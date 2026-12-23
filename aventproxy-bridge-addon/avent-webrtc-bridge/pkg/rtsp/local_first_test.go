package rtsp

// The local path and the cloud path are separate, and local comes first. These
// tests cover the order, what happens when neither works, and the RTSP details
// that keep one bad client or packet from costing the others their picture.

import (
	"bufio"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"

	"avent-webrtc-bridge/pkg/lan"
	"avent-webrtc-bridge/pkg/storage"

	"github.com/pion/rtp"
)

// addTestClient registers a client on the stream without starting anything.
func addTestClient(t *testing.T, stream *CameraStream) (remote net.Conn, client *RTSPClient) {
	t.Helper()
	remote, local := net.Pipe()
	t.Cleanup(func() { remote.Close(); local.Close() })
	client = &RTSPClient{conn: local, session: "sess", stream: stream, reader: bufio.NewReader(local)}
	stream.clients[client.session] = client
	return remote, client
}

func assertClosed(t *testing.T, conn net.Conn) {
	t.Helper()
	_ = conn.SetReadDeadline(time.Now().Add(time.Second))
	if _, err := conn.Read(make([]byte, 1)); !errors.Is(err, io.EOF) && !errors.Is(err, io.ErrClosedPipe) {
		t.Fatalf("client connection is still open: %v", err)
	}
}

func TestClientsAreReleasedWhenNeitherPathWorks(t *testing.T) {
	// No local key and no cloud session: left connected, a client waits on a
	// black picture instead of trying again.
	server, stream := newTestCameraStream(t)
	remote, _ := addTestClient(t, stream)
	stream.connecting, stream.startID = true, 1

	stream.startStream(1)

	assertClosed(t, remote)
	if stream.inUse() {
		t.Fatal("a stream that could not start must not count as in use")
	}
	waitStreamRemoved(t, server, stream.streamId)
}

func TestAnOutdatedStartLeavesTheStreamAlone(t *testing.T) {
	_, stream := newTestCameraStream(t)
	addTestClient(t, stream)
	stream.connecting, stream.startID = true, 2

	stream.startStream(1)

	if !stream.inUse() {
		t.Fatal("an attempt that was replaced tore down its successor")
	}
}

func TestLocalStreamEndTearsDownOnlyItsOwnStream(t *testing.T) {
	server, stream := newTestCameraStream(t)
	remote, _ := addTestClient(t, stream)
	stream.active = true
	current := NewLANBridge(stream.camera, stream.webrtcBridge.rtpForwarder)
	stream.lanBridge = current

	stream.handleLANEnd(NewLANBridge(stream.camera, nil), lan.ErrNoMedia)
	if !stream.isActive() {
		t.Fatal("an earlier session's end took the running stream down")
	}

	stream.handleLANEnd(current, lan.ErrNoMedia)
	assertClosed(t, remote)
	waitStreamRemoved(t, server, stream.streamId)
}

func TestClarityFallsBackToWhatTheMonitorSends(t *testing.T) {
	_, stream := newTestCameraStream(t)
	var asked []uint32
	standardOnly := func(clarity uint32) error {
		asked = append(asked, clarity)
		if clarity == lan.ClarityHD {
			return fmt.Errorf("%w for 10s", lan.ErrNoMedia)
		}
		return nil
	}
	for range 2 {
		if err := stream.startAtBestClarity(standardOnly); err != nil {
			t.Fatal(err)
		}
	}
	if want := []uint32{lan.ClarityHD, lan.ClarityStandard, lan.ClarityStandard}; !slices.Equal(asked, want) {
		t.Fatalf("asked for %v, want %v: the wait for HD is worth it once", asked, want)
	}
}

func TestClarityIsNotBlamedForAnUnreachableMonitor(t *testing.T) {
	_, stream := newTestCameraStream(t)
	calls := 0
	if err := stream.startAtBestClarity(func(uint32) error { calls++; return errors.New("no route to host") }); err == nil {
		t.Fatal("want the error passed on")
	}
	if calls != 1 {
		t.Fatalf("%d attempts, want the cloud tried right away", calls)
	}

	stream.resolution = "sd"
	_ = stream.startAtBestClarity(func(clarity uint32) error {
		if clarity != lan.ClarityStandard {
			t.Errorf("/sd asked for clarity %d", clarity)
		}
		return nil
	})
}

func TestStreamNobodyWaitedForShutsDown(t *testing.T) {
	_, stream := newTestCameraStream(t)
	stream.shutdownDelay = 10 * time.Millisecond
	stream.mutex.Lock()
	stream.connecting = true
	stream.started()
	stream.mutex.Unlock()

	deadline := time.Now().Add(2 * time.Second)
	for stream.isActive() {
		if time.Now().After(deadline) {
			t.Fatal("the monitor keeps streaming to nobody")
		}
		time.Sleep(5 * time.Millisecond)
	}
}

func TestServerListensOnlyWhereTold(t *testing.T) {
	sm := testStorage(t)
	server := NewRTSPServer(0, sm)
	server.Host = "127.0.0.1"
	if err := server.Start(); err != nil {
		t.Fatal(err)
	}
	defer server.Stop()
	if ip := server.listener.Addr().(*net.TCPAddr).IP; !ip.IsLoopback() {
		t.Fatalf("listening on %s, want loopback only", ip)
	}
}

func testStorage(t *testing.T) *storage.StorageManager {
	t.Helper()
	t.Chdir(t.TempDir())
	sm, err := storage.NewStorageManager()
	if err != nil {
		t.Fatal(err)
	}
	return sm
}

