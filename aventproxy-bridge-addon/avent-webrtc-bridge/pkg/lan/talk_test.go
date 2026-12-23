package lan

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"net"
	"testing"
	"time"

	kcp "github.com/xtaci/kcp-go/v5"
)

var testMediaKey = []byte("0123456789abcdef")

// voice is a talk frame the fake monitor received, and what it says.
type voice struct {
	request, codec, rate, bits, channels uint32
	pcm                                  []byte
}

// fakeMonitor is the far end of a media session on the loopback interface.
type fakeMonitor struct {
	t       *testing.T
	router  *packetRouter
	peer    *net.UDPAddr
	control *kcp.UDPSession
	audio   *kcp.UDPSession // conversation 2, both ways
	// answers are the result words the speaker request gets, one message each.
	answers []uint32
	speaker chan uint32 // the operations asked for
	voices  chan voice
}

// newTalkSession connects a client past its login to a fake monitor.
func newTalkSession(t *testing.T, answers ...uint32) (*Client, *fakeMonitor) {
	t.Helper()
	listen := func() *net.UDPConn {
		sock, err := net.ListenUDP("udp4", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { sock.Close() })
		return sock
	}
	ours, theirs := listen(), listen()
	ourAddr, theirAddr := ours.LocalAddr().(*net.UDPAddr), theirs.LocalAddr().(*net.UDPAddr)

	m := &fakeMonitor{t: t, peer: ourAddr, answers: answers, speaker: make(chan uint32, 16), voices: make(chan voice, 256)}
	m.router = newPacketRouter(theirs, ourAddr, testMediaKey, iceCreds{})
	m.control = m.open(convControl)
	go m.serveControl()

	c := NewClient("dev", "key", "pw", "uid", "", nil, nil)
	c.sock, c.peer, c.aesKey = ours, theirAddr, testMediaKey
	c.router = newPacketRouter(ours, theirAddr, testMediaKey, iceCreds{})
	var err error
	if c.stream, err = newKCP(c.router, convControl, theirAddr); err != nil {
		t.Fatal(err)
	}
	go c.readControl()
	go c.attachMedia(context.Background())
	t.Cleanup(func() { c.Close() })
	return c, m
}

func (m *fakeMonitor) open(conv uint32) *kcp.UDPSession {
	m.t.Helper()
	s, err := newKCP(m.router, conv, m.peer)
	if err != nil {
		m.t.Fatal(err)
	}
	m.t.Cleanup(func() { s.Close() })
	return s
}

func (m *fakeMonitor) say(s *kcp.UDPSession, msg []byte) {
	sealed, err := seal(testMediaKey, msg)
	if err == nil {
		_, err = s.Write(sealed)
	}
	if err != nil {
		m.t.Errorf("fake monitor: %v", err)
	}
}

func (m *fakeMonitor) reply(request uint32, cmd uint16, words ...uint32) {
	msg := make([]byte, controlHeaderLen)
	le := binary.LittleEndian
	le.PutUint32(msg[0:], mediaMagic)
	le.PutUint32(msg[4:], request)
	le.PutUint32(msg[8:], controlReply)
	le.PutUint16(msg[12:], cmd)
	le.PutUint32(msg[16:], uint32(4*len(words)))
	for _, w := range words {
		msg = le.AppendUint32(msg, w)
	}
	m.say(m.control, msg)
}

// each hands every message on s to f.
func (m *fakeMonitor) each(s *kcp.UDPSession, f func(msg []byte)) {
	buf := make([]byte, 65535)
	for {
		n, err := s.Read(buf)
		if err != nil {
			return
		}
		if msg, err := open(testMediaKey, buf[:n]); err == nil {
			f(msg)
		}
	}
}

func (m *fakeMonitor) serveControl() {
	le := binary.LittleEndian
	m.each(m.control, func(msg []byte) {
		if le.Uint16(msg[12:]) != cmdSpeaker {
			return
		}
		operation := le.Uint32(msg[controlHeaderLen+4:])
		m.speaker <- operation
		if operation == speakerOpen {
			for _, result := range m.answers {
				m.reply(le.Uint32(msg[4:]), cmdSpeaker, 0, result)
			}
		}
	})
}

