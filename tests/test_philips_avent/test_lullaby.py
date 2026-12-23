"""Tests for the lullaby track ids, which differ from firmware to firmware."""

from __future__ import annotations

import json
from unittest.mock import AsyncMock, MagicMock

import pytest
from homeassistant.exceptions import HomeAssistantError

from custom_components.philips_avent.lullaby import (
    LULLABY_RUNS,
    LULLABY_TRACKS,
    reported_track_id,
    track_id_like,
    track_name,
)
from custom_components.philips_avent.select import AventLullabySelect

# As an SCD973 reports it, with the quotes escaped once too often.
ESCAPED = r"{\"bizcode\":\"phi-no-bm\",\"id\":15400203,\"errcode\":0}"
PLAIN = '{"bizcode":"phi-no-bm","id":15400203,"errcode":0}'


@pytest.mark.parametrize(
    ("report", "track_id"),
    [(ESCAPED, 15400203), (PLAIN, 15400203), ("", None), ("{}", None), ("[]", None), ("no json", None), (None, None)],
)
def test_the_reported_track(report: str | None, track_id: int | None) -> None:
    assert reported_track_id(report) == track_id


def test_names_seen_on_a_monitor() -> None:
    assert track_name(15400203) == "Golden Slumbers"
    assert track_name(15400204) == "Hush Little Baby"
    assert track_name(3542155) == "Brahms' Lullaby"
    assert track_name(18768535) == "Brahms' Lullaby"  # this run counts down


def test_ids_outside_every_run_have_no_name() -> None:
    for track_id in (None, 0, 15400199, 15400215, 18768537):
        assert track_name(track_id) is None
        assert track_id_like("White Noise", track_id) is None


def test_runs_do_not_overlap_and_translate_back() -> None:
    ids = [first + step * i for first, step in LULLABY_RUNS for i in range(len(LULLABY_TRACKS))]
    assert len(set(ids)) == len(LULLABY_RUNS) * 15
    for track_id in ids:
        assert track_id_like(track_name(track_id), track_id) == track_id


def _select(report: str | None) -> AventLullabySelect:
    data = {} if report is None else {"248": report}
    return AventLullabySelect(MagicMock(data=data, device_info={}, set_dps=AsyncMock()), "cam1")


async def test_a_track_is_picked_from_the_monitors_own_run() -> None:
    select = _select(ESCAPED)
    assert select.current_option == "Golden Slumbers"
    await select.async_select_option("Baa Baa Black Sheep")
    (written,), kwargs = select.coordinator.set_dps.await_args
    assert written["201"] == "play"
    assert json.loads(written["202"]) == {"bizcode": "phi-no-bm", "id": 15400200}
    assert reported_track_id(kwargs["optimistic"]["248"]) == 15400200


@pytest.mark.parametrize("report", [None, '{"id": 1}'])
async def test_no_id_is_guessed(report: str | None) -> None:
    select = _select(report)
    assert select.current_option is None
    with pytest.raises(HomeAssistantError):
        await select.async_select_option("White Noise")
    select.coordinator.set_dps.assert_not_awaited()
