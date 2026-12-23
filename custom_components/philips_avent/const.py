"""Constants for the Philips Avent Baby Monitor integration."""

from __future__ import annotations

DOMAIN = "philips_avent"

# Tuya Mobile SDK credentials (static per APK version)
# These are functional identifiers, equivalent to OAuth client_id/secret
# in other HA integrations. Same for all users of the Philips Avent app.
TUYA_SIGNING_KEY = (
    "com.philips.ph.babymonitorplus"
    "_D2:D6:95:A1:1D:1B:84:F9:25:A9:45:6E:27:F4:45:E9:FD:87:C3:74"
    ":63:AA:8A:34:32:A6:6A:23:3B:0F:D5:0F"
    "_8n459nxk9g98gqgcwrpk3csv97uuwajm"
    "_a3nfht4ufwfw9cmkspaftv4x89cx58qx"
)
TUYA_APP_KEY = "wx3at9qprkhskvkcsyhm"
TUYA_PACKAGE_NAME = "com.philips.ph.babymonitorplus"
TUYA_CH_KEY = "071d81fa"

# Default data center (Central Europe). A Tuya account is bound to one data
# center and its session id is rejected by the others, so the real host is
# resolved per account at login time by `region.py` and persisted in the config
# entry. These two constants are only the fallback for entries created before
# that resolution existed (issues #44, #58).
TUYA_API_URL = "https://a1.tuyaeu.com/api.json"
TUYA_DEFAULT_COUNTRY_CODE = "39"

# MQTT is never addressed by a constant: the login response and
# `smartlife.m.user.info.get` both return the account's own broker in their
# `domain` block (`mobileMqttsUrl`, e.g. m1.tuyaeu.com for EU accounts,
# m1.tuyaus.com for American ones) and the bridge connects to that.
TUYA_MQTT_PORT = 8883

# Models the Philips app lists next to each Tuya productId (issue #42). One id
# covers several models, so all of them are named. An id the app lists for
# unrelated models (`kzm54lhabeeucq5a`) stays out and gets the generic name.
PRODUCT_ID_TO_MODEL: dict[str, str] = {
    "selj2idknqhjnids": "Avent SCD951/SCD953",
    "7d9t0rygsm7ztnww": "Avent SCD971/SCD973/SCD974",
    "3l0hsxadkjdhijpi": "Avent SCD641/SCD643",
}
DEFAULT_MODEL = "Avent Baby Monitor"

# DPS codes
DPS_NIGHT_LIGHT = "138"
DPS_BRIGHTNESS = "158"
DPS_LIGHT_COLOR = "204"
DPS_LIGHT_TIMER = "240"
DPS_LIGHT_TIMER_SWITCH = "241"
DPS_LIGHT_TIMER_LENGTH = "242"  # the set length again, 0 once the timer ended
DPS_TEMPERATURE = "207"
DPS_TEMPERATURE_F = "208"
DPS_MOTION_SWITCH = "134"
DPS_MOTION_SENSITIVITY = "106"
DPS_SOUND_SWITCH = "139"
DPS_SOUND_SENSITIVITY = "140"
DPS_LULLABY_CONTROL = "201"
DPS_LULLABY_PLAY = "202"  # the track to play
DPS_LULLABY_CURRENT = "248"  # the track it plays, or played last
DPS_LULLABY_VOLUME = "209"
DPS_LULLABY_MODE = "203"
DPS_LULLABY_STATE = "246"
DPS_LULLABY_TIMER_SWITCH = "243"
DPS_LULLABY_TIMER = "244"
DPS_LULLABY_TIMER_LENGTH = "245"  # the set length again, 0 once the timer ended
DPS_PRIVACY_MODE = "237"
DPS_POWER_STATUS = "205"
DPS_FLIP = "102"
DPS_APP_TALKING = "253"
# Alert delivery differs by family and by negotiated LAN protocol version. A
# decrypted capture (#51) found none of these three in the LAN DP_QUERY set, so
# they exist only from the moment one fires, and on a 3.3 session none of them
# ever arrived as a push. From 3.4 up, where the session is keyed, DPS 212 does
# push: an SCD951 owner measured a motion record arriving 1.3 seconds ahead of
# the poll's 35 (#61), and on an SCD973/26 both a motion and a sound record
# pushed within two seconds (2026-08-11). See events.cloud_poll_needed.
DPS_ALERT_EVENT = "250"
DPS_DECIBEL_EVENT = "141"
# Alarm record with the snapshot the camera uploaded, and the alert channel in
# practice: on an SCD973/26 it carried both `ipc_motion` and `ipc_bang` while
# 250 and 141 stayed empty throughout, so it is not the SCD951-and-SCD953-only
# key it was once taken for (issues #61, #42). See events.py for the payload.
# One slot holding the newest alarm, not a queue.
DPS_ALARM_RECORD = "212"
# SenseIQ (issue #74), named by the device schema as `sleepiq_status` and
# `sleep_session_data`. Computed on the camera and pushed over the LAN while it
# is switched on in the app. See senseiq.py for both payloads. The switch itself
# is in the LAN DP_QUERY set, so whether SenseIQ is on is known without the cloud.
DPS_SENSEIQ_SWITCH = "1"
DPS_BREATHING = "3"
DPS_SLEEP_SESSION = "4"

