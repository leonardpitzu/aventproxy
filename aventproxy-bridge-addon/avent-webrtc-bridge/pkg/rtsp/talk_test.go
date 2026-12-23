package rtsp

import (
	"bytes"
	"context"
	"errors"
	"sync"
	"testing"
	"time"

	"avent-webrtc-bridge/pkg/storage"

	"github.com/pion/rtp"
	pion "github.com/pion/webrtc/v4"
)

// fakeTalk is an open speaker that remembers what it was given.
type fakeTalk struct {
	mu     sync.Mutex
	pcm    []byte
	closed bool
	done   chan struct{}
	err    error
}

func newFakeTalk() *fakeTalk { return &fakeTalk{done: make(chan struct{})} }

func (f *fakeTalk) Write(pcm []byte) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.pcm = append(f.pcm, pcm...)
}

func (f *fakeTalk) Close() {
	f.mu.Lock()
	defer f.mu.Unlock()
	if !f.closed && f.err == nil {
		close(f.done)
	}
	f.closed = true
}

// breakDown ends the session from the monitor's side.
func (f *fakeTalk) breakDown(err error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.err = err
	close(f.done)
}

func (f *fakeTalk) Done() <-chan struct{} { return f.done }
func (f *fakeTalk) Err() error            { return f.err }

func (f *fakeTalk) isClosed() bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.closed
}

func (f *fakeTalk) heard() []byte {
	f.mu.Lock()
	defer f.mu.Unlock()
	return bytes.Clone(f.pcm)
}

func eventually(t *testing.T, what string, ok func() bool) {
	t.Helper()
	for deadline := time.Now().Add(3 * time.Second); !ok(); time.Sleep(2 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatalf("never happened: %s", what)
		}
	}
}

// testTalker counts how often it opens the speaker.
func testTalker(open func(ctx context.Context) (talkSession, error)) (tk *talker, opened func() int) {
	var mu sync.Mutex
	n := 0
	tk = newTalker("Test Cam", func(ctx context.Context) (talkSession, error) {
		mu.Lock()
		n++
		mu.Unlock()
		return open(ctx)
	})
	tk.idle, tk.retry = 150*time.Millisecond, 300*time.Millisecond
	return tk, func() int { mu.Lock(); defer mu.Unlock(); return n }
}

func (t *talker) isOpen() bool {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.current != nil && t.current.session != nil
}

func (t *talker) isIdle() bool {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.current == nil
}

// microphone is one 20 ms packet, as go2rtc sends them.
func microphone() *rtp.Packet {
	return &rtp.Packet{Header: rtp.Header{Version: 2, PayloadType: payloadTypePCMU}, Payload: bytes.Repeat([]byte{0x10}, 160)}
}

func TestTheSpeakerIsOpenOnlyWhileSomebodyTalks(t *testing.T) {
	speaker := newFakeTalk()
	tk, opened := testTalker(func(context.Context) (talkSession, error) { return speaker, nil })

	tk.packet(microphone())
	eventually(t, "the speaker opens", tk.isOpen)
	for range 20 { // longer than the idle time in all
		tk.packet(microphone())
		time.Sleep(10 * time.Millisecond)
	}
	if speaker.isClosed() || opened() != 1 {
		t.Fatalf("closed=%v opened=%d while somebody still talks", speaker.isClosed(), opened())
	}
	eventually(t, "the speaker closes after the last word", speaker.isClosed)

	// 160 samples at 8 kHz are 320 at 16 kHz, little-endian.
	pcm := speaker.heard()
	if len(pcm) != 20*640 {
		t.Fatalf("the speaker got %d bytes, want %d", len(pcm), 20*640)
	}
	want := ulawToLinear(0x10)
	if got := int16(uint16(pcm[len(pcm)-2]) | uint16(pcm[len(pcm)-1])<<8); got != want {
		t.Errorf("last sample %d, want %d", got, want)
	}
}

func TestPacketsWithoutAVoiceDoNotOpenTheSpeaker(t *testing.T) {
	tk, opened := testTalker(func(context.Context) (talkSession, error) { return newFakeTalk(), nil })
	tk.packet(&rtp.Packet{Header: rtp.Header{Version: 2, PayloadType: payloadTypePCMU}}) // ffmpeg's hole punch
	tk.packet(&rtp.Packet{Header: rtp.Header{Version: 2, PayloadType: audioPayloadType}, Payload: []byte{1, 2}})
	if !tk.isIdle() || opened() != 0 {
		t.Error("a lullaby would have been interrupted for nothing")
	}
}

func TestAFailedTalkHoldsOffTheNext(t *testing.T) {
	tk, opened := testTalker(func(context.Context) (talkSession, error) { return nil, errors.New("refused") })
	tk.packet(microphone())
	eventually(t, "the talk fails", tk.isIdle)
	tk.packet(microphone())
	if opened() != 1 {
		t.Fatal("a client that keeps sending must not start a talk per packet")
	}
	eventually(t, "it is tried again", func() bool { tk.packet(microphone()); return opened() == 2 })
}

