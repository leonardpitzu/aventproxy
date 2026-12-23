"""Shared entity helpers for Philips Avent platforms."""

from __future__ import annotations

from collections.abc import Callable
from typing import TYPE_CHECKING

from homeassistant.config_entries import ConfigEntry
from homeassistant.core import callback
from homeassistant.helpers import entity_registry as er
from homeassistant.helpers.device_registry import DeviceInfo
from homeassistant.helpers.entity import Entity
from homeassistant.helpers.entity_platform import AddConfigEntryEntitiesCallback

from .const import DEFAULT_MODEL, DOMAIN, PRODUCT_ID_TO_MODEL

if TYPE_CHECKING:
    from .coordinator import PhilipsAventCoordinator


def build_device_info(coordinator, cam_id: str) -> DeviceInfo:
    """Device registry info shared by every platform.

    The model falls back to a family-generic name because the Tuya productId
    is shared across SCD9xx variants and cannot identify the exact model
    (issue #42). The raw productId is still surfaced as ``model_id`` so it
    shows up in the device page and in diagnostics.
    """
    product_id = (coordinator.device_info or {}).get("productId") or ""
    # Built in one call (DeviceInfo is a dataclass since Home Assistant 2026.12).
    # model_id is only passed when known: None would clear the registry value.
    return DeviceInfo(
        identifiers={(DOMAIN, cam_id)},
        name=coordinator.camera_name,
        manufacturer="Philips",
        model=PRODUCT_ID_TO_MODEL.get(product_id, DEFAULT_MODEL),
        **({"model_id": product_id} if product_id else {}),
    )


def add_while_on(
    coordinator: PhilipsAventCoordinator,
    entry: ConfigEntry,
    async_add_entities: AddConfigEntryEntitiesCallback,
    platform: str,
    build: Callable[[], list[Entity]],
    is_on: Callable[[], bool],
) -> None:
    """Show these entities only while their feature is switched on in the monitor.

    A feature that is off reports nothing, so its entities would sit there
    unknown for good. They appear when the monitor reports the feature on and
    leave when it reports it off. Leaving means the registry too, or Home
    Assistant would list them as no longer provided; it remembers the id and the
    user's changes and gives them back when the entity returns.

    Until the monitor has reported its state nothing is decided: entities that
    were there before stay, new ones wait.
    """
    registry = er.async_get(coordinator.hass)
    unique_ids = [entity.unique_id for entity in build()]
    shown = False

    def _registered() -> list[str]:
        found = (registry.async_get_entity_id(platform, DOMAIN, unique_id) for unique_id in unique_ids if unique_id)
        return [entity_id for entity_id in found if entity_id]

    @callback
    def _follow() -> None:
        nonlocal shown
        wanted = is_on() if coordinator.has_state else shown or bool(_registered())
        if wanted and not shown:
            async_add_entities(build())
        elif not wanted:
            for entity_id in _registered():
                registry.async_remove(entity_id)
        shown = wanted

    entry.async_on_unload(coordinator.async_add_listener(_follow))
    _follow()
