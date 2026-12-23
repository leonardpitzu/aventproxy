# Protocol

How the Philips Avent monitors and the Tuya cloud behind them actually work on
the wire, and the record of how that was established. The narrative is kept
whole, dead ends included: several of the conclusions here were wrong before
they were right, and the wrong turns cost more time than the results did.

The operational documentation lives in [README.md](README.md); this file is for
someone changing the protocol code or porting it to another camera.

## Reverse engineering record

### 1. Summary

How the Tuya Mobile SDK's authentication was reverse engineered, which is what makes it possible to reach these cameras without the vendor's app or web portal.

**Key findings:**

- The API signing algorithm is **HMAC-SHA256** with a composite key derived from four static components extractable from the APK
- Authentication uses the **same password + MFA flow** as the vendor app (email + password + RSA encryption + 6-digit email MFA code), making API traffic indistinguishable from legitimate app usage
- A **passwordless OTP fallback** also exists but uses a different API endpoint
- The signing key is **static per APK version** - extract once, use indefinitely
- The SID is the only rotating credential, renewable via the password + MFA flow
- All WebRTC/MQTT/RTSP bridge logic is protocol-level and API-agnostic
- **Local signaling needs no cloud credential at all**: the
  camera negotiates a stream over its own TCP 6668 session, with the `localKey` as the only
  cloud-derived secret and `smartlife.m.rtc.config.get` not required

**Result:** full API access from Python and Go, with a config flow identical to the app's own login: email, password, then the MFA code from email.

---

### 2. Background and Motivation

#### The Problem

A consumer baby monitor, sold under a major brand name, uses the Tuya IoT platform as its backend. The device:

- Streams video only through the vendor's proprietary mobile app
- Has no documented API or local streaming capability
- Exposes RTSP on port 554 but with AES-encrypted video (unusable without the session key)
- Uses Tuya's whitelabel platform, meaning the vendor's app is a thin skin over Tuya's SDK

The goal: integrate the camera into Home Assistant for local viewing, recording, and automation - without depending on the vendor's app or servers for the video path.

#### Prior Work

An earlier phase of this project produced `aventproxy` - an RTSP proxy that handles the camera's non-standard RTSP implementation (rejects `OPTIONS` requests). This solved the protocol compatibility issue but not the authentication/encryption problem.

#### Why Tuya Mobile SDK

The Tuya platform offers three API surfaces:

| API | Endpoint | Auth | Used By |
|-----|----------|------|---------|
| Mobile SDK | `a1.tuyaeu.com/api.json` | HMAC-SHA256 + SID | Mobile apps |
| Web Portal | `protect-eu.ismartlife.me` | Cookie session | Smart Life web |
| Cloud OpenAPI | `openapi.tuyaeu.com` | HMAC-SHA256 (simple) | IoT developers |

The camera is registered under the vendor's Tuya namespace, invisible to both Smart Life and the Cloud OpenAPI. Only the Mobile SDK API, using the vendor's app credentials, can access it.

---

### 3. Target Architecture

#### Device Network Profile

The camera exposes the following LAN services:

| Port | Protocol | Purpose |
|------|----------|---------|
| 554 | RTSP | Answers, but gated behind the P2P/KCP tunnel - not a consumable stream (see section 14) |
| 6000 | Tuya Auth | RTSP credential negotiation |
| 6668 | Tuya LAN | Tuya localKey control channel (DPS, commands); carries no media |
| 8686 | Unknown | Discovery/control |
| 8687 | Unknown | Discovery/control |

#### App-to-Cloud Communication

The mobile app maintains three persistent connections:

1. **HTTPS** to `a1.tuyaeu.com` - API calls (REST over form-encoded POST)
2. **MQTT/TLS** to `m1.tuyaeu.com:8883` - Real-time signaling, device events
3. **TCP** to camera `192.168.x.x:6668` - Direct LAN video transport

When streaming, the app authenticates via the cloud and holds a direct LAN connection to the camera
on port 6668.

**Later correction (section 14):** port 6668 is the Tuya localKey control channel, not the video
path. The media is WebRTC: signaling over cloud MQTT, then H.264 over UDP between phone and camera.
Because the camera advertises a direct-LAN host ICE candidate, the media does stay on the LAN when
both ends are on it, which is what made this reading look right at the time.

#### Software Stack

- **App framework:** React Native + Tuya Thing SDK 6.7.0
- **Native crypto:** `libthing_security.so` (mbedTLS-based, ARM64)
- **Key-value storage:** MMKV (encrypted)
- **Network:** OkHttp3 with certificate pinning

---

### 4. Phase 1: Network Reconnaissance

#### Methodology

Determined the streaming path by examining active network connections during a live video session.

**Tools:** `adb shell netstat -anp`, `adb root`

#### Findings

```
Process: com.vendor.app:monitor (PID xxxxx)

TCP connections:
  phone:48306 -> camera:6668     ESTABLISHED   (LAN video transport)

UDP listeners:
  0.0.0.0:6666                  (Tuya discovery)
  0.0.0.0:6667                  (Tuya discovery)
  0.0.0.0:7000                  (Tuya discovery)

Process: com.vendor.app (PID xxxxx)

TCP connections:
  phone:38435 -> 3.x.x.x:1443   ESTABLISHED   (Tuya cloud - signaling)
  phone:xxxxx -> [2a05:...]:443  ESTABLISHED   (Tuya MQTT - TLS)
  phone:xxxxx -> [2a05:...]:8883 ESTABLISHED   (Tuya MQTT - TLS)
```

**Key insight:** the video path is local while authentication and signaling go through the cloud.
The initial reading of this capture put the media on port 6668; section 14 corrects that to WebRTC
media over UDP, negotiated through cloud MQTT. The conclusion that matters for a third-party client
holds either way: after login, the frames come from the camera, not from Tuya.

---

### 5. Phase 2: MITM and Traffic Analysis

#### Setup

**Proxy:** mitmproxy (Docker container)
**SSL Unpinning:** Frida 17.9.1 with httptoolkit's SSL unpinning script
**Certificate:** mitmproxy CA installed as Android system certificate

```bash
# Docker proxy
docker run --rm -d --name mitmproxy -p 8080:8080 \
  mitmproxy/mitmproxy mitmdump --set block_global=false --set flow_detail=4

# Android proxy
adb shell "settings put global http_proxy proxy_ip:8080"

# Frida SSL unpinning (spawn mode)
frida -U -f com.vendor.app -l ssl_unpin.js
```

#### Captured API Structure

All API calls use a single endpoint:

```
POST https://a1.tuyaeu.com/api.json
Content-Type: application/x-www-form-urlencoded
```

Parameters are form-encoded (not JSON). Each request includes:

| Parameter | Example | Purpose |
|-----------|---------|---------|
| `a` | `smartlife.m.rtc.config.get` | API action |
| `v` | `1.0` | API version |
| `clientId` | `wx3at9q...` | App key |
| `sid` | `eu16619...` | Session token |
| `sign` | `f728c6b8...` (64 hex chars) | HMAC signature |
| `et` | `3` (encrypted) or `0.0.1` (plain) | Encryption type |
| `time` | `1776695995` | Unix timestamp |
| `postData` | `{\"devId\":\"bf3fb..."}` | Request body (JSON string) |
| `ttid` | `sdk_international@wx3at9q...` | Tenant/app ID |
| `deviceId` | `4ea12...` | Phone device identifier |

**Critical observation:** All responses with `et: '3'` are encrypted. Switching to `et: '0.0.1'` returns plaintext responses - the server accepts both.

#### API Actions Discovered

From a single app session, 50+ API actions were captured. Key ones:

| Action | Purpose |
|--------|---------|
| `smartlife.m.rtc.config.get` | WebRTC configuration (STUN/TURN, ICE, AES key) |
| `tuya.m.device.get` | Full device info (localKey, DPS, online status) |
| `smartlife.m.user.info.get` | User profile + MQTT domain URLs |
| `m.life.home.space.list` | Home/room structure |
| `smartlife.m.p2p.main.pre.link.get` | P2P pre-connection |
| `smartlife.m.token.get` | MQTT token |
| `smartlife.m.rtc.log` | WebRTC telemetry |

---

### 6. Phase 3: API Signing Algorithm Reverse Engineering

This was the core challenge. The `sign` parameter is a 64-character hex string (SHA-256), computed by native code in `libthing_security.so`.

#### 6.1 Java-Side Analysis

**Tool:** jadx (APK decompilation)

The signing flow in Java:

```
ThingApiSignManager.generateSignatureSdk(Map params)
  -> filter params to whitelist
  -> sort alphabetically
  -> if postData present: replace value with swapSignString(MD5(postData))
  -> concatenate as "key=value||key=value||..."
  -> call doCommandNative(context, 1, paramString.getBytes(), null, debugFlag)
  -> return hex string result
```

**Parameter whitelist** (only these keys are included in the signature):
```
a, v, lat, lon, lang, deviceId, appVersion, ttid, isH5, h5Token,
os, clientId, postData, time, requestId, et, n4h5, sid, chKey, sp
```

**swapSignString** rearranges a 32-char hex string in 8-char blocks:
```
Input:  [A][B][C][D]    (4 blocks x 8 chars)
Output: [B][A][D][C]
```

**Initialization:** `doCommandNative(context, 0, appSecret.getBytes(), appKey.getBytes(), debugFlag)` - passes the app credentials to the native layer during SDK init.

#### 6.2 Native Library Analysis

**Target:** `libthing_security.so` (ARM64, ~240KB)
**Tools:** radare2 + r2ghidra plugin, Frida

The native `doCommandNative` is registered via `JNI_OnLoad` using `RegisterNatives`. The function pointer was located at runtime using Frida:

```javascript
var lib = Process.getModuleByName("libthing_security.so");
var tableAddr = lib.base.add(0x38c68); // JNI method table
// Entry 0: doCommandNative at offset 0x13ed8
```

Decompilation of the init function (`fcn.00016528`, called with command 0) revealed:

1. Calls `getPackageManager().getPackageInfo(pkgName, GET_SIGNATURES)`
2. Extracts APK signing certificate via `Signature.toByteArray()`
3. Computes `SHA-256(certificate_bytes)` via JNI callback to `java.security.MessageDigest`
4. Stores the hash alongside `appSecret` and `appKey`
5. Reads additional key material from an embedded file via `read_keys_from_content`

#### 6.3 Signing Key Extraction

The breakthrough came from dumping the constructed signing key directly from process memory.

The key is stored as a `std::__ndk1::basic_string` at a fixed offset in the `.bss` section of `libthing_security.so` (offset `0x39070`). Using Frida:

```javascript
var lib = Process.getModuleByName("libthing_security.so");
var strAddr = lib.base.add(0x39070);
var flag = strAddr.readU8();
// libc++ SSO: if (flag & 1) -> heap allocated
var len = strAddr.add(8).readU64();     // 192
var dataPtr = strAddr.add(16).readPointer();
// Read 192 bytes from dataPtr -> the complete signing key
```

**Result:**
```
{packageName}_{certSHA256}_{embeddedKey}_{appSecret}
```

Where:
- `packageName` = Android package name (from manifest)
- `certSHA256` = SHA-256 of APK signing cert (uppercase hex, colon-separated)
- `embeddedKey` = 32-char alphanumeric string from `assets/cers`
- `appSecret` = Tuya app secret (from BuildConfig)

#### 6.4 Algorithm Verification

With the extracted key, the signing algorithm was verified as standard **HMAC-SHA256**:

```python
import hmac, hashlib

signing_key = "{pkg}_{cert}_{embedded}_{secret}"
params_string = "a=smartlife.p.time.get||appVersion=1.8.0||chKey=071d81fa||..."
signature = hmac.new(signing_key.encode(), params_string.encode(), hashlib.sha256).hexdigest()
# -> matches the captured sign value exactly
```

#### 6.5 Autonomous API Calls

With the signing algorithm known, API calls were made from Python without any phone involvement:

```python
# Independent API call - no phone, no Frida, no proxy
response = call_api("tuya.m.device.get", post_data={"devId": "..."})
# -> returns full device info including localKey, DPS, online status
```

---

### 7. Phase 4: Login Flow and Session Management

#### The SID Problem

The session ID (SID) is the only rotating credential. It's obtained during login and included in every API call. When it expires, a new login is required.

#### Password + MFA Login (Production Flow)

This is the exact flow used by the vendor's mobile app, reverse engineered via Frida instrumentation of a clean first-login (app data wiped, no prior session).

**Step 1 - Obtain RSA token:**
```
Action: thing.m.user.username.token.get  (v2.0)
PostData: {"countryCode": "39", "username": "user@example.com", "isUid": false}
SID: (empty - no session required)
Result: {"token": "f065...", "pbKey": "MIGd...", "publicKey": "1353...", "exponent": "3"}
```

