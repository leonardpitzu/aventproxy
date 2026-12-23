# Philips Avent Baby Monitor for Home Assistant

<p align="center">
  <img src="custom_components/philips_avent/brand/logo.png" alt="Philips AVENT" width="300">
</p>

[![License: MIT](https://img.shields.io/badge/License-MIT-yellow.svg)](LICENSE)
[![HACS](https://img.shields.io/badge/HACS-Custom-41BDF5.svg)](https://github.com/hacs/integration)

A custom [Home Assistant](https://www.home-assistant.io/) integration for [Philips Avent](https://www.philips.co.uk/c-m-mo/baby-monitors) SCD9xx baby monitors - live video, room temperature, night light, lullabies and motion/sound alerts.

Video and control run **over the local network**, with the Tuya cloud used only once at setup to fetch the per-device keys. While a local session is up nothing is sent to or fetched from the cloud at all: commands go out on it, and state, alerts included, arrives on it as the monitor pushes them. When the local path is unavailable the integration falls back to the cloud automatically, so a camera on another subnet still works.

> This is a fork of [thekoma/aventproxy](https://github.com/thekoma/aventproxy).

## Features

| Feature | Entity | Description |
|---|---|---|
| Live video | `camera` | H.264 over RTSP from the bridge add-on: the local path asks for HD and settles for the monitor's standard 1280x720 if no HD picture comes; 1080p on the cloud fallback |
| Talk | `camera` | Speak through the monitor from Home Assistant, off by default. See [Two-way audio](#two-way-audio) |
| Temperature | `sensor` | Room temperature from the built-in sensor |
| Night light | `switch` + `number` | On/off plus brightness 1-100 % |
| Lullabies | `button` + `select` + `number` | Play/stop/next/prev, track, timer, volume |
| Lullaby ends, night light ends | `sensor` | When the running timer switches it off. Only while that timer is switched on. Unknown if it was already running when Home Assistant started, because the monitor reports the length of a timer and not what is left of it |
| Motion alert | `switch` | Enable motion detection on the device. Mutually exclusive with the sound alert |
| Sound alert | `switch` | Enable sound detection on the device. Mutually exclusive with the motion alert |
| Motion detected | `binary_sensor` | Turns on for ~30 s when the monitor reports motion. Only while the motion alert is on |
| Sound detected | `binary_sensor` | Turns on for ~30 s when the monitor reports sound. Only while the sound alert is on |
| Privacy mode | `switch` | Camera lens on/off |
| SenseIQ | `sensor` + `binary_sensor` | Breathing rate, sleep stage, sleep time, in bed since, in bed, moving. SCD923 and SCD973 only, and only while SenseIQ is switched on in the app |

Entities of a feature that is switched off on the monitor are not shown: it
reports nothing, so they would stay unknown for good. They appear when the
feature is switched on, wherever that was done, and go away when it is switched
off. Home Assistant remembers their ids and your changes to them, so automations
that use them work again when they return.

SenseIQ is computed on the monitor and arrives over the LAN session only, so
those entities go unavailable while it is down. The SCD951 and SCD953 do not have
it, and never get them. Breathing rate is measured only while the baby lies
still, so the last measured value is held through movement and cleared once
the crib is empty. Sleep time counts light and deep sleep, not the session
length the monitor reports, which keeps running while the baby is awake or out
of bed. None of this is a medical device; treat it as the app does.

Multiple monitors on one account are supported: the bridge serves each camera from the same port on its own RTSP path, derived from the camera's name.

### Local streaming

There are two separate paths, and the local one always goes first, whether or not
there is internet. The cloud is used only for a stream the local path could not
deliver, for whatever reason: no route to the monitor, a refused session, or a
session that brings no picture within ten seconds. Every new stream starts with
the local path again, and a stream that breaks disconnects its viewers, whose
retry does the same, so nothing stays on the cloud longer than one stream.

The cloud is the fallback, not the prerequisite: the add-on starts and serves
without it, and does not contact the account at start. It refuses to start only
when the cloud session is incomplete *and* no camera has a local key and password. Tuya's MQTT broker is contacted when the cloud path is
actually taken, never before, so an outage there cannot stop a monitor sitting
on the same switch. What still needs the internet is listed under
[Protocol](#protocol).

| Stage | Transport |
|---|---|
| Address | Taken from Home Assistant, which already resolves it; if nothing answers there, UDP 6667 discovery finds the new one |
| Session | TCP 6668, protocol 3.5, authenticated with the device `localKey` |
| Signalling | protocol-302 offer/answer on the same session |
| Connectivity | ICE host candidates, checked directly rather than through a full ICE agent |
| Media | KCP over UDP, AES-128-CBC payloads, each datagram carrying an HMAC-SHA1 trailer |
| Video | H.264 RTP payloads, one whole payload per message |
| Audio | 16 kHz linear PCM, carried as RTP L16 |

Once it is up, nothing in that chain touches the internet. The three credentials
it needs are fetched once at setup and cached in the config entry: `local_key`
and `uid` from the device lookup, and the P2P `password` from the RTC config -
the monitor's media login is `md5(password + "||" + local_key)`.

**The monitor must have reached the Tuya cloud at least once since it booted.**
Until it has, it ignores local signalling offers entirely: the session
negotiates, DPS queries answer, and protocol-302 frames vanish without a reply.
What it collects up there has not been captured, but the shape of the failure
says its P2P subsystem is not running rather than refusing us, since an offer
carrying a deliberately unreachable ICE server is accepted once the monitor is
online. Restoring the WAN fixes it within a minute or so with no power cycle,
and once it has connected the WAN can go away again and local streaming
continues.

A capture of a monitor booting with no route out shows what it wants: DNS for
`m2.tuyaeu.com` and `a2.tuyaeu.com` every ten to twenty seconds, and nothing
else. Once routed it pings `8.8.8.8` about once a second as a reachability
check and holds an HTTPS session to the regional API host. No NTP, so whatever
it needs, it is not the time. [PROTOCOL.md](PROTOCOL.md) has the capture.

**A monitor cannot be run on a network with no internet at all.** The gate is
not something that can be satisfied locally, and each layer was tested in turn.
Answering the reachability probe is not enough: with echo replies permitted and
nothing else, local signalling stayed dead. The name lookup is redirectable,
since the monitor uses the resolver DHCP gave it, and pointed at a listener on
the LAN it connects within seconds. It is the TLS session that ends the matter.
The monitor offers a single cipher suite, `ECDHE_RSA_AES128_CBC_SHA256`, so it
expects a server certificate, and a self-signed certificate carrying the right
name is rejected with alert 48 `unknown_ca`. It validates the chain against a
trust store held in firmware, which nothing on the LAN can sign for. The
workable configuration is an allowlist of `m2.tuyaeu.com`, `a2.tuyaeu.com` and
`h2.iot-dns.com`, the bootstrap resolver, with everything else from the monitor
blocked. Once it is up the WAN can go away for as long as you like.

Two details of the monitor's protocol are worth knowing, because both fail
silently:

- Its ICE server list may not be empty, and every entry must be an **IP
  literal**. Given a hostname it tries to resolve it before gathering anything,
  so with no DNS it reports no candidates at all and hangs up. The bridge sends
  a documentation address, which the monitor does send a binding request to and
  which never answers; gathering its host candidate does not depend on a reply.
- It always takes the ICE controlling role and its STUN success responses carry
  no `MESSAGE-INTEGRITY`. A conformant agent answers 487 Role Conflict or
  discards the responses, which is why the connectivity checks are done in
  `pkg/lan` instead of with pion's ICE agent.

### Cloud and local parity

The cloud path does everything; the local path is the preferred one, and the
difference between them is the remaining work. *Verified* means measured on a
live monitor, not inferred from the protocol.

**Streaming**

| Feature | Cloud | Local | What closing the gap needs |
|---|---|---|---|
| Live video | yes | **yes**, verified | - |
| Live audio, monitor to viewer | yes, G.711 8 kHz | **yes**, verified, L16 16 kHz | - the local path is the better of the two |
| Talkback, viewer to monitor | yes, G.711 8 kHz | yes, L16 16 kHz | A listen on the SCD973. The upstream project heard it on an SCD923 and an SCD951 |
| Serving with no internet | no, by definition | **yes** | - |

**Sensors**

| Feature | Cloud | Local | What closing the gap needs |
|---|---|---|---|
| Temperature | yes | **yes** | DPS `207` is in the monitor's LAN key set: read once when the session comes up, then pushed on change |
| Motion detected | yes, via the poll | **yes**, verified | DPS `212` pushes on a session from 3.4 up. Three alarms in a row arrived in 0.2 to 2.4 s, none needed the poll |
| Sound detected | yes, via the poll | **yes**, verified | Same key, `cmd: ipc_bang`, pushed within a second. `250` and `141` stayed empty throughout on this monitor |
| SenseIQ | no | **yes**, verified | DPS `3` and `4` push only over the LAN. The cloud copy of `3` is an empty string |

**Controls** - every write goes out on the LAN, and reaches for the cloud only
when there is no LAN session to carry it

| Feature | Cloud | Local | Notes |
|---|---|---|---|
| Night light: on/off, brightness, timer | yes | **yes** | `138`, `158`, `240`, `241` |
| Lullaby: play, track, volume, mode, timer | yes | **yes** | `201`, `203`, `209`, `243`, `244`, `246` |
| Motion and sound alerts: switches, sensitivity | yes | **yes** | `134`, `139`, `106`, `140`. The monitor detects one or the other, so turning one switch on turns the other off; turning one off leaves the other alone |
| Privacy mode | yes | **yes** | `237` |

**Reading state** used to be the gap that held several rows above at "on
change". `lan.py` never asked the monitor what its state was - the comment there
said the device does not answer `DP_QUERY` - so the local path saw only what the
monitor volunteered, and the baseline came from the cloud poll.

That comment was written against a 3.3 session, where it was true, and it is
false on 3.5. Asked over a 3.5 session, an SCD973/26 answered `DP_QUERY` with all
37 keys, and the values matched what Home Assistant was showing from the cloud
at that moment: temperature `2570` against 25.7 °C, brightness `70`, lullaby
volume `76`, mode `loop1`, both alert switches and privacy off. The three alert
keys - `212`, `250`, `141` - were absent, as the earlier capture also found.

The integration now asks. One `DP_QUERY` goes out per LAN session, immediately
after it comes up, and its answer becomes the baseline; a firmware that refuses
is left alone and the cloud poll carries on as before. It is a read and only a
read - the query carries no data points, so asking cannot change a setting on
the monitor.

A baseline is deliberately not treated as an event. The answer can carry a
retained alert value, and putting it through the push path would fire the motion
and sound sensors on every reconnect, so it updates state without counting as
news.

#### The cloud is a fallback, not a backstop

With state read at connect and pushed on change, a live LAN session leaves the
cloud with nothing to contribute, so the integration stops asking it. While one
is up there is no poll and no mirrored write: commands go out locally, and the
answer comes back on the same session.

Alerts were the last thing holding the poll open, and they turned out to be
local too. On a session from 3.4 up, the alarm record in DPS `212` is pushed -
three motion alarms measured 0.2 to 2.4 s after the event, against 16 to 29 s
when the same monitor's alerts were arriving on the poll. Below 3.4 the record
never arrives, so those sessions keep polling.

Half of the alarms used to go missing, which is what made alerts look like a
cloud-only feature. `heartbeat(nowait=False)` reads a frame off the same socket
the pushes arrive on and takes whatever comes first, so an alarm landing in that
window came back in place of the keep-alive's ack and was dropped along with it.
The keep-alive now publishes whatever it read.

A restart needs no cloud either. The LAN session is given a moment to come up
first, and its baseline is the first state shown; the cloud is asked only for a
monitor that did not answer there. A command the monitor did not take locally is
sent through the cloud, and one that neither path delivered is reported as an
error instead of being shown as done.

What still crosses the internet: the one-time setup fetch, everything for a
monitor the LAN cannot reach, the alert poll for sessions below 3.4, and
whatever the monitor does on its own account - an alarm
record names a snapshot the camera uploads to Tuya storage, so the alert is
local but the picture behind it is not.

#### The parent unit says all of this is possible

> **Update (2026-10-05).** The capture has now been done and fully decrypted -
> see [The parent-unit path (offline RTSP)](#the-parent-unit-path-offline-rtsp-researched-blocked-on-firmware)
> below and [PROTOCOL.md section 22](PROTOCOL.md#22-the-parent-units-local-video-path-rtsp).
> The short version: the parent unit does **not** use the phone's Tuya P2P/WebRTC
> protocol. The camera serves **standard RTSP** (`rtsp://<cam>/av2_0`, 1080p H.264 +
> L16 audio) over TCP 554 and the parent unit pulls it. Control (RTSP + SDP) is
> plaintext, but the **media is AES-encrypted** - the H.264 slice payloads are
> ciphertext, gated by a bespoke handshake on TCP 6000. (So
> [section 11.1](PROTOCOL.md#111-direct-rtsp-authentication-weeks-of-effort)'s
> "video is encrypted" was right.) The units re-pair via a QR code, but contrary
> to the earlier guess the QR secret `pd` turned out to key **nothing** we can
> reach: it is **not** the SoftAP Wi-Fi password and **not** the 6000/media AES
> key (proven exhaustively), and neither is the Tuya `localKey`. The media key is
> a **static constant inside the camera/parent-unit firmware**, so this path is
> fully mapped but blocked without a firmware dump. Its value is that it works
> **offline**. The speculation below is kept for context but is superseded - in
> particular its "paired for life / written at manufacture" and
> "readable with the `localKey`" guesses are now disproven.

The camera ships with a portable display that talks to it directly, and joins
the house wifi when a known network is in range. On that display: motion and
sound alerts, lullaby and night light control, privacy mode, temperature and a
signal reading. No account, no internet.

That settles the question the table above cannot. Every "no" in it is a channel
not yet found, not a capability the camera lacks - the parent unit is proof the
camera serves alerts and sensors to a local peer. Whatever else the cloud API
offers beyond what that display does is somebody else's fight.

It explains the local stream too. At the standard quality it arrives at 1280x720
where the cloud offers 1080p, and 720p is what the display's own screen shows.
The bridge therefore asks for HD first. That gives 1080p on an SCD951; it has not
been measured on an SCD973, and a monitor that sends no HD picture is asked for
the standard one, once per run of the bridge. The same goes for the data points nobody had
identified - `233` and `234` at 2200 and 1600 are the **Temperature alert**
thresholds, in hundredths of a degree. The manual settles that one: the parent
unit's Temperature alert menu sets a High and a Low value in whole degrees, and
warns when the room leaves that band.

**And the display does all of this over wifi with no internet at all.** So the
monitor's refusal to answer local signalling until it has reached Tuya is not a
property of the device; it is a property of the path the app uses, which this
bridge copies. Something the display does gets local access without that
priming. Finding it would close the last two gaps at once.

Temper the expectation, though. The camera and its display are sold as a pair
and that display never sees a setup flow, so whatever authenticates it is
almost certainly written at manufacture. Proving a path exists is not the same
as being able to walk it. The capture is worth doing anyway, because the three
outcomes all pay: the same Tuya session on 6668 would mean the gate is in the
302 signalling and the `localKey` already opens it; a different protocol means
new but tractable work; and ciphertext under a factory secret still says which
port and service stay alive with no cloud behind them, which is more than is
known now.

None of this touches the credentials. `local_key`, `uid` and the P2P `password`
are fetched once, cached, and never expire, and that fetch can happen from
anywhere with a connection. The gate that matters belongs to the camera, not
the account: today it must have reached Tuya since it last booted. Close that
and the camera need never see the internet again.

It also points at how to find them, and the manual removes the guesswork about
how. The parent unit has a **Connection to Baby Unit** menu with two settings:
*Direct*, where the two units talk to each other on the pairing they were given
in the factory, and *Auto: Direct or Wi-Fi*, which picks whichever link is
better. Only the Wi-Fi case is worth capturing. Put the parent unit on *Auto*
and far enough from the camera that direct is no longer the better link - the
quoted indoor range is 50 m - and both ends are then on the house network, the
exchange crosses the camera's own access point, and it should be the same Tuya
LAN protocol the phone uses, readable with the `localKey` already in hand.

Both links are 802.11 b/g/n on 2412-2462 MHz, so "direct" is a Wi-Fi
association rather than a separate radio; it is still one this project holds no
key for, so sniffing that mode would yield ciphertext. The two units are also
paired for life - the manual states a parent unit only ever connects to the baby
unit shipped in the same box - which is the clearest evidence yet that whatever
authenticates it is written at manufacture.

Since only the camera's side of the conversation is needed, and the camera is
always on the house access point, the display can be anywhere once it has
switched. Alerts are no longer among the questions that capture has to answer -
they turned out to push over the ordinary LAN session, in DPS `212` - but the
display raises them while `134` and `139` are both off, so whatever it listens
to is not the channel the app and this integration use. The signal reading it
draws is the other open question: no DPS holds it, and nothing in the cloud API
would say whether it measures wifi strength or the camera-to-display link.

That leaves one thing outstanding: a camera that comes up with local access
working while it is cut off from the internet. The parent unit manages it, which
is why that capture is worth the walk to a neighbour's flat.

One gap belongs to neither path and is parked: a monitor that has not reached
Tuya since it booted ignores local signalling entirely, and nothing on the LAN
can stand in for that. See the paragraphs above.


## Supported devices

The integration talks to the Tuya API generically, so unlisted Philips Avent monitors may work. Status reflects what users have confirmed:

| Model | Status |
|---|---|
| SCD973 / SCD923 | Fully supported (primary development hardware) |
| SCD951 | Working |
| SCD643/26 | Working |
| SCD971 | Working |
| SCD921 | Partial - video is intermittent, detection inconsistent |
| SCD953/26 | Unconfirmed |

## Installation

Both halves are required: the integration talks to the monitor, the add-on serves the video.

### HACS (recommended)

1. Open HACS in your Home Assistant instance.
2. Go to **Integrations** -> **...** -> **Custom repositories**.
3. Add `https://github.com/leonardpitzu/aventproxy` as an **Integration**.
4. Search for **Philips Avent Baby Monitor** and install it.
5. Restart Home Assistant.

### Add-on

1. Go to **Settings** -> **Add-ons** -> **Add-on Store** -> **...** -> **Repositories**.
2. Add `https://github.com/leonardpitzu/aventproxy`.
3. Install **Philips Avent WebRTC Bridge**.
4. Start it.

There is nothing to configure in the add-on. The integration sets its options through the Supervisor (session, camera keys, port) and restarts it when they change. If the add-on is missing, the integration raises a repair issue that links to it.

Keep the add-on and the integration on the same version. The add-on's options grow with each release, and the Supervisor drops any the installed add-on does not declare.

### Manual

Copy `custom_components/philips_avent/` into your Home Assistant `config/custom_components/` directory and restart.

## Configuration

1. **Settings** -> **Devices & Services** -> **Add Integration** -> **Philips Avent Baby Monitor**.
2. Enter the email and password you use for the Baby Monitor+ app, and check the country matches the one the account was created in.
3. Enter the 6-digit code sent to your email.

Cameras are discovered automatically and all entities are created.

The country matters. A Philips/Tuya account lives in one regional data centre and a session from one is rejected by the others; getting it wrong shows up as a login that fails immediately after the verification code.

### Options

| Option | Default | Purpose |
|---|---|---|
| Bridge host | `localhost` | Where the bridge runs. Only change it if you host the bridge yourself, outside the add-on. The integration configures the add-on only while this is `localhost`; a bridge elsewhere is configured by hand |
| Bridge port | `38554` | RTSP port the bridge listens on |
| Let other devices open the stream | off | The stream has no password, so only Home Assistant's own machine can open it. That is enough for dashboards and HomeKit. Turn it on for a recorder or player on another machine, or one that runs as its own app; everyone on your network can then watch |
| Snapshot interval (minutes) | 0 | How long a snapshot is reused. 0 takes a new one every time, which starts the monitor's stream if nobody is watching |
| Two-way audio | off | Let clients talk through the monitor. See [Two-way audio](#two-way-audio) |

A wrong bridge host makes the camera entity flap between `Unavailable` and `Idle`, because Home Assistant marks a camera unavailable while its stream cannot be opened.

A bridge hosted outside the add-on also needs RTSP over UDP to work, and until
2.5.1 it did not: media was sent to `localhost` whatever address the client had
asked for, so anything not on the bridge's own machine received nothing. It now
goes to the address the RTSP control connection came from, as RFC 2326 says it
should. A `destination=` supplied by the client is ignored on purpose, since
honouring one would let a caller aim the stream at a third party.

### Two-way audio

With the option on you can talk through the monitor, push to talk like on the
parent unit. The monitor's speaker opens when you start to talk and closes three
seconds after you stop. The first moment, until the speaker is open, is not
heard.

For the talk button in Home Assistant's own player:

1. Turn on **Two-way audio** in the integration's options.
2. Turn on the **Two-way audio** preview under **Settings > System > Labs**.
3. Open Home Assistant over HTTPS; browsers give no microphone otherwise.

Other clients talk over the stream's RTSP backchannel (ONVIF, G.711 at 8 kHz),
which go2rtc supports.

The monitor interrupts a playing lullaby while its speaker is open, and restarts
it from the beginning. Watching alone never does that, whether the option is on
or off.

The voice goes over the local network, on the session that carries the picture.
Only if the monitor refuses it there does the app open a separate cloud session
for the talk.

## Automations

`binary_sensor.<camera>_sound_detected` and `binary_sensor.<camera>_motion_detected` turn on for about 30 seconds when the monitor reports an event.

Detection must also be enabled on the device, via the **Motion Alert** / **Sound Alert** switches - otherwise the monitor never sends anything.

```yaml
automation:
  - alias: "Baby crying alert"
    triggers:
      - trigger: state
        entity_id: binary_sensor.baby_monitor_sound_detected
        to: "on"
    actions:
      - action: notify.mobile_app_my_phone
        data:
          title: "Sound detected in nursery"
          message: "Baby may be awake"
```

## How it works

The integration speaks the same Tuya Mobile SDK API as the official app, including the password + MFA login, so its traffic is indistinguishable from the real client.

```
+------------------------------+
|        Home Assistant        |
|                              |
|  +------------------------+  |      Tuya cloud
|  |  Integration           |<-+--->  (setup only:
|  |  entities, DPS, login  |  |       login, keys)
|  +------------------------+  |
|              | add-on options|
|              v               |
|  +------------------------+  |      Monitor
|  |  Bridge add-on         |<-+--->  LAN 6667/6668
|  |  LAN first, cloud      |  |      then ICE + KCP
|  |  fallback -> RTSP      |  |      (cloud fallback:
|  |  :38554                |  |       MQTT + WebRTC)
|  +------------------------+  |
|              |               |
|              v               |
|      camera entities         |
|  rtsp://host:38554/<name>    |
+------------------------------+
```

## Camera data points

DPS are Tuya's mechanism for device control. Each data point has an ID, a code name,
a type, and read/write permissions. Values are read via `tuya.m.device.get` and
written via `tuya.m.device.dp.publish`.

The ones this integration exposes as entities:

| DPS | Code | Description | Values |
|---|---|---|---|
| 134 | `motion_switch` | Motion alert | on/off |
| 138 | `bulb_switch` | Night light | on/off |
| 139 | `decibel_switch` | Sound alert | on/off |
| 158 | `floodlight_lightness` | Brightness | 1-100 |
| 201 | `play_control` | Lullaby | play/stop/next/prev |
| 207 | `sensor_temperature` | Temperature | °C x 100 |
| 209 | `play_volume` | Volume | 1-100 |
| 212 | `alarm_message` | Alarm record (motion/sound event) | base64 JSON |
| 237 | `privacy_switch` | Privacy mode | 0/1 |

### Reading DPS

```python
device = client.get_device("YOUR_DEVICE_ID")
dps = device["dps"]
temperature = dps["207"]  # raw value, divide by 100 for °C
```

### Writing DPS

```python
client.set_dps("YOUR_DEVICE_ID", {"138": True})   # night light on
client.set_dps("YOUR_DEVICE_ID", {"158": 50})      # brightness 50%
client.set_dps("YOUR_DEVICE_ID", {"201": "play"})   # play lullaby
```

### Complete DPS map

#### Video & Image

| ID | Code | Name | Type | Mode | Values/Range |
|----|------|------|------|------|-------------|
| 101 | `basic_indicator` | LED status | bool | rw | true/false |
| 102 | `ipc_flip` | Image rotation | enum | rw | `flip_none`, `flip_horizontal_mirror`, `flip_vertical_mirror`, `flip_rotate_180` |
| 237 | `privacy_switch` | Privacy mode (camera off) | enum | rw | `0` (off), `1` (on) |

#### Night Light

| ID | Code | Name | Type | Mode | Values/Range |
|----|------|------|------|------|-------------|
| 138 | `bulb_switch` | Night light on/off | bool | rw | true/false |
| 158 | `floodlight_lightness` | Brightness | value | rw | 1-100 (step 1) |
| 204 | `nightlight_color` | Color | string | rw | color string |
| 240 | `nightlight_timer` | Auto-off timer (seconds) | value | rw | 1-5400 |
| 241 | `light_timer_switch` | Timer enabled | bool | rw | true/false |
| 242 | `light_timer_display` | Set length while the timer runs, 0 at its end (seconds) | value | ro | -1-86400 |

#### Lullabies

| ID | Code | Name | Type | Mode | Values/Range |
|----|------|------|------|------|-------------|
| 201 | `play_control` | Playback control | enum | rw | `play`, `stop`, `next`, `prev` |
| 202 | `play` | Play specific track | string | rw | track identifier |
| 203 | `play_mode` | Loop mode | enum | rw | `loop`, `loop1`, `shuffle` |
| 209 | `play_volume` | Volume | value | rw | 1-100 (step 1) |
| 243 | `lullaby_timer_switch` | Timer enabled | bool | rw | true/false |
| 244 | `lullaby_timer` | Auto-stop timer (seconds) | value | rw | 0-5400 |
| 245 | `lullaby_display` | Set length while the timer runs, 0 at its end (seconds) | value | ro | -1-86400 |
| 246 | `play_state` | Current state | enum | rw | `playing`, `stopping` |
| 248 | `play_current` | Currently playing | string | rw | JSON: `{"bizcode":"phi-no-bm","id":3542155,"errcode":0}`, on some firmwares with escaped quotes. The ids differ by firmware, see `lullaby.py` |
| 249 | `voice_upgrade` | Custom recording update | string | rw | - |

#### SenseIQ and Cry Translation

SCD923 and SCD973 only. Named by the device schema; payloads measured on an
SCD973/26 (issue #74).

| ID | Code | Name | Type | Mode | Values/Range |
|----|------|------|------|------|-------------|
| 1 | `sleepiq_switch` | SenseIQ on/off | bool | rw | true/false |
| 3 | `sleepiq_status` | Breathing reading | string | ro | `{"r":"b","br":21}`: `r` is `b` still, `m` moving (`br` 0), `o` out of bed; `br` breaths/min. Pushed every 1-15 s while the baby is in the zone, then stops |
| 4 | `sleep_session_data` | Sleep session | raw | ro | base64 of hex of JSON, about once a minute: `st` start (epoch s), `sd` length (s), `css` current stage, `cssd` its length (s), `ssd` finished stages `[{"l":231},...]`. Stages `a` awake, `l` light, `d` deep, `o` out of bed, `i` settling (the first few minutes, later filed as `o`) |
| 5 | `sleepiq_consent` | SenseIQ consent | bool | rw | true/false |
| 6 | `senseiq_diagnostics` | SenseIQ diagnostics | raw | ro | - |
| 7 | `sensiq_diag_consent` | SenseIQ diagnostics consent | bool | rw | true/false |
| 8 | `awake_delay` | Baby awake alert delay (s) | value | rw | 0-3600 |
| 10 | `sleepiq_area` | SenseIQ zone | string | rw | JSON, as `169` |
| 11 | `awake_switch` | Baby awake alert on/off | bool | rw | true/false |
| 13 | `no_senseiq_switch` | No SenseIQ signal alert on/off | bool | rw | true/false |
| 15 | `no_senseiq_signal` | No SenseIQ signal | bool | ro | true/false |
| 2 | `cry_trans_switch` | Cry translation on/off | bool | rw | true/false |
| 9 | `cry_trans_result` | Cry translation result | enum | ro | `0`-`8` |
| 12 | `cry_det_switch` | Cry alert on/off | bool | rw | true/false |
| 14 | `cry_trans_subscr` | Cry translation subscription | string | rw | - |
| 17 | `cry_trans_token` | Cry translation token | raw | rw | - |

#### Temperature Sensor

| ID | Code | Name | Type | Mode | Values/Range |
|----|------|------|------|------|-------------|
| 207 | `sensor_temperature` | Temperature (°C x 100) | value | ro | 0-5000 (scale 2). Value 2250 = 22.50°C |
| 208 | `temp_report` | Temperature (°F x 100) | value | ro | 0-500 (scale 2) |
| 231 | `temp_max_switch` | High temp alert on | bool | rw | true/false |
| 232 | `temp_min_switch` | Low temp alert on | bool | rw | true/false |
| 233 | `temp_max_cvalue` | High temp threshold (°C x 100) | value | rw | 0-4000 (step 100) |
| 234 | `temp_min_cvalue` | Low temp threshold (°C x 100) | value | rw | 0-4000 (step 100) |
| 235 | `temp_max_fvalue` | High temp threshold (°F) | string | rw | - |
| 236 | `temp_min_fvalue` | Low temp threshold (°F) | string | rw | - |

#### Motion & Sound Detection

| ID | Code | Name | Type | Mode | Values/Range |
|----|------|------|------|------|-------------|
| 106 | `motion_sensitivity` | Motion sensitivity | enum | rw | `0` (off), `1` (low), `2` (high) |
| 134 | `motion_switch` | Motion alert on/off | bool | rw | true/false |
| 168 | `motion_area_switch` | Area detection on | bool | rw | true/false |
| 169 | `motion_area` | Detection area | string | rw | JSON: `{"num":1,"region0":{"x":0,"y":0,"xlen":100,"ylen":100}}` |
| 250 | `motion_detection` | Motion event (read-only) | string | ro | event data |
| 139 | `decibel_switch` | Sound detection on/off | bool | rw | true/false |
| 140 | `decibel_sensitivity` | Sound sensitivity | enum | rw | `0` (off), `1` (low), `2` (high) |
| 141 | `decibel_upload` | Sound event (read-only) | string | ro | `decibel_upload` when triggered |
| 239 | `monitor_sensitivity` | Background monitoring | enum | rw | `0`, `1`, `2`, `3` |

#### Talk Data Points

| ID | Code | Name | Type | Mode | Values/Range |
|----|------|------|------|------|-------------|
| 252 | `pu_talking` | Parent unit talkback | enum | rw | `0` (off), `1` (on) |
| 253 | `app_talking` | App talkback | enum | rw | `0` (off), `1` (on) |
| 251 | `background_mode` | Background audio mode | bool | rw | true/false |

#### System

| ID | Code | Name | Type | Mode | Values/Range |
|----|------|------|------|------|-------------|
| 205 | `power_status` | Power state | enum | ro | `0` (battery), `1` (plugged) |
| 206 | `OTA_message` | Firmware update | enum | rw | `0`, `1`, `2` |
| 247 | `device_poweroff` | Power off device | enum | rw | `0`, `1` |
| 254 | `bu_reset` | Base unit reset | string | ro | - |
| 255 | `timer_report` | Report timer | enum | rw | `0`, `1` |

### Video Quality

Video quality is controlled via the media session, not DPS. On the local path a
control message carries it: `4` for HD, `2` for standard. On the cloud path the
`rtc.config.get` response includes `vedioClaritys: [2, 4, 8]`:

| Value | Quality |
|-------|---------|
| 2 | HD (1920x1080) - main stream |
| 4 | SD (640x360) - sub stream |
| 8 | Audio only |

Set the desired quality when initiating the WebRTC connection by selecting the
appropriate stream type in the SDP offer.

### Examples

#### Turn on night light at 30% brightness
```python
client.set_dps(cam_id, {"138": True, "158": 30})
```

#### Play lullaby, volume 40%, auto-stop after 30 minutes
```python
client.set_dps(cam_id, {
    "201": "play",
    "209": 40,
    "243": True,
    "244": 1800,
})
```

#### Stop lullaby
```python
client.set_dps(cam_id, {"201": "stop"})
```

#### Read temperature
```python
device = client.get_device(cam_id)
temp_raw = device["dps"]["207"]  # e.g. 2250
temp_c = temp_raw / 100          # 22.50 °C
```

#### Enable motion + sound alerts
```python
client.set_dps(cam_id, {
    "134": True,   # motion alert on
    "106": "2",    # high sensitivity
    "139": True,   # sound alert on
    "140": "2",    # high sensitivity
})
```

#### Enable talkback (two-way audio)
```python
client.set_dps(cam_id, {"253": "1"})  # app talking on
# Only the flag. The voice needs a media session: see Two-way audio.
```

#### Privacy mode (camera off, audio only)
```python
client.set_dps(cam_id, {"237": "1"})  # privacy on
client.set_dps(cam_id, {"237": "0"})  # privacy off
```

## Development

```bash
# Python integration
python3 -m venv .venv && source .venv/bin/activate
pip install -r requirements_test.txt
pytest
ruff check custom_components/ tools/ tests/ && ruff format --check custom_components/ tools/ tests/

# Go bridge
cd aventproxy-bridge-addon/avent-webrtc-bridge
go build ./... && go vet ./... && go test -race ./... && gofmt -l .
./avent-webrtc-bridge direct --help
```

The signing algorithm is generic to every Tuya Thing SDK app; see [tools/apk-key-extractor/](tools/apk-key-extractor/) for extracting the keys from an arbitrary APK.

`tools/lan302_decode.py` decodes a packet capture of the LAN control channel: give it a pcap and a `localKey` and it prints the whole session decrypted.

To check the local path against a monitor without Home Assistant in the way:

```bash
avent-webrtc-bridge lan --camera-id bfc4... --ip 192.168.0.15 \
  --local-key '...' --password ... --seconds 10
```

It reports each stage as it happens and ends with the resolution and frame
count, or with the stage that failed. Add `--verbose` to trace the protocol.
`tools/fetch_local_key.py` retrieves the `localKey` if it is not already in the
config entry, and `tools/tuya_client.py` is a standalone client for poking at
the cloud API by hand.

## Protocol

Both paths end at the same RTP forwarder, so everything downstream of signalling
is shared.

### Local

| Layer | What it is |
|---|---|
| Transport | TCP 6668, Tuya protocol 3.5: an 18-byte header, AES-GCM body, 4-byte suffix. The length field covers iv, ciphertext and tag, and stops short of the suffix |
| Session key | Nonce exchange under the `localKey` (commands 3, 4, 5), then AES-GCM over the XOR of both nonces, keeping 16 bytes of ciphertext |
| Signalling | Command 32 carries a JSON offer/answer. Its GCM iv is the trace id as ASCII, not random bytes, and a random one is accepted and then ignored |
| Connectivity | ICE, host candidates only. The monitor is always controlling and its binding success responses carry no MESSAGE-INTEGRITY |
| Media | KCP over the same socket, two conversations: control, and one for the media whose id varies per session. Payloads are AES-128-CBC, each datagram carrying an HMAC-SHA1 trailer keyed by the SDP `aes-key` |
| Login | `md5(password + "||" + localKey)`, in a 104-byte frame naming the user `admin` |
| Video | H.264 arriving as RTP payloads: parameter sets whole, slices already fragmented as FU-A. One whole payload per message, once the sub-header is read correctly - it comes in two forms and only one of them states a length |
| Audio | Command `0x00010005`: signed 16-bit little-endian PCM, 16 kHz mono, 640 bytes (20 ms) per unit. Forwarded as RTP L16, which is the same samples in network byte order |

### Cloud

Tuya's Mobile SDK API, signed with HMAC-SHA256 over a composite key extracted
from the app. Password plus emailed MFA yields a `sid`;
`smartlife.m.rtc.config.get` yields the ICE servers, the P2P password and the
MQTT credentials; signalling then runs over Tuya MQTT and the media is ordinary
WebRTC with DTLS-SRTP.
The monitor's own cloud session is separate from this and cannot be stood in
for. It resolves `h2.iot-dns.com` to find its regional endpoints, speaks TLS
1.2 to `m2.tuyaeu.com` on 8883 offering one cipher suite, and validates the
server certificate against a trust store in firmware.

### One description, two transports

The RTSP description is generated when a client sends DESCRIBE, before it is
known whether the stream will end up local or on the cloud, and it has to stay
valid either way. It announces `L16/16000`, which is what the monitor's own
microphone produces and what the local path carries untouched. The cloud gives
G.711 at 8 kHz instead, so that path expands it to L16 and pairs each sample
with an interpolated one; nothing is gained there, but the description stays
true whichever transport a stream took.

Announcing G.711 and companding the local path down to it was the earlier
choice, on the grounds that every RTSP client understands it. go2rtc, which is
what Home Assistant puts in front of this, makes that unnecessary: it packs PCM
into FLAC for MSE and HLS, and converts it to PCMA itself for WebRTC. The lossy
step cost half the bandwidth and bought nothing.

The backchannel is described separately and stays on G.711, because that is
what the camera accepts.

### What a browser needs that ffmpeg does not

The monitor's media is repackaged rather than re-encoded, so the bridge is
responsible for everything RTP says about it. Four things had to be right
before a browser would play the stream, and none of them showed up in ffmpeg:
it ignores RTP timestamps and rebuilds timing from marker bits, tolerates a
handshake talked over, and pays no attention to what the stream claims about
itself. For a long while `ffprobe` reported a flawless 20 fps with audio at the
correct level while browsers got nothing at all.

**One timestamp per picture.** A picture leaves as a burst of a dozen or more
fragments. Stamping each as it goes dates one picture across several instants,
and a decoder reads that literally: as many pictures as there were fragments,
none of them complete. The clock is held until the marker bit ends the unit,
and the parameter sets replayed ahead of a keyframe belong to that unit too.

**An audio clock that counts samples.** A timestamp says when audio was
sampled, not when it was forwarded. Each unit carries 320 samples, so the clock
advances by exactly that, catching up to wall time only after a silence long
enough to mean the monitor stopped sending.

**No media before PLAY.** A client sets its tracks up one at a time over the
same connection that interleaved media will share. Registering it with the
forwarder at SETUP put video packets where the next SETUP response belonged;
clients that tolerate it keep video and lose audio, which is precisely what
Home Assistant did.

**A level the picture actually needs.** The monitor's parameter sets declare
level 5.1 - the 4K ceiling - for 1280x720 at 20 fps, which is 3600 macroblocks
and fits exactly inside level 3.1. Safari sets its decoder up from the level
WebRTC negotiated and refuses a stream claiming more, so it showed a black
window while Chrome and Edge decoded the same bytes without complaint. The
level is recomputed from the picture and rewritten in the parameter sets as
they pass. It is only ever lowered, and nothing else is touched.

### The parent-unit path (offline RTSP): researched, blocked on firmware

The local WebRTC path above still needs the monitor to have reached the Tuya
cloud once since boot. The dedicated **parent unit** has no such dependency - it
shows video with the camera on a network with no internet at all (confirmed on a
hotel Wi-Fi). That makes its protocol the obvious candidate for truly
offline-capable video, so it was reverse-engineered end to end. The conclusion
is that it is **fully mapped but unusable without the camera firmware**: the
media is encrypted with a key that only exists inside the devices. This section
records what it is, so nobody has to rediscover it.

**How it was captured.** A Raspberry Pi 4 with the nexmon monitor-mode firmware
(Kali's `firmware-nexmon` + `brcmfmac-nexmon-dkms`) captured a full re-pair plus
streaming session on 2.4 GHz channel 11. The pairing moment runs on the camera's
own SoftAP, but immediately afterwards the camera and parent unit run the **same
6000 + RTSP session over the home Wi-Fi**, so the whole exchange was recovered by
decrypting that Wi-Fi with its WPA2 passphrase (`airdecap-ng`) - no device had to
be opened.

**Roles and ports.** The **camera is the server**, the **parent unit is the
client** (it opens all three connections and pulls the stream):

| Port | Role |
|---|---|
| UDP 6100 | Parent unit probes for the camera's SoftAP (`phi_<token><camMAC>`); falls through to Wi-Fi |
| TCP 8684 | Registration / time-sync keepalive, `55aa 7e7f` framing, ~5 s |
| TCP 6000 | Binary auth handshake, `55aa 7e7f` framing, AES-ECB bodies - the gate for 554 |
| TCP 554 | Standard RTSP (`rtsp://<cam>/av2_0`), plaintext control, **encrypted media** |

**The pairing QR.** Re-pairing is a button combo on the parent unit: it shows a
QR on its screen (over the live crib feed) and the camera reads it with its lens.
The payload is custom JSON, **not** a standard Wi-Fi QR:

```json
{"dev":"pu", "si":"phi_C01004FDBAF3", "pd":"qI5K3j4FiGKFJYLYG1x4xA==", "ver":"001"}
```

- `dev` - the device showing it (`pu`).
- `si` - the direct-link SoftAP SSID. Its middle token rotates every pairing
  (`C01742` → `C01004` → …); only the trailing `FDBAF3` (a device MAC tail) is stable.
- `pd` - base64 of **16 random bytes**, fresh every re-pair. The only secret in the QR.
- `ver` - payload format version (`001`).

**The 6000 handshake** (`55 aa 7e 7f | crc16(2, LE) | len(2, LE, total) | op(1) |
flag(1) | seq(1) | body`): the checksum is CRC-16/CCITT, poly `0x1021`,
**init `0x1234`**, no reflection, over the bytes from the length field onward.
Bodies are 16-byte-aligned AES-ECB blocks (`op2d` repeats identical ciphertext,
which is the ECB signature). Two values travel in the clear: `op01` carries a
16-byte **session token** plus the ASCII version `"0110"`, and `op30` carries a
16-byte value that reappears verbatim as the RTSP `NO2:` header (base64). `op03`
is a larger blob that is **byte-identical from both sides** - a shared secret
under ECB.

**RTSP is plaintext; the media is not.** `OPTIONS` / `DESCRIBE` / `SETUP` ×2 /
`PLAY`, User-Agent `sky-light (ysp20200805)`, the only auth being the `NO2:`
header on `DESCRIBE`. The SDP is readable: H.264 `profile-level-id=4D0033` with
`sprop-parameter-sets`, plus `L16/16000` audio. There is **no `a=aes-key`** (the
cloud path has one; this path does not). Media returns as RTSP-interleaved RTP.
The RTP/NAL **framing is plaintext** - RTP headers, FU-A fragmentation, and the
PPS (`28ee3c80`, matching the SDP) are all intact - but the **H.264 slice RBSP is
AES-ECB-encrypted**. This was proven on a cleanly decrypted capture: a
reassembled IDR slice has entropy 7.984 bits/byte with **zero** `00 00 03`
emulation-prevention bytes in 11 KB (real H.264 would have several); the in-band
SPS is `27` (plaintext NAL header) + 16 varying bytes + an **identical ciphertext
tail every time** (constant plaintext → constant ciphertext under ECB); and
ffmpeg decodes only grey frames. Audio was not separately confirmed (RF capture
gaps) but uses the same scheme, so assume it is encrypted too.

**What was ruled out.** Every secret obtainable without a firmware dump was
tested against the SoftAP WPA2 PSK, the 6000 handshake, and the media, in all
standard modes and derivations:

- **`pd` is not the SoftAP Wi-Fi password.** The SoftAP is WPA2-PSK-CCMP; 827
  structured derivations of `pd` (base64 string, hex, raw bytes, substrings,
  SSID/token-mixed; PBKDF2 iters 1 and 4096; direct-PMK via MD5/SHA/HMAC) plus
  `aircrack-ng` all fail against a matched-session handshake. The PSK is a fixed
  firmware constant both units share.
- **`pd`, the Tuya `localKey`, the `op01` token and the `NO2`/`op30` value are
  none of them the media/6000 AES key** - not directly, nor via any MD5/SHA/XOR
  combination, in AES-ECB or CBC-with-IV-prefix.

**Conclusion.** The parent-unit path is genuinely offline-capable and completely
characterised, but viewing it needs the media/6000 AES key, which is a **static
constant baked into the camera/parent-unit firmware** (the `ysp` / sky-light ODM
module - not the phone app, which uses the cloud WebRTC path). The only unlocks
left are a **UART/SPI firmware dump** (deterministic) or an **OTA version-spoof**
to obtain a firmware image (risky on a live baby monitor). Until then, offline
video stays on the cloud-at-boot WebRTC path above. Full working notes are in
[PROTOCOL.md](PROTOCOL.md).

### Credentials

Three, all fetched once and cached in the config entry: the `localKey` and
`uid` from the device lookup, and the P2P `password` from the RTC config. None
of them expire.

For how any of this was established, including what turned out to be wrong, see
[PROTOCOL.md](PROTOCOL.md).

## Acknowledgments

The bridge is forked from [tuya-ipc-terminal](https://github.com/seydx/tuya-ipc-terminal) by seydx, which uses WebRTC and codec utilities from [go2rtc](https://github.com/AlexxIT/go2rtc) by AlexxIT. It has since diverged with Philips Avent specifics: RTP timestamp rebasing, SPS/PPS injection, RTSP backchannel audio, MQTT signalling and the local LAN path.

Upstream project: [thekoma/aventproxy](https://github.com/thekoma/aventproxy).

## License

MIT - see [LICENSE](LICENSE).

## Disclaimer

Not affiliated with, endorsed by or connected to Koninklijke Philips N.V., Tuya Inc. or any of their subsidiaries. "Philips" and "AVENT" are registered trademarks of Koninklijke Philips N.V., used here only so users can tell which device this supports. All API access uses the owner's own credentials and the same protocol as the official app.