// report says which protocol and audio format the monitor has and starts its
// microphone, which is what makes a session ready to talk.
func (m *fakeMonitor) report(c *Client, version, rate uint32) {
	m.t.Helper()
	m.reply(0, cmdVersion, version)
	m.reply(2, cmdAudioInfo, 0, 0, talkCodecPCM, rate, talkBitsIndex, 0)
	m.audio = m.open(talkChannel)
	go m.each(m.audio, func(msg []byte) {
		le := binary.LittleEndian
		m.voices <- voice{
			le.Uint32(msg[4:]), le.Uint32(msg[8:]), le.Uint32(msg[12:]), le.Uint32(msg[16:]), le.Uint32(msg[20:]),
			append([]byte{}, msg[talkHeaderLen:talkHeaderLen+le.Uint32(msg[28:])]...),
		}
	})
	m.sendAudio()
	deadline := time.Now().Add(3 * time.Second)
	for {
		c.talk.mu.Lock()
		ready := c.talk.audio != nil && c.talk.hasConv
		c.talk.mu.Unlock()
		if ready {
			return
		}
		if time.Now().After(deadline) {
			m.t.Fatal("the client never learnt what a talk needs")
		}
		time.Sleep(5 * time.Millisecond)
	}
}

func (m *fakeMonitor) sendAudio() {
	msg := message(longSubHeader(640, 1), make([]byte, 640))
	binary.LittleEndian.PutUint32(msg, CmdMediaAudio)
	m.say(m.audio, msg)
}

func (m *fakeMonitor) wantSpeaker(operation uint32) {
	m.t.Helper()
	select {
	case got := <-m.speaker:
		if got != operation {
			m.t.Fatalf("speaker operation %d, want %d", got, operation)
		}
	case <-time.After(3 * time.Second):
		m.t.Fatalf("the monitor was never asked for speaker operation %d", operation)
	}
}

const (
	version11 = 1<<16 | 1
	version12 = 1<<16 | 2
)

func TestTalkReachesTheSpeaker(t *testing.T) {
	c, m := newTalkSession(t, 1)
	m.report(c, version12, talkRateIndex)

	talk, err := c.StartTalk(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	m.wantSpeaker(speakerOpen)
	if _, err := c.StartTalk(context.Background()); !errors.Is(err, ErrTalkBusy) {
		t.Errorf("a second talk = %v, want ErrTalkBusy", err)
	}

	const frames = 20
	pcm := make([]byte, frames*talkFrameBytes)
	for i := range pcm {
		pcm[i] = byte(i / 7)
	}
	began := time.Now()
	for i := 0; i < len(pcm); i += 100 { // a client's packets do not match the frames
		talk.Write(pcm[i:min(i+100, len(pcm))])
	}
	var heard []byte
	for range frames {
		select {
		case v := <-m.voices:
			if v.request != firstTalkRequest || v.codec != talkCodecPCM || v.rate != talkRateIndex || v.bits != talkBitsIndex || v.channels != 0 {
				t.Fatalf("frame header %+v", v)
			}
			heard = append(heard, v.pcm...)
		case <-time.After(3 * time.Second):
			t.Fatalf("the voice stopped after %d bytes", len(heard))
		}
	}
	if !bytes.Equal(heard, pcm) {
		t.Error("the monitor heard something else than was said")
	}
	if took := time.Since(began); took < (frames-2)*talkFrameTime {
		t.Errorf("%d frames went out in %v, faster than they play", frames, took)
	}

	// The voice shares its conversation with the monitor's microphone, which must
	// survive the end of the talk.
	talk.Close()
	m.wantSpeaker(speakerClose)
	if err := talk.Err(); err != nil {
		t.Errorf("Err after Close = %v", err)
	}
	before := c.Snapshot().Audio
	m.sendAudio()
	for deadline := time.Now().Add(3 * time.Second); c.Snapshot().Audio == before; time.Sleep(5 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatal("the monitor's own audio ended with the talk")
		}
	}

	again, err := c.StartTalk(context.Background())
	if err != nil {
		t.Fatalf("a talk after a talk: %v", err)
	}
	again.Close()
}

