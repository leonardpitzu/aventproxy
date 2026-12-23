"""Camera entity for Philips Avent Baby Monitor."""

from __future__ import annotations

import asyncio
import logging
import shlex
import time

from homeassistant.components.camera import Camera, CameraEntityCapabilities, CameraEntityFeature
from homeassistant.components.ffmpeg import async_get_image as ffmpeg_get_image
from homeassistant.core import HomeAssistant
from homeassistant.helpers.entity_platform import AddConfigEntryEntitiesCallback

from .const import (
    CONF_BRIDGE_HOST,
    CONF_BRIDGE_PORT,
    CONF_SNAPSHOT_INTERVAL,
    CONF_TALKBACK,
    DEFAULT_BRIDGE_HOST,
    DEFAULT_BRIDGE_PORT,
    DEFAULT_SNAPSHOT_INTERVAL,
    DEFAULT_TALKBACK,
    build_rtsp_url,
)
from .coordinator import PhilipsAventConfigEntry, PhilipsAventCoordinator
from .entity import build_device_info

_LOGGER = logging.getLogger(__name__)


async def async_setup_entry(
    hass: HomeAssistant,
    entry: PhilipsAventConfigEntry,
    async_add_entities: AddConfigEntryEntitiesCallback,
) -> None:
    coordinators = entry.runtime_data.coordinators
    bridge_port = entry.options.get(CONF_BRIDGE_PORT, DEFAULT_BRIDGE_PORT)
    bridge_host = entry.options.get(CONF_BRIDGE_HOST, DEFAULT_BRIDGE_HOST)
    snapshot_interval_s = entry.options.get(CONF_SNAPSHOT_INTERVAL, DEFAULT_SNAPSHOT_INTERVAL) * 60
    talkback = entry.options.get(CONF_TALKBACK, DEFAULT_TALKBACK)
    entities = []
    for cam_id, coordinator in coordinators.items():
        entities.append(AventCamera(coordinator, cam_id, bridge_port, bridge_host, snapshot_interval_s, talkback))
    async_add_entities(entities)


class AventCamera(Camera):
    """Camera entity pointing to the WebRTC bridge RTSP stream."""

    _attr_has_entity_name = True
    _attr_name = "Camera"
    _attr_supported_features = CameraEntityFeature.STREAM

    def __init__(
        self,
        coordinator: PhilipsAventCoordinator,
        cam_id: str,
        bridge_port: int = DEFAULT_BRIDGE_PORT,
        bridge_host: str = DEFAULT_BRIDGE_HOST,
        snapshot_interval_s: float = DEFAULT_SNAPSHOT_INTERVAL * 60,
        talkback: bool = DEFAULT_TALKBACK,
    ):
        super().__init__()
        self.coordinator = coordinator
        self._cam_id = cam_id
        self._attr_unique_id = f"{cam_id}_camera"
        self._stream_url = build_rtsp_url(bridge_host, bridge_port, coordinator.camera_name, cam_id)
        self._attr_device_info = build_device_info(coordinator, cam_id)
        # What puts the microphone into Home Assistant's own player.
        self._attr_camera_entity_capabilities = CameraEntityCapabilities(two_way_audio=talkback)
        self._snapshot_interval_s = snapshot_interval_s
        self._snapshot: bytes | None = None
        self._snapshot_at = 0.0
        self._grab: asyncio.Task[bytes | None] | None = None

    async def stream_source(self) -> str:
        return self._stream_url

    async def async_camera_image(
        self,
        width: int | None = None,
        height: int | None = None,
    ) -> bytes | None:
        """A JPEG of the live stream, or the last one within the snapshot interval.

        Required by the `camera.snapshot` service. ffmpeg shares the bridge's
        stream when one is running and starts it when none is. Callers that come
        while a grab is under way wait for that one, and it carries on when Home
        Assistant gives up on a caller after ten seconds.
        """
        if self._snapshot and time.monotonic() - self._snapshot_at < self._snapshot_interval_s:
            return self._snapshot
        if self._grab is None or self._grab.done():
            self._grab = self.hass.async_create_background_task(self._async_grab(), "philips_avent_snapshot")
        return await asyncio.shield(self._grab)

    async def _async_grab(self) -> bytes | None:
        """One full-size frame through the bridge; Home Assistant scales it down.

        Over TCP, because a UDP frame that loses a packet comes out grey. The URL
        is quoted because haffmpeg splits its input like a shell would, and a
        camera name may hold an apostrophe.
        """
        try:
            image = await ffmpeg_get_image(self.hass, f"-rtsp_transport tcp -i {shlex.quote(self._stream_url)}")
        except Exception:
            _LOGGER.exception("ffmpeg snapshot failed for %s", self._stream_url)
            return None
        if image:
            self._snapshot, self._snapshot_at = image, time.monotonic()
        return image or None