**Step 2 - Encrypt password and attempt login:**

The password is MD5-hashed, then RSA-encrypted using the `pbKey` from step 1:
```python
md5_pass = hashlib.md5(password.encode()).hexdigest()
pem_key = f"-----BEGIN PUBLIC KEY-----\n{pbKey}\n-----END PUBLIC KEY-----"
rsa_key = RSA.import_key(pem_key)
encrypted = PKCS1_v1_5.new(rsa_key).encrypt(md5_pass.encode()).hex()
```

```
Action: thing.m.user.email.password.login  (v3.0)
PostData: {
  "countryCode": "39", "email": "user@example.com",
  "passwd": "<RSA encrypted MD5>", "token": "<from step 1>",
  "ifencrypt": 1, "options": "{\"group\": 1, \"mfaCode\": \"\"}"
}
Result: {"errorCode": "MFA_NEED_SEND_CODE"}
```

The server validates the password and responds with `MFA_NEED_SEND_CODE`, indicating that MFA is required. Note: using the wrong RSA token endpoint (`thing.m.user.email.token.create` v1.0 instead of `thing.m.user.username.token.get` v2.0) produces a misleading `USER_PASSWD_WRONG` error even with valid credentials.

**Step 3 - Request MFA code (requires new RSA token):**
```
Action: thing.m.user.username.token.get  (v2.0)  - fresh token needed
Action: thing.m.user.username.mfa.code.get  (v1.0)
PostData: {
  "countryCode": "39", "username": "user@example.com",
  "passwd": "<RSA encrypted MD5 with new token>", "token": "<new token>",
  "ifencrypt": 1, "options": "{\"group\": 1, \"mfaCode\": \"null\"}"
}
Result: {"result": {"countryCode": "39", "email": "user@example.com"}, "success": true}
```

The server sends a 6-digit code to the user's email.

**Step 4 - Complete login with MFA code (requires new RSA token):**
```
Action: thing.m.user.username.token.get  (v2.0)  - fresh token needed
Action: thing.m.user.email.password.login  (v3.0)
PostData: {
  "countryCode": "39", "email": "user@example.com",
  "passwd": "<RSA encrypted MD5 with new token>", "token": "<new token>",
  "ifencrypt": 1, "options": "{\"group\": 1, \"mfaCode\": \"179958\"}"
}
Result: {
  "sid": "eu16619...(new session token)...",
  "uid": "eu166195...",
  "nickname": "...",
  "domain": { "mobileMqttsUrl": "m1.tuyaeu.com", ... }
}
```

This flow is identical to the vendor app's behavior. Each password submission requires a fresh RSA token (tokens are single-use). The MFA code is passed inside the `options` JSON field as `mfaCode`, not as a separate `code` parameter.

#### Alternative: Email OTP Login (Passwordless)

The Tuya SDK also exposes a passwordless login endpoint that bypasses both password and MFA:

```
Action: thing.m.user.email.code.send  (no SID needed)
PostData: {"email": "user@example.com", "countryCode": "39", "type": 1}
-> sends 6-digit code to email

Action: thing.m.user.email.code.login  (no SID needed)
PostData: {"email": "user@example.com", "code": "123456", "countryCode": "39"}
-> returns SID directly
```

This endpoint is likely intended for "forgot password" or passwordless onboarding flows. It produces a valid SID with full account access. However, it is not used by the vendor app's normal login flow and uses a different API action, making it potentially distinguishable server-side.

**For the integration, we use the password + MFA flow** (same as the app) to be indistinguishable from normal app traffic. The OTP passwordless flow is documented here as a fallback.

#### Data Centers and Account Region

The captures above were all taken with an Italian account, which hides a
constraint that only shows up outside Europe: **a Tuya account belongs to one
data center, and a SID issued by one is rejected by the others.**

| Region | API host | Example MQTT host | Countries |
|--------|----------|-------------------|-----------|
| Central Europe | `a1.tuyaeu.com` | `m1.tuyaeu.com` | Europe, Middle East, Africa |
| Western America | `a1.tuyaus.com` | `m1.tuyaus.com` | North and South America |
| India | `a1.tuyain.com` | `m1.tuyain.com` | India |
| China | `a1.tuyacn.com` | `m1.tuyacn.com` | China, Hong Kong, Macao, Taiwan |

The vendor app resolves this before any traffic: the country picker on its login
screen selects both the `countryCode` sent in the login payloads and the host
the SDK talks to, from a country table bundled in the APK.

Two observations matter for a reimplementation:

