package rtsp

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"strconv"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"avent-webrtc-bridge/pkg/core"
	"avent-webrtc-bridge/pkg/lan"
	"avent-webrtc-bridge/pkg/storage"
	"avent-webrtc-bridge/pkg/tuya"
)

// reuseAddrControl sets SO_REUSEADDR on the listening socket so the bridge can
// re-bind its fixed port immediately after a restart, even while connections
// from the previous instance linger in TIME_WAIT. Without it the add-on crashes
// with "address already in use" on restart (issue #43).
func reuseAddrControl(network, address string, c syscall.RawConn) error {
	var sockErr error
	if err := c.Control(func(fd uintptr) {
		sockErr = syscall.SetsockoptInt(int(fd), syscall.SOL_SOCKET, syscall.SO_REUSEADDR, 1)
	}); err != nil {
		return err
	}
	return sockErr
}

type RTSPServer struct {
	// Host is the address to listen on, empty for every interface. The stream
	// has no password, so whoever can reach the port can watch.
	Host           string
	port           int
	listener       net.Listener
	storageManager *storage.StorageManager
	clients        map[string]*RTSPClient
	streams        map[string]*CameraStream
	mutex          sync.RWMutex
	ctx            context.Context
	cancel         context.CancelFunc
	// running is read by the accept loop, which holds no lock.
	running      atomic.Bool
	MobileClient *tuya.MobileSDKClient
	mqttManager  *MQTTManager

	// Talkback lets clients talk: the description then offers a return channel,
	// and audio on it opens the monitor's speaker (talk.go). Off by default.
	Talkback bool

	// standardOnly holds the ids of monitors that sent nothing when asked for
	// HD but did at the standard quality, so the wait happens once per run.
	standardOnly sync.Map
}

type RTSPClient struct {
	conn                 net.Conn
	session              string
	cameraPath           string
	stream               *CameraStream
	reader               *bufio.Reader
	transportMode        TransportMode
	videoRTPPort         int
	videoRTCPPort        int
	audioRTPPort         int
	audioRTCPPort        int
	backAudioRTPPort     int // server-side port for back audio
	backAudioRTCPPort    int // server-side port for back audio RTCP
	videoRTPChannel      byte
	videoRTCPChannel     byte
	audioRTPChannel      byte
	audioRTCPChannel     byte
	backAudioRTPChannel  byte
	backAudioRTCPChannel byte
	setupCount           int
}

type CameraStream struct {
	camera       *storage.CameraInfo
	resolution   string
	user         *storage.UserSession
	webrtcBridge *WebRTCBridge
	// lanBridge streams without the cloud when the camera has LAN credentials.
	// It shares the WebRTC bridge's forwarder so RTSP clients are unaffected by
	// which path is in use.
	lanBridge *LANBridge
	talker    *talker
	// talkFailedOn is the local session a talk failed on, see openTalk.
	talkFailedOn *LANBridge
	clients      map[string]*RTSPClient
	mutex        sync.RWMutex
	connecting   bool
	active       bool
	lastActivity time.Time

	// startID numbers the attempts to start this stream. Starting takes many
	// seconds without the lock, so an attempt checks that it is still the
	// current one before it changes anything.
	startID int

	// handlingError prevents re-entrant OnError from PeerConnection.Close during teardown.
	handlingError bool

	// bridgeStarted records that the current bridge has been started once, so a
	// restart replaces it instead of reusing a stopped one.
	bridgeStarted bool

	// Delayed shutdown
	shutdownTimer *time.Timer
	shutdownDelay time.Duration

	// Reference to server for cleanup
	server   *RTSPServer
	streamId string

	// startStreamOverride, if set, replaces startStream (tests only).
	startStreamOverride func()
	// cloudTalkOverride, if set, replaces the cloud's way to talk (tests only).
	cloudTalkOverride func(ctx context.Context) (talkSession, error)
}

type ServerConfig struct {
	Port                 int
	MaxClients           int
	StreamTimeout        time.Duration
	ConnectionTimeout    time.Duration
	EnableAuthentication bool
}

