package lan

import (
	"context"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	kcp "github.com/xtaci/kcp-go/v5"
)

// mediaTimeout is how long a stream may go without a single video or audio
// message before it counts as over. A monitor that loses power or its Wi-Fi
// says nothing, so silence is the only sign. A variable so tests can shorten it.
var mediaTimeout = 10 * time.Second

// sessionReadTimeout only bounds one read of the control session; running into
// it means the monitor had nothing to say.
const sessionReadTimeout = time.Minute

// discoverTimeout covers two of the monitor's broadcasts, about 5 s apart.
const discoverTimeout = 12 * time.Second

// ErrNoMedia ends a stream whose monitor stopped sending, or never began.
var ErrNoMedia = errors.New("lan: no video or audio from the monitor")

// errDisconnected ends a stream the monitor itself hung up on.
var errDisconnected = errors.New("lan: the monitor ended the session")

// Client streams from one monitor over the local network, without the cloud.
//
// The only credentials it needs are the device's localKey and password, both
// of which come from a single cloud device lookup at setup time and can be
// cached indefinitely.
type Client struct {
	DeviceID string
	LocalKey string
	Password string
	UID      string
	// IP skips discovery when Home Assistant already resolved the monitor.
	IP string
	// Clarity is the picture quality to ask for, ClarityStandard unless changed
	// before Start.
	Clarity uint32

	// OnRawMedia receives every decrypted media message, headers included,
	// before anything is made of it. The framing above the payload can only be
	// established against real hardware, so the `lan` diagnostic captures it
	// here rather than guessing at it.
	OnRawMedia func(msg []byte)

	session *Session
	sock    *net.UDPConn
	router  *packetRouter
	peer    *net.UDPAddr
	aesKey  []byte
	// stream carries control messages, media everything else by conversation id:
	// the video and audio, and the voice of a talk.
	stream *kcp.UDPSession
	media  map[uint32]*kcp.UDPSession
	talk   talkState

	mu      sync.Mutex
	closed  bool
	onFrame func(*VideoFrame)
	onAudio func(*AudioFrame)

	// firstMedia closes when the monitor starts sending. ended closes when the
	// stream is over; endErr is set before that and is nil after a Close.
	firstMedia chan struct{}
	firstOnce  sync.Once
	ended      chan struct{}
	endOnce    sync.Once
	endErr     error
	lastMedia  atomic.Int64 // Unix nanoseconds

	statsMu sync.Mutex
	stats   Stats
}

// Stats counts what the media channel delivered, so a stream that is missing
// most of its pictures can be told apart from one that never received them.
type Stats struct {
	Reads      int
	OpenErrors int
	Malformed  int
	Video      int
	Audio      int
	// Frames counts what reached the caller.
	Frames int
	// LongForm and ShortForm count the two sub-header layouts. Short-form
	// messages were read as gigabyte-long units and dropped until 2.3.8.
	LongForm  int
	ShortForm int
	// Raw samples each video message before assembly, as declared/carried and
	// the first payload bytes. Assembly is driven by the declared length, so
	// this is where a wrong reading of it shows.
	Raw []string
	// Other counts commands the dispatcher has no case for. Anything here is
	// media this bridge is discarding.
	Other map[uint32]int
}

// rawSamples is how many messages are recorded verbatim, and rawEvery spaces
// them out: the opening burst is parameter sets and a keyframe, which is the
// least representative part of the stream.
const (
	rawSamples = 12
	rawEvery   = 100
)

func (c *Client) sample(msg []byte, declared int, payload []byte) {
	c.statsMu.Lock()
	defer c.statsMu.Unlock()
	if len(c.stats.Raw) >= rawSamples || c.stats.Video%rawEvery != 1 {
		return
	}
	// From the sub-header to a little past where the payload is assumed to
	// start. A payload that begins eight bytes early shows up plainly here.
	end := min(len(msg), mediaHeaderLen+subHeaderLen+8)
	c.stats.Raw = append(c.stats.Raw, fmt.Sprintf("#%d d%d/c%d %s",
		c.stats.Video, declared, len(payload), hex.EncodeToString(msg[mediaHeaderLen:end])))
}

func (c *Client) count(field *int) {
	c.statsMu.Lock()
	*field++
	c.statsMu.Unlock()
}

func (c *Client) countOther(cmd uint32) {
	c.statsMu.Lock()
	if c.stats.Other == nil {
		c.stats.Other = map[uint32]int{}
	}
	c.stats.Other[cmd]++
	c.statsMu.Unlock()
}

