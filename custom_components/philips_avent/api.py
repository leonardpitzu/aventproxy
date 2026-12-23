"""Tuya Mobile SDK API client for Philips Avent."""

from __future__ import annotations

import hashlib
import hmac
import json
import logging
import time
import uuid
from typing import Any

import aiohttp

from .const import (
    TUYA_API_URL,
    TUYA_APP_KEY,
    TUYA_CH_KEY,
    TUYA_DEFAULT_COUNTRY_CODE,
    TUYA_PACKAGE_NAME,
    TUYA_SIGNING_KEY,
)

_LOGGER = logging.getLogger(__name__)

SIGN_PARAM_WHITELIST = frozenset(
    [
        "a",
        "v",
        "lat",
        "lon",
        "lang",
        "deviceId",
        "appVersion",
        "ttid",
        "isH5",
        "h5Token",
        "os",
        "clientId",
        "postData",
        "time",
        "requestId",
        "et",
        "n4h5",
        "sid",
        "chKey",
        "sp",
    ]
)


def _md5(data: str) -> str:
    """Tuya's signing digest. Not a security choice, so say so: on a FIPS build
    an unqualified md5() raises instead of hashing."""
    return hashlib.md5(data.encode(), usedforsecurity=False).hexdigest()


def _swap(s: str) -> str:
    if len(s) != 32:
        return s
    return s[8:16] + s[0:8] + s[24:32] + s[16:24]


def _sign(params: dict[str, str]) -> str:
    filtered = {k: v for k, v in params.items() if k in SIGN_PARAM_WHITELIST and v}
    if filtered.get("postData"):
        filtered["postData"] = _swap(_md5(filtered["postData"]))
    param_str = "||".join(f"{k}={filtered[k]}" for k in sorted(filtered))
    return hmac.new(TUYA_SIGNING_KEY.encode(), param_str.encode(), hashlib.sha256).hexdigest()


def new_device_id() -> str:
    """A fresh phone device id, in the shape the Tuya SDK uses.

    32 hex characters, which is what this integration has always sent: the old
    `[:40]` slice suggested a longer value but a uuid4 hex is 32 to begin with,
    so it never truncated anything.
    """
    return uuid.uuid4().hex


class TuyaAPIError(Exception):
    def __init__(self, code: str, message: str):
        self.code = code
        self.message = message
        super().__init__(f"{code}: {message}")


# Without internet a request fails at once or not at all; aiohttp would wait five
# minutes for the second kind.
REQUEST_TIMEOUT = aiohttp.ClientTimeout(total=15)

# Codes that mean the stored session is no longer usable, so the entry has to
# re-authenticate rather than retry.
AUTH_ERROR_CODES = ("SID_INVALID", "USER_SESSION_LOSS")


def is_auth_error(err: TuyaAPIError) -> bool:
    """Whether this failure means the account session died."""
    return any(code in err.code for code in AUTH_ERROR_CODES)


def classify_login_error(code: str, *, mfa: bool = False) -> str:
    """Map a Tuya error code to a config-flow error key.

    Unknown codes return "tuya_error" so the real Tuya code is surfaced to the
    user (and logs) instead of being masked as a generic connection failure.
    """
    if mfa:
        if "MFA" in code or "CODE" in code:
            return "invalid_mfa"
    elif "PASSWD" in code:
        return "invalid_auth"
    return "tuya_error"