func NewRTSPServer(port int, storageManager *storage.StorageManager) *RTSPServer {
	ctx, cancel := context.WithCancel(context.Background())

	return &RTSPServer{
		port:           port,
		storageManager: storageManager,
		clients:        make(map[string]*RTSPClient),
		streams:        make(map[string]*CameraStream),
		ctx:            ctx,
		cancel:         cancel,
	}
}
func (s *RTSPServer) Start() error {
	s.mutex.Lock()
	defer s.mutex.Unlock()

	if s.running.Load() {
		return errors.New("server is already running")
	}

	lc := net.ListenConfig{Control: reuseAddrControl}
	listener, err := lc.Listen(s.ctx, "tcp", net.JoinHostPort(s.Host, strconv.Itoa(s.port)))
	if err != nil {
		return fmt.Errorf("failed to listen on port %d: %w", s.port, err)
	}

	s.listener = listener
	s.running.Store(true)

	if s.MobileClient != nil {
		s.mqttManager = NewMQTTManager(s.MobileClient)
	}

	core.Logger.Info().Msgf("RTSP Server started on port %d", s.port)
	core.Logger.Info().Msgf("Available endpoints:")

	// List available camera endpoints
	if err := s.printAvailableEndpoints(); err != nil {
		core.Logger.Warn().Msgf("Could not list camera endpoints: %v", err)
	}

	// Start accepting connections
	go s.acceptConnections()

	// Start cleanup routine
	go s.cleanupRoutine()

	return nil
}

func (s *RTSPServer) Stop() error {
	s.mutex.Lock()
	defer s.mutex.Unlock()

	if !s.running.Load() {
		return errors.New("server is not running")
	}

	core.Logger.Info().Msg("Stopping RTSP server...")

	// Cancel context to stop all goroutines
	s.running.Store(false)
	s.cancel()

	// Close listener
	if s.listener != nil {
		s.listener.Close()
	}

	// Close all client connections
	for _, client := range s.clients {
		client.conn.Close()
	}

	// Stop all streams
	for _, stream := range s.streams {
		stream.Stop()
	}

	if s.mqttManager != nil {
		s.mqttManager.Stop()
	}

	return nil
}

func (s *RTSPServer) IsRunning() bool {
	return s.running.Load()
}

func (s *RTSPServer) GetPort() int {
	return s.port
}

func (s *RTSPServer) GetStats() ServerStats {
	s.mutex.RLock()
	defer s.mutex.RUnlock()

	activeStreams := 0
	for _, stream := range s.streams {
		if stream.isActive() {
			activeStreams++
		}
	}

	return ServerStats{
		Port:         s.port,
		Running:      s.running.Load(),
		ClientCount:  len(s.clients),
		StreamCount:  activeStreams,
		TotalStreams: len(s.streams),
	}
}

type ServerStats struct {
	Port         int  `json:"port"`
	Running      bool `json:"running"`
	ClientCount  int  `json:"clientCount"`
	StreamCount  int  `json:"activeStreamCount"`
	TotalStreams int  `json:"totalStreams"`
}

func (s *RTSPServer) acceptConnections() {
	for s.running.Load() {
		select {
		case <-s.ctx.Done():
			return
		default:
			conn, err := s.listener.Accept()
			if err != nil {
				if s.running.Load() {
					core.Logger.Error().Err(err).Msg("Error accepting connection")
				}
				continue
			}

			// Handle connection in goroutine
			go s.handleConnection(conn)
		}
	}
}