// Snapshot returns the counts so far.
func (c *Client) Snapshot() Stats {
	c.statsMu.Lock()
	defer c.statsMu.Unlock()
	out := c.stats
	out.Other = make(map[uint32]int, len(c.stats.Other))
	for cmd, n := range c.stats.Other {
		out.Other[cmd] = n
	}
	return out
}

// NewClient prepares a client; nothing touches the network until Start.
// Either callback may be nil, in which case that stream is discarded.
func NewClient(deviceID, localKey, password, uid, ip string, onFrame func(*VideoFrame), onAudio func(*AudioFrame)) *Client {
	return &Client{
		DeviceID: deviceID,
		LocalKey: localKey,
		Password: password,
		UID:      uid,
		IP:       ip,
		Clarity:  ClarityStandard,
		onFrame:  onFrame,
		onAudio:  onAudio,
		media:    map[uint32]*kcp.UDPSession{},

		firstMedia: make(chan struct{}),
		ended:      make(chan struct{}),
	}
}

// end records why the stream is over. Only the first reason counts.
func (c *Client) end(err error) {
	c.endOnce.Do(func() {
		c.endErr = err
		close(c.ended)
	})
}

// WaitMedia blocks until the monitor sends its first video or audio. A session
// that negotiates but stays silent returns an error wrapping ErrNoMedia, so the
// caller can try another way to reach the monitor.
func (c *Client) WaitMedia() error {
	select {
	case <-c.firstMedia:
		return nil
	case <-c.ended:
		if c.endErr != nil {
			return c.endErr
		}
		return errors.New("lan: closed before any media arrived")
	}
}

// WaitEnd blocks until the stream is over and says why, nil after a Close.
func (c *Client) WaitEnd() error {
	<-c.ended
	return c.endErr
}

// sawMedia notes that the monitor is still sending.
func (c *Client) sawMedia() {
	c.lastMedia.Store(time.Now().UnixNano())
	c.firstOnce.Do(func() { close(c.firstMedia) })
}

// watchMedia ends the stream once the monitor has been silent for mediaTimeout.
func (c *Client) watchMedia(ctx context.Context) {
	c.lastMedia.Store(time.Now().UnixNano())
	ticker := time.NewTicker(mediaTimeout / 10)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-c.ended:
			return
		case <-ticker.C:
			if silent := time.Since(time.Unix(0, c.lastMedia.Load())); silent > mediaTimeout {
				c.end(fmt.Errorf("%w for %s", ErrNoMedia, mediaTimeout))
				return
			}
		}
	}
}

// readSession keeps the control session read once the stream runs. The monitor
// pushes its state there as well, and unread it would fill the socket. A
// disconnect for this session ends the stream; a lost connection does not,
// because the media does not travel on it and watchMedia judges that.
func (c *Client) readSession(sessionID string) {
	for {
		h, payload, err := c.session.Recv(sessionReadTimeout)
		if err != nil {
			var netErr net.Error
			if errors.As(err, &netErr) && netErr.Timeout() {
				continue
			}
			var opErr *net.OpError
			if errors.Is(err, io.EOF) || errors.Is(err, io.ErrClosedPipe) || errors.As(err, &opErr) {
				debugf("lan: control session over: %v", err)
				return
			}
			debugf("lan: unreadable control frame: %v", err)
			continue
		}
		if h.Cmd != CmdIPCLan302 {
			continue
		}
		var frame SignalFrame
		if err := json.Unmarshal(StripRetcode(payload), &frame); err != nil {
			continue // acknowledgements are not JSON
		}
		if frame.Header.Type == TypeDisconnect && frame.Header.SessionID == sessionID {
			c.end(errDisconnected)
			return
		}
	}
}

var candidateRE = regexp.MustCompile(`candidate:(\S+) (\d+) (\S+) (\d+) (\S+) (\d+) typ (\S+)`)

// Variables so tests can stand in for the network.
var (
	discover = Discover
	dial     = Dial
)