func TestStalledClientIsDroppedAndOthersContinue(t *testing.T) {
	saved := tcpWriteTimeout
	tcpWriteTimeout = 50 * time.Millisecond
	t.Cleanup(func() { tcpWriteTimeout = saved })

	rf := NewRTPForwarder()
	stalledRemote, stalled := net.Pipe() // nobody reads this one
	defer stalledRemote.Close()
	goodRemote, good := net.Pipe()
	defer goodRemote.Close()
	received := make(chan struct{}, 8)
	go func() {
		buf := make([]byte, 1500)
		for {
			if _, err := goodRemote.Read(buf); err != nil {
				return
			}
			received <- struct{}{}
		}
	}()
	if err := rf.AddTCPClient("stalled", stalled, 0, 2, 4); err != nil {
		t.Fatal(err)
	}
	if err := rf.AddTCPClient("good", good, 0, 2, 4); err != nil {
		t.Fatal(err)
	}

	packet := &rtp.Packet{Header: rtp.Header{Version: 2, PayloadType: 96, Marker: true}, Payload: []byte{0x41, 1, 2}}
	for range 2 {
		rf.ForwardVideoPacket(packet)
	}
	for range 2 {
		select {
		case <-received:
		case <-time.After(time.Second):
			t.Fatal("a stalled client cost another one its picture")
		}
	}
	if n := len(rf.snapshotClients(nil)); n != 1 {
		t.Fatalf("%d clients left, want only the one that reads", n)
	}
	assertClosed(t, stalledRemote)
}

func TestUDPBackchannelAcceptsOnlyTheClient(t *testing.T) {
	// Both senders are on loopback, so the client is given another address.
	for _, tc := range []struct {
		name string
		peer net.IP
		want bool
	}{
		{"the client", net.IPv4(127, 0, 0, 1), true},
		{"anyone else", net.IPv4(192, 0, 2, 9), false},
		{"no media address", nil, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			listener, err := net.ListenUDP("udp4", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
			if err != nil {
				t.Fatal(err)
			}
			defer listener.Close()
			rf := NewRTPForwarder()
			heard := make(chan struct{}, 1)
			rf.OnBackchannelAudio = func(*rtp.Packet) { heard <- struct{}{} }
			go rf.handleUDPBackchannelRTP("sess", tc.peer, listener)

			sender, err := net.DialUDP("udp4", nil, listener.LocalAddr().(*net.UDPAddr))
			if err != nil {
				t.Fatal(err)
			}
			defer sender.Close()
			raw, err := (&rtp.Packet{Header: rtp.Header{Version: 2}, Payload: []byte{1}}).Marshal()
			if err != nil {
				t.Fatal(err)
			}
			if _, err := sender.Write(raw); err != nil {
				t.Fatal(err)
			}
			got := false
			select {
			case <-heard:
				got = true
			case <-time.After(200 * time.Millisecond):
			}
			if got != tc.want {
				t.Fatalf("passed to the monitor's speaker = %v, want %v", got, tc.want)
			}
		})
	}
}

// exchange writes one raw request and returns the answer.
func exchange(t *testing.T, remote net.Conn, answers *bufio.Reader, raw string) *http.Response {
	t.Helper()
	_ = remote.SetDeadline(time.Now().Add(2 * time.Second))
	if _, err := io.WriteString(remote, raw); err != nil {
		t.Fatalf("write: %v", err)
	}
	status, err := answers.ReadString('\n')
	if err != nil {
		t.Fatalf("no answer: %v", err)
	}
	resp := &http.Response{Status: strings.TrimSpace(status), Header: http.Header{}}
	for {
		line, err := answers.ReadString('\n')
		if err != nil {
			t.Fatalf("answer cut short: %v", err)
		}
		if line = strings.TrimSpace(line); line == "" {
			return resp
		}
		key, value, _ := strings.Cut(line, ":")
		resp.Header.Set(key, strings.TrimSpace(value))
	}
}

func TestSessionSurvivesKeepAlivesBodiesAndBadPackets(t *testing.T) {
	server, stream := newTestCameraStream(t)
	remote, client := addTestClient(t, stream)
	client.backAudioRTPChannel = 4
	server.addClient(client)
	go server.handleRTSPProtocol(client)
	answers := bufio.NewReader(remote)

	// A keep-alive with a body: left unread, the body becomes the next request.
	resp := exchange(t, remote, answers,
		"GET_PARAMETER rtsp://h/cam RTSP/1.0\r\nCSeq: 7\r\nContent-Length: 8\r\n\r\nposition")
	if resp.Status != "RTSP/1.0 200 OK" || resp.Header.Get("Cseq") != "7" || resp.Header.Get("Session") != "sess" {
		t.Fatalf("GET_PARAMETER answered %q %v", resp.Status, resp.Header)
	}

	// An interleaved backchannel packet that is not RTP.
	if _, err := remote.Write([]byte{'$', 4, 0, 2, 0xff, 0xff}); err != nil {
		t.Fatal(err)
	}

	resp = exchange(t, remote, answers, "PLAY rtsp://h/cam RTSP/1.0\r\nCSeq: 8\r\n\r\n")
	if !strings.Contains(resp.Status, "454") || resp.Header.Get("Cseq") != "8" {
		t.Fatalf("PLAY without a session answered %q %v", resp.Status, resp.Header)
	}
}

func TestOversizedBodyEndsTheConnection(t *testing.T) {
	server := NewRTSPServer(0, nil)
	raw := "GET_PARAMETER rtsp://h/cam RTSP/1.0\r\nCSeq: 1\r\nContent-Length: 999999999\r\n\r\n"
	if _, err := server.parseRTSPRequestFromReader(bufio.NewReader(strings.NewReader(raw))); err == nil {
		t.Fatal("want a refusal, not a read without end")
	}
}