func (s *RTSPServer) handleConnection(conn net.Conn) {
	defer conn.Close()

	session := generateSessionID()
	core.Logger.Debug().Msgf("New RTSP connection established, session=%s", session)

	reader := bufio.NewReader(conn)

	// Parse initial RTSP request
	request, err := s.parseRTSPRequestFromReader(reader)
	if err != nil {
		core.Logger.Error().Err(err).Msg("Error parsing initial RTSP request")
		return
	}

	// Every answer names the request it belongs to, the refusals included.
	refusal := map[string]string{"CSeq": strconv.Itoa(request.CSeq)}

	// Extract camera path from URL
	cameraPath, streamResolution := extractCameraPath(request.URL)
	if cameraPath == "" {
		core.Logger.Error().Msg("Invalid RTSP URL")
		sendRTSPResponse(conn, 400, "Bad Request", refusal, "")
		return
	}

	// Find camera
	camera, user, err := s.findCamera(cameraPath)
	if err != nil {
		core.Logger.Error().Msgf("Error finding camera for path %s: %v", cameraPath, err)
		sendRTSPResponse(conn, 500, "Internal Server Error", refusal, "")
		return
	}

	if camera == nil {
		core.Logger.Error().Msgf("Camera not found for path %s", cameraPath)
		sendRTSPResponse(conn, 404, "Not Found", refusal, "")
		return
	}

	core.Logger.Debug().Msgf("New RTSP connection for camera: %s (%s)", camera.DeviceName, camera.DeviceID)

	// Create or get existing stream
	stream, err := s.getOrCreateStream(camera, streamResolution, user)
	if err != nil {
		core.Logger.Error().Err(err).Msgf("Failed to create stream for camera %s", camera.DeviceName)
		sendRTSPResponse(conn, 500, "Internal Server Error", refusal, "Failed to create stream")
		return
	}

	// Create RTSP client
	client := &RTSPClient{
		conn:                conn,
		reader:              reader,
		session:             session,
		cameraPath:          cameraPath,
		stream:              stream,
		transportMode:       TransportUDP, // Default to UDP
		videoRTPPort:        0,
		audioRTPPort:        0,
		backAudioRTPPort:    0,
		videoRTPChannel:     0,
		audioRTPChannel:     2,
		backAudioRTPChannel: 4,
		setupCount:          0,
	}

	// Add client to server and stream
	s.addClient(client)
	stream.AddClient(client)

	// Handle initial request
	s.handleRTSPMethod(client, request)

	// Handle further requests
	s.handleRTSPProtocol(client)
}

func (s *RTSPServer) findCamera(path string) (*storage.CameraInfo, *storage.UserSession, error) {
	cameras, err := s.storageManager.GetAllCameras()
	if err != nil {
		return nil, nil, err
	}

	// Find camera by RTSP path
	for _, camera := range cameras {
		if camera.RTSPPath == path {
			// Get user for this camera
			users, err := s.storageManager.ListUsers()
			if err != nil {
				continue
			}

			for _, user := range users {
				if user.UserKey == camera.UserKey {
					return &camera, &user, nil
				}
			}
		}
	}

	return nil, nil, nil
}

func (s *RTSPServer) getOrCreateStream(camera *storage.CameraInfo, streamResolution string, user *storage.UserSession) (*CameraStream, error) {
	s.mutex.Lock()
	defer s.mutex.Unlock()

	// Check if stream already exists
	streamId := fmt.Sprintf("%s-%s", camera.DeviceID, streamResolution)
	if stream, exists := s.streams[streamId]; exists {
		if stream.inUse() {
			core.Logger.Trace().Msgf("Reusing existing stream for camera: %s", camera.DeviceName)
			return stream, nil
		}
	}

	// Create new stream
	stream := NewCameraStream(camera, streamResolution, user, s.storageManager, s)

	// Setup bridge dependencies
	if s.MobileClient != nil {
		stream.webrtcBridge.SetMobileClient(s.MobileClient)
	}
	// The MQTT client is Tuya's broker and belongs to the cloud path alone. It
	// is fetched when that path is taken, not here: requiring it up front made
	// an unreachable broker enough to refuse a stream that never needed one.

	stream.attachBridgeErrorHandler()

	s.streams[streamId] = stream

	core.Logger.Debug().Msgf("Created new stream for camera: %s", camera.DeviceName)
	return stream, nil
}

