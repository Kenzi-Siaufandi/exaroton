package exaroton

import (
	"context"
	"crypto/tls"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/gorilla/websocket"
)

// Websocket keepalive and limits.
const (
	wsWriteWait  = 10 * time.Second
	wsPongWait   = 60 * time.Second
	wsPingPeriod = 30 * time.Second
	wsReadLimit  = 1 << 20 // 1 MiB per message
	// defaultSendTimeout bounds Send when the caller's context has no
	// deadline, so Send(context.Background()) cannot block forever waiting
	// for the ready signal.
	defaultSendTimeout = 30 * time.Second
)

// Session represents a websocket session to the server.
//
// Delivery semantics: all channels are buffered and sends are non-blocking.
// If a consumer falls behind, messages are dropped (drop-on-full) rather than
// blocking the read loop. There is no automatic reconnect: when the connection
// closes, channels are closed and the caller must call OpenWebSocket again.
// Session owns the channels: callers must not close or replace them.
type Session struct {
	conn *websocket.Conn

	StatusChan             chan *Server
	ConsoleChan            chan string
	TickChan               chan float64
	StatsChan              chan *Stats
	HeapChan               chan int64
	ManagementResponseChan chan *ManagementResponse
	ManagementNotifyChan   chan *ManagementNotification
	ErrorChan              chan error

	done      chan struct{}
	closeOnce sync.Once
	writeGate chan struct{} // A single writer; acquisition can be cancelled.

	// pingWG tracks pingLoop so listen can wait for it before closing
	// channels.
	pingWG sync.WaitGroup

	// channelsMu guards ErrorChan sends against closeChannels.
	channelsMu     sync.Mutex
	channelsClosed bool

	readyChan chan struct{}
	readyOnce sync.Once

	// sendTimeout bounds Send and the full management request/response cycle
	// when the caller's context carries no deadline.
	sendTimeout time.Duration

	// Do not touch this without locking the mutex
	streamMu sync.Mutex
	streams  map[string]*wsStreamState

	// Do not touch this without locking the mutex
	pendingMu       sync.Mutex
	pendingRequests map[string]chan *ManagementResponse

	// server anchors REST version checks for gated streams (tick 1.16+,
	// management 1.21.9+). version caches Software.Version after the first
	// lookup. Access version fields with versionMu.
	server    *ServerRef
	versionMu sync.Mutex
	version   string
	versionOK bool
}

// wsStreamState preserves waiting channels across stop/start cycles. A local
// stop suppresses late started acknowledgements until the next start request.
type wsStreamState struct {
	ready   chan struct{}
	stopped bool
}

type wsEnvelope struct {
	Stream string          `json:"stream"`
	Type   string          `json:"type"`
	Data   json.RawMessage `json:"data,omitempty"`
}

// WebSocketError is an API error returned by a WebSocket management request.
// Use errors.As to inspect Code and Message.
type WebSocketError struct {
	Code    int    `json:"code"`
	Message string `json:"message"`
}

func (e *WebSocketError) Error() string {
	if e == nil {
		return "websocket error: <nil>"
	}
	return fmt.Sprintf("websocket error (%d): %s", e.Code, e.Message)
}

type wsTickPayload struct {
	Tick float64 `json:"averageTickTime"`
}

type wsHeapPayload struct {
	Usage int64 `json:"usage"`
}

// OpenWebSocket opens a new websocket session to the server.
func (s *ServerRef) OpenWebSocket(ctx context.Context) (*Session, error) {
	if err := s.validate(); err != nil {
		return nil, err
	}
	wsURL, err := s.websocketURL()
	if err != nil {
		return nil, err
	}

	headers := http.Header{}
	headers.Add("Authorization", "Bearer "+s.client.token)
	headers.Add("User-Agent", s.client.userAgentOrDefault())

	dialer := s.client.websocketDialer()
	conn, _, err := dialer.DialContext(ctx, wsURL, headers)
	if err != nil {
		return nil, err
	}

	conn.SetReadLimit(wsReadLimit)
	if err := conn.SetReadDeadline(time.Now().Add(wsPongWait)); err != nil {
		// No session goroutines exist yet; close the unusable connection here.
		_ = conn.Close()
		return nil, fmt.Errorf("set websocket read deadline: %w", err)
	}
	conn.SetPongHandler(func(string) error {
		return conn.SetReadDeadline(time.Now().Add(wsPongWait))
	})

	session := &Session{
		conn:                   conn,
		StatusChan:             make(chan *Server, 10),
		ConsoleChan:            make(chan string, 150),
		TickChan:               make(chan float64, 10),
		StatsChan:              make(chan *Stats, 10),
		HeapChan:               make(chan int64, 10),
		ManagementResponseChan: make(chan *ManagementResponse, 10),
		ManagementNotifyChan:   make(chan *ManagementNotification, 10),
		ErrorChan:              make(chan error, 10),
		done:                   make(chan struct{}),
		readyChan:              make(chan struct{}),
		writeGate:              make(chan struct{}, 1),
		sendTimeout:            defaultSendTimeout,
		streams:                make(map[string]*wsStreamState),
		pendingRequests:        make(map[string]chan *ManagementResponse),
		server:                 s,
	}

	session.pingWG.Add(1)
	go session.listen()
	go func() {
		defer session.pingWG.Done()
		session.pingLoop()
	}()

	return session, nil
}

