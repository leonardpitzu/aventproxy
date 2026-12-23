package lan

import (
	"context"
	"encoding/hex"
	"errors"
	"net"
	"testing"
	"time"
)

const testSessionID = "session-under-test"

func newTestClient(t *testing.T) *Client {
	t.Helper()
	saved := mediaTimeout
	mediaTimeout = 200 * time.Millisecond
	c := NewClient("dev", "key", "pw", "uid", "", nil, nil)
	t.Cleanup(func() {
		c.Close()
		mediaTimeout = saved
	})
	return c
}

// waitEnd fails the test when the stream does not end in time.
func waitEnd(t *testing.T, c *Client) error {
	t.Helper()
	done := make(chan error, 1)
	go func() { done <- c.WaitEnd() }()
	select {
	case err := <-done:
		return err
	case <-time.After(3 * time.Second):
		t.Fatal("the stream never ended")
		return nil
	}
}

func TestSilentMonitorNeverCountsAsStreaming(t *testing.T) {
	c := newTestClient(t)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go c.watchMedia(ctx)

	if err := c.WaitMedia(); !errors.Is(err, ErrNoMedia) {
		t.Fatalf("WaitMedia = %v, want ErrNoMedia so the caller tries the next path", err)
	}
}

func TestStreamEndsWhenTheMonitorGoesQuiet(t *testing.T) {
	c := newTestClient(t)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go c.watchMedia(ctx)

	// Media for longer than the timeout keeps it alive.
	for range 10 {
		c.sawMedia()
		time.Sleep(mediaTimeout / 5)
	}
	select {
	case <-c.ended:
		t.Fatal("ended although media kept arriving")
	default:
	}
	if err := c.WaitMedia(); err != nil {
		t.Fatalf("WaitMedia after media = %v", err)
	}
	if err := waitEnd(t, c); !errors.Is(err, ErrNoMedia) {
		t.Fatalf("ended with %v, want ErrNoMedia", err)
	}
}

func TestCloseIsNotAFailure(t *testing.T) {
	c := newTestClient(t)
	c.Close()
	if err := waitEnd(t, c); err != nil {
		t.Fatalf("a deliberate Close reported %v", err)
	}
}

// sessionPair is a client's control session and the monitor's end of it.
func sessionPair(t *testing.T) (ours, monitor *Session) {
	t.Helper()
	a, b := net.Pipe()
	t.Cleanup(func() { a.Close(); b.Close() })
	key := []byte("0123456789abcdef")
	return &Session{conn: a, Key: key}, &Session{conn: b, Key: key}
}

func sendTestSignal(t *testing.T, s *Session, kind, sessionID string) {
	t.Helper()
	frame := SignalFrame{Header: SignalHeader{Type: kind, SessionID: sessionID}}
	if err := sendSignal(s, []byte("abcdef012345"), frame); err != nil {
		t.Fatalf("send %s: %v", kind, err)
	}
}

func TestDisconnectEndsOnlyItsOwnSession(t *testing.T) {
	c := newTestClient(t)
	var monitor *Session
	c.session, monitor = sessionPair(t)
	go c.readSession(testSessionID)

	// Traffic the client has no use for is read and dropped.
	if err := monitor.Heartbeat(); err != nil {
		t.Fatal(err)
	}
	sendTestSignal(t, monitor, TypeDisconnect, "someone-else")
	sendTestSignal(t, monitor, TypeCandidate, testSessionID)
	select {
	case <-c.ended:
		t.Fatal("ended by a message that was not about this session")
	case <-time.After(50 * time.Millisecond):
	}

	sendTestSignal(t, monitor, TypeDisconnect, testSessionID)
	if err := waitEnd(t, c); !errors.Is(err, errDisconnected) {
		t.Fatalf("ended with %v, want errDisconnected", err)
	}
}

func TestLosingTheControlSessionLeavesTheStreamAlone(t *testing.T) {
	c := newTestClient(t)
	var monitor *Session
	c.session, monitor = sessionPair(t)
	returned := make(chan struct{})
	go func() { c.readSession(testSessionID); close(returned) }()

	monitor.Close()
	select {
	case <-returned:
	case <-time.After(3 * time.Second):
		t.Fatal("the reader spins on a closed session")
	}
	select {
	case <-c.ended:
		t.Fatal("the media does not travel on the control session")
	default:
	}
}

func TestStartupAsksForTheChosenClarity(t *testing.T) {
	standard, err := startupSequence("token", ClarityStandard)
	if err != nil {
		t.Fatal(err)
	}
	// Standard has to stay exactly what the app was captured sending.
	for i, want := range startupMessages {
		if got := hex.EncodeToString(standard[i+1]); got != want {
			t.Errorf("message %d = %s, want %s", i, got, want)
		}
	}

	hd, err := startupSequence("token", ClarityHD)
	if err != nil {
		t.Fatal(err)
	}
	const want = "78563412040001000000000009000000080000000000000004000000"
	if got := hex.EncodeToString(hd[clarityMessage+1]); got != want {
		t.Errorf("clarity command = %s, want %s", got, want)
	}
}

// stubNetwork makes the monitor answer at one address only and counts lookups.
func stubNetwork(t *testing.T, answersAt string, announced *Device) *int {
	t.Helper()
	savedDial, savedDiscover := dial, discover
	t.Cleanup(func() { dial, discover = savedDial, savedDiscover })
	lookups := 0
	dial = func(ip, _, _ string) (*Session, error) {
		if ip != answersAt {
			return nil, errors.New("no route to host")
		}
		return &Session{}, nil
	}
	discover = func(string, time.Duration) (*Device, error) {
		lookups++
		if announced == nil {
			return nil, errors.New("not announced")
		}
		return announced, nil
	}
	return &lookups
}

func TestConnectUsesTheKnownAddressWithoutLooking(t *testing.T) {
	lookups := stubNetwork(t, "192.0.2.10", nil)
	c := NewClient("dev", "key", "pw", "uid", "192.0.2.10", nil, nil)
	if ip, err := c.connect(); err != nil || ip != "192.0.2.10" {
		t.Fatalf("connect = %q, %v", ip, err)
	}
	if *lookups != 0 {
		t.Error("a monitor that answers must not cost a wait for its broadcast")
	}
}

func TestConnectFollowsAMonitorThatMoved(t *testing.T) {
	stubNetwork(t, "192.0.2.20", &Device{IP: "192.0.2.20", Protocol: 3.5})
	c := NewClient("dev", "key", "pw", "uid", "192.0.2.10", nil, nil)
	if ip, err := c.connect(); err != nil || ip != "192.0.2.20" {
		t.Fatalf("connect = %q, %v; a new DHCP lease must not mean the cloud", ip, err)
	}
}

func TestConnectReportsWhyAPresentMonitorRefused(t *testing.T) {
	stubNetwork(t, "", &Device{IP: "192.0.2.10", Protocol: 3.5})
	c := NewClient("dev", "key", "pw", "uid", "192.0.2.10", nil, nil)
	if _, err := c.connect(); err == nil || err.Error() != "no route to host" {
		t.Fatalf("connect error = %v, want the refusal itself", err)
	}
}
