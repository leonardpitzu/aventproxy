"""Local first, cloud second: what a monitor on the LAN needs the internet for.

Nothing, once its key is stored. These tests run the real coordinator and LAN
client against a fake tinytuya device, with the cloud either cut off or counted,
so a cloud call creeping back into the local path fails here rather than in a
house without internet.
"""

from __future__ import annotations

import asyncio
import base64
import json
import shlex
import time
from collections.abc import Callable, Iterator
from typing import Any
from unittest.mock import AsyncMock, MagicMock, patch

import aiohttp
import pytest
from homeassistant.config_entries import ConfigEntryState
from homeassistant.core import HomeAssistant
from homeassistant.exceptions import HomeAssistantError
from homeassistant.helpers import entity_registry as er
from homeassistant.util import dt as dt_util
from pytest_homeassistant.common import MockConfigEntry

from custom_components.philips_avent.api import TuyaAPIError
from custom_components.philips_avent.camera import AventCamera
from custom_components.philips_avent.camera import async_setup_entry as async_setup_camera
from custom_components.philips_avent.const import CONF_SID, CONF_UID, DOMAIN

PACKAGE = "custom_components.philips_avent"
CAM_ID = "cam1"
MONITOR_IP = "192.0.2.5"
CAMERA = {
    "id": CAM_ID,
    "name": "Nursery",
    "product_id": "demo-product",
    "local_key": "local-key",
    "password": "lan-password",
    "lan_ip": MONITOR_IP,
    "lan_version": 3.5,
}
# What a monitor with every optional feature switched off answers.
BASELINE = {"1": False, "134": False, "138": False, "139": False, "207": 2150, "209": 60, "237": "0", "246": "stopping"}
OFFLINE = aiohttp.ClientConnectionError("no route")


class FakeMonitor:
    """The monitor's port 6668, shared by every socket the client opens."""

    def __init__(self) -> None:
        self.reachable = True
        self.dps: dict[str, Any] | None = dict(BASELINE)
        self.frames: list[dict[str, Any]] = []
        self.write_result: dict[str, Any] | None = None
        self.writes: list[tuple[str, Any]] = []
        self.versions: list[float] = []
        self.scans = 0
        self.scan_error: Exception | None = None

    def scan(self, **_kwargs: Any) -> dict[str, dict[str, Any]]:
        self.scans += 1
        if self.scan_error:
            error, self.scan_error = self.scan_error, None
            raise error
        return {MONITOR_IP: {"gwId": CAM_ID, "version": "3.5"}} if self.reachable else {}

    def device(self, _dev_id: str, _ip: str, _key: str, version: float = 3.3) -> MagicMock:
        self.versions.append(version)
        device = MagicMock()
        device._get_socket = lambda _renew: True if self.reachable else 905
        device.status = lambda: {"dps": dict(self.dps)} if self.dps else {"Err": "904"}
        device.receive = self._receive
        device.heartbeat = lambda nowait=False: None if self.reachable else {"Err": "902"}
        device.set_value = self._write
        return device

    def _receive(self) -> dict[str, Any] | None:
        if not self.reachable:
            return {"Err": "905", "Error": "offline"}
        if self.frames:
            return self.frames.pop(0)
        time.sleep(0.005)
        return None

    def _write(self, key: str, value: Any) -> dict[str, Any] | None:
        self.writes.append((key, value))
        return self.write_result


@pytest.fixture
def monitor() -> Iterator[FakeMonitor]:
    fake = FakeMonitor()
    with (
        patch(f"{PACKAGE}.lan.tinytuya.Device", fake.device),
        patch(f"{PACKAGE}.lan.tinytuya.deviceScan", fake.scan),
        patch(f"{PACKAGE}.lan.reconnect_delay", return_value=0.01),
        patch(f"{PACKAGE}.async_configure_bridge_app", AsyncMock()),
    ):
        yield fake


@pytest.fixture
def cloud() -> Iterator[MagicMock]:
    """A cloud that cannot be reached, until a test says otherwise."""
    api = MagicMock(device_id="dev1")
    for call in ("get_device", "get_rtc_config", "set_dps", "discover_cameras"):
        setattr(api, call, AsyncMock(side_effect=OFFLINE))
    with patch(f"{PACKAGE}.PhilipsAventAPI", return_value=api):
        yield api


