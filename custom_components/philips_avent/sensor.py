"""Sensor entities for Philips Avent Baby Monitor."""

from __future__ import annotations

import time
from dataclasses import dataclass
from datetime import UTC, datetime

from homeassistant.components.sensor import (
    SensorDeviceClass,
    SensorEntity,
    SensorStateClass,
)
from homeassistant.const import Platform, UnitOfTemperature, UnitOfTime
from homeassistant.core import HomeAssistant, callback
from homeassistant.helpers.entity_platform import AddConfigEntryEntitiesCallback
from homeassistant.helpers.update_coordinator import CoordinatorEntity
from homeassistant.util import dt as dt_util

from .const import (
    DPS_LIGHT_TIMER,
    DPS_LIGHT_TIMER_LENGTH,
    DPS_LIGHT_TIMER_SWITCH,
    DPS_LULLABY_STATE,
    DPS_LULLABY_TIMER,
    DPS_LULLABY_TIMER_LENGTH,
    DPS_LULLABY_TIMER_SWITCH,
    DPS_NIGHT_LIGHT,
    DPS_SLEEP_SESSION,
    DPS_TEMPERATURE,
)
from .coordinator import PhilipsAventConfigEntry, PhilipsAventCoordinator
from .entity import add_while_on, build_device_info
from .run_timer import RunTimer
from .senseiq import SLEEP_STAGES, SleepSession, occupied_reading, parse_sleep_session


async def async_setup_entry(
    hass: HomeAssistant,
    entry: PhilipsAventConfigEntry,
    async_add_entities: AddConfigEntryEntitiesCallback,
) -> None:
    coordinators = entry.runtime_data.coordinators
    async_add_entities(AventTemperatureSensor(coordinator, cam_id) for cam_id, coordinator in coordinators.items())
    for cam_id, coordinator in coordinators.items():
        _add_senseiq(coordinator, cam_id, entry, async_add_entities)
        for description in RUN_TIMERS:
            _add_run_timer(coordinator, cam_id, entry, async_add_entities, description)


@dataclass(frozen=True)
class RunTimerDescription:
    """The data points behind one "ends" sensor."""

    name: str
    icon: str
    switch_dps: str
    # Where the length is reported, first choice first: a baseline holds only
    # some of these keys.
    length_dps: tuple[str, str]
    # The data point that says the lullaby or light runs, and its value then.
    state_dps: str
    running_value: str | bool


RUN_TIMERS = (
    RunTimerDescription(
        name="Lullaby Ends",
        icon="mdi:timer-music-outline",
        switch_dps=DPS_LULLABY_TIMER_SWITCH,
        length_dps=(DPS_LULLABY_TIMER, DPS_LULLABY_TIMER_LENGTH),
        state_dps=DPS_LULLABY_STATE,
        running_value="playing",
    ),
    RunTimerDescription(
        name="Night Light Ends",
        icon="mdi:timer-outline",
        switch_dps=DPS_LIGHT_TIMER_SWITCH,
        length_dps=(DPS_LIGHT_TIMER, DPS_LIGHT_TIMER_LENGTH),
        state_dps=DPS_NIGHT_LIGHT,
        running_value=True,
    ),
)


def _add_senseiq(
    coordinator: PhilipsAventCoordinator,
    cam_id: str,
    entry: PhilipsAventConfigEntry,
    async_add_entities: AddConfigEntryEntitiesCallback,
) -> None:
    def _build() -> list[SensorEntity]:
        return [
            AventBreathingRate(coordinator, cam_id),
            AventSleepStage(coordinator, cam_id),
            AventSleepTime(coordinator, cam_id),
            AventInBedSince(coordinator, cam_id),
        ]

    add_while_on(coordinator, entry, async_add_entities, Platform.SENSOR, _build, lambda: coordinator.senseiq_on)


def _add_run_timer(
    coordinator: PhilipsAventCoordinator,
    cam_id: str,
    entry: PhilipsAventConfigEntry,
    async_add_entities: AddConfigEntryEntitiesCallback,
    description: RunTimerDescription,
) -> None:
    """Follow a timer all the time, and show when it ends while it is switched on."""
    timer = RunTimer()

    @callback
    def _follow() -> None:
        dps = coordinator.data
        running = None
        if description.state_dps in dps and description.switch_dps in dps:
            running = dps[description.switch_dps] is True and dps[description.state_dps] == description.running_value
        length_s = next((dps[key] for key in description.length_dps if dps.get(key)), None)
        timer.update(running, length_s, dt_util.utcnow())

    # Registered ahead of the entity, so the entity reads a timer that is current.
    entry.async_on_unload(coordinator.async_add_listener(_follow))
    _follow()
    add_while_on(
        coordinator,
        entry,
        async_add_entities,
        Platform.SENSOR,
        lambda: [AventRunEnd(coordinator, cam_id, description, timer)],
        lambda: coordinator.data.get(description.switch_dps) is True,
    )


class AventRunEnd(CoordinatorEntity, SensorEntity):
    """When the running lullaby or night light timer ends."""

    _attr_has_entity_name = True
    _attr_device_class = SensorDeviceClass.TIMESTAMP

    def __init__(
        self,
        coordinator: PhilipsAventCoordinator,
        cam_id: str,
        description: RunTimerDescription,
        timer: RunTimer,
    ):
        super().__init__(coordinator)
        self._timer = timer
        self._attr_name = description.name
        self._attr_icon = description.icon
        self._attr_unique_id = f"{cam_id}_{description.name.lower().replace(' ', '_')}"
        self._attr_device_info = build_device_info(coordinator, cam_id)

    @property
    def native_value(self) -> datetime | None:
        return self._timer.ends_at