TIMER_OPTIONS = {
    "Off": 0,
    "5 min": 300,
    "10 min": 600,
    "20 min": 1200,
    "30 min": 1800,
    "60 min": 3600,
    "90 min": 5400,
}
TIMER_SECONDS_TO_LABEL = {v: k for k, v in TIMER_OPTIONS.items()}

CONF_SID = "sid"
CONF_API_HOST = "api_host"
# Phone device id, generated once and kept, see api.new_device_id and issue #73.
CONF_DEVICE_ID = "device_id"
CONF_COUNTRY_CODE = "country_code"
CONF_ECODE = "ecode"
CONF_PARTNER = "partner_identity"
CONF_UID = "uid"
CONF_CAMERA_ID = "camera_id"
CONF_CAMERA_NAME = "camera_name"
CONF_BRIDGE_PORT = "bridge_port"
DEFAULT_BRIDGE_PORT = 38554
CONF_BRIDGE_HOST = "bridge_host"
DEFAULT_BRIDGE_HOST = "localhost"
# Two-way audio: whether a client may talk through the monitor. Off by default:
# opening the speaker makes the monitor stop a playing lullaby and restart it
# with a fresh timer afterwards (issue #72).
CONF_TALKBACK = "talkback"
DEFAULT_TALKBACK = False
# Whether other devices may open the bridge app's RTSP stream. It has no
# password, so only Home Assistant's own machine can unless this is on.
CONF_NETWORK_ACCESS = "network_access"
DEFAULT_NETWORK_ACCESS = False
# Minutes a snapshot is reused before a new one is taken; 0 takes one every time.
# A snapshot starts the monitor's stream when nobody is watching, and dashboards
# and HomeKit ask for one every few seconds.
CONF_SNAPSHOT_INTERVAL = "snapshot_interval"
DEFAULT_SNAPSHOT_INTERVAL = 0
MAX_SNAPSHOT_INTERVAL = 1440


def sanitize_rtsp_path(name: str, cam_id: str) -> str:
    """Convert a camera display name into an RTSP path component.

    Spaces, forward slashes and backslashes are replaced with underscores.
    If the result is empty or consists only of an underscore, falls back to
    the camera id. Returns the path component WITHOUT a leading slash; the
    caller composes the URL.

    Mirrors `pkg/storage/path.go::SanitizeRTSPPath` in the Go bridge. The two
    helpers MUST stay in sync - they determine whether the integration's RTSP
    URL matches the path the bridge serves.
    """
    safe = name.replace(" ", "_").replace("/", "_").replace("\\", "_")
    if safe == "" or safe == "_":
        safe = cam_id
    return safe


def build_rtsp_url(host: str, port: int, name: str, cam_id: str) -> str:
    """Build the RTSP URL Home Assistant should pull the stream from.

    The host defaults to localhost, which only holds when the bridge runs
    alongside Home Assistant (add-on, or same container). A bridge in its own
    container or on another machine is not reachable there, and the resulting
    "Connection refused" makes the camera entity flap between Unavailable and
    Idle, because Home Assistant marks a camera unavailable while its stream
    cannot be opened (issue #62).
    """
    return f"rtsp://{host or DEFAULT_BRIDGE_HOST}:{port}/{sanitize_rtsp_path(name, cam_id)}"