// removeStream deletes stream from the server map only if it is still the
// registered instance for that streamId. A stale async cleanup must not remove
// a replacement CameraStream that reconnected under the same id.
func (s *RTSPServer) removeStream(stream *CameraStream) {
	if stream == nil {
		return
	}
	s.mutex.Lock()
	defer s.mutex.Unlock()

	if existing, exists := s.streams[stream.streamId]; exists && existing == stream {
		delete(s.streams, stream.streamId)
		core.Logger.Trace().Msgf("Removed stream %s from server map", stream.streamId)
	}
}

func (s *RTSPServer) addClient(client *RTSPClient) {
	s.mutex.Lock()
	defer s.mutex.Unlock()
	s.clients[client.session] = client
}

func (s *RTSPServer) removeClient(sessionID string) {
	s.mutex.Lock()
	defer s.mutex.Unlock()

	if client, exists := s.clients[sessionID]; exists {
		// Remove client from stream
		if client.stream != nil {
			client.stream.RemoveClient(sessionID)
		}

		client.conn.Close()
		delete(s.clients, sessionID)
	}
}

func (s *RTSPServer) printAvailableEndpoints() error {
	cameras, err := s.storageManager.GetAllCameras()
	if err != nil {
		return err
	}

	if len(cameras) == 0 {
		core.Logger.Warn().Msg("  No cameras available. Run 'cameras refresh' first.")
		return nil
	}

	for _, camera := range cameras {
		var skill *tuya.Skill
		if camera.Skill != "" {
			if err := json.Unmarshal([]byte(camera.Skill), &skill); err != nil {
				core.Logger.Debug().Err(err).Msgf("Could not parse skill for %s, assuming one resolution", camera.DeviceName)
			}
		}
		supportClarity := skill != nil && (skill.WebRTC&(1<<5)) != 0
		baseUrl := fmt.Sprintf("rtsp://localhost:%d%s", s.port, camera.RTSPPath)

		if supportClarity {
			core.Logger.Info().Msgf("  %s/hd (%s)", baseUrl, camera.DeviceName)
			core.Logger.Info().Msgf("  %s/sd (%s)", baseUrl, camera.DeviceName)
		} else {
			core.Logger.Info().Msgf("  %s (%s)", baseUrl, camera.DeviceName)
		}
	}

	return nil
}

func (s *RTSPServer) cleanupRoutine() {
	ticker := time.NewTicker(30 * time.Second)
	defer ticker.Stop()

	for {
		select {
		case <-s.ctx.Done():
			return
		case <-ticker.C:
			s.cleanupInactiveStreams()
		}
	}
}

// idleFor reports whether the stream has served nobody for at least d.
func (cs *CameraStream) idleFor(d time.Duration) bool {
	cs.mutex.RLock()
	defer cs.mutex.RUnlock()
	return len(cs.clients) == 0 && time.Since(cs.lastActivity) > d
}

func (cs *CameraStream) isActive() bool {
	cs.mutex.RLock()
	defer cs.mutex.RUnlock()
	return cs.active
}

// inUse reports whether the stream is running or on its way there.
func (cs *CameraStream) inUse() bool {
	cs.mutex.RLock()
	defer cs.mutex.RUnlock()
	return cs.active || cs.connecting
}

func (s *RTSPServer) cleanupInactiveStreams() {
	s.mutex.Lock()
	defer s.mutex.Unlock()

	for deviceID, stream := range s.streams {
		if stream.idleFor(5 * time.Minute) {
			core.Logger.Trace().Msgf("Cleaning up inactive stream for camera: %s", stream.camera.DeviceName)
			stream.Stop()
			delete(s.streams, deviceID)
		}
	}
}

func NewCameraStream(camera *storage.CameraInfo, resolution string, user *storage.UserSession, storageManager *storage.StorageManager, server *RTSPServer) *CameraStream {
	stream := &CameraStream{
		camera:        camera,
		resolution:    resolution,
		user:          user,
		clients:       make(map[string]*RTSPClient),
		active:        false,
		lastActivity:  time.Now(),
		shutdownDelay: 30 * time.Second,
		server:        server,
		streamId:      fmt.Sprintf("%s-%s", camera.DeviceID, resolution),
	}

	stream.talker = newTalker(camera.DeviceName, stream.openTalk)
	stream.webrtcBridge = NewWebRTCBridge(camera, resolution, user, storageManager)
	stream.webrtcBridge.rtpForwarder.OnBackchannelAudio = stream.onMicrophone

	return stream
}

