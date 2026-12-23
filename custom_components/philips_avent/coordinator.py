"""Data update coordinator for Philips Avent."""

from __future__ import annotations

import logging
import time
from dataclasses import dataclass
from datetime import timedelta
from typing import Any

import aiohttp
from homeassistant.config_entries import ConfigEntry
from homeassistant.core import HomeAssistant, callback
from homeassistant.exceptions import ConfigEntryAuthFailed, HomeAssistantError
from homeassistant.helpers.event import async_call_later
from homeassistant.helpers.update_coordinator import DataUpdateCoordinator, UpdateFailed

from .api import PhilipsAventAPI, TuyaAPIError, is_auth_error
from .const import (
    DPS_ALARM_RECORD,
    DPS_BREATHING,
    DPS_LULLABY_CONTROL,
    DPS_LULLABY_STATE,
    DPS_SENSEIQ_SWITCH,
)
from .events import LULLABY_SETTLE_SECONDS, cloud_poll_needed, lullaby_state_settled
from .lan import TuyaLANClient
from .lan_policy import LOCAL_START_TIMEOUT
from .payload import dps_delta, truncated_dps
from .senseiq import BREATHING_FRESH_SECONDS, BreathingReading, has_senseiq, parse_breathing

LULLABY_STATE_MAP = {"play": "playing", "stop": "stopping"}

_LOGGER = logging.getLogger(__name__)

POLL_FAST = timedelta(seconds=30)
POLL_SLOW = timedelta(seconds=120)


@dataclass
class PhilipsAventData:
    """What a set-up config entry hands to its platforms."""

    api: PhilipsAventAPI
    coordinators: dict[str, PhilipsAventCoordinator]


type PhilipsAventConfigEntry = ConfigEntry[PhilipsAventData]