def _cloud_calls(api: MagicMock) -> int:
    return sum(
        getattr(api, call).await_count for call in ("get_device", "get_rtc_config", "set_dps", "discover_cameras")
    )


async def _setup(hass: HomeAssistant, *cameras: dict[str, Any]) -> MockConfigEntry:
    entry = MockConfigEntry(
        domain=DOMAIN,
        data={CONF_SID: "sid", CONF_UID: "uid", "device_id": "dev1", "cameras": list(cameras) or [CAMERA]},
    )
    entry.add_to_hass(hass)
    with patch.object(hass.config_entries, "async_forward_entry_setups", AsyncMock()):
        await hass.config_entries.async_setup(entry.entry_id)
    return entry


async def _until(hass: HomeAssistant, condition: Callable[[], bool], timeout: float = 3.0) -> None:
    """Let the LAN listener run until it has done what the test waits for."""
    deadline = time.monotonic() + timeout
    while not condition():
        assert time.monotonic() < deadline, "timed out waiting for the LAN listener"
        await asyncio.sleep(0.01)


async def _stop(entry: MockConfigEntry) -> None:
    for coordinator in entry.runtime_data.coordinators.values():
        await coordinator.stop_lan()


# ---------------------------------------------------------------------------
# start
# ---------------------------------------------------------------------------


async def test_a_restart_without_internet_loads_from_the_lan(hass: HomeAssistant, monitor, cloud) -> None:
    entry = await _setup(hass)
    assert entry.state is ConfigEntryState.LOADED
    coordinator = entry.runtime_data.coordinators[CAM_ID]
    assert coordinator.data == BASELINE
    assert coordinator.last_update_success
    assert _cloud_calls(cloud) == 0
    await _stop(entry)


async def test_the_lan_is_used_even_when_the_cloud_would_answer(hass: HomeAssistant, monitor, cloud) -> None:
    cloud.get_device = AsyncMock(return_value={"dps": {"207": 9999}})
    entry = await _setup(hass)
    coordinator = entry.runtime_data.coordinators[CAM_ID]
    await coordinator.async_refresh()
    assert coordinator.data["207"] == BASELINE["207"]
    assert _cloud_calls(cloud) == 0
    await _stop(entry)


async def test_a_known_address_skips_the_scan_and_keeps_the_protocol(hass: HomeAssistant, monitor, cloud) -> None:
    entry = await _setup(hass)
    assert monitor.scans == 0
    assert set(monitor.versions) == {3.5}
    await _stop(entry)


async def test_an_address_without_a_protocol_is_scanned_for(hass: HomeAssistant, monitor, cloud) -> None:
    """An entry from before the protocol was stored must not settle for 3.3, which pushes no alarms."""
    entry = await _setup(hass, {k: v for k, v in CAMERA.items() if k != "lan_version"})
    assert monitor.scans == 1
    assert monitor.versions[0] == 3.5
    assert entry.data["cameras"][0]["lan_version"] == 3.5
    await _stop(entry)


async def test_the_cloud_takes_over_when_the_lan_cannot(hass: HomeAssistant, monitor, cloud) -> None:
    monitor.reachable = False
    cloud.get_device = AsyncMock(return_value={"dps": {"207": 1900}})
    entry = await _setup(hass)
    assert entry.state is ConfigEntryState.LOADED
    coordinator = entry.runtime_data.coordinators[CAM_ID]
    assert coordinator.data == {"207": 1900}

    # And hands back as soon as the monitor answers locally.
    monitor.reachable = True
    await _until(hass, lambda: coordinator.lan_connected and coordinator.data["207"] == BASELINE["207"])
    calls = _cloud_calls(cloud)
    await coordinator.async_refresh()
    assert _cloud_calls(cloud) == calls
    await _stop(entry)


async def test_no_lan_and_no_cloud_is_retried(hass: HomeAssistant, monitor, cloud) -> None:
    monitor.reachable = False
    entry = await _setup(hass)
    assert entry.state is ConfigEntryState.SETUP_RETRY