func (cs *CameraStream) AddClient(client *RTSPClient) {
	cs.mutex.Lock()
	defer cs.mutex.Unlock()

	// Cancel any pending shutdown
	if cs.shutdownTimer != nil {
		cs.shutdownTimer.Stop()
		cs.shutdownTimer = nil
		core.Logger.Trace().Msgf("Cancelled pending shutdown for camera %s - new client connected", cs.camera.DeviceName)
	}

	cs.clients[client.session] = client
	cs.lastActivity = time.Now()

	// Start stream if not active and not already connecting
	if !cs.active && !cs.connecting {
		cs.connecting = true
		cs.startID++
		// Stop cancels a cloud bridge for good and clears its OnError. A client
		// reconnecting before the async removeStream lands (Scrypted does this
		// in milliseconds) gets this same stream, so it needs a fresh bridge.
		// Now rather than later: clients register with the bridge's forwarder.
		if cs.bridgeStarted {
			cs.replaceBridge()
			cs.bridgeStarted = false
		} else {
			cs.attachBridgeErrorHandler() // cleared when a local stream ended
		}
		if cs.startStreamOverride != nil {
			go cs.startStreamOverride()
		} else {
			go cs.startStream(cs.startID)
		}
	}
}

func (cs *CameraStream) RemoveClient(sessionID string) {
	cs.mutex.Lock()
	defer cs.mutex.Unlock()

	// Remove from RTP forwarder
	if cs.webrtcBridge != nil && cs.webrtcBridge.rtpForwarder != nil {
		cs.webrtcBridge.rtpForwarder.RemoveClient(sessionID)
	}

	delete(cs.clients, sessionID)
	cs.lastActivity = time.Now()

	// Schedule stream shutdown if no clients and stream is active
	if len(cs.clients) == 0 && cs.active {
		cs.scheduleShutdown()
	}
}

func (cs *CameraStream) Stop() {
	// Snapshot first: RemoveClient deletes from this map and takes the lock, so
	// ranging it directly races with a client connecting.
	cs.mutex.RLock()
	sessions := make([]string, 0, len(cs.clients))
	for sessionID := range cs.clients {
		sessions = append(sessions, sessionID)
	}
	cs.mutex.RUnlock()

	for _, sessionID := range sessions {
		cs.RemoveClient(sessionID)
	}

	// Stop the stream
	cs.stopStream()
}

// startStream brings the camera up on the first path that works: the local
// network, then the cloud. The two share nothing but the RTSP side. When
// neither works the clients are disconnected, so that they retry, and a retry
// starts with the local network again.
func (cs *CameraStream) startStream(id int) {
	lanErr := cs.startLAN(id)
	if lanErr == nil {
		return
	}
	core.Logger.Info().Err(lanErr).Msgf("No local stream for %s, trying the cloud", cs.camera.DeviceName)

	cloudErr := cs.startCloud(id)
	if cloudErr == nil {
		return
	}

	cs.mutex.RLock()
	current := cs.isCurrent(id)
	cs.mutex.RUnlock()
	if current {
		cs.handleBridgeError(fmt.Errorf("no stream: local: %w; cloud: %w", lanErr, cloudErr))
	}
}

// isCurrent reports whether start attempt id is still wanted. Callers must hold
// cs.mutex.
func (cs *CameraStream) isCurrent(id int) bool {
	return cs.connecting && cs.startID == id
}

// started marks the stream as running. Callers must hold cs.mutex.
func (cs *CameraStream) started() {
	cs.connecting = false
	cs.active = true
	if len(cs.clients) == 0 {
		// Everyone left while it was starting, and nobody will leave again to
		// trigger the shutdown.
		cs.scheduleShutdown()
	}
}