func TestATalkThatBreaksDownIsClosed(t *testing.T) {
	speaker := newFakeTalk()
	tk, _ := testTalker(func(context.Context) (talkSession, error) { return speaker, nil })
	tk.packet(microphone())
	eventually(t, "the speaker opens", tk.isOpen)
	speaker.breakDown(errors.New("session lost"))
	eventually(t, "the talk ends", tk.isIdle)
	if !speaker.isClosed() {
		t.Error("the session was not closed")
	}
}

func TestASpeakerThatOpensTooLateIsClosed(t *testing.T) {
	speaker := newFakeTalk()
	cancelled := make(chan struct{})
	tk, _ := testTalker(func(ctx context.Context) (talkSession, error) {
		<-ctx.Done()
		close(cancelled)
		return speaker, nil // it opened just then
	})
	tk.packet(microphone())
	tk.stop()
	<-cancelled
	eventually(t, "the late speaker closes", speaker.isClosed)
}

// talkingStream is a stream that runs over a local session no talk works on.
func talkingStream(t *testing.T) *CameraStream {
	server, stream := newTestCameraStream(t)
	server.Talkback = true
	stream.active = true
	stream.lanBridge = NewLANBridge(&storage.CameraInfo{}, stream.webrtcBridge.rtpForwarder)
	return stream
}

func TestTalkWithoutACloudIsLocalOrNothing(t *testing.T) {
	stream := talkingStream(t)
	for range 2 {
		if _, err := stream.openTalk(context.Background()); err == nil {
			t.Fatal("there was nothing to talk over")
		}
		if stream.talkFailedOn != nil {
			t.Fatal("without a cloud the local session must be tried every time")
		}
	}
}

func TestCloudTalkIsTheFallback(t *testing.T) {
	stream := talkingStream(t)
	var cloudErr error
	stream.cloudTalkOverride = func(context.Context) (talkSession, error) {
		if cloudErr != nil {
			return nil, cloudErr
		}
		return newFakeTalk(), nil
	}
	if _, err := stream.openTalk(context.Background()); err != nil {
		t.Fatalf("the cloud should have carried the talk: %v", err)
	}
	if stream.talkFailedOn != stream.lanBridge {
		t.Error("the local failure was not remembered")
	}
	cloudErr = errors.New("no internet")
	if _, err := stream.openTalk(context.Background()); !errors.Is(err, cloudErr) {
		t.Fatalf("openTalk = %v", err)
	}
	if stream.talkFailedOn != nil {
		t.Error("with the cloud gone it is the local session's turn again")
	}
}

func TestTheMicrophoneNeedsTalkbackAndARunningStream(t *testing.T) {
	for name, tc := range map[string]struct{ talkback, active, want bool }{
		"talkback off":       {false, true, false},
		"stream not running": {true, false, false},
		"both":               {true, true, true},
	} {
		t.Run(name, func(t *testing.T) {
			stream := talkingStream(t)
			stream.server.Talkback, stream.active = tc.talkback, tc.active
			stream.talker.open = func(ctx context.Context) (talkSession, error) { return newFakeTalk(), nil }
			stream.webrtcBridge.rtpForwarder.OnBackchannelAudio(microphone())
			if got := !stream.talker.isIdle(); got != tc.want {
				t.Errorf("talking = %v, want %v", got, tc.want)
			}
		})
	}
}

func TestStoppingTheStreamGivesTheSpeakerBack(t *testing.T) {
	stream := talkingStream(t)
	speaker := newFakeTalk()
	stream.talker.open = func(context.Context) (talkSession, error) { return speaker, nil }
	stream.onMicrophone(microphone())
	eventually(t, "the speaker opens", stream.talker.isOpen)
	stream.stopStream()
	if !speaker.isClosed() {
		t.Error("the speaker was left open")
	}
	stream.onMicrophone(microphone())
	if !stream.talker.isIdle() {
		t.Error("a stopped stream started a talk")
	}
}

func TestCloudSessionIsReadyAtEitherQuality(t *testing.T) {
	// Only hd used to report ready, so an sd session waited forever.
	wb := NewWebRTCBridge(&storage.CameraInfo{}, "sd", nil, nil)
	done := make(chan error, 1)
	go func() { done <- wb.waiter.Wait() }()
	time.Sleep(20 * time.Millisecond)
	wb.onConnectionState(pion.PeerConnectionStateConnected)
	select {
	case err := <-done:
		if err != nil {
			t.Error(err)
		}
	case <-time.After(time.Second):
		t.Fatal("still waiting although the camera is connected")
	}
}

func TestAFailedCloudStartLeavesNothingOpen(t *testing.T) {
	wb := NewWebRTCBridge(&storage.CameraInfo{}, "sd", nil, nil)
	wb.Stop() // never started: nothing to stop, and it stays usable
	if wb.stopped || wb.ctx.Err() != nil {
		t.Fatal("a bridge that never started must stay usable")
	}
	pc, err := pion.NewPeerConnection(pion.Configuration{})
	if err != nil {
		t.Fatal(err)
	}
	wb.peerConnection = pc // as after an offer nobody answered
	wb.Stop()
	if pc.ConnectionState() != pion.PeerConnectionStateClosed {
		t.Error("the peer connection was left open")
	}
}
