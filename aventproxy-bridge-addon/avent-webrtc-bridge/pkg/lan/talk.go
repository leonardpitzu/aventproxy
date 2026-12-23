package lan

import (
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"sync"
	"time"

	kcp "github.com/xtaci/kcp-go/v5"
)

// Push to talk over the local session, the way the Philips app does it: a
// command on the control conversation opens the monitor's speaker, and the
// voice then goes out on the media session that already carries the picture.
// Nothing else is opened, so a talk needs neither the cloud nor the internet,
// and the speaker is only taken while somebody talks.
//
// Upstream worked the protocol out and heard it on an SCD923 and an SCD951.

// Control messages are magic, request id, type, command and sub-command (u16
// each) and the payload length, all little-endian, then the payload.
const (
	controlHeaderLen = 20
	controlReply     = 1 // the type of an answer; a request has 0

	cmdAudioInfo = 2  // answered with the monitor's audio format
	cmdSpeaker   = 8  // channel, then speakerOpen or speakerClose
	cmdVersion   = 10 // answered with the talk protocol's version

	speakerOpen  = 0
	speakerClose = 1

	// firstTalkRequest follows the request ids the startup messages use up.
	firstTalkRequest = 7
)

// Talk frames are magic, request id, codec, the indexes of rate, sample size
// and channel count, a millisecond clock and the audio's length, then the audio.
const (
	talkHeaderLen = 32
	talkCodecPCM  = 0x81 // signed 16-bit little-endian
	talkChannel   = 2

	talkFrameBytes = 320                   // as the app cuts it
	talkFrameTime  = 10 * time.Millisecond // what 320 bytes of 16 kHz PCM last

	// talkQueueFrames is half a second. A sender further ahead than that loses
	// audio rather than letting the delay grow.
	talkQueueFrames = 50
)

// The only audio format a talk sends, as indexes in the monitor's own tables.
const (
	talkRateIndex = 3 // 16 kHz in sampleRates
	talkBitsIndex = 1 // 16 bits
)

// talkReplyTimeout is how long the app waits for the speaker to open. A variable
// so tests can shorten it.
var talkReplyTimeout = 8 * time.Second

// talkWriteTimeout bounds one write. A monitor that stops acknowledging fills
// the send window, and a blocked write would hold up the end of the stream.
const talkWriteTimeout = time.Second

// Why a talk did not start.
var (
	ErrTalkNotReady    = errors.New("lan: this session cannot talk yet")
	ErrTalkBusy        = errors.New("lan: somebody is already talking")
	ErrTalkNoReply     = errors.New("lan: the monitor did not answer the talk request")
	ErrTalkRefused     = errors.New("lan: the monitor refused the talk")
	ErrTalkUnsupported = errors.New("lan: the monitor has no talk this bridge knows")
)

// audioInfo is the audio format a monitor reports.
type audioInfo struct{ codec, rate, bits, channels uint32 }

// talkVersion is the version of the talk protocol; zero when none was reported.
type talkVersion struct{ major, minor uint32 }

// answer reads the result word of an answer to speakerOpen. Version 1.1 first
// says 1 for "wait" and then 3 for "go"; the ones around it say 1 for "go".
func (v talkVersion) answer(result uint32) (open, wait bool) {
	switch {
	case v == talkVersion{1, 1}:
		return result == 3, result == 1
	case v.major == 0 || v == talkVersion{1, 0}:
		return result == 1, false
	default:
		return result == 1 || result == 4, false
	}
}

// talkState is what the session has learnt about talking. The monitor's answers
// fill it in as they arrive.
type talkState struct {
	mu      sync.Mutex
	audio   *audioInfo // nil until the monitor reported it
	version talkVersion
	conv    uint32 // the conversation a talk goes out on
	hasConv bool
	busy    bool
	request uint32 // the id of the latest talk request
	replies chan []byte
}

// talkConversation is where the voice goes: the app gives every channel its own
// conversation, numbered in the lower half, and talks on channel 2. The monitor
// sends its microphone on the same one, which is no conflict because the two
// directions of a KCP conversation are counted separately.
func talkConversation(mediaConv uint32) uint32 {
	return mediaConv&^0xffff | talkChannel
}

// sawConversation notes the first conversation the monitor opened.
func (s *talkState) sawConversation(conv uint32) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if !s.hasConv {
		s.conv, s.hasConv = talkConversation(conv), true
	}
}