// websocketDialer shares the connection settings that have equivalents in
// Gorilla. Arbitrary RoundTrippers cannot execute an upgraded connection and
// are intentionally not invoked. Never mutate DefaultDialer or the transport.
func (c *Client) websocketDialer() websocket.Dialer {
	dialer := *websocket.DefaultDialer
	transport := c.httpClient.Transport
	if transport == nil {
		transport = http.DefaultTransport
	}
	if t, ok := transport.(*http.Transport); ok && t != nil {
		dialer.Proxy = t.Proxy
		dialer.NetDialContext = t.DialContext
		dialer.NetDial = t.Dial
		// Gorilla performs its own TLS handshake, including through proxies.
		// Transport's already-TLS dial hooks cannot safely be reused here.
		dialer.NetDialTLSContext = nil
		if t.TLSClientConfig != nil {
			dialer.TLSClientConfig = t.TLSClientConfig.Clone()
		} else {
			dialer.TLSClientConfig = &tls.Config{}
		}
		// The upgrade is HTTP/1.1 even when REST has configured HTTP/2 ALPN.
		dialer.TLSClientConfig.NextProtos = []string{"http/1.1"}
		if t.TLSHandshakeTimeout > 0 {
			dialer.HandshakeTimeout = t.TLSHandshakeTimeout
		}
	}
	return dialer
}

// websocketURL derives the websocket endpoint from the client's baseURL,
// so custom baseURLs (tests, proxies) work. https->wss, http->ws.
func (s *ServerRef) websocketURL() (string, error) {
	base := s.client.baseURL
	if base == "" {
		base = "https://api.exaroton.com/v1/"
	}
	u, err := url.Parse(base)
	if err != nil {
		return "", fmt.Errorf("invalid baseURL: %w", err)
	}
	switch u.Scheme {
	case "https":
		u.Scheme = "wss"
	case "http":
		u.Scheme = "ws"
	case "wss", "ws":
	default:
		return "", fmt.Errorf("unsupported baseURL scheme %q", u.Scheme)
	}
	u.Path = strings.TrimSuffix(u.Path, "/") + "/servers/" + url.PathEscape(s.serverID) + "/websocket"
	u.RawQuery = ""
	u.Fragment = ""
	return u.String(), nil
}

// serverSoftwareVersion returns the cached server software version
// (e.g. "1.21.9"), fetching it via REST once. The second return value is
// false when the version is unknown (no server ref, fetch error, or empty
// version); callers fail open in that case.
func (s *Session) serverSoftwareVersion(ctx context.Context) (string, bool) {
	s.versionMu.Lock()
	if s.versionOK {
		v := s.version
		s.versionMu.Unlock()
		return v, v != ""
	}
	s.versionMu.Unlock()

	if s.server == nil {
		return "", false
	}
	info, err := s.server.GetServer(ctx)
	if err != nil || info == nil {
		return "", false
	}
	v := info.Software.Version

	s.versionMu.Lock()
	s.version = v
	s.versionOK = true
	s.versionMu.Unlock()
	return v, v != ""
}

// requireMinVersion ensures the server software is at least major.minor.patch
// (e.g. tick needs 1.16.0, management needs 1.21.9). It fails open when the
// version is unknown so REST outages or unparseable versions never block a
// stream the server might support.
func (s *Session) requireMinVersion(ctx context.Context, major, minor, patch int, stream string) error {
	v, ok := s.serverSoftwareVersion(ctx)
	if !ok {
		return nil
	}
	gotMajor, gotMinor, gotPatch, ok := parseMinecraftVersion(v)
	if !ok {
		return nil
	}
	if gotMajor != major {
		if gotMajor < major {
			return fmt.Errorf("%s stream requires Minecraft %d.%d.%d+, server is %s", stream, major, minor, patch, v)
		}
		return nil
	}
	if gotMinor != minor {
		if gotMinor < minor {
			return fmt.Errorf("%s stream requires Minecraft %d.%d.%d+, server is %s", stream, major, minor, patch, v)
		}
		return nil
	}
	if gotPatch < patch {
		return fmt.Errorf("%s stream requires Minecraft %d.%d.%d+, server is %s", stream, major, minor, patch, v)
	}
	return nil
}