async def test_an_expired_login_does_not_end_the_local_retries(hass: HomeAssistant, monitor, cloud) -> None:
    monitor.reachable = False
    cloud.get_device = AsyncMock(side_effect=TuyaAPIError("USER_SESSION_LOSS", "gone"))
    entry = await _setup(hass)
    assert entry.state is ConfigEntryState.SETUP_RETRY
    assert [flow["context"]["source"] for flow in hass.config_entries.flow.async_progress()] == ["reauth"]


async def test_one_unreachable_monitor_does_not_hold_back_the_other(hass: HomeAssistant, monitor, cloud) -> None:
    entry = await _setup(hass, CAMERA, {**CAMERA, "id": "cam2", "lan_ip": "", "lan_version": None})
    assert entry.state is ConfigEntryState.LOADED
    assert entry.runtime_data.coordinators[CAM_ID].last_update_success
    assert not entry.runtime_data.coordinators["cam2"].last_update_success
    await _stop(entry)


# ---------------------------------------------------------------------------
# commands
# ---------------------------------------------------------------------------


async def test_a_command_the_monitor_took_stays_local(hass: HomeAssistant, monitor, cloud) -> None:
    entry = await _setup(hass)
    coordinator = entry.runtime_data.coordinators[CAM_ID]
    await coordinator.set_dps({"138": True})
    assert monitor.writes == [("138", True)]
    assert coordinator.data["138"] is True
    assert _cloud_calls(cloud) == 0
    await _stop(entry)


async def test_a_command_the_monitor_did_not_take_goes_to_the_cloud(hass: HomeAssistant, monitor, cloud) -> None:
    cloud.set_dps = AsyncMock(return_value={"success": True})
    entry = await _setup(hass)
    coordinator = entry.runtime_data.coordinators[CAM_ID]
    monitor.write_result = {"Err": "905", "Error": "offline"}
    await coordinator.set_dps({"138": True})
    cloud.set_dps.assert_awaited_once_with(CAM_ID, {"138": True})
    await _stop(entry)


async def test_a_command_nothing_delivered_is_an_error_and_not_shown(hass: HomeAssistant, monitor, cloud) -> None:
    entry = await _setup(hass)
    coordinator = entry.runtime_data.coordinators[CAM_ID]
    monitor.write_result = {"Err": "905", "Error": "offline"}
    with pytest.raises(HomeAssistantError):
        await coordinator.set_dps({"138": True})
    assert coordinator.data["138"] is False
    await _stop(entry)


# ---------------------------------------------------------------------------
# the session
# ---------------------------------------------------------------------------


async def test_a_heartbeat_nobody_answers_ends_the_session(hass: HomeAssistant, monitor, cloud) -> None:
    entry = await _setup(hass)
    client = entry.runtime_data.coordinators[CAM_ID]._lan_client
    monitor.reachable = False
    assert client._send_heartbeat() == (False, None)
    await _stop(entry)


async def test_the_listener_survives_an_unexpected_error(hass: HomeAssistant, monitor, cloud) -> None:
    monitor.scan_error = OSError("address in use")
    with patch(f"{PACKAGE}.lan.RECONNECT_DELAY", 0.01):
        cloud.get_device = AsyncMock(return_value={"dps": {}})
        entry = await _setup(hass, {**CAMERA, "lan_ip": ""})
        coordinator = entry.runtime_data.coordinators[CAM_ID]
        await _until(hass, lambda: coordinator.lan_connected)
    await _stop(entry)


async def test_pushes_do_not_put_off_the_cloud_poll(hass: HomeAssistant, monitor, cloud) -> None:
    """A 3.3 session needs the poll for alarms, and SenseIQ pushes every few seconds."""
    entry = await _setup(hass)
    coordinator = entry.runtime_data.coordinators[CAM_ID]
    unsub = coordinator.async_add_listener(lambda: None)
    scheduled = coordinator._unsub_refresh
    coordinator._on_lan_dps_update({"207": 2200})
    assert coordinator.data["207"] == 2200
    assert coordinator._unsub_refresh is scheduled
    unsub()
    await _stop(entry)