func TestTalkWaitsForTheFinalAnswer(t *testing.T) {
	c, m := newTalkSession(t, 1, 3)
	m.report(c, version11, talkRateIndex)
	talk, err := c.StartTalk(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	talk.Close()
}

func TestFailedTalkGivesTheSpeakerBack(t *testing.T) {
	saved := talkReplyTimeout
	talkReplyTimeout = 200 * time.Millisecond
	t.Cleanup(func() { talkReplyTimeout = saved })

	for name, tc := range map[string]struct {
		answers []uint32
		want    error
	}{
		"refused":               {[]uint32{2}, ErrTalkRefused},
		"no answer":             {nil, ErrTalkNoReply},
		"only told to wait":     {[]uint32{1}, ErrTalkNoReply},
		"told to wait, then no": {[]uint32{1, 2}, ErrTalkRefused},
	} {
		t.Run(name, func(t *testing.T) {
			c, m := newTalkSession(t, tc.answers...)
			m.report(c, version11, talkRateIndex)
			for range 2 { // the second try shows that the session was freed
				if _, err := c.StartTalk(context.Background()); !errors.Is(err, tc.want) {
					t.Fatalf("StartTalk = %v, want %v", err, tc.want)
				}
				m.wantSpeaker(speakerOpen)
				m.wantSpeaker(speakerClose)
			}
		})
	}
}

func TestTalkIsNotAskedForWhenItCannotWork(t *testing.T) {
	t.Run("nothing reported yet", func(t *testing.T) {
		c, m := newTalkSession(t, 1)
		if _, err := c.StartTalk(context.Background()); !errors.Is(err, ErrTalkNotReady) {
			t.Errorf("StartTalk = %v, want ErrTalkNotReady", err)
		}
		if len(m.speaker) != 0 {
			t.Error("the speaker was asked for")
		}
	})
	for name, tc := range map[string]struct{ version, rate uint32 }{
		"newer protocol": {2 << 16, talkRateIndex},
		"8 kHz audio":    {version12, 0},
	} {
		t.Run(name, func(t *testing.T) {
			c, m := newTalkSession(t, 1)
			m.report(c, tc.version, tc.rate)
			if _, err := c.StartTalk(context.Background()); !errors.Is(err, ErrTalkUnsupported) {
				t.Errorf("StartTalk = %v, want ErrTalkUnsupported", err)
			}
			if len(m.speaker) != 0 {
				t.Error("the speaker was asked for")
			}
		})
	}
}

func TestTalkEndsWithTheStream(t *testing.T) {
	c, m := newTalkSession(t, 1)
	m.report(c, version12, talkRateIndex)
	talk, err := c.StartTalk(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	c.Close()
	select {
	case <-talk.Done():
	case <-time.After(3 * time.Second):
		t.Fatal("the talk outlived its stream")
	}
	if talk.Err() == nil {
		t.Error("a talk that lost its stream must say so")
	}
	talk.Close() // must return although nobody is there
}

// A monitor that vanishes acknowledges nothing, so the send window fills and
// writes block. Closing the talk has to return all the same: the stream's lock
// is held while it does.
func TestTalkWithAVanishedMonitorCanBeClosed(t *testing.T) {
	c, m := newTalkSession(t, 1)
	m.report(c, version12, talkRateIndex)
	talk, err := c.StartTalk(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	m.router.Close()
	talk.stream.SetWindowSize(4, 4)
	talk.Write(make([]byte, 40*talkFrameBytes))
	time.Sleep(300 * time.Millisecond)

	closed := make(chan struct{})
	go func() { talk.Close(); close(closed) }()
	select {
	case <-closed:
	case <-time.After(3 * talkWriteTimeout):
		t.Fatal("Close hangs on a monitor that is gone")
	}
}
