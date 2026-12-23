"""Timing policy for the persistent LAN connection.

Kept free of Home Assistant imports so the decisions can be unit-tested without
an HA runtime; `lan.py` owns the sockets and calls into here.
"""

from __future__ import annotations

# The monitor closes an idle LAN socket after roughly 30-45 seconds, which shows
# up as "Unexpected Payload from Device" followed by a reconnect every ~30s
# (issue #62). tinytuya leaves keep-alive to the caller on persistent sockets, so
# a ping well inside that window keeps the session up. Receives block for up to
# SOCKET_TIMEOUT seconds, so the effective ping interval is this value plus that.
HEARTBEAT_INTERVAL = 8.0

# Force a reconnect when nothing at all has been heard for this long. A working
# connection answers every heartbeat, so this only fires on a wedged socket.
DATA_TIMEOUT = 600.0

# Delay before retrying a connection, from the second consecutive failure on.
RECONNECT_DELAY = 15.0

# Longest a start waits for the first LAN attempt before it turns to the cloud. A
# monitor at its stored address answers within a second or two; one that moved is
# found by a broadcast scan, and tinytuya listens 18 seconds for that.
LOCAL_START_TIMEOUT = 45.0

# tinytuya error codes (see tinytuya.core.error_helper). Only the connection
# ones mean the socket is gone. 902 is a request nobody answered through all of
# tinytuya's own retries: a monitor that lost power says nothing at all, and
# taking that silence for a live session kept its last state on show. 904 says a
# frame could not be parsed, which the monitor also produces for stray keep-alive
# acks, and dropping the connection over one of those is what kept the camera
# entity churning (issue #62).
LAN_ERR_CONNECT = "901"
LAN_ERR_TIMEOUT = "902"
LAN_ERR_PAYLOAD = "904"
LAN_ERR_OFFLINE = "905"
LAN_ERR_KEY = "914"
CONNECTION_ERRORS = frozenset({LAN_ERR_CONNECT, LAN_ERR_TIMEOUT, LAN_ERR_OFFLINE})
# A write that ended in one of these never reached the monitor. An answer that
# could not be read (904) is still an answer, so that write counts as delivered.
UNDELIVERED_ERRORS = CONNECTION_ERRORS | {LAN_ERR_KEY}

# Reconnect once this many unparseable frames arrive in a row.
MAX_PAYLOAD_ERRORS = 3


def is_connection_error(err_code: str | None) -> bool:
    """True when a tinytuya error code means the LAN socket is unusable."""
    return str(err_code or "") in CONNECTION_ERRORS


def write_delivered(result: object) -> bool:
    """Whether the monitor took a write, from what tinytuya's set_value returned.

    tinytuya reports a failure in the return value and raises nothing, and an
    empty acknowledgement comes back as None.
    """
    return not isinstance(result, dict) or str(result.get("Err") or "") not in UNDELIVERED_ERRORS


def should_reconnect(err_code: str | None, consecutive_payload_errors: int) -> bool:
    """Whether a device error frame justifies dropping the connection.

    A connection error always does. An unparseable frame only does once several
    arrive in a row, so a single odd frame no longer costs the user a reconnect
    cycle and, with it, a spell of the camera showing as unavailable.
    """
    if is_connection_error(err_code):
        return True
    return consecutive_payload_errors >= MAX_PAYLOAD_ERRORS


def heartbeat_due(now: float, last_heartbeat: float, interval: float = HEARTBEAT_INTERVAL) -> bool:
    """True when the next keep-alive ping is due."""
    return now - last_heartbeat >= interval


def data_stale(now: float, last_data: float, timeout: float = DATA_TIMEOUT) -> bool:
    """True when nothing has been received for `timeout` seconds."""
    return now - last_data > timeout


def reconnect_delay(consecutive_failures: int, delay: float = RECONNECT_DELAY) -> float:
    """Seconds to wait before the next connection attempt.

    The first failure retries immediately: a device that closed the socket is
    usually ready again straight away, and waiting only widens the window where
    the integration falls back to cloud polling. Repeated failures back off so a
    monitor that is really gone is not hammered.
    """
    if consecutive_failures <= 1:
        return 0.0
    return delay


# Protocol version for the local Tuya session. 3.3 is what the integration has
# always used and what every model connects with today. The SCD973/26 announces
# 3.5 in its discovery broadcast (capture on #51), and a session negotiated at the
# wrong version cannot read frames the camera sends, which is the likely source
# of the "Unexpected Payload from Device" frames on #62. Try what the camera
# announces, keep 3.3 as the fallback so local control cannot regress.
PROTOCOL_VERSION_DEFAULT = 3.3
SUPPORTED_PROTOCOL_VERSIONS = (3.1, 3.2, 3.3, 3.4, 3.5)


def parse_protocol_version(value: object) -> float | None:
    """Read the protocol version out of a discovery broadcast.

    tinytuya reports it as a string such as "3.5". Anything unrecognised gives
    None, so the caller falls back to the default rather than handing tinytuya a
    version it cannot speak.
    """
    if isinstance(value, bool):
        return None
    if isinstance(value, (int, float)):
        version = float(value)
    elif isinstance(value, str) and value.strip():
        try:
            version = float(value.strip())
        except ValueError:
            return None
    else:
        return None
    return version if version in SUPPORTED_PROTOCOL_VERSIONS else None


def version_candidates(announced: float | None, default: float = PROTOCOL_VERSION_DEFAULT) -> list[float]:
    """Protocol versions to try for a local session, best guess first.

    The announced version comes first because the camera should know what it
    speaks. The default follows as a fallback, since 3.4 and up negotiate a
    session key and a firmware that refuses can still be reached the old way.
    """
    candidates = []
    if announced is not None:
        candidates.append(announced)
    if default not in candidates:
        candidates.append(default)
    return candidates
