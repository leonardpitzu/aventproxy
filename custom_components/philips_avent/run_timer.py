"""When a running lullaby or night light timer ends.

The monitor reports the length a timer is set to and whether the thing it
controls is running, never how much is left: DPS 245 and 242, named as time
left, hold the set length until they drop to 0 at the end. So the end is the
moment a run was seen to start plus the length, and a new length during a run
restarts the monitor's own timer. A run already going when it is first seen
started at an unknown moment, and its end stays unknown.

No Home Assistant imports here, so the unit tests can load it directly.
"""

from __future__ import annotations

from datetime import datetime, timedelta


class RunTimer:
    """Follows one timer through the states the monitor reports."""

    def __init__(self) -> None:
        self.ends_at: datetime | None = None
        self._running: bool | None = None
        self._started_at: datetime | None = None
        self._length_s: int | None = None

    def update(self, running: bool | None, length_s: int | None, now: datetime) -> None:
        """Take in the current state; `running` is None while it is not known."""
        if running is None:
            return
        length_s = length_s or self._length_s
        started = self._running is False
        restarted = self._running is True and self._length_s is not None and length_s != self._length_s
        if not running:
            self._started_at = None
        elif started or restarted:
            self._started_at = now
        self._running, self._length_s = running, length_s
        known = self._started_at is not None and length_s is not None
        self.ends_at = self._started_at + timedelta(seconds=length_s) if known else None