# ---------------------------------------------------------------------------
# features switched off on the monitor
# ---------------------------------------------------------------------------

SENSEIQ = {"in_bed", "moving", "breathing_rate", "sleep_stage", "sleep_time", "in_bed_since"}
DETECTORS = {"motion_detected", "sound_detected"}


def _shown(hass: HomeAssistant, entry: MockConfigEntry) -> set[str]:
    entries = er.async_entries_for_config_entry(er.async_get(hass), entry.entry_id)
    return {item.unique_id.removeprefix(f"{CAM_ID}_") for item in entries}


@pytest.fixture
async def loaded(hass: HomeAssistant, monitor, cloud) -> Callable:
    """Set the entry up with its real binary_sensor and sensor platforms."""

    async def _load(**registered: str) -> MockConfigEntry:
        entry = MockConfigEntry(
            domain=DOMAIN,
            data={CONF_SID: "sid", CONF_UID: "uid", "device_id": "dev1", "cameras": [CAMERA]},
        )
        entry.add_to_hass(hass)
        registry = er.async_get(hass)
        for suffix, entity_id in registered.items():
            platform, object_id = entity_id.split(".")
            registry.async_get_or_create(
                platform, DOMAIN, f"{CAM_ID}_{suffix}", suggested_object_id=object_id, config_entry=entry
            )
        with patch(f"{PACKAGE}.PLATFORMS", ["binary_sensor", "sensor"]):
            assert await hass.config_entries.async_setup(entry.entry_id)
            await hass.async_block_till_done()
        return entry

    return _load


async def test_features_switched_off_are_hidden(hass: HomeAssistant, loaded) -> None:
    entry = await loaded(moving="binary_sensor.rex_moving", motion_detected="binary_sensor.rex_motion")
    assert not _shown(hass, entry) & (SENSEIQ | DETECTORS)
    assert "temperature" in _shown(hass, entry)
    await _stop(entry)


async def test_a_feature_switched_on_and_off_comes_and_goes(hass: HomeAssistant, loaded) -> None:
    entry = await loaded(motion_detected="binary_sensor.rex_motion")
    coordinator = entry.runtime_data.coordinators[CAM_ID]

    coordinator._on_lan_dps_update({"1": True, "134": True})
    await hass.async_block_till_done()
    assert _shown(hass, entry) >= SENSEIQ | {"motion_detected"}
    assert "sound_detected" not in _shown(hass, entry)
    # The entity comes back under the id it had, so nothing that uses it breaks.
    assert hass.states.get("binary_sensor.rex_motion") is not None

    coordinator._on_lan_dps_update({"1": False, "134": False})
    await hass.async_block_till_done()
    assert not _shown(hass, entry) & (SENSEIQ | DETECTORS)
    assert hass.states.get("binary_sensor.rex_motion") is None

    coordinator._on_lan_dps_update({"134": True})
    await hass.async_block_till_done()
    assert hass.states.get("binary_sensor.rex_motion") is not None
    await _stop(entry)


async def test_a_monitor_without_the_switches_keeps_its_detectors(hass: HomeAssistant, loaded, monitor) -> None:
    monitor.dps = {"207": 2150}
    entry = await loaded()
    assert _shown(hass, entry) >= DETECTORS
    assert not _shown(hass, entry) & SENSEIQ
    await _stop(entry)


async def test_the_end_of_a_timer_shows_while_the_timer_is_on(hass: HomeAssistant, loaded, monitor) -> None:
    monitor.dps = {**BASELINE, "243": False, "244": 1800}
    entry = await loaded()
    coordinator = entry.runtime_data.coordinators[CAM_ID]
    assert not {item for item in _shown(hass, entry) if item.endswith("_ends")}

    coordinator._on_lan_dps_update({"243": True})
    coordinator._async_show({**coordinator.data, "246": "playing"})
    await hass.async_block_till_done()
    entity_id = er.async_get(hass).async_get_entity_id("sensor", DOMAIN, f"{CAM_ID}_lullaby_ends")
    ends_at = dt_util.parse_datetime(hass.states.get(entity_id).state)
    assert abs((ends_at - dt_util.utcnow()).total_seconds() - 1800) < 5

    coordinator._on_lan_dps_update({"243": False})
    await hass.async_block_till_done()
    assert hass.states.get(entity_id) is None
    await _stop(entry)