// parseMinecraftVersion parses leading "major.minor[.patch]" numbers from a
// software version string, tolerating suffixes like "-pre1" or "+build".
func parseMinecraftVersion(v string) (major, minor, patch int, ok bool) {
	v = strings.TrimSpace(v)
	if v == "" {
		return 0, 0, 0, false
	}
	if i := strings.IndexAny(v, "-+_ "); i >= 0 {
		v = v[:i]
	}
	parts := strings.Split(v, ".")
	if len(parts) < 2 {
		return 0, 0, 0, false
	}
	var nums []int
	for _, p := range parts {
		if p == "" {
			return 0, 0, 0, false
		}
		n, err := strconv.Atoi(p)
		if err != nil || n < 0 {
			return 0, 0, 0, false
		}
		nums = append(nums, n)
		if len(nums) == 3 {
			break
		}
	}
	for len(nums) < 3 {
		nums = append(nums, 0)
	}
	return nums[0], nums[1], nums[2], true
}

func (s *Session) listen() {
	defer func() {
		_ = s.shutdown(false)
		// pingLoop may still call sendError; wait for it to exit before
		// closing the channels.
		s.pingWG.Wait()
		s.closeChannels()
	}()

	for {
		select {
		case <-s.done:
			return
		default:
		}

		var msg wsEnvelope
		err := s.conn.ReadJSON(&msg)
		if err != nil {
			if !websocket.IsCloseError(err, websocket.CloseNormalClosure, websocket.CloseGoingAway) {
				select {
				case <-s.done:
				default:
					s.sendError(err)
				}
			}
			return
		}
		if err := s.conn.SetReadDeadline(time.Now().Add(wsPongWait)); err != nil {
			s.sendError(fmt.Errorf("set websocket read deadline: %w", err))
			return
		}

		s.routeMessage(msg)
	}
}

func (s *Session) pingLoop() {
	ticker := time.NewTicker(wsPingPeriod)
	defer ticker.Stop()
	for {
		select {
		case <-s.done:
			return
		case <-ticker.C:
			if err := s.sendPing(); err != nil {
				return
			}
		}
	}
}

func (s *Session) sendPing() error {
	select {
	case <-s.done:
		return fmt.Errorf("session closed")
	default:
	}
	// Control writes bypass the application writer gate. Gorilla's internal
	// writer lock and the network write are both bounded by this deadline.
	err := s.conn.WriteControl(websocket.PingMessage, nil, time.Now().Add(wsWriteWait))
	if err != nil {
		s.sendError(err)
		// shutdown does not wait for pingWG; it is safe in pingLoop itself.
		_ = s.shutdown(false)
	}
	return err
}

func (s *Session) closeChannels() {
	s.channelsMu.Lock()
	defer s.channelsMu.Unlock()
	if s.channelsClosed {
		return
	}
	s.channelsClosed = true

	// Only listen closes these channels. The guard above prevents repeat
	// cleanup; nil checks also support partially initialized internal sessions.
	if s.StatusChan != nil {
		close(s.StatusChan)
	}
	if s.ConsoleChan != nil {
		close(s.ConsoleChan)
	}
	if s.TickChan != nil {
		close(s.TickChan)
	}
	if s.StatsChan != nil {
		close(s.StatsChan)
	}
	if s.HeapChan != nil {
		close(s.HeapChan)
	}
	if s.ManagementResponseChan != nil {
		close(s.ManagementResponseChan)
	}
	if s.ManagementNotifyChan != nil {
		close(s.ManagementNotifyChan)
	}
	if s.ErrorChan != nil {
		close(s.ErrorChan)
	}
}

func (s *Session) decodeMessage(msg wsEnvelope, target any) bool {
	if err := json.Unmarshal(msg.Data, target); err != nil {
		s.sendError(fmt.Errorf("decode %s %s payload: %w", msg.Stream, msg.Type, err))
		return false
	}
	return true
}

