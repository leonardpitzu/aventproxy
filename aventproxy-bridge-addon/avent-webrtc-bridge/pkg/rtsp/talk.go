package rtsp

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"time"

	"avent-webrtc-bridge/pkg/core"

	"github.com/pion/rtp"
)

// Push to talk. Opening the monitor's speaker interrupts a playing lullaby
// (issue #72), so watching never does it: the speaker opens when a client starts
// sending its microphone and is given back once that stops. Home Assistant sends
// the microphone only while its button is on.

const (
	// talkIdle is how long the speaker stays open after the last audio, which
	// comes every 20 ms or so while somebody talks.
	talkIdle = 3 * time.Second
	// talkRetry is how long a talk that failed holds off the next one, or a
	// client that keeps sending would start one with every packet.
	talkRetry = 10 * time.Second
)

// RTP payload types of the G.711 the description offers to clients.
const (
	payloadTypePCMU = 0
	payloadTypePCMA = 8
)

// talkSession is a speaker that is open, over whichever path opened it.
type talkSession interface {
	// Write takes 16 kHz mono 16-bit little-endian PCM and does not block.
	Write(pcm []byte)
	Close()
	// Done closes when the session is over; Err then says why, nil after Close.
	Done() <-chan struct{}
	Err() error
}

// talker runs the talks of one stream, one at a time.
type talker struct {
	name  string
	open  func(ctx context.Context) (talkSession, error)
	idle  time.Duration
	retry time.Duration

	mu      sync.Mutex
	current *talk // nil while nobody talks
	retryAt time.Time
}

// talk lasts from the first packet of a client until its audio stops.
type talk struct {
	ctx     context.Context
	cancel  context.CancelFunc
	idle    *time.Timer
	began   time.Time
	decoder g711Decoder
	session talkSession // nil until the speaker is open

	sent, early int // packets played, and packets that came too early
}

func newTalker(name string, open func(ctx context.Context) (talkSession, error)) *talker {
	return &talker{name: name, open: open, idle: talkIdle, retry: talkRetry}
}

// packet takes one packet of a client's microphone. What arrives before the
// speaker is open is lost.
func (t *talker) packet(p *rtp.Packet) {
	// ffmpeg opens its way through a firewall with an empty packet. Taken for a
	// voice, every snapshot would interrupt the lullaby.
	if len(p.Payload) == 0 || (p.PayloadType != payloadTypePCMU && p.PayloadType != payloadTypePCMA) {
		return
	}

	t.mu.Lock()
	defer t.mu.Unlock()
	c := t.current
	if c == nil {
		if time.Now().Before(t.retryAt) {
			return
		}
		c = &talk{began: time.Now(), decoder: g711Decoder{alaw: p.PayloadType == payloadTypePCMA}}
		c.ctx, c.cancel = context.WithCancel(context.Background())
		c.idle = time.AfterFunc(t.idle, func() { t.end(c, nil) })
		t.current = c
		go t.run(c)
	}
	c.idle.Reset(t.idle)
	if c.session == nil {
		c.early++
		return
	}
	c.sent++
	c.session.Write(pcmSwapBytes(c.decoder.decode(p.Payload)))
}

// run opens the speaker for one talk and watches over it.
func (t *talker) run(c *talk) {
	session, err := t.open(c.ctx)
	if err != nil {
		t.end(c, err)
		return
	}

	t.mu.Lock()
	if t.current != c { // it was over before the speaker opened
		session.Close()
		t.mu.Unlock()
		return
	}
	c.session = session
	t.mu.Unlock()
	core.Logger.Info().Msgf("Talking to %s, the speaker opened after %v", t.name, time.Since(c.began).Round(time.Millisecond))

	<-session.Done()
	if err := session.Err(); err != nil {
		t.end(c, err)
	}
}

// end finishes a talk, with the reason if it failed. The speaker is closed
// before the next talk can ask for it.
func (t *talker) end(c *talk, err error) {
	t.mu.Lock()
	defer t.mu.Unlock()
	if c == nil || t.current != c {
		return
	}
	t.current = nil
	c.idle.Stop()
	c.cancel()
	if c.session != nil {
		c.session.Close()
	}
	if err != nil {
		t.retryAt = time.Now().Add(t.retry)
		core.Logger.Warn().Err(err).Msgf("Could not talk to %s, next try in %v at the earliest", t.name, t.retry)
		return
	}
	core.Logger.Info().Msgf("Stopped talking to %s after %v: %d packets played, %d came before the speaker was open",
		t.name, time.Since(c.began).Round(time.Millisecond), c.sent, c.early)
}

// stop ends the talk under way, if any.
func (t *talker) stop() {
	t.mu.Lock()
	c := t.current
	t.mu.Unlock()
	t.end(c, nil)
}

// onMicrophone takes the audio a client sends. A stream that is starting or
// already stopped has nothing to talk over.
func (cs *CameraStream) onMicrophone(p *rtp.Packet) {
	if cs.server.Talkback && cs.isActive() {
		cs.talker.packet(p)
	}
}

// openTalk opens the monitor's speaker: over the local session the stream runs
// on, and through the cloud only when there is none or it did not work.
//
// A monitor that does not answer costs eight seconds, so a failure is remembered
// for as long as the local session lasts and the cloud goes first then. Without
// the cloud, or once that failed too, it is the local session's turn again.
func (cs *CameraStream) openTalk(ctx context.Context) (talkSession, error) {
	cs.mutex.RLock()
	active, local, failedOn := cs.active, cs.lanBridge, cs.talkFailedOn
	cs.mutex.RUnlock()
	if !active {
		return nil, errors.New("the stream is not running")
	}

	localErr := errors.New("the stream does not run over the local network")
	if local != nil {
		localErr = errors.New("it failed earlier in this session")
		if local != failedOn {
			session, err := local.StartTalk(ctx)
			if err == nil {
				return session, nil
			}
			if ctx.Err() != nil {
				return nil, err
			}
			localErr = err
		}
	}
	openCloud := cs.openCloudTalk
	if cs.cloudTalkOverride != nil {
		openCloud = cs.cloudTalkOverride
	} else if !cs.hasCloud() {
		return nil, fmt.Errorf("local: %w; no cloud session configured", localErr)
	}

	core.Logger.Info().Err(localErr).Msgf("No local talk to %s, trying the cloud", cs.camera.DeviceName)
	session, cloudErr := openCloud(ctx)
	cs.mutex.Lock()
	cs.talkFailedOn = local
	if cloudErr != nil {
		cs.talkFailedOn = nil
	}
	cs.mutex.Unlock()
	if cloudErr != nil {
		return nil, fmt.Errorf("local: %w; cloud: %w", localErr, cloudErr)
	}
	return session, nil
}