- The earlier steps of the login are **not** a reliable region check. Against
  the wrong data center, `thing.m.user.username.token.get` still returns a
  token and `thing.m.user.username.mfa.code.get` still emails a code; only the
  final `thing.m.user.email.password.login` fails, with `USER_SESSION_INVALID`.
  That asymmetry is what made this look like an MFA bug rather than a routing
  bug (issues #44, #58).
- The successful login response is **self-describing**. Its `domain` block
  carries the account's own endpoints, so nothing downstream has to guess:

```
"domain": {
  "mobileApiUrl": "a1.tuyaeu.com",
  "mobileMqttsUrl": "m1.tuyaeu.com",
  "regionCode": "EU",
  ...
}
```

The integration therefore maps country to data center for the login attempt,
then replaces its own guess with `domain.mobileApiUrl` once the login succeeds,
and hands that host to the bridge in the config JSON (`api_host`). MQTT is never
hard-coded on either side: the bridge reads `domain.mobileMqttsUrl`.

#### SID Lifecycle

- **Issued at:** login (password + MFA, or OTP)
- **Expires after:** unknown (estimated weeks/months based on app behavior)
- **Renewal:** re-trigger the full password + MFA flow
- **Scope:** full account access (all devices, all APIs)
- **Bound to:** the data center that issued it (see above)

#### Home Assistant Config Flow

The login maps naturally to a multi-step HA config flow:

1. **Step 1:** User enters email + password, and confirms the account country
   (pre-filled from Home Assistant's own country setting)
2. **Step 2 (automatic):** Integration resolves the data center, encrypts the
   password, calls login API, triggers MFA
3. **Step 3:** User checks email, enters 6-digit MFA code in HA
4. **Step 4 (automatic):** Integration completes login, stores SID plus the
   account's API host and country code
5. **On expiry:** Integration prompts user to re-authenticate (same flow)

---

### 8. Phase 5: Key Extraction Industrialization

#### Static Components (Extractable from APK)

| Component | Source | Tool |
|-----------|--------|------|
| `packageName` | AndroidManifest.xml | jadx / aapt |
| `certSHA256` | APK signing certificate | `keytool -printcert -jarfile` |
| `appKey` | `BuildConfig.THING_SMART_APPKEY` | jadx + grep |
| `appSecret` | `BuildConfig.THING_SMART_SECRET` | jadx + grep |
| `ttid` | `BuildConfig.THING_SMART_TTID` | jadx + grep |

All five are constants compiled into the APK. They persist across app updates (same signing key, same build configuration). They change only if the vendor re-signs the APK or updates their Tuya credentials.

#### Embedded Key (`assets/cers`)

The `cers` file in the APK assets contains encoded key material. It is decoded by a native function (`read_keys_from_content` in `libthing_security_algorithm.so`) using a proprietary format:

- Base64-encoded content
- First segment: hex seed (variable length)
- Remainder: encrypted key material
- Decryption algorithm: proprietary (embedded in native code)

**Extraction methods:**
1. **Frida (one-shot):** Attach to running app, dump the signing key from memory offset `0x39070` in `libthing_security.so`. This gives all components at once.
2. **Native decoder reversal:** Possible but time-intensive. The algorithm uses mbedTLS primitives.

#### Docker Container for Static Extraction

A Docker container automates extraction of the 4 static components:

```bash
docker build -t apk-key-extractor tools/apk-key-extractor/
docker run --rm \
  -v /path/to/app.apk:/input/app.apk \
  -v $(pwd)/output:/output \
  apk-key-extractor
```

Output: JSON file with all extracted components. The embedded key requires one additional Frida run if the `cers` decoder is not reversed.

#### For Other Tuya Whitelabel Apps

The entire process is generic. Any app built on the Tuya Thing SDK uses the same signing mechanism. The steps for a new target:

1. Obtain the APK
2. Run the Docker extractor -> 4/5 components
3. Run Frida one-shot on a phone with the app -> embedded key
4. Combine -> complete signing key
5. Use OTP login flow -> SID
6. Full API access

---

### 9. Complete API Reference

#### Authentication

| Action | Version | Description | Requires SID |
|--------|---------|-------------|:---:|
| `thing.m.user.username.token.get` | 2.0 | Get RSA token for password encryption | No |
| `thing.m.user.email.password.login` | 3.0 | Password + MFA login -> returns SID | No |
| `thing.m.user.username.mfa.code.get` | 1.0 | Trigger MFA code email | No |
| `thing.m.user.email.code.send` | 1.0 | Send OTP to email (passwordless) | No |
| `thing.m.user.email.code.login` | 1.0 | Login with OTP -> returns SID (passwordless) | No |

#### Device Management

| Action | Description | PostData |
|--------|-------------|----------|
| `tuya.m.device.get` | Full device info | `{"devId": "..."}` |
| `m.life.home.space.list` | List homes | - |
| `smartlife.m.user.info.get` | User profile + domain URLs | - |

#### Streaming

| Action | Description | PostData |
|--------|-------------|----------|
| `smartlife.m.rtc.config.get` | WebRTC config (ICE/STUN/TURN) | `{"devId": "..."}` |
| `smartlife.m.p2p.main.pre.link.get` | Pre-connect signal | `{"devId": "..."}` |
| `smartlife.m.token.get` | MQTT token | - |

#### Request Signing

```python
import hmac, hashlib

WHITELIST = {"a","v","lat","lon","lang","deviceId","appVersion","ttid",
             "isH5","h5Token","os","clientId","postData","time",
             "requestId","et","n4h5","sid","chKey","sp"}

def sign(params, signing_key):
    filtered = {k: v for k, v in params.items() if k in WHITELIST and v}
    if "postData" in filtered:
        md5 = hashlib.md5(filtered["postData"].encode()).hexdigest()
        # Swap 8-char blocks: [A][B][C][D] -> [B][A][D][C]
        filtered["postData"] = md5[8:16]+md5[0:8]+md5[24:32]+md5[16:24]
    param_str = "||".join(f"{k}={filtered[k]}" for k in sorted(filtered))
    return hmac.new(signing_key.encode(), param_str.encode(), hashlib.sha256).hexdigest()
```

---

### 10. Integration Architecture

#### Home Assistant Custom Component

```
+---------------------------------------------+
|                Home Assistant               |
|                                             |
|  +--------------------------------------+   |
|  |      Config Flow (like Tado)         |   |
|  |  1. Enter email                      |   |
|  |  2. Receive OTP via email            |   |
|  |  3. Enter OTP -> get SID             |   |
|  |  4. Auto-discover cameras            |   |
|  +----------+---------------------------+   |
|             |                               |
|  +----------v---------------------------+   |
|  |      Tuya Mobile SDK Client          |   |
|  |  - HMAC-SHA256 signing               |   |
|  |  - SID management + auto-refresh     |   |
|  |  - WebRTC config fetching            |   |
|  +----------+---------------------------+   |
|             |                               |
|  +----------v---------------------------+   |
|  |      WebRTC -> RTSP Bridge           |   |
|  |  - MQTT signaling                    |   |
|  |  - ICE/STUN/TURN negotiation         |   |
|  |  - RTP forwarding to RTSP server     |   |
|  +----------+---------------------------+   |
|             |                               |
|  +----------v---------------------------+   |
|  |      camera entity                   |   |
|  |  rtsp://localhost:8554/CameraName    |   |
|  +--------------------------------------+   |
+---------------------------------------------+
```

#### Credential Hierarchy

```
Static (per APK version, extract once):
  +-- packageName        <- from AndroidManifest.xml
  +-- certSHA256         <- from APK signing certificate
  +-- embeddedKey        <- from assets/cers (Frida one-shot)
  +-- appSecret          <- from BuildConfig.java

Dynamic (per user session):
  +-- SID                <- from OTP login (renewable via email)
```

---

### 11. Failures and Dead Ends

#### 11.1 Direct RTSP Authentication (Weeks of Effort)

> **Note (2026-10-04, see [section 22](#22-the-parent-units-local-video-path-rtsp)).**
> This conclusion holds, with one addition: port 6000 is not only where the
> video key is negotiated, it is also an **authorization gate** - the camera
> serves 554 at all only to a client that has completed the 6000 handshake. The
> RTSP transport and the SDP parameter sets are plaintext; the coded slice data
> is AES-encrypted (confirmed: IDR slice headers are ciphertext, and the
> bridge's `pkg/lan/media.go` shows the camera's `IV ‖ AES-CBC` media format).
> Section 22 has the full framing, checksum and handshake decode.
>
> *(An interim draft briefly claimed the video was plaintext - that was an
> extraction artifact, now corrected.)*

**Approach:** The camera's RTSP server on port 554 is open (no auth) but streams AES-encrypted video. A custom proxy (`baby_rtsp_proxy.py`) successfully handled the RTSP handshake and received video frames - but they were encrypted with an AES key negotiated on port 6000 using the Tuya LAN protocol.

**What worked:** DESCRIBE, SETUP, PLAY all succeed. Raw H.264 NALUs are received.
**What failed:** Video is AES-encrypted. The key is negotiated in a binary handshake on port 6000 that involves the device's `localKey` and a session-specific derivation.
**Why abandoned:** The LAN encryption protocol is complex, firmware-specific (AltoBeam chipset), and the key derivation involves multiple rounds of AES/MD5 that proved impractical to reverse without firmware dumps.

#### 11.2 Smart Life Web Portal Login

**Approach:** Use the existing open-source tool `tuya-ipc-terminal` which authenticates via the Smart Life web portal (`protect-eu.ismartlife.me`).

**What happened:** The user's email is recognized by the Smart Life endpoint (the `GetLoginToken` API succeeds, returning an RSA public key). However, the password login fails with `USER_PASSWD_WRONG`.

**Root cause:** Tuya whitelabel apps use isolated namespaces. An account created in the vendor's app exists in Tuya's unified user database (the email is recognized) but the password is scoped to the vendor's namespace. The Smart Life web portal cannot authenticate vendor-namespaced accounts.

**Time wasted:** ~2 hours trying different country codes, credential formats, and endpoint variations.

#### 11.3 Wrong RSA Token Endpoint for Password Login

**Approach:** Implement the password login flow on the mobile SDK API using `thing.m.user.email.token.create` (v1.0) to obtain the RSA token for password encryption.

**What happened:** Password login consistently returned `USER_PASSWD_WRONG` despite using the exact same password and MD5+RSA encryption verified by Frida hooks on the real app. The real app also appeared to receive the same error and retry multiple times.

**Root cause:** The app uses `thing.m.user.username.token.get` (v2.0) for the RSA token, not `thing.m.user.email.token.create` (v1.0). These are different endpoints that return different RSA keys. Encrypting the password with a token from the wrong endpoint produces a valid-looking ciphertext that the server cannot decrypt, resulting in a misleading `USER_PASSWD_WRONG` instead of a more informative error.

**Additional discovery:** The correct flow returns `MFA_NEED_SEND_CODE` (not `USER_PASSWD_WRONG`) when the password is valid but MFA is required. The MFA code is passed inside `options.mfaCode`, not as a separate `code` field. Each password submission also requires a fresh single-use RSA token.

**How it was found:** By doing a clean first-login capture (app data wiped) with Frida hooks on `ThingApiParams` constructor + `putPostData`, the exact sequence of API actions, versions, and parameter names was recorded.

**Time wasted:** ~3 hours across multiple sessions.

#### 11.4 Tuya Cloud OpenAPI

**Approach:** Use `tinytuya` (Python library) with the vendor's `appKey`/`appSecret` to access the Tuya Cloud OpenAPI.

**What happened:** `tinytuya.Cloud(apiKey=..., apiSecret=...)` returns `"clientId is invalid"`.

**Root cause:** The vendor's `appKey`/`appSecret` are for the Mobile SDK API, not the Cloud OpenAPI. These are entirely different API surfaces with different credential systems. The Cloud OpenAPI requires IoT Platform developer credentials, not mobile app credentials.

#### 11.5 MMKV/SharedPreferences Token Extraction

**Approach:** Extract session tokens directly from the app's local storage on a rooted phone.

**What happened:**
- SharedPreferences: fully encrypted (keys are SHA-256 hashes, values are encrypted blobs)
- MMKV: uses Tuya's custom MMKV wrapper (`com.thingclips.smart.mmkv.MMKV`, not `com.tencent.mmkv.MMKV`) with encryption enabled
- The MMKV files when dumped and parsed show only encrypted/garbled data

**Why abandoned:** The encryption keys for MMKV and SharedPreferences are derived from the Android Keystore, making offline extraction impractical.

#### 11.6 Frida Java Bridge via Python API

**Approach:** Use Frida's Python API (`frida.attach()`, `session.create_script()`) to call Java methods for signing requests - creating a "signing proxy" where the phone signs requests and the PC makes API calls.

**What happened:** `Java is not defined` error. The Java bridge is not available when using `session.create_script()` in some Frida versions. The bridge works fine when using `frida` CLI with `-l script.js`, but not via the Python API.

**Workaround:** Used Frida CLI with script output parsed by Python. Clumsy but functional.

**User's valid criticism:** *"A phone running 24/7 as an HSM to sign API requests? I'd rather buy a different camera."* This drove the effort to fully reverse the signing algorithm.

#### 11.7 Brute-Forcing the Signing Key Derivation

**Approach:** With a known input-output pair (parameter string -> signature), try all plausible key derivations from `appSecret`, `appKey`, and the APK certificate hash.

**Attempts (all failed):**
- HMAC-SHA256 with appSecret, appKey, or any combination
- SHA-256 with various concatenations
- HMAC with MD5 of credentials
- XOR combinations
- Certificate hash (SHA-256, SHA-1) as key or mixed with credentials
- Swapped/rearranged credential strings

**Why it failed:** The actual key includes a fourth component (`embeddedKey` from `assets/cers`) that was not part of any obvious derivation from the known credentials. Over 40 combinations were tested before pivoting to memory extraction.

**Total time:** ~1 hour of systematic elimination.

#### 11.8 Frida Hooks Crashing the App

Multiple Frida hook attempts crashed the target app:

- **JSONObject constructor hook:** Hooked `new JSONObject(String)` to intercept API responses. Caused infinite recursion (the hook itself triggers JSON parsing) -> stack overflow -> app crash.
- **MessageDigest hook:** Successfully hooked but SHA-256 calls during signing were NOT going through Java's `MessageDigest` - the native code uses mbedTLS directly, not JNI callbacks to Java crypto.
- **Java.perform + Module operations:** Mixing Java bridge operations with native `Module`/`Memory` operations in the same callback caused access violations.
- **App PID instability:** The app's PID changed frequently (app restarts after Frida detaches ungracefully), requiring PID re-detection before each hook attempt.

#### 11.9 r2ghidra Decompilation Limitations

The r2ghidra decompiler produced useful but incomplete results for the 769-line `doCommandNative` function. Key limitations:

- Variable names are meaningless (`iVar25`, `puVar15`)
- Complex JNI call chains (vtable dispatches via `[x8, #0x108]`) are not resolved
- The decompiler cannot identify which Java methods are being called through JNI
- String references are resolved but method signatures require manual cross-referencing

The decompilation was useful for understanding the high-level flow (init -> cert hash -> store key -> sign), but the actual key construction required memory dumping rather than static analysis.

#### 11.10 MQTT Credential Derivation (Multiple Failed Attempts)

**Context:** After successfully reversing the API signing algorithm (Phase 3) and login flow (Phase 4), the final obstacle was connecting to the MQTT broker for WebRTC signaling. The existing open-source tool (`tuya-ipc-terminal`) uses MQTT credentials from the Smart Life web portal (`/api/jarvis/mqtt`), which is inaccessible to vendor-namespaced accounts.

**Attempt 1 - Web portal MQTT config API:** The endpoint `smartlife.m.mqtt.config.get` and `tuya.m.mqtt.config.get` both return `API_OR_API_VERSION_WRONG` on the mobile SDK. These APIs don't exist on the mobile platform.

**Attempt 2 - Token as MQTT password:** The `smartlife.m.token.get` API returns a UUID token. Using it as MQTT password with various username formats (`web_{uid}`, `uid`, `ecode`) -> all rejected with "Not authorized".

**Attempt 3 - MD5(MD5(appKey) + ecode) as password:** From the Frida login capture, the app computes this hash after login. Used as MQTT password -> still "Not authorized".

**Attempt 4 - SID cookie on web portal:** Tried calling the Smart Life web portal's `/api/jarvis/mqtt` with the mobile SDK SID set as a cookie -> `USER_SESSION_LOSS`. Different session systems.

**Attempt 5 - Client ID only (no username/password):** The app's MQTT client doesn't call `setUserName()`/`setPassword()` through the standard Java setters. Tried connecting with just the client ID -> "Server unavailable".

**Breakthrough:** Hooked `MqttConnectOptions.getUserName()` and `getPassword()` instead of the setters. The MQTT library reads credentials through getters during connection, revealing that credentials ARE set - just through a different code path (the `SdkMqttCertificationInfo` class).

**Root cause of all failures:** The MQTT password uses `doCommandNative(cmd=2)` - a different native function than the API signing (cmd=1). Command 2 computes `MD5(MD5(signing_key) + ecode)` and returns the middle 16 characters. The signing key (not appKey or appSecret alone) is the HMAC key, which is why no combination of partial credentials worked.

**Time wasted:** ~2 hours across MQTT credential attempts, decompilation of multiple MQTT classes, and testing 20+ derivation formulas.

---

### 12. Phase 6: MQTT Credential Derivation

The final piece of the puzzle: connecting to the MQTT broker for WebRTC signaling.

#### The Problem

The existing WebRTC bridge (`tuya-ipc-terminal`) obtains MQTT credentials from the Smart Life web portal. This endpoint is inaccessible for vendor-namespaced accounts. The mobile app uses a completely different credential derivation.

#### Discovery Method

1. **Frida hook on `MqttConnectOptions.getUserName()` / `getPassword()`** - the standard `setUserName`/`setPassword` methods were never called. The Tuya SDK uses a custom certification info class (`SdkMqttCertificationInfo`) that provides credentials through getter methods.

2. **Decompilation of `SdkMqttCertificationInfo`** (jadx) revealed:
   - Username is constructed from `partnerIdentity`, `appKey`, `chKey`, SID, and a hash suffix
   - Password comes from `doCommandNative(context, 2, ecode.getBytes(), null, debug)`, taking the middle 16 characters

3. **Native cmd=2 reversal** (r2ghidra) showed the algorithm: two rounds of hashing with the signing key and ecode. Tested as `MD5(MD5(signing_key) + ecode)` -> exact match.

#### MQTT Credential Formulas

**Username:**
```
{partnerIdentity}_v1_{appKey}_{chKey}_mb_{SID}{MD5(MD5(appKey) + ecode)[-16:]}
```

**Password:**
```python
md5_key = hashlib.md5(signing_key.encode()).hexdigest()
full_hash = hashlib.md5((md5_key + ecode).encode()).hexdigest()
password = full_hash[8:24]  # middle 16 characters
```

**Client ID:**
```
{packageName}_mb_{deviceHash}_{MD5(uid + "sdkfasodifca")}_DEFAULT
```

**MQTT Subscribe Topic:**
```
{partnerIdentity}/mb/{uid}
```

#### Broker Endpoints

| Transport | URL | Port |
|-----------|-----|------|
| TLS (app uses this) | `ssl://m1.tuyaeu.com` | 8883 |
| WebSocket (web portal) | `wss://m1.tuyaeu.com/mqtt` | 443 |

Both transports accept the same credentials.

#### Validation

All MQTT credentials are derived from values available in the login response (`sid`, `ecode`, `partnerIdentity`, `uid`) combined with the static signing key. No additional API calls or phone access needed after login.

```python
# Complete MQTT connection - no phone, no web portal, no Frida
client = mqtt.Client(client_id=mqtt_client_id)
client.username_pw_set(mqtt_username, mqtt_password)
client.tls_set(cert_reqs=ssl.CERT_REQUIRED)
client.connect("m1.tuyaeu.com", 8883)
# -> Connected successfully
```

---

### 13. Phase 7: LAN Protocol & DPS Push Discovery

#### Cloud MQTT - Dead End for DPS Push

After successfully reversing the MQTT credentials (Phase 6), we tested whether DPS status updates arrive on the mobile SDK's MQTT topic (`{partnerIdentity}/mb/{uid}`).

**Result: No.** The Tuya cloud MQTT broker for mobile SDK connections is used **exclusively for WebRTC signaling** (protocol 302). DPS changes made via the REST API are not forwarded to the MQTT topic. We tested with three topic variants (`{partner}/mb/{uid}`, `/av/u/{uid}`, `smart/device/out/{devId}`) - all subscribed successfully but delivered zero DPS messages during controlled tests.

The mobile app likely receives push notifications via Firebase Cloud Messaging, not MQTT.

#### LAN Protocol - Working Real-Time Push

The device responds to the Tuya LAN protocol (version 3.3) on the local network. Discovery via UDP broadcast on ports 6666/6667 reveals the device at its LAN IP.

**Connection sequence:**
1. `tinytuya.deviceScan()` -> finds device by `gwId` match
2. Create `Device(device_id, ip, local_key, version=3.3)` with `localKey` from API discovery
3. `set_socketPersistent(True)` + `updatedps([dps_list])` -> primes the connection
4. `receive()` in a loop -> blocks until data arrives or socket timeout

**DPS push behavior:**
- After `updatedps()`, the device dumps its full current state
- Device-initiated changes push in real-time (temperature fluctuations, alert events)
- Cloud API-initiated changes (commands we send) are NOT echoed on LAN
- The persistent socket drops periodically (error 904 "Unexpected Payload"); auto-reconnect handles this

**Superseded.** The `updatedps()` priming above is a record of the first attempt,
not current practice: it is documented to crash this firmware and was never
adopted. The session is primed with `DP_QUERY(10)` instead, which is what the
phone app sends and what the shipping integration sends \u2014 see the 3.5 key set in
Phase 10.

#### Alert Event Discovery

Controlled testing with motion and sound detection revealed the event DPS codes:

| DPS | Value | Meaning |
|-----|-------|---------|
| 250 | `"motion_detection"` | Motion detected by camera |
| 141 | `"decibel_upload"` | Sound detected above threshold |
| 212 | base64 JSON alarm record | Motion (`ipc_motion`), sound (`ipc_bang`) or a SenseIQ alert (`ipc_car`, SCD923/SCD973), with a timestamp and the snapshot the camera uploaded |

**Later correction (measured 2026-08-11, SCD973/26 on a 3.5 session).** Which of
these carries an alert is firmware-dependent and cannot be predicted from the
model. On this monitor **250 and 141 were empty throughout** a run of a dozen
alarms; every one of them arrived in **212**, motion and sound alike. The
reverse split had previously been reported on SCD951 units, so an integration
has to read both.

**Detection is one mode at a time.** The monitor detects motion (video) *or*
sound (audio), never both: DPS `134` and `139` select which, and only the one
written last is acted on. The monitor does **not** keep the pair consistent -
setting `139` leaves `134` reading `true` and pushes back only the key that was
written - so the two DPS can describe a state the hardware cannot be in. A
client has to clear the other key itself. A test that enables both measures only
the mode set last: enabling sound after motion made motion alarms stop pushing
and appear on the cloud poll instead, which looked exactly like a
per-alert-type difference and was not.

**Alerts push over the LAN, from protocol 3.4 up.** Three motion alarms measured
end to end, using the timestamp inside the 212 payload against the moment the
push was handled: 2.4 s, 0.2 s and 0.6 s. On a 3.3 session the record never
arrives at all and only a cloud poll ever sees it. The alert keys are also
absent from the `DP_QUERY` key set, so they exist only from the moment one
fires.

**The camera rate-limits alarms.** Consecutive motion records came 182 s and
195 s apart however often the camera was waved at, so a missing record is
usually the camera's cooldown rather than a lost frame. A lost push is
distinguishable: it turns up on a later poll tick, a suppressed alarm never
exists.

**The keep-alive can eat an alert.** tinytuya's `heartbeat(nowait=False)` reads
a frame off the same socket the pushes arrive on and returns whatever comes
first, so an alarm pushed into that window is delivered to the keep-alive
instead of to the receive loop. With an 8 s keep-alive against a 5 s socket
timeout this lost about half of them - five of ten alarms in one run reached
Home Assistant only via the cloud poll, 16 to 29 s late, with the session never
dropping. Publish whatever the keep-alive read.

**The alert is local, the snapshot is not.** A 212 record names a JPEG in a Tuya
storage bucket (`ty-eu-storage30/...`), so the notification arrives without the
cloud but the picture it points at does not.

#### Updated DPS Reference

| DPS | Name | Type | Push via LAN? |
|-----|------|------|---------------|
| 207 | Temperature (°C x 100) | int | Yes |
| 212 | Alarm record | base64 JSON | Yes, from protocol 3.4 up - `ipc_motion` / `ipc_bang` |
| 250 | Alert event | string | Yes - `"motion_detection"` (empty on some firmwares) |
| 141 | Sound event | string | Yes - `"decibel_upload"` (empty on some firmwares) |
| 138 | Night light | bool | Yes (initial state) |
| 134 | Motion switch | bool | Yes (initial state) |
| 139 | Sound switch | bool | Yes (initial state) |
| 158 | Brightness | int | Yes (initial state) |
| 246 | Lullaby state | string | Yes - `"playing"` / `"stopping"` |
| 101 | Unknown status | bool | Yes |
| 209 | Volume | int | Initial state only |
| 248 | Lullaby track info | JSON string | Initial state, and pushed when the track changes |

#### Integration Architecture

```
Baby Monitor (LAN, 192.168.85.x)
    |
    +-- Tuya LAN protocol 3.3 --> TuyaLANClient (lan.py)
    |   Real-time push: temperature, motion, sound       --> Coordinator
    |                                                          |
    +-- Tuya Cloud API (a1.tuyaeu.com) --> PhilipsAventAPI    |
        Polling every 120s (fallback)                    --> Coordinator
                                                               |
                                                          All HA entities
```

---

### 14. Phase 8: Streaming Path - WebRTC Signaling and Media


Authentication (sections 6 to 8) yields API access; this phase documents how the **video itself** is obtained. The camera streams over **WebRTC**, negotiated in two independent phases:

1. **Signaling** - a short SDP **offer/answer + ICE-candidate** exchange. The official app carries it over the **Tuya cloud MQTT** broker. This is the only part that touches the internet.
2. **Media** - once ICE picks a path, H.264 video flows **peer-to-peer over UDP**. The camera advertises a **direct-LAN host candidate** (e.g. `192.168.0.15:<port>`), so on the same LAN the media never leaves the network.

#### Cloud signaling frame format

```
publish  -> /av/moto/<motoId>/u/<deviceId>      # offer + local ICE candidates -> camera
subscribe<- /av/u/<uid>                          # answer + camera ICE candidates <- camera

{ "protocol": 302, "pv": "2.2", "t": <ms>,
  "data": {
    "header": { "type": "offer|answer|candidate|disconnect",
                "from": <msid>, "to": <deviceId>, "sub_dev_id": "",
                "sessionid": <32-hex>, "moto_id": <motoId>, "tid": "", "seq": 0, "rtx": 0 },
    "msg":    { "mode": "webrtc", "sdp": "...", "auth": <from rtc.config.get>,
                "token": [<ice servers>], "stream_type": 1 } } }
```

The publish topic matches this project's bridge exactly (`pkg/tuya/mqttCamera.go`). For the
subscribe topic the capture reads `msid`; the bridge subscribes with the account `uid` from
`smartlife.m.user.info.get` and receives answers reliably, so `uid` is the tested value here.
`msid` is a different derived string (see section 12), which suggests either the app uses one and
we use the other, or the broker accepts both.

`msg.token` is the **ICE-server list** (`rtc.config.get -> p2p_config.ices`), not a string. `auth`, `motoId`, and the ICE servers all come from the `smartlife.m.rtc.config.get` call introduced in section 9.

#### Two media modes

| Mode | Codec / transport | Crypto | Consumable by |
|------|-------------------|--------|---------------|
| `webrtc` | RTP/H.264 over **DTLS-SRTP** (standard WebRTC) | SRTP keys from the DTLS handshake | any standard stack (`aiortc`, `pion`) |
| `imm` | Tuya `AES/KCP` custom codec (`m=application 9 imm 6001`, `a=rtpmap:6001 AES/KCP 330`) | AES-128, key shipped plaintext in SDP `a=aes-key` | custom decoder |

Over the **cloud** path, requesting `mode: webrtc` yields an ordinary DTLS-SRTP/H.264 stream, which is what this project's bridge does and why `pion` decodes it with no proprietary cipher.

#### Correction: the LAN path does not offer DTLS-SRTP

The captured local session (section 16) never negotiates DTLS-SRTP. Its offer is `m=application 9 imm 6001` with `a=rtpmap:6001 AES/KCP 330`, and the answer comes back `AES/KCP 3`. The `mode` field is **absent entirely** from a LAN offer: the codec is carried in the m-line instead. So `imm` is not merely an alternative documented for completeness, it is what the local path gives you.

The saving grace is that `a=aes-key:` sits in the SDP in cleartext, so `imm` is decodable without reversing a key schedule. Anyone implementing local streaming should plan for AES/KCP rather than expecting to reuse a standard WebRTC stack.

#### Correction: port 554 is not a shortcut

The reconnaissance note (section 3) that 554 carries "AES-encrypted RTSP" was tested to conclusion: the port answers `400 Bad <method>` to every standard RTSP verb and path/auth combination. It is a **P2P/KCP-tunnel-gated** endpoint, not a standalone consumable RTSP server. The real local stream is the WebRTC media leg above, not port 554.

### 15. Phase 9: Native SDK Analysis (`libThingP2PSDK.so`)

The streaming engine is the native P2P SDK (`libThingP2PSDK.so`, ARM64), pulled from the device and analyzed statically (`nm -D`, `strings`, `objdump`).

**Media is off-the-shelf WebRTC - confirmed by symbols:**
- libsrtp: `srtp_protect`, `srtp_unprotect_aead`
- mbedTLS DTLS: `mbedtls_ssl_*`, `mbedtls_x509write_crt_*`, `mbedtls_ctr_drbg_seed`
- `imm_p2p_rtc_sdp_set_dtls_cert_fingerprint`, plus a full SDP builder API: `imm_p2p_rtc_sdp_{add_media,add_video_codec,add_audio_codec,add_candidate,set_aes_key,get_aes_key}`

This is decisive for the cloud path: the `webrtc` mode is genuine DTLS-SRTP that `aiortc` decodes natively. Note that on the **local** path the choice does not exist, as the captured LAN offer carries no `mode` field and negotiates AES/KCP (sections 14 and 16).

**Signaling command surface (string-extracted JSON templates):**

```jsonc
{"cmd":"connect_v3","args":{"remote_id":"%s","dev_id":"%s","token":%.*s,
   "trace_id":"%s","timeout_ms":%d,"lan_mode":%d,"preconnect_enable":%d,
   "connect_session":"%s"}}
{"cmd":"signaling_result","args":{"code":%d,"remote_id":"%s","signaling":%.*s}}
{"cmd":"retransmit_signaling","args":{"sessionid":"%s","remote_id":"%s","path":"%s"}}
```

The cloud-vs-LAN selector inside the SDK is the integer **`lan_mode`** flag on `connect_v3`/`connect_v2`/`connect` - not the `header.path` string (the only `path` literals in the binary are `mqtt` and `relay`). Threads `create signaling lan thread` and `create signaling mqtt worker thread` confirm two distinct signaling transports behind one API.

### 16. Phase 10: The Local-Signaling Path (Zero-WAN)


The official app keeps streaming with the camera's WAN unplugged. The capture that settles how: camera blocked from WAN at the gateway, app streaming throughout, traffic taken **on the access point the camera associates with** and decrypted offline with the device `localKey`.

**The headline: local signaling needs no cloud credential.** The offer carries no `auth`, no `mode` and no `stream_type`, and `moto_id` is empty. `smartlife.m.rtc.config.get` is not required to negotiate a stream. The only cloud-derived secret anywhere in the flow is the `localKey`, which is a one-time fetch.

#### The wire sequence

All of it on **TCP 6668**, one connection:

| # | Direction | Tuya seq | Cmd | Frame | Payload |
|---|-----------|----------|-----|-------|---------|
| 1 | app -> cam | 1 | 3 | `SESS_KEY_NEG_START` | `local_nonce[16]` |
| 2 | cam -> app | - | 4 | `SESS_KEY_NEG_RESP` | `remote_nonce[16]` + `hmac[32]` |
| 3 | app -> cam | 2 | 5 | `SESS_KEY_NEG_FINISH` | `hmac_sha256(localKey, remote_nonce)` |
| 4 | app -> cam | 3 | 10 | `DP_QUERY` | primes the session |
| 5 | cam -> app | - | 10 | reply | ~616 B |
| 6 | app -> cam | 4 | 32 | `IPC_LAN_302` - `type: "offer"` | ~1633 B |
| 7 | cam -> app | - | 32 | `IPC_LAN_302` - ACK | 32 B |
| 8 | cam -> app | - | 32 | `IPC_LAN_302` - `type: "answer"` | ~1246 B |
| 9 | both | 5...14 | 32 | `IPC_LAN_302` - `type: "candidate"` | trickle, both directions |
| 10 | cam -> app | - | 8 | `STATUS` | DPS pushes |

**Offer shape** (values redacted):

```jsonc
"header": { "from": "<account uid>", "to": "<devId>", "moto_id": "",
            "path": "lan", "type": "offer", "is_pre": 0,
            "p2p_skill": 1635, "security_level": 3,
            "sessionid": "<devId><epoch><8 rand>",
            "trace_id": "<UUID>_<devId>_<epoch_ms>" }
"msg": { "sdp": "...", "preconnect": true, "log": {...},
         "token": [ ...stun/turn... ], "tcp_token": {...} }
```

The answer is the same shape with `p2p_skill: 1123` and `type: "answer"`.

`token` and `tcp_token` are present but pointed at cloud STUN/TURN and a `tcp4:...:1443` relay that were unreachable for the whole capture. ICE probed them, failed, and settled on the direct LAN host pair: media ran `cam:47154 -> phone:50218`, 753 packets, no cloud involvement. So those blocks look carriable-but-ignorable rather than required. Whether the camera rejects an offer that omits them is untested.

#### Correction: why the earlier frametype-32 attempt only got an ACK

The previous version of this section blamed `ThingSmartP2PSDK::SendMessageThroughLAN` for enumerating interfaces with `getifaddrs` and answering on the SDK's own UDP socket. **That does not hold.** Filtering the capture for it: the only TCP between phone and camera is 6668, the phone's only UDP to the camera is the media port pair itself, and the answer comes back on the same 6668 session. There is no LAN UDP signaling port to find.

The decompiled chain agrees, and there is no socket in `libThingP2PSDK.so` at all:

```
SendMessageThroughLAN(devId, json, len)                      # native -> Java, a JNI upcall
  -> P2PMQTTServiceManager.send302MessageThroughMqtt(byLan=true, devId, json)
  -> homeCamera.lan302Publish(devId, json, cb)
  -> ThingSmartDevice.lanControl(devId, json, FrameTypeEnum.IPC_LAN_302.type=32, cb)
answer <- registerDeviceHardwareResponseListener(FrameTypeEnum.IPC_LAN_302.getType(), ...)
```

The real reason the earlier attempt failed is simpler: **it published cold.** The camera answers only on a session that has been through `SESS_KEY_NEG 3 -> 4 -> 5` and then primed with `DP_QUERY(10)`. The 32-byte cmd-32 frames that test saw are exactly the ACK at step 7 above. It stopped one step short rather than being wrong about the frame type.

#### What the local channel does not carry: alert events

A second capture answered the obvious follow-up, whether a correctly negotiated
local session would also deliver motion and sound alerts. **It does not.** The
local channel carries the alert *configuration* and none of the alert *events*.

The method matters here, because the first attempt was invalid: with the camera's
WAN cut, an alarm record referencing an uploaded snapshot cannot be produced at
all, so a negative result could not distinguish "the LAN never carries it" from
"no alarm was ever recorded". The controlled run restored WAN, which makes the
cloud path a ground truth running in parallel with the LAN capture. Same trigger,
three observers:

| Channel | Saw the event? |
|---------|----------------|
| Phone app push notification | yes |
| LAN `STATUS(8)` on 6668 | no, one frame carrying `248` only |
| Integration's cloud poll | no, the binary sensor never moved |

Grepping the whole decoded capture for `212`, `250` and `141` returns nothing.
The DP set the camera answers `DP_QUERY` with says the same:

| Present on the LAN | Absent from the LAN |
|--------------------|---------------------|
| `134` motion switch, `139` sound switch | `212` alarm record |
| `106` / `140` sensitivities | `250` alert event |
| `237` privacy, `248`, `207` temperature, lullaby DPs | `141` decibel event |

Full LAN `DP_QUERY` key set, for the record:

```
1 2 5 7 8 10 11 12 13 16 21 101 106 134 138 139 140 158 168 169
203 207 209 231 233 234 237 239 241 243 244 246 247 248 251 252 253
```

**Confirmed live on 2026-08-10, read-only, against an SCD973/26 on a 3.5 session.**
All 37 keys came back, and the values matched what Home Assistant was showing
from the cloud at that moment: `207` = 2570 against 25.7 °C, `158` = 70,
`209` = 76, `203` = `loop1`, `134`/`139` false, `237` = 0. So `lan.py`'s comment
that this device does not answer `DP_QUERY` holds only for the 3.3 session it
was written against. The other half of that comment - that `updatedps()` crashes
the firmware - was not tested and should stay untested.

**Implemented the same day.** `lan.py` now sends one `DP_QUERY` per LAN session,
straight after the session comes up and before the receive loop, so it can never
share the socket with a keep-alive. A firmware that answers with an error frame
is left alone and the cloud poll goes on providing the baseline.

The command is a read and nothing else, which is worth stating precisely because
the monitor sits in a child's room. In tinytuya's command table `DP_QUERY` is
10, `CONTROL` - the write path - is 7, and `UPDATEDPS` is 18. `status()`
generates command 10 with no data points in the body, so asking cannot alter a
setting. `updatedps()` remains unused and untested.

One trap is worth recording. The answer is state, not an event: fed through the
push path it would replay any retained value in `250` or `141` on every
reconnect and fire the alert sensors each time. The coordinator therefore takes
a baseline flag and skips the event bookkeeping when it is set.

The parent unit identifies several keys the capture could not. Everything in
this set is something that display shows or lets you set, which is what the set
is for: `233` and `234` at 2200 and 1600 are the Temperature alert thresholds, in
hundredths of a degree.

**Correction from a later test.** The capture above was taken while the observing
Home Assistant box held a **3.3** session. On a session negotiated at **3.5**,
`212` *does* arrive as a push: an SCD951 owner on 2026.7.0-rc9 measured a motion
record pushed with the sensor firing 1.3 s later, against 35 s through the cloud
poll ([issue #61](https://github.com/thekoma/aventproxy/issues/61)). Both
observations hold together: `212` is absent from the `DP_QUERY` snapshot, and a
3.3 session cannot read the frames that carry it, so it looked absent entirely.

Sound on that same monitor still arrived through the poll rather than a push, so
the picture is not uniform even within one device. Polling remains the floor:
`212` holds one slot, briefly, and nothing guarantees a poll lands inside it.

**Where the app learns about alerts is still open.** In the controlled run the app
was notified while neither the LAN session nor the cloud poll saw anything, which
points at Tuya's push-notification service. That has not been reverse engineered.

#### Consequences for this project

- **The camera fans cmd-32 frames out to every connected LAN client.** A Home Assistant box holding a tinytuya session was receiving copies of the answer and candidate frames and discarding them. If the integration ever wants the LAN signaling path, the traffic is already being handed to it. This is also the likely identity of the `Unexpected Payload from Device` frames behind [issue #62](https://github.com/thekoma/aventproxy/issues/62): real frames, on a session negotiated at a version that cannot read them.
- **The camera announces `"version": "3.5"`** in its 6667 discovery broadcast (6699/GCM framing). `lan.py` built a 3.3 session and discarded the announcement until 2026.7.0-rc9, which tries the announced version and falls back to 3.3.
- **A LAN signaling path would route around `smartlife.m.rtc.config.get` entirely.** That call is what fails with `PERMISSION_DENIED` on [issue #48](https://github.com/thekoma/aventproxy/issues/48) for an account whose session is otherwise fine, and it is also what ties streaming to the regional server holding the account.
- **The 904 frames have a concrete mechanism.** The camera's `STATUS` pushes arrive as `{"protocol":4,"t":...,"data":{"dps":{...}}}` behind a **15-byte 3.5 version header**. A decoder that only knows 3.1 through 3.4 falls through to hex on them, and tinytuya constructed with `version=3.3` reports them as unparseable, which is exactly the `Unexpected Payload from Device` seen on #62.
- **Local control is the user-facing prize, not local streaming.** With the camera's WAN cut, streaming kept working while control did not: the app reported the camera offline and switch changes never applied. A correctly negotiated local session should let `set_dps` keep working with no internet, which is a visible win independent of the signaling work.

#### The media channel: video and audio

After ICE the monitor opens KCP conversations and every datagram is a KCP
segment followed by `HMAC-SHA1(aes-key, segment)`; the payload is
`IV(16) || AES-128-CBC(aes-key, IV)`, PKCS#7 padded. Inside that, a media
message is:

```
header      32 B   command(4) ... stream description at offset 24
sub-header  16 B   length(4) timestamp(8) flags(4)      length = 12 + data
        or   8 B   timestamp(4) flags(4)
data                                                     the rest of the message
```

Both streams share this framing, so only the command and the description
differ:

| Command | Stream | Description at offset 24 | Payload |
|---------|--------|--------------------------|---------|
| `0x00010003` | Video | codec, width, height, fps | H.264 as RTP payloads: parameter sets whole, slices already FU-A fragmented |
| `0x00010005` | Audio | codec, rate index, channels | signed 16-bit **little-endian linear PCM**, 640 bytes per unit |

**The sub-header comes in two lengths and only one of them states a length.**
The long form is sixteen bytes and its length field accounts for everything
after it; the short form is eight bytes of timestamp and flags, and the payload
starts immediately. Tell them apart by asking the length field to prove itself:
if `length - 12` equals the bytes remaining, the sub-header is the long form,
and otherwise it is the short one and those four bytes were never a length. The
`00 00 00 0a` flag word sits directly before the payload in both, which is the
easiest landmark when reading a capture by eye.

Getting this wrong is expensive and quiet. Reading a short-form message as the
long form yields a declared length in the billions, and any sanity check on that
number will drop the message; on an SCD973/26 that discarded roughly four fifths of
the video, and it discarded a specific four fifths. Long-form messages carry the
keyframes; the short form carries the FU-A fragments of NAL type 1, so what
survives is IDR and nothing else - a stream that decodes into a handful of
enormous access units, arrives late or not at all, and produces framing
symptoms in every direction that have nothing to do with the framing.

**A payload is a message.** Once both forms are read correctly, every message
carries a whole unit; nothing is split and nothing needs rejoining. The
appearance of split payloads was the misread length, not the wire.

The login sequence has always asked for both: the sixth startup control message
is `78563412 05000100 ...`, command `0x00010005`. An implementation that decodes
only `0x00010003` therefore receives the audio, decrypts it, and drops it.

**The audio is not a compressed codec, which is the part worth stating plainly.**
Measured over a 12 s capture of a quiet room:

- 388,480 bytes in 12 s, which is **16,187 Hz** read as 16-bit mono, and the
  description's rate index of 3 says 16 kHz independently.
- 640 bytes per unit at ~51 units/s is 320 samples, i.e. **20 ms**.
- The odd bytes take only two values, `0x00` and `0xFF` - the signature of
  little-endian 16-bit PCM at low amplitude. Read as big-endian the same bytes
  give ±10,000 noise, so the byte order is settled.
- Silence is `0x00`. In u-law silence is `0xFF` and `0x00` is full-scale
  negative, so G.711 is excluded rather than merely unlikely.

Sample values ran -42..+39 with an RMS of 4.6: a real, very quiet room, not a
muted or absent microphone.

#### Decision: one description, and it announces what the monitor produces

The RTSP description is built at DESCRIBE, before it is known which transport a
stream will use, and it must survive a local session failing over to the cloud
mid-stream. The local path yields 16 kHz PCM; the cloud yields G.711 at 8 kHz
from the camera's `skill`.

It announces `L16/16000`, so the local path forwards the monitor's samples
untouched save for byte order, and the cloud path expands its G.711 into the
same form. The first version did the opposite - announced G.711 and companded
the local path down to it, on the grounds that every client understands G.711.
That was the wrong way round for this deployment:

| | Approach | Verdict |
|---|---|---|
| Chosen | Announce `L16/16000`; the cloud path expands G.711 to match | The local path, which is the one that runs, keeps every bit the microphone produced |
| Rejected | Announce G.711; the local path resamples 16 kHz to 8 kHz and compands | Threw away the 4-8 kHz band and quantised to 256 levels for a compatibility nobody needed |
| Rejected | Describe the session per transport | The description is issued before the transport is known, and a mid-session fallback would invalidate it |

What makes the lossy version unnecessary is go2rtc, which Home Assistant has
shipped and enabled by default since 2024.11 and which sits in front of this
bridge. It packs `PCM` into `FLAC` for MSE, MP4 and HLS, and converts `PCM` to
`PCMA/8000` itself when WebRTC needs it. Its own documentation is blunt about
the alternative: "PCMA and PCMU are VERY low-quality codecs. They support only
256! different sounds. Use them only when you have no other options."

The backchannel keeps its own description and stays on G.711, because that is
what clients send and the cloud session accepts. The two directions are
negotiated separately, and the local path gets the voice expanded to 16 kHz PCM.

#### Talking over the local session

The app talks over the session that already carries the picture, and opens
nothing else for it. The upstream project decoded this and heard it on an SCD923
and an SCD951; it has not been tried on an SCD973 yet.

On the control conversation a message is the magic, a request id, a type (0
request, 1 answer), a 16-bit command and sub-command, and the payload length.
Everything is little-endian. Three commands matter here:

| Command | Meaning |
|---|---|
| 2 | The monitor's audio format: codec, and indexes for rate, sample size and channels |
| 8 | Open (0) or close (1) the speaker, after a channel word that is always 0 |
| 10 | The protocol version, major in the high half and minor in the low |

The answer to an open request depends on that version. Below 1.1, 1 means go. On
1.1, 1 means wait for another answer and 3 means go. From 1.2 on, 1 and 4 both
mean go.

The voice then goes out on media channel 2, the conversation the monitor's own
microphone comes in on. A frame is a 32-byte header (magic, request id, codec
`0x81`, the three format indexes, a millisecond clock, the length) and 320 bytes
of 16 kHz 16-bit PCM, one every 10 ms. Each message is encrypted like the rest
of the session.

#### What a browser needs that ffmpeg does not

The monitor's media is repackaged rather than re-encoded, which makes the
bridge answerable for everything RTP says about it. Four separate faults each
produced a working `ffprobe` and a black window in a browser, and every one of
them was found by reading bytes rather than by reasoning about the layers
above. It is worth stating why: ffmpeg ignores RTP timestamps and rebuilds
timing from marker bits, tolerates its handshake being talked over, and pays no
attention to what a stream claims about itself. Throughout the worst of this it
reported a clean 19.6 fps and audio at the right level while nothing played.

**One timestamp per access unit.** A picture leaves as a burst of a dozen or
more fragments, and each was being stamped with the wall clock as it went.
Measured on the wire, 400 video packets carried **357 distinct timestamps** for
26 pictures, the fragments of one picture landing one or two ticks apart. A
decoder reads that literally - 357 pictures, microseconds long, none complete.
RFC 6184 asks the opposite: every packet of an access unit carries one
timestamp and the last carries the marker bit. The clock is now held until the
marker closes the unit, kept strictly increasing so a burst cannot put two
pictures inside one tick of the 90 kHz clock, and the parameter sets replayed
ahead of a keyframe are dated with the unit they describe. After the fix the
same measurement reads 28 distinct timestamps for 27 pictures, consecutive
pictures 4513 ticks apart, which is 1/20 s exactly.

**An audio clock that counts samples.** A timestamp records when audio was
sampled, not when it happened to be forwarded. Each unit carries 320 samples,
so the clock must advance by exactly 320; measured, it was advancing by nought
or one, because it too was being taken from the wall clock at the moment of
sending. It now counts samples, catching up to wall time only after a gap long
enough to mean the monitor stopped sending.

**No media before PLAY.** RTSP clients set their tracks up one at a time over
the same connection that interleaved media will share, and this server
registered the client with the forwarder on the first SETUP. Media then began
arriving where the second SETUP's response belonged. go2rtc reports it exactly:

```
can't get track error="malformed response: $\x00\x04Z..."
```

That is a video packet, not a response. The client loses the track it was
setting up - audio, since video is negotiated first - and carries on with what
it has. It hides well: a client that finishes both SETUPs before the camera
connection comes up sees nothing wrong, which covers every cold probe and most
ffmpeg runs, while a client attaching to a stream already in flight is flooded
immediately. RFC 2326 puts the start of the stream at PLAY, and this is why.

**A level the picture actually needs.** The monitor's SPS declares `4d 00 33` -
Main profile, level **5.1** - for 1280x720 at 20 fps. That picture is 3600
macroblocks, exactly level 3.1's ceiling, at a fifth of the macroblock rate 3.1
permits; 5.1 is the ceiling for 4K. The declaration is simply wrong at source.

Safari believes it. It configures its decoder from the level WebRTC negotiated,
which is 3.1 from the browser's own offer, and refuses a stream claiming more:
a black window and a reconnect loop, while go2rtc showed it connected and
sending (`SEND h264 packets=3105`, `SEND pcm_alaw packets=778`). It is a
decoder refusal, not a connection failure. Safari also greys out MSE playback
of the same stream, refusing `avc1.4D0033` outright. Chrome and Edge ignore the
claim and decode the identical bytes, which is why this looked for hours like a
Home Assistant fault.

The proof came before the fix. Republishing the stream through ffmpeg with
`-c:v copy -bsf:v h264_metadata=level=31`, so that not one coded bit differs
and only the declaration changes, made Safari play it immediately with sound.
The bridge now computes the level the picture needs from the frame size and
rate, by H.264 Annex A table A-1, and rewrites `level_idc` in the parameter
sets as they pass. It is only ever lowered - a level below the true requirement
is the one direction that could break a decoder trusting it - and nothing else
in the stream is altered.

#### What the consumers downstream will and will not carry

Two constraints in Home Assistant shaped all of the above, and neither is
visible from the bridge:

- **Its `stream` integration accepts `aac` and `mp3` only.** Any other audio
  codec is dropped silently on the HLS path, so PCM can never be heard there
  whatever the bridge sends. Audio reaches a browser only over WebRTC, where
  go2rtc converts `PCM/16000` to `PCMA/8000` itself.
- **Its frontend renders both players and keeps WebRTC only when WebRTC reports
  video.** Anything that stops a browser assembling a picture - the timestamps,
  the lost audio track, the level - silently demotes the stream to HLS, and
  with it the audio. A stream that plays with a few seconds of delay and no
  sound is the signature of that fallback, not of a fault in the stream.

Dashboard cards are muted unconditionally: `hui-image` renders
`<ha-camera-stream muted>` with no controls, and the picture-entity card
disables pointer events over the video. Browsers refuse to autoplay with sound,
so every Lovelace live view is silent by design. Audio requires the camera's
more-info dialog, which gets controls, or a card that exposes an unmute.

### 17. Completed Architecture

With the streaming path mapped, the end-to-end local pipeline is:

```
cloud lookup, once at setup   (localKey, P2P password, uid; cached in the config entry)
        |
        v
signalling transport
   +- LanSignaling         offer/answer over TCP 6668            preferred
   +- CloudMqttSignaling   offer/answer over Tuya MQTT           fallback
        |
        v
LAN: ICE host pair, then KCP with AES-CBC     cloud: WebRTC DTLS-SRTP
   video H.264, audio 16 kHz PCM              video H.264, audio G.711 -> L16
        |
        v
RTSP re-publish  ->  Home Assistant
```

Both transports are implemented and share the RTP forwarder, so everything downstream of signalling is the same code. The remaining cloud touch is the one-time credential lookup, and because those credentials are cached in the config entry, a monitor that has reached the cloud since booting streams with the WAN unplugged.

State is read locally too: one `DP_QUERY` per LAN session supplies the baseline, which leaves the cloud poll as a backstop for the alert data points that never appear in that answer.

---

### 18. Security Considerations

#### Responsible Disclosure

This research targets personal devices owned by the researcher. No third-party systems were accessed. The methodology is documented to enable interoperability and consumer choice, not to compromise security.

#### Credential Scope

- The signing key is static per APK version and grants no access by itself
- A valid SID (from OTP login) is required for any meaningful API call
- OTP login requires access to the registered email address
- No credentials from other users are accessible or compromised

#### Recommendations for Tuya

1. **Signing key in native code:** Storing the complete key as a contiguous string in `.bss` makes memory extraction trivial. Consider computing the HMAC in-place without materializing the full key.
2. **Embedded key in assets:** The `cers` file is a static asset. If it contained per-install randomness, the signing key would not be extractable from the APK alone.
3. **et parameter:** The API accepts `et: '0.0.1'` (plaintext) even though the app sends `et: '3'` (encrypted). If plaintext mode is not intended for production, it should be disabled server-side.

---

### 19. Reproducibility Guide

#### Decrypting a local session from a packet capture


- **Capture on the access point, not on a neighbouring host.** The AP bridges station-to-station traffic locally, so phone-to-camera frames never reach a third party on the same subnet.
- **`tinytuya.parse_header` rejects frames larger than `MAX_PAYLOAD_LENGTH`.** The offer is 1633 bytes and trips it, so a naive frame walker silently skips the single most interesting frame and the sequence numbers merely appear to jump from 3 to 5. Pass `header=` into `unpack_message` as well, which otherwise re-parses and re-applies the same ceiling.
- **For 6699/GCM frames a wrong key does not raise.** `unpack_message` returns `crc_good=False`. Select the key by `crc_good`, not by catching exceptions.
- **Camera->app frames carry a 4-byte retcode and app->camera frames do not.** So `local_nonce` sits at offset 0 in cmd 3 while `remote_nonce` sits at offset 4 in cmd 4. Get that wrong and you derive a plausible-looking session key that decrypts nothing. Self-test: `RESP[16:48] == hmac_sha256(localKey, local_nonce)`.
- **A working decoder lives in `tools/lan302_decode.py`.** It takes a pcap and a `localKey`, reassembles the TCP streams, replays the `SESS_KEY_NEG` exchange to recover the session key, and pretty-prints every frame with `IPC_LAN_302` flagged.
- **Session key, the 3.5 derivation:** `AES(localKey).encrypt(xor(local_nonce, remote_nonce), pad=False, iv=local_nonce[:12])[12:28]`, with GCM AAD being frame bytes `[4:18]`.

#### Requirements

- A Tuya whitelabel camera and its companion APK
- A rooted Android phone (for Frida one-shot key extraction)
- Python 3.10+ with `pycryptodome`, `requests`, `paho-mqtt`
- Docker (for APK static analysis)
- `jadx`, `keytool`, `frida-tools`

#### Step-by-Step

**1. Extract static keys (Docker, no phone):**
```bash
docker run --rm -v /path/to/app.apk:/input/app.apk -v $(pwd):/output apk-key-extractor
# -> outputs: packageName, certSHA256, appKey, appSecret
```

**2. Extract embedded key (Frida, one-time):**
```bash
# On rooted phone with app running:
frida -U -p $(adb shell pidof com.vendor.app) -e '
var lib = Process.getModuleByName("libthing_security.so");
var addr = lib.base.add(0x39070);
var len = addr.add(8).readU64();
var ptr = addr.add(16).readPointer();
var key = "";
for (var i = 0; i < len; i++) key += String.fromCharCode(ptr.add(i).readU8());
console.log("SIGNING_KEY=" + key);
'
# -> outputs: complete signing key (parse with underscore separators)
```

**3. Login (Python, no phone - same flow as the vendor app):**
```python
# Step 3a: Get RSA token
token = call_api("thing.m.user.username.token.get", "2.0",
                 {"countryCode": "39", "username": "user@example.com", "isUid": False}, sid="")

# Step 3b: Encrypt password (MD5 + RSA)
md5_pass = hashlib.md5(password.encode()).hexdigest()
rsa_key = RSA.import_key(f"-----BEGIN PUBLIC KEY-----\n{token['pbKey']}\n-----END PUBLIC KEY-----")
encrypted = PKCS1_v1_5.new(rsa_key).encrypt(md5_pass.encode()).hex()

# Step 3c: Login attempt -> triggers MFA
call_api("thing.m.user.email.password.login", "3.0",
         {"countryCode": "39", "email": "user@example.com", "passwd": encrypted,
          "token": token["token"], "ifencrypt": 1,
          "options": '{"group": 1, "mfaCode": ""}'}, sid="")
# -> returns MFA_NEED_SEND_CODE

# Step 3d: Request MFA code (needs fresh RSA token)
token2 = call_api("thing.m.user.username.token.get", "2.0", ...)
encrypted2 = encrypt_password(password, token2["pbKey"])
call_api("thing.m.user.username.mfa.code.get", "1.0",
         {"countryCode": "39", "username": "user@example.com", "passwd": encrypted2,
          "token": token2["token"], "ifencrypt": 1,
          "options": '{"group": 1, "mfaCode": "null"}'}, sid="")
# -> server sends 6-digit code to email

# Step 3e: Complete login with MFA code (needs fresh RSA token)
token3 = call_api("thing.m.user.username.token.get", "2.0", ...)
encrypted3 = encrypt_password(password, token3["pbKey"])
result = call_api("thing.m.user.email.password.login", "3.0",
                  {"countryCode": "39", "email": "user@example.com", "passwd": encrypted3,
                   "token": token3["token"], "ifencrypt": 1,
                   "options": '{"group": 1, "mfaCode": "179958"}'}, sid="")
sid = result["sid"]
ecode = result["ecode"]
partner = result["partnerIdentity"]
```

**4. Derive MQTT credentials (no additional API calls):**
```python
# Username
md5_appkey = hashlib.md5(app_key.encode()).hexdigest()
username_tail = hashlib.md5((md5_appkey + ecode).encode()).hexdigest()[-16:]
mqtt_user = f"{partner}_v1_{app_key}_{ch_key}_mb_{sid}{username_tail}"

# Password
md5_signkey = hashlib.md5(signing_key.encode()).hexdigest()
pw_full = hashlib.md5((md5_signkey + ecode).encode()).hexdigest()
mqtt_pass = pw_full[8:24]  # middle 16 chars

# Client ID
uid_hash = hashlib.md5((uid + "sdkfasodifca").encode()).hexdigest()
mqtt_client = f"{pkg}_mb_{device_hash}_{uid_hash}_DEFAULT"
```

**5. Connect MQTT and stream:**
```python
# MQTT connection
client = mqtt.Client(client_id=mqtt_client)
client.username_pw_set(mqtt_user, mqtt_pass)
client.tls_set(cert_reqs=ssl.CERT_REQUIRED)
client.connect("m1.tuyaeu.com", 8883)

# Get WebRTC config
rtc = call_api("smartlife.m.rtc.config.get", post_data={"devId": "camera_id"}, sid=sid)

# WebRTC signaling via MQTT -> RTP -> RTSP bridge
```

**6. Or use the bridge tool:**
```bash
./tuya-ipc-terminal direct \
  --signing-key "pkg_cert_key_secret" \
  --sid "$SID" \
  --app-key "$APP_KEY" \
  --device-id "$DEVICE_HASH" \
  --camera-id "$CAMERA_ID" \
  --camera-name "MyCamera" \
  --port 8554

# -> rtsp://localhost:8554/MyCamera
```

---

### 20. What the Monitor Needs the Cloud For

Local streaming works with the WAN unplugged, but only if the monitor reached
Tuya at some point since it booted. A monitor power-cycled while the WAN is
down negotiates a 3.5 session, answers `DP_QUERY` with live DPS, and then
ignores every protocol-302 offer without a word. This section is the capture
that shows what it is waiting for.

**Method.** `tcpdump` on the access point the monitor associates with, filtered
to its MAC and to traffic leaving the subnet, plus DNS and NTP. Alongside it, a
poller attempting a full local session every fifteen seconds, so the moment the
monitor starts answering is timestamped against the capture.

**Blocked, freshly booted.** The route out was removed rather than filtered, so
`connect()` fails before anything reaches the wire:

```
16x  A? m2.tuyaeu.com     the MQTT broker
 5x  A? a2.tuyaeu.com     the API host
tcp: 0    ntp: 0    icmp: 0
```

It resolves those two names every ten to twenty seconds and gets no further.
Throughout, the LAN control channel is entirely healthy and the offers are
dropped in silence.

**Route restored.** Local signalling began answering about ninety seconds
later, with no power cycle:

```
09:01:35  192.168.0.15 > 8.8.8.8: ICMP echo request     31 in 35s
tcp -> 35.156.159.242:443                               64 packets, a2.tuyaeu.com
port 8883                                               0 packets
```

**What this rules out.** No NTP in either state, and port 123 was captured
explicitly. Whatever the monitor gains from the cloud, it is not the time,
which was the more attractive of the two theories: session credentials are
timestamped, and the device has no battery-backed clock.

**What it points at.** The monitor pings `8.8.8.8` roughly once a second, which
is a deliberate reachability probe rather than traffic with a purpose. That
probe plus an HTTPS session to the regional API host is the whole of its cloud
conversation in this window; the MQTT broker it resolved while blocked is never
contacted on 8883. The most likely reading is that the P2P subsystem starts
once the device believes it is online and has an API session, and that the
local 302 handler belongs to that subsystem. Answering the probe locally would
test it, and would be the first step towards a monitor that never needs the
WAN at all.

**Two corrections this capture produced.**

The placeholder ICE server is contacted. The offer advertises `192.0.2.1:3478`,
a documentation address that cannot answer, and the monitor sends it binding
requests anyway:

```
192.168.0.15.37929 > 192.0.2.1.3478: UDP, length 56
```

It does not need a reply to gather its own host candidate, but "never
contacted" was wrong.

The obvious capture filter is also wrong. `not net 192.168.0.0/24` matches
either endpoint, and the monitor is inside that subnet, so the expression
excludes everything it sends. Every outbound TCP packet was silently dropped
from the first capture; only a separate `port 53` clause preserved the DNS that
made the run readable at all. The filter has to exclude subnet-internal traffic
as a pair:

```
ether host <mac> and not (src net 192.168.0.0/24 and dst net 192.168.0.0/24)
```

### 21. Can the Monitor Run With No Internet At All? No.

Section 20 ended with a proposal: answer the reachability probe locally and see
whether that is the whole of the gate. It is not, and following the question
down to its end produces a firm negative. On stock firmware this monitor cannot
be brought up in a house that has no internet connection.

**The reachability probe is not the gate.** With ICMP to `8.8.8.8` permitted
and everything else to the outside blocked, the monitor's echo requests are
answered and it does nothing with them:

```
12 requests > 8.8.8.8
12 replies  < 8.8.8.8
```

The round-robin across `8.8.8.8`, `1.1.1.1` and `9.9.9.9` collapses to a single
target as soon as one answers, which confirms the probe is a reachability test
rather than traffic with a destination in mind. Local signalling stayed dead
for three minutes afterwards, against the ninety seconds a real WAN takes.

**The name lookup is locally satisfiable.** The monitor uses the resolver it
was given by DHCP rather than a hardcoded one, so a gateway-level override for
`m2.tuyaeu.com` is honoured. Pointed at a listener on the LAN it connects
within seconds, which disposes of DNS as a possible blocker and puts the whole
question on the transport.

**What it sends is a narrow ClientHello.** One hundred and thirty bytes, TLS
1.2 with no `supported_versions`, a single cipher suite alongside the
renegotiation SCSV, and three extensions:

```
cipher suites   c027 ECDHE_RSA_AES128_CBC_SHA256, 00ff SCSV
extensions      server_name = m2.tuyaeu.com
                signature_algorithms, supported_groups
```

No ALPN and no session ticket. `ECDHE_RSA` settles an important point on its
own: the monitor expects a server certificate, not a pre-shared key, so there
is a certificate decision to be made and it is the device that makes it.

**It makes that decision correctly.** Served a self-signed certificate whose
subject and SAN both cover `m2.tuyaeu.com`, it rejects the handshake twice in a
row:

```
15:21:52  CONNECT from 192.168.0.15   HANDSHAKE REJECTED: TLSV1_ALERT_UNKNOWN_CA
15:22:43  CONNECT from 192.168.0.15   HANDSHAKE REJECTED: TLSV1_ALERT_UNKNOWN_CA
```

Alert 48 is `unknown_ca`. The monitor carries a trust store in firmware and
validates the chain against it. No certificate that can be generated on the LAN
will be accepted, because the missing ingredient is a signature from an
authority the device already trusts, and that is not something a local setup
can manufacture.

**One endpoint that section 20 missed.** The same window shows a third name,
resolved and contacted on 443:

```
DNS   h2.iot-dns.com,  m2.tuyaeu.com
SYN   99.83.166.254:443   x6      h2.iot-dns.com, an AWS Global Accelerator address
      <sink>:8883         x2
```

`h2.iot-dns.com` is Tuya's bootstrap resolver, the service a device asks where
its regional endpoints live. It sits behind the same wall.

**Verdict.** The cloud dependency is not a reachability check that can be
spoofed, nor a name that can be redirected. It terminates in a TLS session the
device authenticates, and authentication is the one layer a local emulator
cannot forge. Local streaming remains genuinely local and survives arbitrary
WAN outages once the monitor is up, but the boot requires the real cloud. The
practical configuration is an allowlist of `m2.tuyaeu.com`, `a2.tuyaeu.com` and
`h2.iot-dns.com`, with everything else from the monitor blocked.

**What remains untested.** Embedded TLS clients frequently validate the chain
and skip hostname verification. Alert 48 reports only that the chain failed, so
it says nothing about whether a legitimately issued certificate for some other
name would be objected to. If hostname checking is absent, a publicly trusted
certificate would complete the handshake and expose the MQTT `CONNECT` that
follows, which is where the device's own credentials live. That is the only
remaining route to an offline monitor, and it needs a certificate from a public
authority to test.

### 22. The Parent Unit's Local Video Path (RTSP)

The portable display (the parent unit, "PU") gets video from the camera with no
cloud at all - it works with the camera's WAN cut and even on a camera that
booted with no internet, which is the offline case sections 20-21 could not
crack through the app's path. This section is a capture of how the PU does it,
taken at the UniFi AP both units associate with, decrypted at the Ethernet
layer (so WPA2 is already off). It corrects [section 11.1](#111-direct-rtsp-authentication-weeks-of-effort).

**The PU does not use Tuya P2P/WebRTC.** It opens four plain channels to the
camera:

| Channel | Purpose |
|---------|---------|
| TCP 554 | Standard **RTSP**. `rtsp://<cam>/av2_0`, no `Authorization`, no `401`. |
| TCP 6000 | A binary handshake in a `55aa 7e7f` framing. The **authorization gate** for 554. |
| TCP 8684 | Keepalive / time-sync. PU sends an ASCII id, camera replies its wall clock. |
| UDP 6100 | A `{"ssid":"phi_<...>"}` probe for the camera's direct-mode SoftAP; fails over to Wi-Fi. |

The PU's RTSP `User-Agent` is `sky-light (ysp20200805)`, which points at an ODM
camera SDK ("ysp"/"sky-light", AltoBeam chipset) rather than anything Philips
wrote.

**The RTSP control is standard and in the clear** (the media payload is not -
see below). The negotiation:

```
OPTIONS  rtsp://<cam>/av2_0 RTSP/1.0
DESCRIBE rtsp://<cam>/av2_0 RTSP/1.0      -> 200, SDP below
SETUP    trackID=0  (Transport: RTP/AVP/TCP;unicast;interleaved=0-1)
SETUP    trackID=1  (Transport: RTP/AVP/TCP;unicast;interleaved=2-3)
PLAY     rtsp://<cam>/av2_0/
```

SDP:

```
m=video 0 RTP/AVP 96
a=rtpmap:96 H264/90000
a=fmtp:96  packetization-mode=1; profile-level-id=4D0033; sprop-parameter-sets=...
m=audio 0 RTP/AVP 97
a=rtpmap:97 L16/16000/1
```

After `PLAY`, RTP flows interleaved on the same TCP socket: `24 <ch> <len16>`
then an RTP header `80 60 <seq> <ts> <ssrc>` (version 2, payload type 96), then
the H.264 NAL framing (FU-A fragments, type 28). **The framing is in the clear,
but the coded payload is not.** The RTP headers, the FU-A indicator/header, the
PPS (`28ee3c80`, matching the SDP) and the SDP's parameter sets are all
plaintext - but the slice *content* is AES-encrypted:

- Every decoded frame comes out grey (the decoder conceals all 8160 macroblocks).
- An IDR's first FU-A fragment begins `3c 85` then bytes whose top bit is 0, so
  `first_mb_in_slice ≠ 0` - impossible for a valid IDR, whose first slice must
  cover macroblock 0. The slice header is ciphertext.
- The bridge's own Tuya-P2P media path confirms the mechanism: `pkg/lan/media.go`
  decrypts media as `IV(16) ‖ AES-CBC(key, …)` with PKCS7 padding. The camera
  encrypts its media on every path; only the transport differs.

So **section 11.1 was right after all: the video is AES-encrypted, and the
port-6000 handshake is what establishes the key** (this corrects an earlier
draft of this section that wrongly called the video plaintext). The SDP still
gives the true SPS - **H.264 Main profile, level 5.1, 1920×1080** - and the
audio is L16/16 kHz mono, so the stream is 1080p, higher than the bridge's
current local WebRTC path (1280×720). But reaching a viewable picture needs the
6000-derived key, not just the RTSP pull.

**The gate is specifically port 6000.** A cold RTSP client gets
`400 Bad OPTIONS request` regardless of the URL form or the User-Agent. Tested
live against the camera, with the `localKey` in hand:

- A full, working tinytuya **6668** session (protocol 3.5, 39 DPS read back)
  held open from a third host does **not** open 554. So the gate is not "any
  authenticated Tuya session from this IP".
- Replaying the **8684** registration (send the ASCII id, the camera returns a
  fresh timestamp; its 2-byte checksum field is not validated) does **not**
  open 554 either.
- Only a client that has completed the **6000** handshake from its own IP is
  served RTSP. The camera was streaming to the real PU at the same moment it
  returned 400 to another host, so the gate is per-client.

**The 6000 frame format** (fully decoded from the capture):

```
55 aa 7e 7f | crc(2, LE) | len(2, LE) | op(1) | flag(1) | seq(2, LE) | body
  magic         CRC-16       total       opcode   flags      counter
```

- **Checksum**: CRC-16/CCITT, polynomial `0x1021`, **init `0x1234`**, no input/output
  reflection, no final XOR, computed over the bytes from the length field onward
  (`frame[6:]`), stored little-endian at offset 4. Verified against all 156
  distinct frames in the capture. It *is* validated on port 6000 (unlike 8684),
  so a client must recompute it for every frame it sends.
- **flag**: bit `0x80` marks a response. The camera's challenges (`op30`, `op31`)
  and keepalives (`op2d`) arrive with the low nibble set (`0x09`); the PU answers
  with the identical body and the flag OR'd with `0x80`.
- **body**: `15-byte header/nonce` followed by `N × 16` bytes. Every variable
  payload (`op03`, `op0e`, `op02`, `op17`, `op05`, `op22`) satisfies
  `(len − 15) mod 16 == 0`, and `op22` shows **repeated 16-byte ciphertext
  blocks** - the signature of **AES-128-ECB**. Cheap on the camera's SoC, which
  fits a cost-constrained design.

**Choreography** (one handshake):

| Step | Dir | Op | Body |
|------|-----|----|------|
| 1 | PU→cam | `01` | 15-byte PU nonce + `"0010"` (version) |
| 2 | cam→PU | `30` | 15-byte **challenge**; PU echoes it (flag\|0x80) |
| 3 | cam→PU | `31` | 15-byte **challenge**; PU acks |
| 4 | PU→cam | `03` | 96 bytes ECB (6 blocks); camera echoes and appends one 16-byte block |
| 5 | PU→cam | `0e` | 1 block; camera echoes it |
| 6 | PU→cam | `02` | 5 blocks; camera replies with **61 blocks** (976 bytes) |
| 7 | PU→cam | `17` | 1 block; camera replies with 21 blocks |
| 8+ | PU→cam | `01'`→`05` | a second phase: a fresh PU nonce, then `op05` session messages |

Throughout, the camera injects `op2d` keepalives that the PU must echo, and an
`op11` message carries a plaintext ASCII wall-clock (`h20261004193359`), the same
time-sync the 8684 channel does - so the 15-byte field is a per-message plaintext
payload in some messages (`op11`, the `op30`/`op31` challenges, the `op2d` token),
not always an opaque nonce.

**ECB leakage (useful for the eventual crack).** Because the mode is ECB,
repeated ciphertext blocks expose repeated plaintext, and several hold across the
transcript: `op05` is a constant 128-byte (8-block) message within a handshake;
`op02` and `op05` share an identical plaintext block; and `op22` is filled with a
16-byte value repeated three times that also appears as `op03`'s final block -
a per-handshake secret (likely the derived session key/token) recurring across
messages. Each such block is a known-plaintext anchor: once `pd` is in hand,
`AES-ECB(key?, plaintext?) == ciphertext` validates the key and construction in
one check, so deriving `f` is faster than a blind search.

**It is a real challenge-response, and the challenge rotates.** The camera's
`op30`/`op31` were byte-identical across the two handshakes in the capture
(minutes apart) but had **changed when re-probed about an hour later with no
camera reboot** - so they are session/time-scoped, not device or per-boot
constants. The PU's `op03`/`op02` are a function of the live challenge (they were
constant in the capture because the challenge was; they do **not** depend on the
PU's per-connection `op01` nonce). AES-128-ECB under the Tuya `localKey` yields
nothing on the blobs, so the key is not the `localKey`.

**Why a stale replay fails (measured).** With the CRC understood, replaying the
recorded PU frames - echoing the *live* challenge correctly - drives the
handshake to completion: the camera answers every step (`op03`/`op0e`/`op02`/
`op17`/`op05` responses). But port 554 still returns `400`, because the recorded
`op03`/`op02` were computed against the *old* challenge. The camera processes the
frames but does not authorize. So there is **no replay shortcut**: a client must
read the live `op30`/`op31` and **compute** its responses from them plus the
pairing secret.

**Where the key comes from - the QR.** The camera and PU re-pair when a button
combination on the parent unit shows a **QR code** that the camera scans. The QR
decodes to JSON:

```json
{"dev":"pu", "si":"phi_<PU-id>", "pd":"<base64, 16 bytes>", "ver":"001"}
```

`si` is the PU's SoftAP SSID (same `phi_*` scheme as the camera's SoftAP seen in
the UDP 6100 probe); **`pd` is exactly 16 bytes - AES-128 key sized - and is the
pairing secret**, generated fresh per pairing (an un-activated QR's `pd` does not
match an existing session). `pd` plausibly does double duty: the ASCII form as
the Direct-mode WPA passphrase, the 16 raw bytes as the handshake key.

**What remains.** The 6000 gate is a symmetric AES-128-ECB challenge-response
keyed by `pd`, and it yields the key that also decrypts the media. To get a
picture from Home Assistant on any boot:

1. Obtain `pd` for the active pairing (re-pair with a QR whose payload is
   photographed, so `pd` is known), and capture one fresh handshake - giving a
   matched (`pd`, live `op30`/`op31`, `op03`/`op02`, `op05`/`op22`) set.
2. Derive the construction `op03/op02/op05 = f(pd, op30, op31)`. With ECB and a
   known key and transcript, this is a small search; the recurring session-secret
   block (in `op22` and the tail of `op03`) is the likely media key or its seed.
3. Implement it: open 6000, read the live challenge, compute the responses with
   `pd`, send each frame with a correct CRC (`init=0x1234`), echo `op2d`
   keepalives, keep the 8684 registration alive, pull `rtsp://<cam>/av2_0`
   (User-Agent `sky-light (ysp20200805)`), then **decrypt each media NAL** with
   the session key (the `IV ‖ AES-CBC` scheme from `pkg/lan/media.go`).

That is more than a plain RTSP pull - the slice payloads must be decrypted - but
it needs no WebRTC, no cloud-MQTT signalling and no bridge re-packaging, and it
**survives an offline boot**, which the app's P2P path does not. That offline
capability, not simplicity, is the reason this path is worth finishing.

#### 22.1 The SCD973 dialect and the version trailer

The SCD973 runs a newer firmware (`"ver":"001"` in the QR) that adds a
challenge-response to the 6000 login the SCD923/26 does not have. This was filed
as issue #1 on `H3adsho0ot/philips-avent-scd923-26-local-protocol`, and the
maintainer is collaborating from the firmware side.

A metadata-only diagnostic (one connect, one login, then receive only) run
against the live camera shows that the **login trailer selects the camera's
path**:

- `0\0` (legacy trailer): the camera sends `0x8001` first (a 24-byte body =
  8-byte status plus a verbatim 16-byte echo of the wrapped login block), then
  `0x092d` keepalives and periodic `0x0930`/`0x0931` pairs. Device info
  (`0x8002`) never follows (waited 25 s).
- `0010\0` (the parent unit's v001 trailer): no `0x8001` at all. The camera goes
  straight into the challenge stream, `0x0930` then `0x0931`, re-emitted about
  every 1.5 s interleaved with `0x092d`, clearly waiting for a computed response.

So `0010` acts as a protocol-version selector: it suppresses the legacy
login-ack and puts the camera directly into the challenge-response. The
login-ack is a blind echo either way, so it never validates the key. (`op30`/
`op31` in the choreography table are these same `0x0930`/`0x0931`, carried with
`flag=0x09`.)

Two earlier claims above are softened by the maintainer's firmware-side view and
should be read with care:

- `op01` was called a per-connection nonce. It may instead be
  `Enc(pairingKey, sessionKey)`. The tests above only rule out the chain
  `sk = decrypt(pd, op01[:16])` then `decrypt(sk, op03/op02)`; they do not rule
  out `op01` being a wrapped session key.
- `op03`/`op0e`/`op05` were read as challenge answers from their position after
  the challenges. On the SCD923 those ops are stream-settings, talkback and a
  router-info request, so the SCD973 may keep those roles and the answer role is
  not established. The matched capture is what will settle it.

Maintainer facts worth keeping: the SCD923 handheld app dispatches only
`0x0901`..`0x0919` (no `0x0930`/`0x0931`, and no dormant v001 path found in it);
their block cipher accepts any 16-byte key, so the base64 `pd` does not imply a
different cipher; on the SCD923 ports 6000 and 8684 share one session key, and
the 8684 heartbeat reply carries an extra 16-byte field that is constant within
a session (meaning unknown).

---

*This document describes research conducted on personally-owned devices for interoperability purposes. All credentials shown are anonymized or redacted. The Tuya trademark belongs to Tuya Inc.*

---

No additional API calls or phone access needed after login.

## Tuya Mobile SDK API

### Signing Algorithm

The Tuya mobile SDK (`a1.tuyaeu.com/api.json`) uses **HMAC-SHA256** for request signing.

#### Key Construction

```
signing_key = "{packageName}_{certSHA256}_{embeddedKey}_{appSecret}"
```

Components:
- **packageName**: Android package name (e.g. `com.philips.ph.babymonitorplus`)
- **certSHA256**: SHA-256 of APK signing certificate, uppercase hex with colons (e.g. `D2:D6:95:A1:...`)
- **embeddedKey**: extracted from `assets/cers` in the APK, decoded via `SignFileDecoder` in `libthing_security.so`
- **appSecret**: Tuya app secret passed during SDK init

#### Parameter String Construction

1. Filter params to whitelist: `a, v, lat, lon, lang, deviceId, appVersion, ttid, isH5, h5Token, os, clientId, postData, time, requestId, et, n4h5, sid, chKey, sp`
2. Remove empty values
3. If `postData` exists, replace value with `swapSignString(MD5(postData))`
4. Sort keys alphabetically
5. Join as `key=value||key=value||...`

#### swapSignString

Rearranges a 32-char hex string in 8-char blocks:

```
input:  [A][B][C][D]   (each block = 8 chars)
output: [B][A][D][C]
```

#### Signature

```
sign = HMAC-SHA256(signing_key, params_string)
```

Output is lowercase hex, 64 chars.

### API Endpoint

```
POST https://a1.tuyaeu.com/api.json
Content-Type: application/x-www-form-urlencoded
User-Agent: Thing-UA=APP/Android/1.8.0/SDK/6.7.0
```

### Required Parameters

| Parameter | Value | Notes |
|-----------|-------|-------|
| a | API action name | e.g. `smartlife.p.time.get` |
| v | API version | usually `1.0` |
| clientId | Tuya appKey | |
| sid | session ID | from login |
| sign | HMAC-SHA256 | computed as above |
| time | unix timestamp | seconds |
| et | encryption type | `0.0.1` for plaintext |
| nd | `1` | |
| os | `Android` | |
| lang | `en_US` | |
| ttid | `sdk_international@{appKey}` | |
| deviceId | phone device ID | |
| appVersion | app version | |
| sdkVersion | SDK version | |
| requestId | UUID | |
| postData | JSON string | optional, for POST body |

### Credentials (Example - extract your own)

```
appKey:       <extract from BuildConfig.THING_SMART_APPKEY>
appSecret:    <extract from BuildConfig.THING_SMART_SECRET>
embeddedKey:  <extract from assets/cers via Frida>
certSHA256:   <extract via: keytool -printcert -jarfile app.apk>
packageName:  <from AndroidManifest.xml>
sid:          <from OTP login - see login flow below>
phoneDeviceId: <any unique string>
chKey:        <extract from app traffic or Frida>
```

### Tested API Actions

| Action | Description |
|--------|-------------|
| `smartlife.p.time.get` | Server time |
| `smartlife.m.user.info.get` | User profile + MQTT domain URLs |
| `tuya.m.device.get` | Device info (devId, localKey, dps, online status) |
| `m.life.home.space.list` | Home/space list |
| `smartlife.m.rtc.config.get` | WebRTC config (STUN/TURN, ICE, AES key, session) |
| `smartlife.m.p2p.main.pre.link.get` | P2P pre-link |
| `smartlife.m.token.get` | MQTT token |

### RE Methodology

1. MITM proxy (mitmproxy Docker + Frida SSL unpinning) to capture API traffic
2. Identified all parameters and encrypted responses (`et: '3'`)
3. Frida hooks on `ThingApiSignManager.generateSignatureSdk` to understand Java-side flow
4. Decompiled APK with jadx to read `ThingApiSignManager`, `ThingNetworkSecurity`, `JNICLibrary`
5. Identified native signing in `libthing_security.so` via `doCommandNative(cmd=1)`
6. r2ghidra decompilation of `doCommandNative` and `computeDigest` revealed key stored at global `0x39070`
7. Frida memory dump of the runtime global extracted the full signing key
8. Verified with independent Python HMAC-SHA256 implementation - exact match