# ---------------------------------------------------------------------------
# alarms
# ---------------------------------------------------------------------------


def _alarm(at: float) -> str:
    return base64.b64encode(json.dumps({"cmd": "ipc_motion", "time": int(at)}).encode()).decode()


async def test_an_alarm_counts_when_the_monitor_clock_is_wrong(hass: HomeAssistant, loaded, monitor) -> None:
    """The monitor sets its clock over the internet, so without it the stamp is years off."""
    monitor.dps = {**BASELINE, "134": True}
    entry = await loaded()
    coordinator = entry.runtime_data.coordinators[CAM_ID]
    motion = er.async_get(hass).async_get_entity_id("binary_sensor", DOMAIN, f"{CAM_ID}_motion_detected")
    assert hass.states.get(motion).state == "off"

    coordinator._on_lan_dps_update({"212": _alarm(86_400)})
    assert hass.states.get(motion).state == "on"
    await _stop(entry)
    await hass.config_entries.async_unload(entry.entry_id)


# ---------------------------------------------------------------------------
# snapshots
# ---------------------------------------------------------------------------


async def test_a_snapshot_is_shared_and_reused(hass: HomeAssistant, monitor, cloud) -> None:
    entry = await _setup(hass)
    coordinator = entry.runtime_data.coordinators[CAM_ID]
    coordinator.camera_name = "Rex's room"
    camera = AventCamera(coordinator, CAM_ID, snapshot_interval_s=60)
    camera.hass = hass
    with patch(f"{PACKAGE}.camera.ffmpeg_get_image", AsyncMock(return_value=b"jpeg")) as grab:
        assert await asyncio.gather(camera.async_camera_image(), camera.async_camera_image()) == [b"jpeg"] * 2
        assert await camera.async_camera_image() == b"jpeg"
    grab.assert_awaited_once()
    # haffmpeg splits its input like a shell, which an apostrophe must survive.
    assert shlex.split(grab.await_args.args[1]) == ["-rtsp_transport", "tcp", "-i", camera._stream_url]
    await _stop(entry)


# ---------------------------------------------------------------------------
# push to talk
# ---------------------------------------------------------------------------


@pytest.mark.parametrize(("options", "talks"), [({}, False), ({"talkback": True}, True)])
async def test_the_microphone_is_offered_only_with_two_way_audio_on(
    hass: HomeAssistant, monitor, cloud, options: dict[str, bool], talks: bool
) -> None:
    entry = await _setup(hass)
    hass.config_entries.async_update_entry(entry, options=options)
    cameras: list[AventCamera] = []
    await async_setup_camera(hass, entry, cameras.extend)
    assert [c.camera_entity_capabilities.two_way_audio for c in cameras] == [talks]
    await _stop(entry)


# ---------------------------------------------------------------------------
# the bridge app
# ---------------------------------------------------------------------------


@pytest.mark.parametrize(("options", "bind"), [({}, "127.0.0.1"), ({"network_access": True}, "")])
async def test_the_stream_is_open_to_others_only_on_request(
    hass: HomeAssistant, monitor, cloud, options: dict[str, bool], bind: str
) -> None:
    entry = MockConfigEntry(
        domain=DOMAIN,
        data={CONF_SID: "sid", CONF_UID: "uid", "device_id": "dev1", "cameras": [CAMERA]},
        options=options,
    )
    entry.add_to_hass(hass)
    with (
        patch.object(hass.config_entries, "async_forward_entry_setups", AsyncMock()),
        patch(f"{PACKAGE}.async_configure_bridge_app", AsyncMock()) as configure,
    ):
        await hass.config_entries.async_setup(entry.entry_id)
        await hass.async_block_till_done()
    assert configure.await_args.args[1]["bind"] == bind
    await _stop(entry)