func (s *Session) routeMessage(msg wsEnvelope) {
	switch msg.Type {
	case "ready":
		s.readyOnce.Do(func() {
			close(s.readyChan)
		})
		return
	case "started":
		s.streamMu.Lock()
		state := s.streamStateLocked(msg.Stream)
		if !state.stopped {
			select {
			case <-state.ready:
			default:
				close(state.ready)
			}
		}
		s.streamMu.Unlock()
		return
	case "connected", "keep-alive":
		return
	case "disconnected":
		reason := string(msg.Data)
		s.sendError(fmt.Errorf("connection disconnected: %s", reason))
		_ = s.shutdown(false)
		return
	case "stopped":
		s.markStreamStopped(msg.Stream)
		return
	case "error":
		// Not specified by the public stream protocol. Surface the raw payload
		// rather than guessing that it shares the management error schema.
		s.sendError(fmt.Errorf("websocket %s error: %s", msg.Stream, msg.Data))
		return
	}

	switch msg.Stream {
	case "status":
		if msg.Type == "status" {
			var server Server
			if s.decodeMessage(msg, &server) {
				select {
				case s.StatusChan <- &server:
				default:
				}
			}
		}

	case "console":
		if msg.Type == "line" {
			var line string
			if s.decodeMessage(msg, &line) {

				select {
				case s.ConsoleChan <- line:
				default:
				}
			}
		}

	case "tick":
		if msg.Type == "tick" {
			var tick wsTickPayload
			if s.decodeMessage(msg, &tick) {
				select {
				case s.TickChan <- tick.Tick:
				default:
				}
			}
		}

	case "stats":
		if msg.Type == "stats" {
			var stats Stats
			if s.decodeMessage(msg, &stats) {
				select {
				case s.StatsChan <- &stats:
				default:
				}
			}
		}

	case "heap":
		if msg.Type != "heap" {
			return
		}
		var heap wsHeapPayload
		if s.decodeMessage(msg, &heap) {
			select {
			case s.HeapChan <- heap.Usage:
			default:
			}
		}
	case "management":
		switch msg.Type {
		case "response":
			var response ManagementResponse
			if !s.decodeMessage(msg, &response) {
				return
			}

			s.pendingMu.Lock()
			ch, found := s.pendingRequests[response.ID]
			s.pendingMu.Unlock()

			if found {
				select {
				case ch <- &response:
				default:
				}
			} else {
				select {
				case s.ManagementResponseChan <- &response:
				default:
				}
			}
		case "notification":
			var notification ManagementNotification
			if s.decodeMessage(msg, &notification) {
				select {
				case s.ManagementNotifyChan <- &notification:
				default:
				}
			}
		}
	}
}

// streamStateLocked returns the shared state; the caller must hold streamMu.
func (s *Session) streamStateLocked(name string) *wsStreamState {
	if s.streams == nil {
		s.streams = make(map[string]*wsStreamState)
	}
	state := s.streams[name]
	if state == nil {
		state = &wsStreamState{ready: make(chan struct{})}
		s.streams[name] = state
	}
	return state
}

func (s *Session) markStreamStopped(streamName string) {
	s.streamMu.Lock()
	defer s.streamMu.Unlock()

	state := s.streamStateLocked(streamName)
	state.stopped = true
	// Preserve an unstarted channel: waiters may already hold it.
	select {
	case <-state.ready:
		state.ready = make(chan struct{})
	default:
	}
}

func (s *Session) waitForStream(ctx context.Context, channel string) error {
	s.streamMu.Lock()
	ch := s.streamStateLocked(channel).ready
	s.streamMu.Unlock()

	select {
	case <-ch:
		return nil
	case <-ctx.Done():
		return fmt.Errorf("timeout waiting for stream %s: %w", channel, ctx.Err())
	case <-s.done:
		return fmt.Errorf("session closed while waiting for stream %s (the server might be offline)", channel)
	}
}

func (s *Session) withSendTimeout(ctx context.Context) (context.Context, context.CancelFunc) {
	if _, ok := ctx.Deadline(); ok {
		return ctx, func() {}
	}
	timeout := s.sendTimeout
	if timeout <= 0 {
		timeout = defaultSendTimeout
	}
	return context.WithTimeout(ctx, timeout)
}