// startLAN streams over the local network. It needs no account, no data centre
// and no internet, and does not look at whether there is any. A nil result with
// the attempt no longer current means there is nothing left to start.
func (cs *CameraStream) startLAN(id int) error {
	cs.mutex.RLock()
	forwarder := cs.webrtcBridge.rtpForwarder
	cs.mutex.RUnlock()

	bridge := NewLANBridge(cs.camera, forwarder)
	if !bridge.Possible() {
		return errors.New("no local key and password stored for this camera")
	}
	core.Logger.Info().Msgf("Starting local stream for camera: %s", cs.camera.DeviceName)
	if err := cs.startAtBestClarity(bridge.Start); err != nil {
		return err
	}

	cs.mutex.Lock()
	defer cs.mutex.Unlock()
	if !cs.isCurrent(id) {
		bridge.Stop()
		return nil
	}
	core.Logger.Info().Msgf("Streaming %s over the local network", cs.camera.DeviceName)
	cs.lanBridge = bridge
	cs.started()
	bridge.Watch(func(err error) { cs.handleLANEnd(bridge, err) })
	return nil
}

// startAtBestClarity asks for HD unless the client chose /sd. 1080p has been seen
// to work on some models only, so a monitor that sends nothing at HD is asked
// once more at the standard quality.
func (cs *CameraStream) startAtBestClarity(start func(clarity uint32) error) error {
	_, standardOnly := cs.server.standardOnly.Load(cs.camera.DeviceID)
	if cs.resolution == "sd" || standardOnly {
		return start(lan.ClarityStandard)
	}

	err := start(lan.ClarityHD)
	if !errors.Is(err, lan.ErrNoMedia) {
		return err
	}
	core.Logger.Info().Msgf("%s sent nothing at HD, asking for the standard quality", cs.camera.DeviceName)
	if err := start(lan.ClarityStandard); err != nil {
		return err
	}
	cs.server.standardOnly.Store(cs.camera.DeviceID, true)
	return nil
}

// startCloud streams through Tuya. This is the only place a stream needs the
// internet, and it is reached only after startLAN failed.
func (cs *CameraStream) startCloud(id int) error {
	if !cs.hasCloud() {
		return errors.New("no cloud session configured")
	}

	cs.mutex.RLock()
	current := cs.isCurrent(id)
	cs.mutex.RUnlock()
	if !current {
		return nil
	}

	// Without the lock: an unreachable broker is retried for a good while.
	mqttClient, err := cs.server.mqttManager.GetClient(cs.camera.DeviceID)
	if err != nil {
		return fmt.Errorf("mqtt: %w", err)
	}

	cs.mutex.Lock()
	defer cs.mutex.Unlock()
	if !cs.isCurrent(id) {
		return nil
	}
	core.Logger.Info().Msgf("Starting cloud stream for camera: %s", cs.camera.DeviceName)
	cs.webrtcBridge.SetMobileClient(cs.server.MobileClient)
	cs.webrtcBridge.SetMQTTClient(mqttClient)
	cs.bridgeStarted = true
	if err := cs.webrtcBridge.Start(); err != nil {
		return err
	}
	cs.started()
	return nil
}

func (cs *CameraStream) stopStream() {
	cs.mutex.Lock()
	defer cs.mutex.Unlock()
	cs.stopStreamInternal()
}

// replaceBridge swaps in a fresh WebRTC bridge with the error handler
// attached. It does not reach the cloud; startCloud does that. Callers must
// hold cs.mutex.
func (cs *CameraStream) replaceBridge() {
	if cs.webrtcBridge != nil {
		cs.webrtcBridge.OnError = nil
		cs.webrtcBridge.Stop()
	}

	var storageManager *storage.StorageManager
	if cs.server != nil {
		storageManager = cs.server.storageManager
	}
	cs.webrtcBridge = NewWebRTCBridge(cs.camera, cs.resolution, cs.user, storageManager)
	cs.webrtcBridge.rtpForwarder.OnBackchannelAudio = cs.onMicrophone

	cs.attachBridgeErrorHandler()
}