// onControl takes in one decrypted message of the control conversation.
func (s *talkState) onControl(msg []byte) {
	le := binary.LittleEndian
	if len(msg) < controlHeaderLen || le.Uint32(msg) != mediaMagic || le.Uint32(msg[8:]) != controlReply {
		return
	}
	payload := msg[controlHeaderLen:]
	if n := le.Uint32(msg[16:]); uint64(n) <= uint64(len(payload)) {
		payload = payload[:n]
	} else {
		return
	}

	s.mu.Lock()
	defer s.mu.Unlock()
	switch le.Uint16(msg[12:]) {
	case cmdAudioInfo:
		if len(payload) >= 24 {
			s.audio = &audioInfo{le.Uint32(payload[8:]), le.Uint32(payload[12:]), le.Uint32(payload[16:]), le.Uint32(payload[20:])}
			debugf("lan: the monitor's audio is %+v", *s.audio)
		}
	case cmdVersion:
		if len(payload) >= 4 {
			word := le.Uint32(payload)
			s.version = talkVersion{word >> 16, word & 0xffff}
			debugf("lan: the monitor's talk protocol is %d.%d", s.version.major, s.version.minor)
		}
	case cmdSpeaker:
		debugf("lan: the monitor answers the speaker request: % x", payload)
		if s.replies != nil && le.Uint32(msg[4:]) == s.request {
			select {
			case s.replies <- append([]byte{}, payload...):
			default: // more answers than any version sends
			}
		}
	}
}

// begin claims the session for one talk.
func (s *talkState) begin() (request, conv uint32, version talkVersion, replies <-chan []byte, err error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	switch {
	case s.busy:
		err = ErrTalkBusy
	case s.audio == nil:
		err = fmt.Errorf("%w: it has not reported its audio format", ErrTalkNotReady)
	case !s.hasConv:
		err = fmt.Errorf("%w: no media conversation", ErrTalkNotReady)
	case s.version.major > 1:
		err = fmt.Errorf("%w: protocol %d.%d", ErrTalkUnsupported, s.version.major, s.version.minor)
	case s.audio.rate != talkRateIndex || s.audio.bits != talkBitsIndex || s.audio.channels != 0:
		err = fmt.Errorf("%w: its audio is %+v, not 16 kHz 16-bit mono", ErrTalkUnsupported, *s.audio)
	}
	if err != nil {
		return 0, 0, talkVersion{}, nil, err
	}
	s.busy = true
	s.request = max(s.request+1, firstTalkRequest)
	ch := make(chan []byte, 4)
	s.replies = ch
	return s.request, s.conv, s.version, ch, nil
}

func (s *talkState) finish() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.busy, s.replies = false, nil
}

// speakerMessage renders the command that opens or closes the speaker.
func speakerMessage(request, operation uint32) []byte {
	const payloadLen = 8 // channel, always 0, and operation
	msg := make([]byte, controlHeaderLen+payloadLen)
	le := binary.LittleEndian
	le.PutUint32(msg[0:], mediaMagic)
	le.PutUint32(msg[4:], request)
	le.PutUint16(msg[12:], cmdSpeaker)
	le.PutUint32(msg[16:], payloadLen)
	le.PutUint32(msg[controlHeaderLen+4:], operation)
	return msg
}

// talkFrame renders one frame of voice.
func talkFrame(request uint32, at time.Time, pcm []byte) []byte {
	msg := make([]byte, talkHeaderLen+len(pcm))
	le := binary.LittleEndian
	le.PutUint32(msg[0:], mediaMagic)
	le.PutUint32(msg[4:], request)
	le.PutUint32(msg[8:], talkCodecPCM)
	le.PutUint32(msg[12:], talkRateIndex)
	le.PutUint32(msg[16:], talkBitsIndex)
	// msg[20:24] is the channel index, 0 for mono.
	le.PutUint32(msg[24:], uint32(at.UnixMilli()))
	le.PutUint32(msg[28:], uint32(len(pcm)))
	copy(msg[talkHeaderLen:], pcm)
	return msg
}

// sendSealed encrypts and sends one message without ever blocking for long.
func (c *Client) sendSealed(stream *kcp.UDPSession, msg []byte) error {
	sealed, err := seal(c.aesKey, msg)
	if err != nil {
		return err
	}
	if err := stream.SetWriteDeadline(time.Now().Add(talkWriteTimeout)); err != nil {
		return err
	}
	_, err = stream.Write(sealed)
	return err
}

