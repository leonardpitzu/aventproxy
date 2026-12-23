package rtsp

import (
	"context"
	"fmt"
	"sync"

	"github.com/pion/rtp"
)

// The cloud's way to talk, for when the local one does not work: a second,
// two-way WebRTC session next to the stream. It shares nothing with the stream,
// and its picture goes to nobody.

// What a monitor plays from a WebRTC session is 16 kHz PCM whatever the session
// agreed on, and only in small packets. Upstream measured both on two models:
// G.711 came out as noise, and 320-byte packets not at all.
const (
	cloudTalkPacketBytes = 160 // 5 ms
	cloudTalkPacketTicks = 40  // the same on the session's 8 kHz RTP clock
)

type cloudTalk struct {
	bridge *WebRTCBridge

	mu      sync.Mutex
	pending []byte // less than one packet
	seq     uint16
	ts      uint32

	done chan struct{}
	once sync.Once
	err  error // set before done closes
}

// hasCloud reports whether there is a cloud session to fall back to.
func (cs *CameraStream) hasCloud() bool {
	return cs.server.MobileClient != nil && cs.server.mqttManager != nil
}

func (cs *CameraStream) openCloudTalk(ctx context.Context) (talkSession, error) {
	mqttClient, err := cs.server.mqttManager.GetClient(cs.camera.DeviceID)
	if err != nil {
		return nil, fmt.Errorf("mqtt: %w", err)
	}
	// The picture is thrown away, so the small one will do.
	bridge := NewWebRTCBridge(cs.camera, "sd", cs.user, cs.server.storageManager)
	bridge.Talkback = true
	bridge.SetMobileClient(cs.server.MobileClient)
	bridge.SetMQTTClient(mqttClient)

	t := &cloudTalk{bridge: bridge, done: make(chan struct{})}
	bridge.OnError = t.end
	defer context.AfterFunc(ctx, func() { bridge.waiter.Done(ctx.Err()) })()
	if err := bridge.Start(); err != nil {
		t.Close()
		return nil, err
	}
	return t, nil
}

func (t *cloudTalk) end(err error) {
	t.once.Do(func() {
		t.err = err
		close(t.done)
	})
}

func (t *cloudTalk) Write(pcm []byte) {
	track := t.bridge.backchannel.Load()
	if track == nil {
		return // the monitor has not opened its side yet
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	t.pending = append(t.pending, pcm...)
	for len(t.pending) >= cloudTalkPacketBytes {
		// The track fills in the SSRC and payload type it negotiated. A packet
		// that fails to go out is lost; a dead session reports itself.
		_ = track.WriteRTP(&rtp.Packet{
			Header:  rtp.Header{Version: 2, SequenceNumber: t.seq, Timestamp: t.ts},
			Payload: append([]byte{}, t.pending[:cloudTalkPacketBytes]...),
		})
		t.pending = t.pending[cloudTalkPacketBytes:]
		t.seq++
		t.ts += cloudTalkPacketTicks
	}
}

func (t *cloudTalk) Close() {
	t.end(nil)
	t.bridge.Stop()
}

func (t *cloudTalk) Done() <-chan struct{} { return t.done }
func (t *cloudTalk) Err() error            { return t.err }
