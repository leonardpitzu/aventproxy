"""When a lullaby or night light timer ends, from the states the monitor reports."""

from __future__ import annotations

from datetime import UTC, datetime, timedelta

from custom_components.philips_avent.run_timer import RunTimer

START = datetime(2026, 1, 1, 20, 0, tzinfo=UTC)
MINUTE = timedelta(minutes=1)


def _started(length_s: int | None = 600) -> RunTimer:
    timer = RunTimer()
    timer.update(False, length_s, START - MINUTE)
    timer.update(True, length_s, START)
    return timer


def test_a_run_ends_its_length_after_it_started():
    timer = _started()
    timer.update(True, 600, START + MINUTE)
    assert timer.ends_at == START + 10 * MINUTE


def test_a_run_already_going_has_no_known_end():
    timer = RunTimer()
    timer.update(None, 600, START)
    timer.update(True, 600, START)
    assert timer.ends_at is None


def test_a_new_length_restarts_the_timer():
    timer = _started()
    timer.update(True, 1800, START + MINUTE)
    assert timer.ends_at == START + 31 * MINUTE


def test_a_length_reported_late_counts_from_the_start():
    timer = _started(None)
    assert timer.ends_at is None
    timer.update(True, 600, START + MINUTE)
    assert timer.ends_at == START + 10 * MINUTE


def test_a_length_that_drops_out_keeps_the_end():
    timer = _started()
    timer.update(True, None, START + MINUTE)
    assert timer.ends_at == START + 10 * MINUTE


def test_a_stop_clears_the_end():
    timer = _started()
    timer.update(False, 600, START + MINUTE)
    assert timer.ends_at is None