// connect opens the control session and returns the monitor's address. A known
// address is tried first and is only a hint: a router hands out a new one while
// the bridge runs, and the monitor's own broadcast then tells where it went.
func (c *Client) connect() (string, error) {
	var knownErr error
	if c.IP != "" {
		if c.session, knownErr = dial(c.IP, c.DeviceID, c.LocalKey); knownErr == nil {
			return c.IP, nil
		}
		debugf("lan: %s does not answer at its known address, looking for it: %v", c.DeviceID, knownErr)
	}

	dev, err := discover(c.DeviceID, discoverTimeout)
	if err != nil {
		return "", errors.Join(knownErr, err)
	}
	if dev.Protocol < 3.5 {
		return "", fmt.Errorf("lan: %s announces protocol %.1f, local streaming needs 3.5", c.DeviceID, dev.Protocol)
	}
	if dev.IP == c.IP {
		return "", knownErr // it is there, and refuses us
	}
	c.session, err = dial(dev.IP, c.DeviceID, c.LocalKey)
	return dev.IP, err
}

// Start finds the monitor, negotiates a session and begins streaming.
func (c *Client) Start(ctx context.Context) error {
	ip, err := c.connect()
	if err != nil {
		return err
	}

	sock, err := net.ListenUDP("udp4", &net.UDPAddr{})
	if err != nil {
		return err
	}
	c.sock = sock

	local, err := newICECreds()
	if err != nil {
		return err
	}
	offer, err := NewOffer(c.UID, c.DeviceID, local.Ufrag, local.Pwd)
	if err != nil {
		return err
	}
	if err := offer.SendOffer(c.session); err != nil {
		return err
	}

	hostIP, err := localAddrFor(&net.UDPAddr{IP: net.ParseIP(ip), Port: Port})
	if err != nil {
		return err
	}
	port := sock.LocalAddr().(*net.UDPAddr).Port
	if err := offer.SendCandidate(c.session, hostCandidate(hostIP, port)); err != nil {
		return err
	}

	remote, aesKey, peer, err := c.collectAnswer(offer)
	if err != nil {
		return err
	}

	connCtx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	if err := iceConnect(connCtx, sock, peer, local, remote); err != nil {
		return err
	}

	// The monitor splits control and media across two KCP conversations, so a
	// router under both sessions sorts the datagrams by conversation id.
	router := newPacketRouter(sock, peer, aesKey, local)
	c.router = router

	control, err := newKCP(router, convControl, peer)
	if err != nil {
		return err
	}
	c.stream, c.peer, c.aesKey = control, peer, aesKey
	go c.readControl() // before the login, whose answers a talk needs
	if err := c.login(); err != nil {
		return err
	}
	go c.attachMedia(ctx)
	go c.keepAlive(ctx)
	go c.readSession(offer.SessionID)
	go c.watchMedia(ctx)
	return nil
}

// readControl takes in what the monitor says on the control conversation, until
// Close ends the read.
func (c *Client) readControl() {
	buf := make([]byte, 65535)
	for {
		n, err := c.stream.Read(buf)
		if err != nil {
			return
		}
		if msg, err := open(c.aesKey, buf[:n]); err == nil {
			c.talk.onControl(msg)
		}
	}
}

// attachMedia starts a reader for each conversation the monitor opens.
//
// Which id carries the video is not fixed: it has been seen as 1 and as 2 on
// the same camera, so the session follows whatever arrives.
func (c *Client) attachMedia(ctx context.Context) {
	for {
		select {
		case <-ctx.Done():
			return
		case <-c.ended:
			return
		case conv := <-c.router.opened:
			if conv == convControl {
				continue
			}
			if _, err := c.conversation(conv); err != nil {
				debugf("lan: conversation %d could not be opened: %v", conv, err)
				continue
			}
			c.talk.sawConversation(conv)
		}
	}
}

// conversation returns the conversation with this id. Whichever side uses it
// first, the monitor or a talk, it is opened once and read from then on.
func (c *Client) conversation(conv uint32) (*kcp.UDPSession, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if stream, ok := c.media[conv]; ok {
		return stream, nil
	}
	if c.closed {
		return nil, net.ErrClosed
	}
	stream, err := newKCP(c.router, conv, c.peer)
	if err != nil {
		return nil, err
	}
	c.media[conv] = stream
	go c.readLoop(stream)
	return stream, nil
}