class PhilipsAventCoordinator(DataUpdateCoordinator[dict[str, Any]]):
    """State of one monitor, over the LAN whenever it can be reached there.

    Two paths that do not mix. The LAN session reads the whole state when it
    comes up and pushes every change after that; while it is up nothing here
    calls the cloud, whether or not there is internet. The cloud is asked only
    for a monitor the LAN cannot reach, and for the alarms of one whose LAN
    protocol does not push them (see events.cloud_poll_needed).
    """

    def __init__(
        self,
        hass: HomeAssistant,
        entry: ConfigEntry,
        api: PhilipsAventAPI,
        camera_id: str,
        camera_name: str,
        local_key: str | None = None,
        lan_ip: str | None = None,
        lan_version: float | None = None,
        product_id: str = "",
    ):
        super().__init__(
            hass,
            _LOGGER,
            config_entry=entry,
            name=f"Philips Avent {camera_name}",
            update_interval=POLL_FAST,
        )
        self.api = api
        self.camera_id = camera_id
        self.camera_name = camera_name
        # The entry knows the product; the rest (schema, firmware) is only filled
        # in when the cloud path is used, so nothing may depend on it.
        self.device_info: dict = {"productId": product_id} if product_id else {}
        # DPS values by key. Empty until either path has delivered; has_state
        # turns true once one of them has reported the whole set, as opposed to
        # the single keys a push carries.
        self.data = {}
        self.has_state = False
        self._local_key = local_key
        self._lan_ip = lan_ip
        self._lan_version = lan_version
        self._lan_client: TuyaLANClient | None = None
        self.last_lan_dps: dict[str, Any] = {}
        self.lan_update_sequence = 0
        self._pending_lullaby: str | None = None
        self._pending_lullaby_since: float | None = None
        self._lullaby_unsub = None
        # The last SenseIQ breathing reading pushed over the LAN and when, on the
        # monotonic clock. Kept apart from `data` so a cloud poll cannot hand
        # back a stale copy as if the camera had just sent it.
        self.breathing: BreathingReading | None = None
        self.breathing_at: float | None = None
        self._breathing_unsub = None

    @property
    def senseiq_on(self) -> bool:
        """Whether SenseIQ is switched on, which only a monitor that has it can be."""
        schema = self.device_info.get("schema")
        if schema and not has_senseiq(schema):
            return False
        return self.data.get(DPS_SENSEIQ_SWITCH) is True

    async def start_local(self) -> bool:
        """Start the LAN session and wait for its first attempt to end.

        True once the monitor answered locally, which is when a start needs no
        cloud at all.
        """
        await self.start_lan()
        if self._lan_client is None:
            return False
        return await self._lan_client.wait_first_attempt(LOCAL_START_TIMEOUT)

    async def start_lan(self) -> None:
        if not self._local_key:
            return
        self._lan_client = TuyaLANClient(
            self.hass,
            self.camera_id,
            self._local_key,
            self._on_lan_dps_update,
            ip=self._lan_ip,
            version=self._lan_version,
        )
        await self._lan_client.start()

    def set_local_key(self, local_key: str) -> None:
        """Adopt a local key learned after construction, before the LAN starts."""
        self._local_key = local_key

    async def stop_lan(self) -> None:
        self._cancel_pending_lullaby()
        if self._breathing_unsub:
            self._breathing_unsub()
            self._breathing_unsub = None
        if self._lan_client:
            await self._lan_client.stop()
            self._lan_client = None

    @property
    def lan_connected(self) -> bool:
        return self._lan_client is not None and self._lan_client.connected

    @property
    def lan_ip(self) -> str:
        """Monitor's address, so the bridge need not repeat the discovery."""
        return (self._lan_client.ip if self._lan_client else None) or ""

    @property
    def lan_protocol_version(self) -> float | None:
        """Protocol the live LAN session negotiated, which decides what it can push."""
        return self._lan_client.protocol_version if self._lan_client else None

    @callback
    def _on_lan_dps_update(self, dps: dict[str, Any], baseline: bool = False) -> None:
        """Merge DPS the LAN session reported into entity state.

        A baseline is the answer to a DP_QUERY sent when the session comes up, so
        it is state and not news: recording it as a push would let a retained
        alert value fire the motion or sound sensor on every reconnect.
        """
        if baseline:
            self.has_state = True
        else:
            self.last_lan_dps = dict(dps)
            self.lan_update_sequence += 1
            if DPS_BREATHING in dps:
                self._record_breathing(dps[DPS_BREATHING])
        _LOGGER.debug(
            "LAN %s for %s: %s",
            "baseline" if baseline else "push",
            self.camera_name,
            truncated_dps(dps),
        )

        dps = self._hold_lullaby_state(dps)
        self._async_show({**self.data, **dps})

    @callback
    def _async_show(self, data: dict[str, Any]) -> None:
        """Put new state on show without touching the poll schedule.

        async_set_updated_data() restarts the poll timer. SenseIQ pushes every
        few seconds, so on a session that does need the poll, for the alarms a
        3.3 monitor never pushes, that poll would never come due.
        """
        self.data = data
        self.last_update_success = True
        self.async_update_listeners()

    @callback
    def _record_breathing(self, raw: Any) -> None:
        """Keep a breathing push, and look again once it has gone stale.

        The camera stops sending when the baby is lifted out, so nothing else
        would tell the entities the crib is empty.
        """
        reading = parse_breathing(raw)
        if reading is None:
            return
        self.breathing = reading
        self.breathing_at = time.monotonic()
        if self._breathing_unsub:
            self._breathing_unsub()
        self._breathing_unsub = async_call_later(self.hass, BREATHING_FRESH_SECONDS, self._breathing_expired)

    @callback
    def _breathing_expired(self, _now=None) -> None:
        self._breathing_unsub = None
        self.async_update_listeners()

    @callback
    def _hold_lullaby_state(self, dps: dict[str, Any]) -> dict[str, Any]:
        """Keep a lullaby state out of entity state until it stands still.

        The camera re-announces `stopping` and then `playing` within a third of a
        second when a viewing session ends, which reached the Lullaby Playing
        sensor as a flicker (issue #72). Holding the value lets such a pair
        cancel itself.
        """
        if DPS_LULLABY_STATE not in dps:
            return dps

        value = dps[DPS_LULLABY_STATE]
        rest = {k: v for k, v in dps.items() if k != DPS_LULLABY_STATE}

        if DPS_LULLABY_STATE not in self.data:
            # Nothing on show yet that could flicker.
            return dps

        if value == self.data.get(DPS_LULLABY_STATE):
            # Already the state on show; nothing to hold or cancel.
            self._cancel_pending_lullaby()
            return rest

        self._pending_lullaby = value
        self._pending_lullaby_since = time.monotonic()
        if self._lullaby_unsub:
            self._lullaby_unsub()
        self._lullaby_unsub = async_call_later(self.hass, LULLABY_SETTLE_SECONDS, self._commit_lullaby_state)
        _LOGGER.debug(
            "Holding lullaby state %r for %s until it settles",
            value,
            self.camera_name,
        )
        return rest

    @callback
    def _cancel_pending_lullaby(self) -> None:
        if self._lullaby_unsub:
            self._lullaby_unsub()
            self._lullaby_unsub = None
        self._pending_lullaby = None
        self._pending_lullaby_since = None

    @callback
    def _commit_lullaby_state(self, _now=None) -> None:
        """Apply a held lullaby state once it has stood still."""
        self._lullaby_unsub = None
        if not lullaby_state_settled(self._pending_lullaby, self._pending_lullaby_since, time.monotonic()):
            return
        value = self._pending_lullaby
        self._pending_lullaby = None
        self._pending_lullaby_since = None
        if value is None:
            return
        _LOGGER.debug("Lullaby state settled at %r for %s", value, self.camera_name)
        self._async_show({**self.data, DPS_LULLABY_STATE: value})

    @callback
    def _apply_optimistic(self, dps: dict, extra: dict | None = None) -> None:
        """Show a delivered command's effect before the monitor confirms it."""
        optimistic = {str(k): v for k, v in dps.items()}
        lullaby_cmd = optimistic.get(DPS_LULLABY_CONTROL)
        if lullaby_cmd in LULLABY_STATE_MAP:
            optimistic[DPS_LULLABY_STATE] = LULLABY_STATE_MAP[lullaby_cmd]
        if extra:
            optimistic.update(extra)
        self._async_show({**self.data, **optimistic})

    async def set_dps(self, dps: dict, *, optimistic: dict | None = None) -> dict:
        """Send a DPS command, over the LAN when there is a session for it.

        A command that reached the monitor locally is done: the monitor reports
        the change onwards itself, so repeating it through the cloud only sends
        the same write out over the internet. The cloud is the path for a
        monitor we cannot reach locally, not a second copy of every press.

        `optimistic` carries values the monitor reports back under a different
        key than the one written, such as the lullaby track in DPS 248.
        """
        result = await self._set_dps_local(dps) or await self._set_dps_cloud(dps)
        self._apply_optimistic(dps, optimistic)
        return result

    async def _set_dps_local(self, dps: dict) -> dict | None:
        """The local path: None when there is no session or the monitor did not take it."""
        if self._lan_client is None or not self._lan_client.connected:
            return None
        result = await self._lan_client.set_dps(dps)
        if result:
            _LOGGER.debug("DPS sent via LAN for %s: %s", self.camera_name, dps)
        return result

    async def _set_dps_cloud(self, dps: dict) -> dict:
        """The cloud path, for a command the LAN could not deliver."""
        try:
            result = await self.api.set_dps(self.camera_id, dps)
        except (TuyaAPIError, aiohttp.ClientError, TimeoutError) as err:
            raise HomeAssistantError(f"The monitor could not be reached over the LAN or the cloud: {err!r}") from err
        _LOGGER.debug("DPS sent via the cloud for %s: %s", self.camera_name, dps)
        return result or {}

    @property
    def alerts_need_the_cloud(self) -> bool:
        """Whether this monitor reports alarms in the record DPS.

        Alarms land in DPS 212 as a timestamped record on some firmwares and in
        250 and 141 as marker values on others, and the model does not say
        which: an SCD973/26 used 212 exclusively while both marker keys stayed
        empty. 212 is also a single slot holding the newest alarm rather than a
        queue, so a second alert overwrites the first and anything the session
        misses is gone. Whether the session can carry it at all depends on the
        protocol version, which is what decides the poll - see
        events.cloud_poll_needed.
        """
        return DPS_ALARM_RECORD in self.data

    async def _async_update_data(self) -> dict:
        needs_cloud = cloud_poll_needed(self.lan_connected, self.alerts_need_the_cloud, self.lan_protocol_version)
        self.update_interval = POLL_FAST if needs_cloud else POLL_SLOW

        if self.has_state and not needs_cloud:
            return self.data
        return await self._read_cloud()

    async def _read_cloud(self) -> dict:
        """The cloud path: the monitor's state as Tuya last saw it.

        A LAN session wins over whatever happens here. One that came up while the
        request was out has newer state than the answer, and one that is up keeps
        its state on show when the cloud fails.
        """
        served_locally = self.lan_connected and self.has_state
        try:
            device = await self.api.get_device(self.camera_id)
        except (TuyaAPIError, aiohttp.ClientError, TimeoutError) as err:
            login_expired = isinstance(err, TuyaAPIError) and is_auth_error(err)
            if self.lan_connected:
                _LOGGER.debug("Cloud poll for %s failed, the LAN session carries on: %r", self.camera_name, err)
                if login_expired and self.config_entry:
                    self.config_entry.async_start_reauth_if_available(self.hass)
                return self.data
            if login_expired:
                raise ConfigEntryAuthFailed(f"Authentication failed: {err}") from err
            raise UpdateFailed(f"Not reachable over the LAN, and the cloud failed: {err!r}") from err

        self.device_info = {**self.device_info, **device}
        if not served_locally and self.lan_connected and self.has_state:
            return self.data
        api_dps = device.get("dps") or {}
        changed = dps_delta(self.data, api_dps)
        if changed:
            _LOGGER.debug("Cloud poll changed DPS for %s: %s", self.camera_name, changed)
        self.has_state = True
        return {**self.data, **api_dps}