// attachBridgeErrorHandler wires WebRTC OnError to handleBridgeError on the current bridge.
func (cs *CameraStream) attachBridgeErrorHandler() {
	if cs.webrtcBridge == nil {
		return
	}
	cs.webrtcBridge.OnError = func(err error) {
		cs.handleBridgeError(err)
	}
}

// handleLANEnd tears the stream down when its local session ended by itself.
// The clients reconnect, and that start tries the local network first again.
func (cs *CameraStream) handleLANEnd(bridge *LANBridge, err error) {
	cs.mutex.RLock()
	current := cs.lanBridge == bridge
	cs.mutex.RUnlock()
	if current {
		cs.handleBridgeError(fmt.Errorf("local stream: %w", err))
	}
}

// handleBridgeError tears down a failed session and force-closes RTSP clients
// so they reconnect against a fresh stream (required for persistent clients like Scrypted).
func (cs *CameraStream) handleBridgeError(err error) {
	cs.mutex.Lock()
	if cs.handlingError || (!cs.active && !cs.connecting) {
		cs.mutex.Unlock()
		return
	}
	cs.handlingError = true

	core.Logger.Error().Err(err).Msgf("Stream failed for camera %s", cs.camera.DeviceName)

	clients := make([]*RTSPClient, 0, len(cs.clients))
	for _, client := range cs.clients {
		clients = append(clients, client)
	}

	// Clear OnError before Stop so PeerConnection.Close cannot re-enter this path.
	if cs.webrtcBridge != nil {
		cs.webrtcBridge.OnError = nil
	}
	cs.stopStreamInternal()
	cs.handlingError = false
	cs.mutex.Unlock()

	for _, client := range clients {
		if client.conn != nil {
			_ = client.conn.Close()
		}
	}
}

func (cs *CameraStream) stopStreamInternal() {
	// Check if we should actually stop
	if !cs.active && !cs.connecting {
		return
	}

	wasActive := cs.active
	cs.active = false
	cs.connecting = false

	// Cancel any pending shutdown
	if cs.shutdownTimer != nil {
		cs.shutdownTimer.Stop()
		cs.shutdownTimer = nil
	}

	// Only log if we were actually active
	if wasActive {
		core.Logger.Info().Msgf("Stopping stream for camera: %s", cs.camera.DeviceName)
	}

	// While the session it runs on can still tell the monitor.
	cs.talker.stop()

	// Stop WebRTC bridge (sends SendDisconnect to clean device-side session)
	if cs.webrtcBridge != nil {
		cs.webrtcBridge.OnError = nil
		cs.webrtcBridge.Stop()
	}

	if cs.lanBridge != nil {
		cs.lanBridge.Stop()
		cs.lanBridge, cs.talkFailedOn = nil, nil
	}

	// MQTT client is NOT closed - kept alive for next stream (matches app behavior)

	// Remove from server map in a separate goroutine to avoid potential deadlock.
	// Pass the stream pointer so a stale cleanup cannot delete a replacement.
	go func() {
		if cs.server != nil {
			cs.server.removeStream(cs)
		}
	}()
}

func (cs *CameraStream) scheduleShutdown() {
	// Don't schedule if we're not active
	if !cs.active {
		return
	}

	// Cancel any existing timer
	if cs.shutdownTimer != nil {
		cs.shutdownTimer.Stop()
	}

	core.Logger.Trace().Msgf("Scheduling shutdown for camera %s in %v", cs.camera.DeviceName, cs.shutdownDelay)

	cs.shutdownTimer = time.AfterFunc(cs.shutdownDelay, func() {
		cs.mutex.Lock()
		defer cs.mutex.Unlock()

		// Double-check no clients connected during the delay and stream is still active
		if len(cs.clients) == 0 && cs.active {
			core.Logger.Info().Msgf("Executing delayed shutdown for camera %s", cs.camera.DeviceName)
			cs.stopStreamInternal()
		}

		cs.shutdownTimer = nil
	})
}