// collectAnswer waits for the monitor's answer and its first host candidate.
func (c *Client) collectAnswer(offer *Offer) (remote iceCreds, aesKey []byte, peer *net.UDPAddr, err error) {
	deadline := time.Now().Add(20 * time.Second)
	for time.Now().Before(deadline) {
		frame, err := ReadSignal(c.session, time.Until(deadline))
		if err != nil {
			return iceCreds{}, nil, nil, err
		}
		switch frame.Header.Type {
		case TypeAnswer:
			remote.Ufrag = sdpAttr(frame.Msg.SDP, "ice-ufrag")
			remote.Pwd = sdpAttr(frame.Msg.SDP, "ice-pwd")
			raw, decErr := hex.DecodeString(sdpAttr(frame.Msg.SDP, "aes-key"))
			if decErr != nil {
				return iceCreds{}, nil, nil, fmt.Errorf("lan: bad aes-key in answer: %w", decErr)
			}
			aesKey = raw
		case TypeCandidate:
			if addr, parseErr := parseCandidate(frame.Msg.Candidate); parseErr == nil {
				peer = addr
			}
		case TypeDisconnect:
			return iceCreds{}, nil, nil, errors.New("lan: monitor refused the session")
		}
		if remote.Ufrag != "" && peer != nil {
			return remote, aesKey, peer, nil
		}
	}
	return iceCreds{}, nil, nil, errors.New("lan: monitor never completed the answer")
}

func (c *Client) login() error {
	msgs, err := startupSequence(LoginToken(c.Password, c.LocalKey), c.Clarity)
	if err != nil {
		return err
	}
	for _, msg := range msgs {
		sealed, err := seal(c.aesKey, msg)
		if err != nil {
			return err
		}
		if _, err := c.stream.Write(sealed); err != nil {
			return err
		}
		time.Sleep(120 * time.Millisecond)
	}
	return nil
}

func (c *Client) readLoop(stream *kcp.UDPSession) {
	buf := make([]byte, 65535)
	for {
		// No deadline: a conversation may pause and carry on, and Close ends the
		// read. Silence on all of them is what watchMedia looks for.
		n, err := stream.Read(buf)
		if err != nil {
			return
		}
		c.count(&c.stats.Reads)
		msg, err := open(c.aesKey, buf[:n])
		if err != nil {
			c.count(&c.stats.OpenErrors)
			continue
		}
		if c.OnRawMedia != nil {
			c.OnRawMedia(msg)
		}
		cmd, ts, long, payload, ok := mediaPayload(msg)
		if !ok {
			c.count(&c.stats.Malformed)
			continue
		}
		if long {
			c.count(&c.stats.LongForm)
		} else {
			c.count(&c.stats.ShortForm)
		}
		switch cmd {
		case CmdMediaVideo:
			c.sawMedia()
			c.count(&c.stats.Video)
			c.sample(msg, len(payload), payload)
			if c.onFrame != nil {
				c.count(&c.stats.Frames)
				c.onFrame(parseVideo(msg, ts, payload))
			}
		case CmdMediaAudio:
			c.sawMedia()
			c.count(&c.stats.Audio)
			if c.onAudio != nil {
				c.onAudio(parseAudio(msg, ts, payload))
			}
		default:
			c.countOther(cmd)
		}
	}
}

// keepAlive holds the signalling session open; the monitor drops an idle one.
func (c *Client) keepAlive(ctx context.Context) {
	ticker := time.NewTicker(HeartbeatInterval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			if err := c.session.Heartbeat(); err != nil {
				return
			}
		}
	}
}

// Close tears the session down.
func (c *Client) Close() error {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.closed {
		return nil
	}
	c.closed = true
	c.end(nil)
	if c.stream != nil {
		c.stream.Close()
	}
	for _, m := range c.media {
		m.Close()
	}
	if c.sock != nil {
		c.sock.Close()
	}
	if c.session != nil {
		return c.session.Close()
	}
	return nil
}

func sdpAttr(sdp, name string) string {
	for _, line := range strings.Split(sdp, "\r\n") {
		if strings.HasPrefix(line, "a="+name+":") {
			return strings.TrimPrefix(line, "a="+name+":")
		}
	}
	return ""
}

func parseCandidate(line string) (*net.UDPAddr, error) {
	line = strings.TrimSpace(strings.TrimPrefix(strings.TrimSpace(line), "a="))
	m := candidateRE.FindStringSubmatch(line)
	if m == nil {
		return nil, errors.New("lan: unusable candidate")
	}
	ip := net.ParseIP(m[5])
	if ip == nil {
		return nil, errors.New("lan: candidate carries no address")
	}
	port, err := strconv.Atoi(m[6])
	if err != nil {
		return nil, err
	}
	return &net.UDPAddr{IP: ip, Port: port}, nil
}
