# Avent WebRTC Bridge

Go binary that connects to Philips Avent baby monitors via Tuya WebRTC signaling and re-publishes the video stream as a local RTSP endpoint.

Originally forked from [tuya-ipc-terminal](https://github.com/seydx/tuya-ipc-terminal) by seydx, which itself incorporates WebRTC and codec utilities from [go2rtc](https://github.com/AlexxIT/go2rtc) by AlexxIT. The bridge has since diverged significantly with Philips Avent-specific functionality.

## What it does

For each stream, the local path first:

1. Opens a session with the monitor over the LAN (TCP 6668), at the known address or the one its broadcast gives
2. Exchanges the offer and answer on that session and receives the media over ICE and KCP
3. Counts it as working once media arrives, asking for HD first and for standard if no HD comes

If any of that fails, the cloud path, which shares nothing with it:

1. Authenticates with the Tuya cloud using the Mobile SDK API (same as the Philips Baby Monitor+ app)
2. Connects to the MQTT broker for WebRTC signaling
3. Establishes a peer connection with the camera

Either way it rebases the RTP timestamps to wall clock, injects SPS/PPS before keyframes and serves the stream as RTSP on a configurable port.

## Usage

```bash
go build -o avent-webrtc-bridge .

avent-webrtc-bridge direct \
    --signing-key "..." \
    --sid "..." \
    --ecode "..." \
    --partner "..." \
    --app-key "..." \
    --device-id "..." \
    --package "com.philips.ph.babymonitorplus" \
    --camera-id "..." \
    --camera-name "MyCamera" \
    --port 38554
```

The stream is then available at `rtsp://localhost:38554/MyCamera`.

You don't normally run this manually. In the Home Assistant app the bridge runs `addon --config /data/options.json`, with the options the HA integration set through the Supervisor.

## Key differences from upstream

- **RTP timestamp rebasing** to 90kHz (video) and 8kHz (audio) wall clock, fixing 100% frame drop in browsers
- **SPS/PPS injection** before IDR keyframes for reliable stream startup
- **MQTT singleton** preventing broker kick loops from duplicate client IDs
- **Dead client cleanup** removing stale RTSP connections
- **Tuya Mobile SDK API** authentication (HMAC-SHA256 signed requests) instead of browser portal
- **Push to talk** through the RTSP backchannel: the monitor's speaker is open only while a client sends audio, over the LAN session first

## Building

Requires Go 1.23+.

```bash
go build -o avent-webrtc-bridge .
```

Static build for containers:

```bash
CGO_ENABLED=0 go build -o avent-webrtc-bridge .
```

## License

MIT