class AventTemperatureSensor(CoordinatorEntity, SensorEntity):
    _attr_device_class = SensorDeviceClass.TEMPERATURE
    _attr_state_class = SensorStateClass.MEASUREMENT
    _attr_native_unit_of_measurement = UnitOfTemperature.CELSIUS
    _attr_has_entity_name = True
    _attr_name = "Temperature"

    def __init__(self, coordinator: PhilipsAventCoordinator, cam_id: str):
        super().__init__(coordinator)
        self._cam_id = cam_id
        self._attr_unique_id = f"{cam_id}_temperature"
        self._attr_device_info = build_device_info(coordinator, cam_id)

    @property
    def native_value(self) -> float | None:
        dps = self.coordinator.data
        if dps and DPS_TEMPERATURE in dps:
            return dps[DPS_TEMPERATURE] / 100.0
        return None


class AventSenseIQSensor(CoordinatorEntity, SensorEntity):
    """SenseIQ data, which only ever arrives over the LAN session."""

    _attr_has_entity_name = True

    def __init__(self, coordinator: PhilipsAventCoordinator, cam_id: str, unique_suffix: str):
        super().__init__(coordinator)
        self._cam_id = cam_id
        self._attr_unique_id = f"{cam_id}_{unique_suffix}"
        self._attr_device_info = build_device_info(coordinator, cam_id)

    @property
    def available(self) -> bool:
        return super().available and self.coordinator.lan_connected

    def _session(self) -> SleepSession | None:
        return parse_sleep_session((self.coordinator.data or {}).get(DPS_SLEEP_SESSION))


class AventBreathingRate(AventSenseIQSensor):
    """Breaths per minute.

    The camera measures only while the baby lies still and sends 0 while it
    moves, so the last measured rate is held through movement rather than
    dropping to unknown every few seconds. It clears once the crib is empty.
    """

    _attr_name = "Breathing Rate"
    _attr_icon = "mdi:lungs"
    _attr_native_unit_of_measurement = "breaths/min"
    _attr_state_class = SensorStateClass.MEASUREMENT

    def __init__(self, coordinator: PhilipsAventCoordinator, cam_id: str):
        super().__init__(coordinator, cam_id, "breathing_rate")
        self._update_rate()

    @callback
    def _handle_coordinator_update(self) -> None:
        self._update_rate()
        super()._handle_coordinator_update()

    @callback
    def _update_rate(self) -> None:
        reading = occupied_reading(self.coordinator.breathing, self.coordinator.breathing_at, time.monotonic())
        if reading is None:
            self._attr_native_value = None
        elif reading.breathing_rate:
            self._attr_native_value = reading.breathing_rate


class AventSleepStage(AventSenseIQSensor):
    _attr_name = "Sleep Stage"
    # For the state labels in strings.json; the name above still wins.
    _attr_translation_key = "sleep_stage"
    _attr_icon = "mdi:sleep"
    _attr_device_class = SensorDeviceClass.ENUM
    # The whole session rides along for dashboards; recording it every minute
    # would only repeat the stage history the state already keeps.
    _unrecorded_attributes = frozenset({"stage_duration", "session_duration", "history"})

    def __init__(self, coordinator: PhilipsAventCoordinator, cam_id: str):
        super().__init__(coordinator, cam_id, "sleep_stage")
        self._attr_options = list(SLEEP_STAGES.values())

    @property
    def native_value(self) -> str | None:
        session = self._session()
        return session.stage if session else None

    @property
    def extra_state_attributes(self) -> dict | None:
        session = self._session()
        if session is None:
            return None
        return {
            "stage_duration": session.stage_duration,
            "session_duration": session.duration,
            "history": [{"stage": stage, "seconds": seconds} for stage, seconds in session.history],
        }


class AventSleepTime(AventSenseIQSensor):
    """Light plus deep sleep in the current session.

    Not the session length the camera reports, which keeps counting while the
    baby is awake or out of bed.
    """

    _attr_name = "Sleep Time"
    _attr_icon = "mdi:bed-clock"
    _attr_device_class = SensorDeviceClass.DURATION
    _attr_native_unit_of_measurement = UnitOfTime.SECONDS
    _attr_suggested_unit_of_measurement = UnitOfTime.MINUTES

    def __init__(self, coordinator: PhilipsAventCoordinator, cam_id: str):
        super().__init__(coordinator, cam_id, "sleep_time")

    @property
    def native_value(self) -> int | None:
        session = self._session()
        return session.asleep if session else None


class AventInBedSince(AventSenseIQSensor):
    _attr_name = "In Bed Since"
    _attr_icon = "mdi:bed"
    _attr_device_class = SensorDeviceClass.TIMESTAMP

    def __init__(self, coordinator: PhilipsAventCoordinator, cam_id: str):
        super().__init__(coordinator, cam_id, "in_bed_since")

    @property
    def native_value(self) -> datetime | None:
        session = self._session()
        if session is None or not session.started:
            return None
        return datetime.fromtimestamp(session.started, tz=UTC)