// Send writes a message after the ready signal. Management requests wait for their stream; writes have a deadline.
// When ctx carries no deadline, a session-level timeout (30s by default)
// applies so the ready/stream waits cannot block forever.
func (s *Session) Send(ctx context.Context, v any) error {
	ctx, cancel := s.withSendTimeout(ctx)
	defer cancel()
	if err := ctx.Err(); err != nil {
		return fmt.Errorf("cannot send message: %w", err)
	}

	// Fast-fail on a closed session: when done and readyChan are both closed,
	// select picks a ready case pseudo-randomly and could bypass the check.
	select {
	case <-s.done:
		return fmt.Errorf("cannot send message: session is closed (the server might be offline)")
	default:
	}

	select {
	case <-s.readyChan:
	case <-s.done:
		return fmt.Errorf("cannot send message: session is closed (the server might be offline)")
	case <-ctx.Done():
		return fmt.Errorf("cannot send message: %w", ctx.Err())
	}

	env, isEnvelope := v.(wsEnvelope)
	needsStream := isEnvelope && env.Stream != "" && env.Type != "start" && env.Type != "stop"
	for {
		if needsStream {
			if err := s.waitForStream(ctx, env.Stream); err != nil {
				return err
			}
		}
		select {
		case s.writeGate <- struct{}{}:
		case <-ctx.Done():
			return fmt.Errorf("cannot send message: %w", ctx.Err())
		case <-s.done:
			return fmt.Errorf("cannot send message: session is closed")
		}
		if needsStream {
			// A stop may have overtaken us while we waited for the writer.
			// Release the writer before waiting again so a start can proceed.
			s.streamMu.Lock()
			state := s.streamStateLocked(env.Stream)
			ready := false
			select {
			case <-state.ready:
				ready = !state.stopped
			default:
			}
			s.streamMu.Unlock()
			if !ready {
				<-s.writeGate
				continue
			}
		}
		break
	}
	defer func() { <-s.writeGate }()

	if err := ctx.Err(); err != nil {
		return fmt.Errorf("cannot send message: %w", err)
	}
	select {
	case <-s.done:
		return fmt.Errorf("cannot send message: session is closed")
	default:
	}
	// Marshal before changing stream state: an encoding failure sends nothing
	// and must not invalidate an otherwise healthy subscription.
	data, err := json.Marshal(v)
	if err != nil {
		return err
	}
	if err := ctx.Err(); err != nil {
		return fmt.Errorf("cannot send message: %w", err)
	}
	select {
	case <-s.done:
		return fmt.Errorf("cannot send message: session is closed")
	default:
	}
	deadline := time.Now().Add(wsWriteWait)
	if d, ok := ctx.Deadline(); ok && d.Before(deadline) {
		deadline = d
	}
	if err := s.conn.SetWriteDeadline(deadline); err != nil {
		return fmt.Errorf("set websocket write deadline: %w", err)
	}
	if isEnvelope && env.Stream != "" {
		switch env.Type {
		case "stop":
			// Serialize local starts/stops with the writer, but never hold the
			// state mutex across I/O. Late started events are ignored until start.
			s.markStreamStopped(env.Stream)
		case "start":
			s.streamMu.Lock()
			s.streamStateLocked(env.Stream).stopped = false
			s.streamMu.Unlock()
		}
	}
	if err := s.conn.WriteMessage(websocket.TextMessage, data); err != nil {
		// A failed frame write leaves Gorilla's connection unusable. Closing
		// also releases all stream/request waiters; no state rollback is safe.
		_ = s.shutdown(false)
		return err
	}
	return nil
}

func (s *Session) sendError(err error) {
	s.channelsMu.Lock()
	defer s.channelsMu.Unlock()
	if s.channelsClosed {
		return
	}
	select {
	case <-s.done:
		return
	default:
	}
	select {
	case s.ErrorChan <- err:
	default:
	}
}

// Close shuts the session down. It attempts a close control frame for at most
// 100ms, then closes the socket; listen closes the session channels. It is
// idempotent and never waits for the application writer gate.
func (s *Session) Close() error {
	return s.shutdown(true)
}

func (s *Session) shutdown(graceful bool) error {
	first := false
	// Keep the Once callback non-blocking: listen and failed keepalives must
	// be able to close the socket even while Close attempts its control frame.
	s.closeOnce.Do(func() {
		close(s.done)
		first = true
	})
	if graceful && !first {
		return nil
	}
	if graceful {
		defer s.conn.Close()
		// WriteControl is safe alongside a data writer. Its deadline also
		// bounds waiting for Gorilla's internal writer lock.
		return s.conn.WriteControl(websocket.CloseMessage,
			websocket.FormatCloseMessage(websocket.CloseNormalClosure, ""),
			time.Now().Add(100*time.Millisecond))
	}
	return s.conn.Close()
}