// StartTalk opens the monitor's speaker and returns once it agreed. Whatever
// goes wrong after the request went out, the speaker is closed again.
func (c *Client) StartTalk(ctx context.Context) (*Talk, error) {
	request, conv, version, replies, err := c.talk.begin()
	if err != nil {
		return nil, err
	}
	if err = c.sendSealed(c.stream, speakerMessage(request, speakerOpen)); err == nil {
		err = c.awaitSpeaker(ctx, version, replies)
	}
	var stream *kcp.UDPSession
	if err == nil {
		stream, err = c.conversation(conv)
	}
	if err != nil {
		_ = c.closeSpeaker() // the first error is the one that matters
		return nil, err
	}

	t := &Talk{
		client:  c,
		request: request,
		stream:  stream,
		frames:  make(chan []byte, talkQueueFrames),
		stop:    make(chan struct{}),
		done:    make(chan struct{}),
	}
	go t.run()
	return t, nil
}

// awaitSpeaker waits for the monitor to say that its speaker is open.
func (c *Client) awaitSpeaker(ctx context.Context, version talkVersion, replies <-chan []byte) error {
	timeout := time.NewTimer(talkReplyTimeout)
	defer timeout.Stop()
	for {
		select {
		case reply := <-replies:
			if len(reply) < 8 {
				return fmt.Errorf("%w: short answer % x", ErrTalkRefused, reply)
			}
			result := binary.LittleEndian.Uint32(reply[4:])
			open, wait := version.answer(result)
			if open {
				return nil
			}
			if !wait {
				return fmt.Errorf("%w: result %d", ErrTalkRefused, result)
			}
		case <-timeout.C:
			return ErrTalkNoReply
		case <-ctx.Done():
			return ctx.Err()
		case <-c.ended:
			return errTalkStreamEnded
		}
	}
}

// errTalkStreamEnded ends a talk whose stream is over.
var errTalkStreamEnded = errors.New("lan: the stream ended")

// closeSpeaker gives the speaker back and frees the session for the next talk.
// The app sends the request id 0 with this one.
func (c *Client) closeSpeaker() error {
	defer c.talk.finish()
	return c.sendSealed(c.stream, speakerMessage(0, speakerClose))
}

// Talk is one open speaker.
type Talk struct {
	client  *Client
	request uint32
	stream  *kcp.UDPSession

	mu      sync.Mutex
	pending []byte // less than one frame

	frames    chan []byte
	stop      chan struct{}
	done      chan struct{}
	closeOnce sync.Once
	err       error // set before done closes
}

// Write takes 16 kHz mono 16-bit little-endian PCM. It never blocks: what does
// not fit the queue is lost.
func (t *Talk) Write(pcm []byte) {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.pending = append(t.pending, pcm...)
	for len(t.pending) >= talkFrameBytes {
		frame := append([]byte{}, t.pending[:talkFrameBytes]...)
		t.pending = t.pending[talkFrameBytes:]
		select {
		case t.frames <- frame:
		default:
		}
	}
}

// run sends the frames at the pace they play. After a pause it starts over
// instead of catching up.
func (t *Talk) run() {
	defer close(t.done)
	pace := time.NewTimer(0)
	defer pace.Stop()
	var next time.Time
	for {
		var frame []byte
		select {
		case frame = <-t.frames:
		case <-t.stop:
			return
		case <-t.client.ended:
			t.err = errTalkStreamEnded
			return
		}
		if now := time.Now(); next.Before(now) {
			next = now
		}
		pace.Reset(time.Until(next))
		select {
		case <-pace.C:
		case <-t.stop:
			return
		}
		if err := t.client.sendSealed(t.stream, talkFrame(t.request, time.Now(), frame)); err != nil {
			t.err = fmt.Errorf("lan: sending the voice: %w", err)
			return
		}
		next = next.Add(talkFrameTime)
	}
}

// Done closes when the talk is over, and Err then says why: nil after a Close.
func (t *Talk) Done() <-chan struct{} { return t.done }

// Err is valid once Done is closed.
func (t *Talk) Err() error { return t.err }

// Close stops the voice and gives the speaker back. The stream goes on: the
// conversation the voice used also carries the monitor's own audio.
func (t *Talk) Close() {
	t.closeOnce.Do(func() {
		close(t.stop)
		<-t.done
		if err := t.client.closeSpeaker(); err != nil {
			debugf("lan: could not close the speaker: %v", err)
		}
	})
}
