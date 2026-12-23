"""The lullaby tracks and the ids each monitor knows them by.

Every monitor plays the same 15 tracks in the same order, but numbers them by
its firmware, in one run of consecutive ids. No data point lists them, so the
runs seen so far are kept here, and the track a monitor reports says which one
is its own. Without that, a track picked in Home Assistant is sent with another
monitor's id, which the monitor ignores.

No Home Assistant imports, so tests can load it on its own.
"""

from __future__ import annotations

import json

LULLABY_TRACKS = (
    # Lullabies
    "Baa Baa Black Sheep",
    "Brahms' Lullaby",
    "Rock-a-Bye Baby",
    "Golden Slumbers",
    "Hush Little Baby",
    # Noise
    "Mother's Shh",
    "Calming River",
    "Heartbeat",
    "Vacuum Cleaner",
    "White Noise",
    # Nature sounds
    "Garden Bird Song",
    "Valley Wind",
    "Ocean Shore",
    "Night-time Nature",
    "Rain Shower",
)

# The id of the first track, and the step from one track to the next. The model
# does not say which run a monitor has: two SCD973 differ.
LULLABY_RUNS = (
    (3542154, 1),  # SCD973
    (15400200, 1),  # SCD973, another firmware
    (12072916, 1),  # firmware 1.1.12, from upstream
    (3219038, 1),  # SCD923, from upstream
    (12552458, 1),  # SCD953, from upstream
    (18768536, -1),  # SCD971, SCD973 or SCD974 on firmware 1.4.0, from upstream; counts down
)

LULLABY_BIZCODE = "phi-no-bm"


def reported_track_id(report: object) -> int | None:
    """The track id in DPS 248, None if it holds none.

    Some firmwares escape the quotes inside the value once too often, which
    makes it invalid JSON.
    """
    if not isinstance(report, str):
        return None
    try:
        info = json.loads(report.replace('\\"', '"'))
    except json.JSONDecodeError:
        return None
    track_id = info.get("id") if isinstance(info, dict) else None
    return track_id if isinstance(track_id, int) else None


def _locate(track_id: int | None) -> tuple[int, int, int] | None:
    """The run an id belongs to and its position there: first id, step, index."""
    if track_id is None:
        return None
    for first, step in LULLABY_RUNS:
        index = (track_id - first) * step
        if 0 <= index < len(LULLABY_TRACKS):
            return first, step, index
    return None


def track_name(track_id: int | None) -> str | None:
    """The name of a track, None if the id is in no known run."""
    located = _locate(track_id)
    return LULLABY_TRACKS[located[2]] if located else None


def track_id_like(name: str, current_id: int | None) -> int | None:
    """The id of a track on the monitor that reported `current_id`.

    None if that monitor's run is not known.
    """
    located = _locate(current_id)
    if located is None:
        return None
    first, step, _ = located
    return first + step * LULLABY_TRACKS.index(name)
