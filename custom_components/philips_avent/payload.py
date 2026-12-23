"""Pure helpers shared between the integration runtime and unit tests.

This module contains no Home Assistant or aiohttp imports so it can be
loaded by tests without dragging in the full HA stack.
"""

from __future__ import annotations

# Hosts that mean "the bridge app next to Home Assistant". Only that bridge is
# configured by the integration; one anywhere else is the user's own process.
LOCAL_BRIDGE_HOSTS = frozenset({"", "localhost", "127.0.0.1", "::1"})


def bridge_runs_as_app(bridge_host: str | None) -> bool:
    """Whether the integration should configure the bridge app."""
    return (bridge_host or "").strip().lower() in LOCAL_BRIDGE_HOSTS


def bridge_bind_address(bridge_host: str | None, *, network_access: bool) -> str:
    """The address the bridge app listens on, empty for every interface.

    The stream has no password, so by default only this machine can open it. It
    follows the configured host, or Home Assistant itself could not connect.
    """
    if network_access:
        return ""
    return "::1" if (bridge_host or "").strip() == "::1" else "127.0.0.1"


def bridge_app_action(current: dict, desired: dict, *, running: bool) -> str | None:
    """What the bridge app needs once its options are set to `desired`.

    None when they already match: a restart drops every open stream, so a Home
    Assistant start or an integration reload must not cause one (issue #73).
    Otherwise "restart" so a running app reads its new options, or "start" if
    it was stopped.
    """
    if current == desired:
        return None
    return "restart" if running else "start"


DELTA_VALUE_MAX_CHARS = 300


def dps_delta(old: dict | None, new: dict | None, max_chars: int = DELTA_VALUE_MAX_CHARS) -> dict:
    """The DPS entries that appeared or changed value, for a debug log line.

    Whole-state dumps are unreadable on a monitor with 40 data points, and the
    cloud poll never said what moved. That gap is why "the app notified and Home
    Assistant showed nothing" has meant decoding a diagnostics dump by hand every
    time (issues #42, #61): a sound alert that lands in an unexpected DPS leaves
    no trace at all.

    Long values are cut to `max_chars`, which keeps a base64 alarm record
    readable without filling the log with a snapshot reference.
    """
    if not new:
        return {}
    old = old or {}

    return truncated_dps({k: v for k, v in new.items() if k not in old or old[k] != v}, max_chars)


def truncated_dps(dps: dict | None, max_chars: int = DELTA_VALUE_MAX_CHARS) -> dict:
    """DPS entries with long values cut down, for logging a push as it arrived.

    A push is worth logging even when it repeats a value, so this keeps every key
    it was given.
    """
    if not dps:
        return {}
    return {
        key: (
            value[:max_chars] + f"...(+{len(value) - max_chars} chars)"
            if isinstance(value, str) and len(value) > max_chars
            else value
        )
        for key, value in dps.items()
    }


def build_bridge_config(
    *,
    signing_key: str,
    sid: str,
    ecode: str,
    partner: str,
    app_key: str,
    device_id: str,
    package_name: str,
    api_host: str,
    bridge_port: int,
    cameras: list,
    uid: str = "",
    talkback: bool = False,
    bind: str = "127.0.0.1",
) -> dict:
    """Build the bridge app's options.

    Mirrors ``BridgeConfig`` in ``cmd/addon/addon.go``, and every key must also be
    in the app's ``config.yaml`` schema: the Supervisor drops options it has no
    schema entry for. `api_host` carries the
    data center the account was logged into, because a Tuya session is rejected
    by any other host (issues #44, #58). `talkback` lets clients
    talk, which the monitor answers by stopping a playing lullaby, so it
    defaults to off (issue #72). `bind` comes from `bridge_bind_address`.
    """
    return {
        "signing_key": signing_key,
        "sid": sid,
        "ecode": ecode,
        "partner": partner,
        "app_key": app_key,
        "device_id": device_id,
        "package_name": package_name,
        "api_host": api_host,
        "uid": uid,
        "talkback": talkback,
        "bridge_port": bridge_port,
        "bind": bind,
        "cameras": build_cameras_payload(cameras),
    }


def build_cameras_payload(cameras: list) -> list:
    """Build the canonical bridge-JSON cameras list.

    Accepts any of the dict shapes we may hold:
    - stored entry camera: ``{"id", "name", "product_id", "local_key", "password"}``
    - raw Tuya discovery dict: ``{"devId"|"deviceId", "name"|"deviceName", "productId"|"productKey"}``
    - in-memory shape from async_setup_entry: ``{"deviceId", "deviceName", "productId"}``

    Returns a list of ``{"camera_id", "camera_name", "product_id", "local_key",
    "password"}`` dicts, the contract consumed by the Go bridge in
    ``cmd/addon/addon.go``. `local_key` and `password` are what the LAN path
    needs: the monitor's P2P login is ``md5(password + "||" + local_key)``, so
    without both the bridge can only reach the camera through the cloud.
    """
    return [
        {
            "camera_id": cam.get("deviceId") or cam.get("devId") or cam.get("id", ""),
            "camera_name": cam.get("deviceName") or cam.get("name", "camera"),
            "product_id": (cam.get("productId") or cam.get("product_id") or cam.get("productKey") or ""),
            "local_key": cam.get("localKey") or cam.get("local_key") or "",
            "password": cam.get("password") or "",
            "lan_ip": cam.get("lanIp") or cam.get("lan_ip") or "",
        }
        for cam in cameras
    ]