class PhilipsAventAPI:
    """Async Tuya Mobile SDK client."""

    def __init__(
        self,
        session: aiohttp.ClientSession,
        sid: str = "",
        api_url: str | None = None,
        country_code: str = TUYA_DEFAULT_COUNTRY_CODE,
        device_id: str | None = None,
    ):
        self._session = session
        self.sid = sid
        # The phone device id Tuya sees. A real phone keeps one, and so must we:
        # a fresh value on every Home Assistant restart rewrote the bridge config
        # file for no reason, which made the add-on restart every time and
        # sometimes left it stopped (issue #73). The config entry persists it.
        self.device_id = device_id or new_device_id()
        # Both depend on which Tuya data center holds the account; the config
        # flow resolves them at login and persists them in the config entry
        # (issues #44, #58).
        self.api_url = api_url or TUYA_API_URL
        self.country_code = country_code

    def _build_params(self, action: str, version: str = "1.0", post_data: Any = None) -> dict[str, str]:
        params = {
            "a": action,
            "v": version,
            "time": str(int(time.time())),
            "appVersion": "1.8.0",
            "appRnVersion": "5.92",
            "channel": "oem",
            "chKey": TUYA_CH_KEY,
            "clientId": TUYA_APP_KEY,
            "cp": "gzip",
            "deviceCoreVersion": "6.7.0",
            "deviceId": self.device_id,
            "et": "0.0.1",
            "nd": "1",
            "lang": "en_US",
            "os": "Android",
            "osSystem": "14",
            "platform": "ha_integration",
            "requestId": str(uuid.uuid4()),
            "sdkVersion": "6.7.0",
            "sid": self.sid,
            "timeZoneId": "Europe/Rome",
            "ttid": f"sdk_international@{TUYA_APP_KEY}",
        }
        if post_data is not None:
            params["postData"] = json.dumps(post_data) if not isinstance(post_data, str) else post_data
        params["sign"] = _sign(params)
        return params

    async def _call(
        self,
        action: str,
        version: str = "1.0",
        post_data: Any = None,
        extra_params: dict[str, str] | None = None,
    ) -> dict:
        params = self._build_params(action, version, post_data)
        if extra_params:
            params.update(extra_params)
        async with self._session.post(
            self.api_url,
            data=params,
            headers={
                "User-Agent": "Thing-UA=APP/Android/1.8.0/SDK/6.7.0",
                "Content-Type": "application/x-www-form-urlencoded",
            },
            timeout=REQUEST_TIMEOUT,
        ) as resp:
            result = await resp.json(content_type=None)
        if not result.get("success"):
            raise TuyaAPIError(
                result.get("errorCode", "UNKNOWN"),
                result.get("errorMsg", "Unknown error"),
            )
        return result.get("result")

    # -- Login flow --------------------------------------------------------

    async def get_rsa_token(self, email: str, country_code: str | None = None) -> dict:
        return await self._call(
            "thing.m.user.username.token.get",
            "2.0",
            {
                "countryCode": country_code or self.country_code,
                "username": email,
                "isUid": False,
            },
        )

    async def login_password(
        self,
        email: str,
        encrypted_password: str,
        token: str,
        country_code: str | None = None,
        mfa_code: str = "",
    ) -> dict:
        old_sid = self.sid
        self.sid = ""
        try:
            return await self._call(
                "thing.m.user.email.password.login",
                "3.0",
                {
                    "countryCode": country_code or self.country_code,
                    "email": email,
                    "passwd": encrypted_password,
                    "token": token,
                    "ifencrypt": 1,
                    "options": json.dumps({"group": 1, "mfaCode": mfa_code}),
                },
            )
        except TuyaAPIError:
            self.sid = old_sid
            raise

    async def trigger_mfa(
        self,
        email: str,
        encrypted_password: str,
        token: str,
        country_code: str | None = None,
    ) -> dict:
        old_sid = self.sid
        self.sid = ""
        try:
            return await self._call(
                "thing.m.user.username.mfa.code.get",
                "1.0",
                {
                    "countryCode": country_code or self.country_code,
                    "username": email,
                    "passwd": encrypted_password,
                    "token": token,
                    "ifencrypt": 1,
                    "options": json.dumps({"group": 1, "mfaCode": "null"}),
                },
            )
        finally:
            self.sid = old_sid

    @staticmethod
    def encrypt_password(password: str, pb_key: str) -> str:
        """RSA-encrypt the password digest the way the Tuya app does.

        Blocking: callers run this in an executor. Uses `cryptography`, which
        Home Assistant already ships, rather than pulling in a second crypto
        wheel for one PKCS#1 v1.5 operation.
        """
        from cryptography.hazmat.primitives.asymmetric import padding
        from cryptography.hazmat.primitives.serialization import load_pem_public_key

        pem = f"-----BEGIN PUBLIC KEY-----\n{pb_key}\n-----END PUBLIC KEY-----\n"
        key = load_pem_public_key(pem.encode())
        return key.encrypt(_md5(password).encode(), padding.PKCS1v15()).hex()

    # -- Device / Camera ---------------------------------------------------

    async def get_user_info(self) -> dict:
        return await self._call("smartlife.m.user.info.get")

    async def get_homes(self) -> list:
        return await self._call("m.life.home.space.list")

    async def get_device(self, dev_id: str) -> dict:
        return await self._call("tuya.m.device.get", post_data={"devId": dev_id})

    async def set_dps(self, dev_id: str, dps: dict) -> dict:
        return await self._call(
            "tuya.m.device.dp.publish",
            "1.0",
            {"devId": dev_id, "gwId": dev_id, "dps": dps},
        )

    async def get_rtc_config(self, dev_id: str) -> dict:
        return await self._call("smartlife.m.rtc.config.get", post_data={"devId": dev_id})

    async def discover_cameras(self) -> list[dict]:
        """Find all IPC cameras in the account."""
        cameras = []
        seen_ids = set()

        homes = []
        try:
            homes = await self.get_homes()
            _LOGGER.debug("Found %d homes: %s", len(homes), homes)
        except TuyaAPIError as e:
            _LOGGER.debug("Home list failed: %s", e)

        for home in homes:
            gid = str(home.get("gid", ""))
            if not gid:
                continue

            # Strategy 1: room-based discovery
            for api_version in ("2.0", "1.0"):
                try:
                    rooms = await self._call(
                        "tuya.m.location.get",
                        api_version,
                        post_data={"gid": gid},
                        extra_params={"gid": gid},
                    )
                    _LOGGER.debug("Rooms (v%s, gid=%s): %s", api_version, gid, rooms)
                    if isinstance(rooms, list):
                        for room in rooms:
                            for dev in room.get("deviceList", []):
                                dev_id = dev.get("devId") or dev.get("deviceId")
                                if dev_id and dev_id not in seen_ids:
                                    seen_ids.add(dev_id)
                                    cameras.append(dev)
                                    _LOGGER.debug(
                                        "Found device via rooms: %s (id=%s, category=%s)",
                                        dev.get("name", dev.get("deviceName", "?")),
                                        dev_id,
                                        dev.get("category", "?"),
                                    )
                    if cameras:
                        break
                except TuyaAPIError as e:
                    _LOGGER.debug("Room discovery v%s failed for gid %s: %s", api_version, gid, e)

            # Strategy 2: group device list per home (gid as form param)
            if not cameras:
                try:
                    result = await self._call(
                        "tuya.m.my.group.device.list",
                        extra_params={"gid": gid},
                    )
                    _LOGGER.debug("Group device list for gid %s: %s", gid, result)
                    if isinstance(result, list):
                        for dev in result:
                            dev_id = dev.get("devId") or dev.get("deviceId")
                            if dev_id and dev_id not in seen_ids:
                                seen_ids.add(dev_id)
                                cameras.append(dev)
                                _LOGGER.debug(
                                    "Found device via group list: %s (id=%s, category=%s)",
                                    dev.get("name", dev.get("deviceName", "?")),
                                    dev_id,
                                    dev.get("category", "?"),
                                )
                except TuyaAPIError as e:
                    _LOGGER.debug("Group device list failed for gid %s: %s", gid, e)

        if cameras:
            _LOGGER.info("Discovered %d devices", len(cameras))
            return cameras

        # Strategy 3: tuya.m.my.group.device.relation.list
        for home in homes:
            gid = str(home.get("gid", ""))
            if not gid:
                continue
            try:
                result = await self._call(
                    "tuya.m.my.group.device.relation.list",
                    extra_params={"gid": gid},
                )
                _LOGGER.debug("Device relation list for gid %s: %s", gid, result)
                if isinstance(result, list):
                    for dev in result:
                        dev_id = dev.get("devId") or dev.get("deviceId") or dev.get("id")
                        if dev_id and dev_id not in seen_ids:
                            seen_ids.add(dev_id)
                            cameras.append(dev)
            except TuyaAPIError as e:
                _LOGGER.debug("Device relation list failed for gid %s: %s", gid, e)

        if cameras:
            _LOGGER.info("Discovered %d devices via relation list", len(cameras))
            return cameras

        # Strategy 4: tuya.m.device.list.get
        try:
            result = await self._call("tuya.m.device.list.get")
            _LOGGER.debug("Device list get: %s", result)
            if isinstance(result, list):
                for dev in result:
                    dev_id = dev.get("devId") or dev.get("deviceId")
                    if dev_id and dev_id not in seen_ids:
                        seen_ids.add(dev_id)
                        cameras.append(dev)
        except TuyaAPIError as e:
            _LOGGER.debug("Device list get failed: %s", e)

        if cameras:
            _LOGGER.info("Discovered %d devices via device list", len(cameras))
            return cameras

        _LOGGER.warning("All device discovery strategies failed")
        return cameras

    # -- MQTT credentials --------------------------------------------------

    @staticmethod
    def derive_mqtt_password(ecode: str) -> str:
        return _md5(_md5(TUYA_SIGNING_KEY) + ecode)[8:24]

    @staticmethod
    def derive_mqtt_username(sid: str, ecode: str, partner_identity: str) -> str:
        tail = _md5(_md5(TUYA_APP_KEY) + ecode)[-16:]
        return f"{partner_identity}_v1_{TUYA_APP_KEY}_{TUYA_CH_KEY}_mb_{sid}{tail}"

    @staticmethod
    def derive_mqtt_client_id(uid: str, device_id: str) -> str:
        uid_hash = _md5(uid + "sdkfasodifca")
        return f"{TUYA_PACKAGE_NAME}_mb_{device_id}_{uid_hash}_DEFAULT"
