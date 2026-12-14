package executor

import (
	"bytes"
	"context"
	"fmt"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/MoeForge/moego/ojson"
	"github.com/gorilla/websocket"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/runtime/executor/helps"
	cliproxyauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	cliproxyexecutor "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
	log "github.com/sirupsen/logrus"
)

type codexWebsocketSessionStore struct {
	mu       sync.Mutex
	sessions map[string]*codexWebsocketSession
}

var globalCodexWebsocketSessionStore = &codexWebsocketSessionStore{
	sessions: make(map[string]*codexWebsocketSession),
}

type websocketConnectionCloser struct {
	conn *websocket.Conn
	once sync.Once
	err  error
}

func newWebsocketConnectionCloser(conn *websocket.Conn) *websocketConnectionCloser {
	if conn == nil {
		return nil
	}
	return &websocketConnectionCloser{conn: conn}
}

func (c *websocketConnectionCloser) Close() error {
	if c == nil || c.conn == nil {
		return nil
	}
	c.once.Do(func() {
		c.err = c.conn.Close()
	})
	return c.err
}

type codexWebsocketSession struct {
	sessionInstructions helps.CodexInstructionChain
	sessionID           string
	ephemeral           bool

	reqMu sync.Mutex

	connMu sync.Mutex
	// recoverTransport (under connMu): the current turn belongs to a downstream websocket,
	// so a transport loss ends the turn but not the downstream socket.
	recoverTransport         bool
	turnContext              context.Context // attempt context of the current turn
	conn                     *websocket.Conn
	connCloser               *websocketConnectionCloser
	connGen                  uint64
	connKey                  codexWebsocketConnectionKey
	connSessionHeader        string
	proxyURL                 string
	wsURL                    string
	authID                   string
	multiAgentV2OptimizedGen uint64
	closed                   bool
	lifecycleBindMu          sync.Mutex
	lifecycle                cliproxyexecutor.ExecutionLifecycle
	lifecycleModel           string
	lifecycleGen             uint64
	connCfg                  *config.Config
	hasConnCfg               bool
	useSIWC                  bool

	writeMu sync.Mutex

	activeMu     sync.Mutex
	active       codexWebsocketActive
	terminalConn *websocket.Conn
	terminalErr  error

	responseStateConn *websocket.Conn
	// Presence marks a terminal response; the value is its optional effort update.
	terminalResponseIDs map[string]string
	// activeResponseID is the newest response known to run, or to have run,
	// on responseStateConn. The read loop sets it on response.created and on
	// the terminal event of that same response, before the payload is
	// delivered downstream. activeResponseTerminal then tells an interrupt
	// snapshot that the turn already ended even while its read channel is
	// still awaiting teardown. A duplex socket may also reject a queued
	// create while another response runs; only the matching id ends the
	// active response. An empty id means no response.created was seen yet.
	activeResponseID       string
	activeResponseTerminal bool
	duplexPendingCreates   int
	duplexUnackSteers      int
	duplexAcceptedSteers   map[string]codexDuplexAcceptedSteer
	duplexWaitingParent    string

	readerConn *websocket.Conn
	readerGen  uint64

	upstreamDisconnectOnce    sync.Once
	upstreamDisconnectCh      chan error
	upstreamDisconnectErrMu   sync.RWMutex
	upstreamDisconnectErrConn *websocket.Conn
	upstreamDisconnectErr     error

	lastEventMu   sync.Mutex
	lastEventConn *websocket.Conn
	lastEventType string
}

type codexDuplexAcceptedSteer struct {
	parent      string
	successorID string
}

type codexWebsocketRead struct {
	connection codexWebsocketConnectionRef
	conn       *websocket.Conn
	msgType    int
	payload    []byte
	err        error
}

func (s *codexWebsocketSession) hasActiveTurnLocked(conn *websocket.Conn) bool {
	if s.active.connection.conn != conn || s.active.ch == nil {
		return false
	}
	if !s.activeResponseTerminal {
		return true
	}
	if s.duplexPendingCreates > 0 || s.duplexUnackSteers > 0 {
		return true
	}
	for _, accepted := range s.duplexAcceptedSteers {
		if accepted.successorID == "" && accepted.parent != s.duplexWaitingParent {
			return true
		}
	}
	return false
}

func (s *codexWebsocketSession) hasActiveTurn(conn *websocket.Conn) bool {
	if s == nil || conn == nil {
		return false
	}
	s.activeMu.Lock()
	defer s.activeMu.Unlock()
	return s.hasActiveTurnLocked(conn)
}

func (s *codexWebsocketSession) beginDuplexCreate(conn *websocket.Conn) bool {
	if s == nil || conn == nil {
		return true
	}
	s.activeMu.Lock()
	wasActive := s.hasActiveTurnLocked(conn)
	if s.active.connection.conn == conn && s.active.ch != nil {
		s.duplexPendingCreates++
	}
	s.activeMu.Unlock()
	return wasActive
}

func (s *codexWebsocketSession) beginDuplexSteer(conn *websocket.Conn) bool {
	if s == nil || conn == nil {
		return true
	}
	s.activeMu.Lock()
	wasActive := s.hasActiveTurnLocked(conn)
	if s.active.connection.conn == conn && s.active.ch != nil {
		s.duplexUnackSteers++
	}
	s.activeMu.Unlock()
	return wasActive
}

func (s *codexWebsocketSession) clearDuplexWaitingParent(conn *websocket.Conn) {
	if s == nil || conn == nil {
		return
	}
	s.activeMu.Lock()
	if s.active.connection.conn == conn && s.active.ch != nil {
		s.duplexWaitingParent = ""
	}
	s.activeMu.Unlock()
}

// The caller holds activeMu. A new activation or a cleared connection starts
// without inherited duplex turn state.
func (s *codexWebsocketSession) resetDuplexStateLocked() {
	s.duplexPendingCreates = 0
	s.duplexUnackSteers = 0
	s.duplexAcceptedSteers = nil
	s.duplexWaitingParent = ""
}

func (s *codexWebsocketSession) resetTerminalError(conn *websocket.Conn) {
	if s == nil || conn == nil {
		return
	}
	s.activeMu.Lock()
	s.terminalConn = conn
	s.terminalErr = nil
	if s.responseStateConn != conn {
		s.responseStateConn = conn
		s.terminalResponseIDs = make(map[string]string)
	}
	s.activeMu.Unlock()
}

func (s *codexWebsocketSession) markTerminalError(conn *websocket.Conn, err error) bool {
	if s == nil || conn == nil || err == nil {
		return false
	}
	s.connMu.Lock()
	if s.conn != conn {
		s.connMu.Unlock()
		return false
	}
	s.activeMu.Lock()
	s.terminalConn = conn
	s.terminalErr = err
	s.activeMu.Unlock()
	s.connMu.Unlock()
	return true
}

const codexWebsocketWriteChunkSize = 32 * 1024

var (
	testWebsocketWritePayloadHook func(conn *websocket.Conn)
	testWebsocketWriteChunkHook   func(chunkIndex int, totalChunks int)
)

func (s *codexWebsocketSession) writeMessage(conn *websocket.Conn, msgType int, payload []byte) error {
	if s == nil {
		return fmt.Errorf("codex websockets executor: session is nil")
	}
	if conn == nil {
		return fmt.Errorf("codex websockets executor: websocket conn is nil")
	}
	s.writeMu.Lock()
	defer s.writeMu.Unlock()
	if testWebsocketWritePayloadHook != nil {
		testWebsocketWritePayloadHook(conn)
	}
	if len(payload) <= codexWebsocketWriteChunkSize {
		return conn.WriteMessage(msgType, payload)
	}
	w, errNext := conn.NextWriter(msgType)
	if errNext != nil {
		return errNext
	}
	totalChunks := (len(payload) + codexWebsocketWriteChunkSize - 1) / codexWebsocketWriteChunkSize
	for i := 0; i < len(payload); i += codexWebsocketWriteChunkSize {
		end := i + codexWebsocketWriteChunkSize
		if end > len(payload) {
			end = len(payload)
		}
		chunkIdx := i / codexWebsocketWriteChunkSize
		if testWebsocketWriteChunkHook != nil {
			testWebsocketWriteChunkHook(chunkIdx, totalChunks)
		}
		if _, errWrite := w.Write(payload[i:end]); errWrite != nil {
			_ = w.Close()
			return errWrite
		}
	}
	return w.Close()
}

func (s *codexWebsocketSession) setMultiAgentV2Optimized(connection codexWebsocketConnectionRef, optimized bool) {
	if s == nil || connection.conn == nil {
		return
	}
	s.connMu.Lock()
	if s.conn == connection.conn && s.connGen == connection.generation {
		if optimized {
			s.multiAgentV2OptimizedGen = connection.generation
		} else {
			s.multiAgentV2OptimizedGen = 0
		}
	}
	s.connMu.Unlock()
}

func (s *codexWebsocketSession) isMultiAgentV2Optimized(connection codexWebsocketConnectionRef) bool {
	if s == nil || connection.conn == nil {
		return false
	}
	s.connMu.Lock()
	defer s.connMu.Unlock()
	return s.conn == connection.conn && s.connGen == connection.generation && s.multiAgentV2OptimizedGen == connection.generation
}

// sendTerminalWebsocketRead reports whether it invalidated a full channel's connection before waiting.
func sendTerminalWebsocketRead(ch chan<- codexWebsocketRead, done <-chan struct{}, event codexWebsocketRead, invalidate func()) bool {
	select {
	case ch <- event:
		return false
	case <-done:
		return false
	default:
	}

	invalidated := invalidate != nil
	if invalidated {
		invalidate()
	}
	select {
	case ch <- event:
	case <-done:
	}
	return invalidated
}

func (s *codexWebsocketSession) parentEffort(id string) string {
	if s == nil || id == "" {
		return ""
	}
	s.activeMu.Lock()
	defer s.activeMu.Unlock()
	return s.terminalResponseIDs[id]
}

func (s *codexWebsocketSession) inheritEffort(reporter *helps.UsageReporter, body []byte) string {
	parent := strings.TrimSpace(ojson.GetBytesNoCopy(body, "previous_response_id").String())
	return reporter.InheritCodexEffort(s.parentEffort(parent))
}

func (s *codexWebsocketSession) rememberEffort(payload []byte, update string) {
	if s == nil || update == "" {
		return
	}
	id := ojson.GetBytesNoCopy(payload, "response.id").String()
	s.activeMu.Lock()
	// Only the read loop can mark a response terminal. Do not retain the event buffer.
	if _, terminal := s.terminalResponseIDs[id]; terminal {
		s.terminalResponseIDs[strings.Clone(id)] = update
	}
	s.activeMu.Unlock()
}

func (s *codexWebsocketSession) configureConn(conn *websocket.Conn) {
	if s == nil || conn == nil {
		return
	}
	s.resetTerminalError(conn)
	s.resetUpstreamDisconnectError(conn)
	conn.SetPingHandler(func(appData string) error {
		sessionID := ""
		if s != nil {
			sessionID = s.sessionID
		}
		sessionKind := sessionObjectKind(s)
		log.Debugf("codex websockets: upstream ping received session=%s session_object=%s ping_bytes=%d", sessionID, sessionKind, len(appData))
		log.Debugf("codex websockets: upstream pong write started session=%s session_object=%s", sessionID, sessionKind)
		if s.hasActiveTurn(conn) {
			extendCodexWebsocketReadDeadline(conn)
		}
		start := time.Now()
		// Gorilla websocket allows concurrent WriteControl with WriteMessage.
		// Avoid writeMu here so keepalive pongs are not starved by long payload writes.
		errPong := conn.WriteControl(websocket.PongMessage, []byte(appData), time.Now().Add(10*time.Second))
		if errPong != nil {
			log.Warnf("codex websockets: upstream pong write failed session=%s session_object=%s duration=%v err=%v", sessionID, sessionKind, time.Since(start), errPong)
		} else {
			log.Debugf("codex websockets: upstream pong replied session=%s session_object=%s duration=%v", sessionID, sessionKind, time.Since(start))
		}
		return errPong
	})
	conn.SetPongHandler(func(string) error {
		if s.hasActiveTurn(conn) {
			extendCodexWebsocketReadDeadline(conn)
		}
		return nil
	})
	defaultCloseHandler := conn.CloseHandler()
	conn.SetCloseHandler(func(code int, text string) error {
		s.setUpstreamDisconnectError(conn, &websocket.CloseError{Code: code, Text: text})
		return defaultCloseHandler(code, text)
	})
}

func (s *codexWebsocketSession) bindExecutionLifecycle(opts cliproxyexecutor.Options, conn *websocket.Conn, closer *websocketConnectionCloser, model string) error {
	if closer == nil && conn != nil {
		closer = newWebsocketConnectionCloser(conn)
	}
	if closer == nil {
		return fmt.Errorf("codex websockets executor: websocket connection closer is nil")
	}
	// Ephemeral sessions are closed before Execute/ExecuteStream hands control back
	// to the conductor, so bind only the physical connection closer and let the
	// conductor retain ownership of opts.ExecutionLifecycle.
	if s == nil || s.ephemeral {
		return cliproxyexecutor.BindExecutionResource(opts, closer)
	}
	lifecycle := opts.ExecutionLifecycle
	if lifecycle == nil || conn == nil {
		return nil
	}

	s.lifecycleBindMu.Lock()
	defer s.lifecycleBindMu.Unlock()

	s.connMu.Lock()
	if s.conn == conn && s.connCloser == nil {
		s.connCloser = closer
	}
	connection := codexWebsocketConnectionRef{conn: s.conn, generation: s.connGen}
	alreadyBound := connection.conn == conn && s.connCloser == closer && s.lifecycle == lifecycle && s.lifecycleGen == connection.generation
	ownedByAnotherLifecycle := connection.conn == conn && s.lifecycle != nil && s.lifecycle != lifecycle
	s.connMu.Unlock()
	if alreadyBound {
		return nil
	}
	if ownedByAnotherLifecycle {
		return fmt.Errorf("codex websockets executor: websocket connection is already owned by another lifecycle")
	}

	if errBind := lifecycle.Bind(func() error {
		return s.closeBoundConnection(connection, closer, lifecycle)
	}); errBind != nil {
		return errBind
	}
	if retained, ok := lifecycle.(interface{ Retain() }); ok {
		retained.Retain()
	}

	s.connMu.Lock()
	if s.conn != connection.conn || s.connGen != connection.generation || s.connCloser != closer {
		s.connMu.Unlock()
		return fmt.Errorf("codex websockets executor: websocket connection closed during lifecycle bind")
	}
	previous := s.lifecycle
	s.lifecycle = lifecycle
	s.lifecycleModel = strings.TrimSpace(model)
	s.lifecycleGen = connection.generation
	s.connMu.Unlock()
	if previous != nil && previous != lifecycle {
		previous.End("target_replaced")
	}
	return nil
}

func (s *codexWebsocketSession) closeBoundConnection(connection codexWebsocketConnectionRef, closer *websocketConnectionCloser, lifecycle cliproxyexecutor.ExecutionLifecycle) error {
	if s == nil || connection.conn == nil {
		return nil
	}
	s.detachConnectionRef(connection, lifecycle)
	errClose := closer.Close()
	go lifecycle.End("connection_closed")
	return errClose
}

func (s *codexWebsocketSession) detachConnection(conn *websocket.Conn, lifecycle cliproxyexecutor.ExecutionLifecycle) *websocketConnectionCloser {
	if s == nil || conn == nil {
		return nil
	}
	s.connMu.Lock()
	connection := codexWebsocketConnectionRef{conn: conn, generation: s.connGen}
	s.connMu.Unlock()
	return s.detachConnectionRef(connection, lifecycle)
}

func closeWebsocketAfterBindFailure(sess *codexWebsocketSession, conn *websocket.Conn, closer *websocketConnectionCloser) {
	if conn == nil || closer == nil {
		return
	}
	if sess != nil {
		sess.detachConnection(conn, nil)
	}
	if errClose := closer.Close(); errClose != nil {
		log.Errorf("websockets executor: close lifecycle bind failure connection error: %v", errClose)
	}
}

func (s *codexWebsocketSession) effectiveConfig(authID string, fallback *config.Config) *config.Config {
	if s == nil {
		return fallback
	}
	s.connMu.Lock()
	sameConn := s.conn != nil && s.hasConnCfg && strings.TrimSpace(s.authID) == strings.TrimSpace(authID)
	cfg := s.connCfg
	s.connMu.Unlock()
	if sameConn {
		return cfg
	}
	return fallback
}

func codexWebsocketRequestUsesSIWC(ctx context.Context, auth *cliproxyauth.Auth, headers http.Header, explicitUseSIWC ...bool) bool {
	if len(explicitUseSIWC) > 0 {
		return explicitUseSIWC[0]
	}
	if !codexUseSIWC(auth) {
		return false
	}
	if headers != nil {
		if authHeader := strings.TrimSpace(headers.Get("Authorization")); strings.HasPrefix(strings.ToLower(authHeader), "bearer ") {
			tok := strings.TrimSpace(authHeader[len("Bearer "):])
			if siwcTok := codexSIWCAccessToken(auth); siwcTok != "" && tok != "" {
				return tok == siwcTok
			}
		}
	}
	return codexUseSIWCForRequest(ctx, auth, headers)
}

func configureRawCodexWebsocketConn(conn *websocket.Conn, authID string, wsURL string) {
	if conn == nil {
		return
	}
	conn.SetPingHandler(func(appData string) error {
		log.Debugf("codex websockets: upstream ping received session= session_object=none ping_bytes=%d", len(appData))
		log.Debugf("codex websockets: upstream pong write started session= session_object=none")
		extendCodexWebsocketReadDeadline(conn)
		start := time.Now()
		errPong := conn.WriteControl(websocket.PongMessage, []byte(appData), time.Now().Add(10*time.Second))
		if errPong != nil {
			log.Warnf("codex websockets: upstream pong write failed session= session_object=none duration=%v err=%v", time.Since(start), errPong)
		} else {
			log.Debugf("codex websockets: upstream pong replied session= session_object=none duration=%v", time.Since(start))
		}
		return errPong
	})
	conn.SetPongHandler(func(string) error {
		extendCodexWebsocketReadDeadline(conn)
		return nil
	})
}

func (s *codexWebsocketSession) setLastEventType(conn *websocket.Conn, eventType string) {
	if s == nil || conn == nil || eventType == "" {
		return
	}
	s.lastEventMu.Lock()
	if s.lastEventConn == conn {
		s.lastEventType = eventType
	}
	s.lastEventMu.Unlock()
}

func (s *codexWebsocketSession) getLastEventType(conn *websocket.Conn) string {
	if s == nil || conn == nil {
		return ""
	}
	s.lastEventMu.Lock()
	defer s.lastEventMu.Unlock()
	if s.lastEventConn != conn {
		return ""
	}
	return s.lastEventType
}

func newEphemeralCodexWebsocketSession() *codexWebsocketSession {
	return &codexWebsocketSession{
		sessionID:            "",
		ephemeral:            true,
		upstreamDisconnectCh: make(chan error, 1),
	}
}

func (s *codexWebsocketSession) resetUpstreamDisconnectError(conn *websocket.Conn) {
	if s == nil || conn == nil {
		return
	}
	s.upstreamDisconnectErrMu.Lock()
	s.upstreamDisconnectErrConn = conn
	s.upstreamDisconnectErr = nil
	s.upstreamDisconnectErrMu.Unlock()

	s.lastEventMu.Lock()
	s.lastEventConn = conn
	s.lastEventType = ""
	s.lastEventMu.Unlock()
}

func (s *codexWebsocketSession) setUpstreamDisconnectError(conn *websocket.Conn, err error) {
	if s == nil || conn == nil || err == nil {
		return
	}
	s.upstreamDisconnectErrMu.Lock()
	if s.upstreamDisconnectErrConn == conn && s.upstreamDisconnectErr == nil {
		s.upstreamDisconnectErr = err
	}
	s.upstreamDisconnectErrMu.Unlock()
}

func (s *codexWebsocketSession) upstreamDisconnectError(conn *websocket.Conn) error {
	if s == nil || conn == nil {
		return nil
	}
	s.upstreamDisconnectErrMu.RLock()
	defer s.upstreamDisconnectErrMu.RUnlock()
	if s.upstreamDisconnectErrConn != conn {
		return nil
	}
	return s.upstreamDisconnectErr
}

func (s *codexWebsocketSession) notifyUpstreamDisconnect(err error) {
	if s == nil {
		return
	}
	if cliproxyexecutor.IsUpstreamWebsocketTurnError(err) {
		// The active turn reports it; an idle loss ends no turn and keeps the downstream socket.
		return
	}
	s.upstreamDisconnectOnce.Do(func() {
		if s.upstreamDisconnectCh == nil {
			return
		}
		select {
		case s.upstreamDisconnectCh <- err:
		default:
		}
		close(s.upstreamDisconnectCh)
	})
}

func executionSessionIDFromOptions(opts cliproxyexecutor.Options) string {
	if len(opts.Metadata) == 0 {
		return ""
	}
	raw, ok := opts.Metadata[cliproxyexecutor.ExecutionSessionMetadataKey]
	if !ok || raw == nil {
		return ""
	}
	switch v := raw.(type) {
	case string:
		return strings.TrimSpace(v)
	case []byte:
		return strings.TrimSpace(string(v))
	default:
		return ""
	}
}

func (e *CodexWebsocketsExecutor) getOrCreateSession(sessionID string) *codexWebsocketSession {
	sessionID = strings.TrimSpace(sessionID)
	if sessionID == "" {
		return nil
	}
	if e == nil {
		return nil
	}
	store := e.store
	if store == nil {
		store = globalCodexWebsocketSessionStore
	}
	store.mu.Lock()
	defer store.mu.Unlock()
	if store.sessions == nil {
		store.sessions = make(map[string]*codexWebsocketSession)
	}
	if sess, ok := store.sessions[sessionID]; ok && sess != nil {
		return sess
	}
	sess := &codexWebsocketSession{
		sessionID:            sessionID,
		upstreamDisconnectCh: make(chan error, 1),
	}
	store.sessions[sessionID] = sess
	return sess
}

func (e *CodexWebsocketsExecutor) UpstreamDisconnectChan(sessionID string) <-chan error {
	sess := e.getOrCreateSession(sessionID)
	if sess == nil {
		return nil
	}
	return sess.upstreamDisconnectCh
}

func (e *CodexWebsocketsExecutor) ensureUpstreamConn(ctx context.Context, auth *cliproxyauth.Auth, sess *codexWebsocketSession, wantedKey codexWebsocketConnectionKey, headers http.Header) (codexWebsocketConnectionRef, *websocketConnectionCloser, *http.Response, error) {
	wantedKey.proxyURL = executionProxyURL(ctx, sess.effectiveConfig(wantedKey.authID, e.cfg), auth)
	if sess == nil {
		conn, closer, resp, errDial := e.dialCodexWebsocket(ctx, auth, wantedKey.wsURL, headers)
		if conn != nil {
			configureRawCodexWebsocketConn(conn, wantedKey.authID, wantedKey.wsURL)
		}
		return codexWebsocketConnectionRef{conn: conn}, closer, resp, errDial
	}

	sess.connMu.Lock()
	if sess.closed {
		sess.connMu.Unlock()
		return codexWebsocketConnectionRef{}, nil, nil, fmt.Errorf("codex websockets executor: session is closed")
	}
	connection := codexWebsocketConnectionRef{conn: sess.conn, generation: sess.connGen}
	reader := codexWebsocketConnectionRef{conn: sess.readerConn, generation: sess.readerGen}
	if connection.conn != nil && sess.effectiveConnKeyLocked() == wantedKey {
		closer := sess.connCloser
		startReader := reader != connection
		if startReader {
			sess.readerConn = connection.conn
			sess.readerGen = connection.generation
		}
		sess.connMu.Unlock()
		if startReader {
			sess.configureConn(connection.conn)
			go e.readUpstreamLoop(sess, connection)
		}
		return connection, closer, nil, nil
	}
	oldCloser := sess.connCloser
	oldLifecycle := sess.lifecycle
	oldAuthID := sess.authID
	oldWSURL := sess.wsURL
	if connection.conn != nil {
		sess.conn = nil
		sess.connCloser = nil
		sess.connCfg = nil
		sess.hasConnCfg = false
		sess.multiAgentV2OptimizedGen = 0
		sess.lifecycle = nil
		sess.lifecycleModel = ""
		sess.lifecycleGen = 0
		if reader == connection {
			sess.readerConn = nil
			sess.readerGen = 0
		}
		sess.connGen++
		if sess.connGen == 0 {
			sess.connGen++
		}
	}
	sess.connKey = codexWebsocketConnectionKey{}
	sess.connMu.Unlock()

	if connection.conn != nil {
		sess.cancelReadForConnection(connection, fmt.Errorf("codex websockets executor: target changed"))
		logCodexWebsocketDisconnected(sess.sessionID, oldAuthID, oldWSURL, "target_changed", nil)
		if oldCloser != nil {
			if errClose := oldCloser.Close(); errClose != nil {
				log.Errorf("codex websockets executor: close stale websocket error: %v", errClose)
			}
		} else if errClose := connection.conn.Close(); errClose != nil {
			log.Errorf("codex websockets executor: close websocket error: %v", errClose)
		}
		if oldLifecycle != nil {
			oldLifecycle.End("target_changed")
		}
	}

	if errLoss := cliproxyexecutor.WebsocketInputLossError(ctx); errLoss != nil {
		return codexWebsocketConnectionRef{}, nil, nil, errLoss
	}
	wantedKey.proxyURL = executionProxyURL(ctx, e.cfg, auth)
	conn, closer, resp, errDial := e.dialCodexWebsocket(ctx, auth, wantedKey.wsURL, headers)
	if errDial != nil {
		return codexWebsocketConnectionRef{}, closer, resp, errDial
	}

	sess.connMu.Lock()
	if sess.closed {
		sess.connMu.Unlock()
		if errClose := closer.Close(); errClose != nil {
			log.Errorf("codex websockets executor: close websocket error: %v", errClose)
		}
		return codexWebsocketConnectionRef{}, nil, nil, fmt.Errorf("codex websockets executor: session closed while dialing")
	}
	if sess.conn != nil {
		previous := codexWebsocketConnectionRef{conn: sess.conn, generation: sess.connGen}
		previousCloser := sess.connCloser
		previousKey := sess.effectiveConnKeyLocked()
		sess.connMu.Unlock()
		if errClose := closer.Close(); errClose != nil {
			log.Errorf("codex websockets executor: close websocket error: %v", errClose)
		}
		if previousKey == wantedKey {
			return previous, previousCloser, nil, nil
		}
		return codexWebsocketConnectionRef{}, nil, nil, fmt.Errorf("codex websockets executor: session connection profile changed while dialing")
	}
	sess.connGen++
	if sess.connGen == 0 {
		sess.connGen++
	}
	connection = codexWebsocketConnectionRef{conn: conn, generation: sess.connGen}
	sess.conn = conn
	sess.connCloser = closer
	sess.connKey = wantedKey
	sess.connSessionHeader = codexSessionHeaderValue(headers)
	sess.wsURL = wantedKey.wsURL
	sess.authID = wantedKey.authID
	sess.multiAgentV2OptimizedGen = 0
	sess.proxyURL = wantedKey.proxyURL
	sess.connCfg = e.cfg
	sess.hasConnCfg = true
	sess.useSIWC = wantedKey.useSIWC
	sess.readerConn = conn
	sess.readerGen = connection.generation
	sess.connMu.Unlock()

	sess.resetTerminalError(conn)
	sess.configureConn(conn)
	go e.readUpstreamLoop(sess, connection)
	logCodexWebsocketConnectedWithReused(sess, sess.sessionID, wantedKey.authID, wantedKey.wsURL, false)
	return connection, closer, resp, nil
}

func (e *CodexWebsocketsExecutor) readUpstreamLoop(sess *codexWebsocketSession, connection codexWebsocketConnectionRef) {
	if e == nil || sess == nil || connection.conn == nil {
		return
	}
	for {
		extendCodexWebsocketReadDeadline(connection.conn)
		msgType, payload, errRead := connection.conn.ReadMessage()
		if !sess.isCurrentConnection(connection) {
			return
		}
		if errRead != nil {

			sess.connMu.Lock()
			recoverTransport := sess.recoverTransport
			sess.connMu.Unlock()
			if recoverTransport {
				errRead = codexWebsocketTurnTransportError(errRead)
			}
			sess.markTerminalError(connection.conn, errRead)
			if cliproxyexecutor.IsUpstreamWebsocketTurnError(errRead) {
				e.invalidateUpstreamConn(sess, connection, "upstream_disconnected", errRead)
				sess.dispatchRead(connection, codexWebsocketRead{err: errRead}, true)
			} else {
				sess.dispatchRead(connection, codexWebsocketRead{err: errRead}, true)
				e.invalidateUpstreamConn(sess, connection, "upstream_disconnected", errRead)
			}
			return
		}

		if msgType != websocket.TextMessage {
			if msgType == websocket.BinaryMessage {
				errBinary := fmt.Errorf("codex websockets executor: unexpected binary message")
				sess.markTerminalError(connection.conn, errBinary)
				sess.dispatchRead(connection, codexWebsocketRead{err: errBinary}, true)
				e.invalidateUpstreamConn(sess, connection, "unexpected_binary", errBinary)
				return
			}
			continue
		}

		payload = bytes.TrimSpace(payload)
		if len(payload) > 0 {
			eventType := strings.Clone(ojson.GetBytesNoCopy(payload, "type").String())
			if eventType != "" {
				sess.setLastEventType(connection.conn, eventType)
			}
			// Track the running response before delivery: downstream may
			// still be processing this turn after its active read channel is
			// cleared, and interrupts arriving after the completion must not
			// forward while teardown is still pending. Terminal events only
			// end their own response; a duplex socket can reject a queued
			// create while another response is still running.
			//
			// Failure events (error, response.failed) use the duplex
			// attribution shapes: an explicit response id (response.id or
			// top-level response_id) ends only that response, while an
			// id-less failure ends the running one. Success terminals only
			// carry response.id, and one without an id is left unattributed,
			// as before.
			effectiveEventType := eventType
			if effectiveEventType == "" {
				effectiveEventType = helps.CodexResponseEventType(payload)
			}
			responseID := strings.Clone(ojson.GetBytesNoCopy(payload, "response.id").String())
			if effectiveEventType == "response.created" {
				parent := strings.Clone(ojson.GetBytesNoCopy(payload, "response.previous_response_id").String())
				sess.activeMu.Lock()
				if sess.responseStateConn == connection.conn && sess.active.connection == connection && sess.active.ch != nil {
					if parent == "" {
						parent = sess.activeResponseID
					}
					if responseID != "" {
						sess.activeResponseID = responseID
						sess.activeResponseTerminal = false
					}
					if sess.duplexPendingCreates > 0 {
						sess.duplexPendingCreates--
					}
					sess.duplexWaitingParent = ""
					for id, accepted := range sess.duplexAcceptedSteers {
						if accepted.parent == parent && accepted.successorID == "" {
							accepted.successorID = responseID
							sess.duplexAcceptedSteers[id] = accepted
						}
					}
				}
				sess.activeMu.Unlock()
			} else if strings.HasPrefix(effectiveEventType, "response.steer.") {
				steerID := strings.Clone(ojson.GetBytesNoCopy(payload, "steer.id").String())
				steerParent := strings.Clone(ojson.GetBytesNoCopy(payload, "steer.previous_response_id").String())
				sess.activeMu.Lock()
				if sess.responseStateConn == connection.conn && sess.active.connection == connection && sess.active.ch != nil {
					if steerParent == "" {
						steerParent = sess.activeResponseID
					}
					switch effectiveEventType {
					case "response.steer.accepted":
						if sess.duplexUnackSteers > 0 {
							sess.duplexUnackSteers--
						}
						if sess.duplexAcceptedSteers == nil {
							sess.duplexAcceptedSteers = make(map[string]codexDuplexAcceptedSteer)
						}
						sess.duplexAcceptedSteers[steerID] = codexDuplexAcceptedSteer{parent: steerParent}
					case "response.steer.failed":
						if _, accepted := sess.duplexAcceptedSteers[steerID]; accepted {
							delete(sess.duplexAcceptedSteers, steerID)
						} else if sess.duplexUnackSteers > 0 {
							sess.duplexUnackSteers--
						}
					case "response.steer.pending":
						sess.duplexWaitingParent = steerParent
					}
				}
				sess.activeMu.Unlock()
			} else if isTerminalEvent(effectiveEventType) {
				failure := effectiveEventType == "error" || effectiveEventType == "response.failed"
				if failure && responseID == "" {
					responseID = strings.Clone(ojson.GetBytesNoCopy(payload, "response_id").String())
				}
				if responseID != "" || failure {
					sess.activeMu.Lock()
					if sess.responseStateConn == connection.conn {
						runningActive := sess.activeResponseID != "" && !sess.activeResponseTerminal
						terminalID := responseID
						if terminalID == "" && runningActive {
							// Id-less failure: the running response ended.
							terminalID = sess.activeResponseID
						}
						if terminalID != "" && effectiveEventType != "error" {
							// Match the pre-existing terminal-ID recording,
							// which never covered error events.
							sess.terminalResponseIDs[terminalID] = ""
						}
						if runningActive && terminalID != "" && sess.activeResponseID == terminalID {
							sess.activeResponseTerminal = true
						} else if failure {
							if sess.duplexPendingCreates > 0 {
								sess.duplexPendingCreates--
							} else if sess.activeResponseID == "" {
								sess.activeResponseTerminal = true
							}
						}
						if terminalID != "" {
							for id, accepted := range sess.duplexAcceptedSteers {
								if accepted.successorID == terminalID {
									delete(sess.duplexAcceptedSteers, id)
								}
							}
						}
					}
					sess.activeMu.Unlock()
				}
			}
		}

		sess.dispatchRead(connection, codexWebsocketRead{msgType: msgType, payload: payload}, false)
	}
}

func (e *CodexWebsocketsExecutor) invalidateUpstreamConn(sess *codexWebsocketSession, connection codexWebsocketConnectionRef, reason string, err error) {
	e.invalidateUpstreamConnWithNotify(sess, connection, reason, err, true)
}

func (e *CodexWebsocketsExecutor) invalidateUpstreamConnWithoutDisconnectNotify(sess *codexWebsocketSession, connection codexWebsocketConnectionRef, reason string, err error) {
	e.invalidateUpstreamConnWithNotify(sess, connection, reason, err, false)
}

func (e *CodexWebsocketsExecutor) invalidateUpstreamConnWithNotify(sess *codexWebsocketSession, connection codexWebsocketConnectionRef, reason string, err error, notify bool) {
	if sess == nil || connection.conn == nil {
		return
	}

	sess.connMu.Lock()
	current := sess.conn
	authID := sess.authID
	wsURL := sess.wsURL
	sessionID := sess.sessionID
	if current == nil || current != connection.conn || sess.connGen != connection.generation {
		sess.connMu.Unlock()
		return
	}
	lifecycle := sess.lifecycle
	turnContext := sess.turnContext
	sess.turnContext = nil
	closer := sess.connCloser
	sess.lifecycle = nil
	sess.lifecycleModel = ""
	sess.lifecycleGen = 0
	sess.conn = nil
	sess.connCloser = nil
	sess.connCfg = nil
	sess.hasConnCfg = false
	sess.connKey = codexWebsocketConnectionKey{}
	sess.multiAgentV2OptimizedGen = 0
	if sess.readerConn == connection.conn && sess.readerGen == connection.generation {
		sess.readerConn = nil
		sess.readerGen = 0
	}
	if cliproxyexecutor.IsUpstreamWebsocketTurnError(err) {
		cliproxyexecutor.NotifyWebsocketInputLoss(turnContext)
	}
	sess.connMu.Unlock()

	lastEvent := sess.getLastEventType(connection.conn)
	logCodexWebsocketDisconnectedWithLastEvent(sess, sessionID, authID, wsURL, reason, lastEvent, err)
	if notify {
		sess.notifyUpstreamDisconnect(err)
	}
	if closer != nil {
		if errClose := closer.Close(); errClose != nil {
			log.Errorf("codex websockets executor: close websocket error: %v", errClose)
		}
	} else if errClose := connection.conn.Close(); errClose != nil {
		log.Errorf("codex websockets executor: close websocket error: %v", errClose)
	}
	if lifecycle != nil {
		if owner, ok := lifecycle.(interface{ EndWebsocketTurn(context.Context, string) }); ok && turnContext != nil && err != nil {
			// The active turn's attempt must survive to deliver its result or error to the conductor and client.
			owner.EndWebsocketTurn(turnContext, reason)
		} else {
			lifecycle.End(reason)
		}
	}
}

func (e *CodexWebsocketsExecutor) sessionStore() *codexWebsocketSessionStore {
	if e == nil {
		return nil
	}
	if e.store != nil {
		return e.store
	}
	return globalCodexWebsocketSessionStore
}

func (e *CodexWebsocketsExecutor) SharesExecutionSessionsWith(other cliproxyauth.ProviderExecutor) bool {
	if e == nil || other == nil {
		return false
	}
	store := e.sessionStore()
	if store == nil {
		return false
	}
	switch next := other.(type) {
	case *CodexWebsocketsExecutor:
		return next != nil && store == next.sessionStore()
	case *CodexAutoExecutor:
		return next != nil && next.wsExec != nil && store == next.wsExec.sessionStore()
	default:
		return false
	}
}

func (e *CodexWebsocketsExecutor) CloseAuthExecutionSessions(authID string) {
	if e == nil {
		return
	}
	closeCodexWebsocketSessionsInStoreForAuthID(e.sessionStore(), authID, "auth_removed")
}

func (e *CodexWebsocketsExecutor) CloseExecutionSession(sessionID string) {
	sessionID = strings.TrimSpace(sessionID)
	if e == nil {
		return
	}
	if sessionID == "" {
		return
	}
	if sessionID == cliproxyauth.CloseAllExecutionSessionsID {
		e.closeAllExecutionSessions("executor_shutdown")
		return
	}

	store := e.sessionStore()
	store.mu.Lock()
	sess := store.sessions[sessionID]
	delete(store.sessions, sessionID)
	store.mu.Unlock()

	e.closeExecutionSession(sess, "session_closed")
}

func (e *CodexWebsocketsExecutor) closeAllExecutionSessions(reason string) {
	if e == nil {
		return
	}

	store := e.store
	if store == nil {
		store = globalCodexWebsocketSessionStore
	}
	store.mu.Lock()
	sessions := make([]*codexWebsocketSession, 0, len(store.sessions))
	for sessionID, sess := range store.sessions {
		delete(store.sessions, sessionID)
		if sess != nil {
			sessions = append(sessions, sess)
		}
	}
	store.mu.Unlock()

	for i := range sessions {
		e.closeExecutionSession(sessions[i], reason)
	}
}

func (e *CodexWebsocketsExecutor) closeExecutionSession(sess *codexWebsocketSession, reason string) {
	closeCodexWebsocketSession(sess, reason)
}

func closeCodexWebsocketSession(sess *codexWebsocketSession, reason string) {
	if sess == nil {
		return
	}
	reason = strings.TrimSpace(reason)
	if reason == "" {
		reason = "session_closed"
	}

	sess.connMu.Lock()
	connection := codexWebsocketConnectionRef{conn: sess.conn, generation: sess.connGen}
	authID := sess.authID
	wsURL := sess.wsURL
	lifecycle := sess.lifecycle
	closer := sess.connCloser
	sess.lifecycle = nil
	sess.lifecycleModel = ""
	sess.lifecycleGen = 0
	sess.connCloser = nil
	sess.multiAgentV2OptimizedGen = 0
	sess.connCfg = nil
	sess.hasConnCfg = false
	sessionID := sess.sessionID
	sess.closed = true
	sess.conn = nil
	sess.connKey = codexWebsocketConnectionKey{}
	sess.connGen++
	if sess.connGen == 0 {
		sess.connGen++
	}
	if sess.readerConn == connection.conn && sess.readerGen == connection.generation {
		sess.readerConn = nil
		sess.readerGen = 0
	}
	sess.connMu.Unlock()

	closeErr := fmt.Errorf("codex websockets executor: session closed: %s", reason)
	if connection.conn != nil {
		if delivered := sess.dispatchRead(connection, codexWebsocketRead{
			err: closeErr,
		}, true); !delivered {
			sess.cancelActiveConnection(closeErr)
		}

		logCodexWebsocketDisconnectedWithLastEvent(sess, sessionID, authID, wsURL, reason, sess.getLastEventType(connection.conn), nil)
		if closer != nil {
			if errClose := closer.Close(); errClose != nil {
				log.Errorf("codex websockets executor: close websocket error: %v", errClose)
			}
		} else if errClose := connection.conn.Close(); errClose != nil {
			log.Errorf("codex websockets executor: close websocket error: %v", errClose)
		}
	} else {
		sess.cancelActiveConnection(closeErr)
	}

	if lifecycle != nil {
		lifecycle.End(reason)
	}
}

func sessionObjectKind(sess *codexWebsocketSession) string {
	if sess == nil {
		return "none"
	}
	if strings.TrimSpace(sess.sessionID) != "" {
		return "persistent"
	}
	return "ephemeral"
}

func logCodexWebsocketConnected(sessionID string, authID string, wsURL string) {
	logCodexWebsocketConnectedWithReused(nil, sessionID, authID, wsURL, false)
}

func logCodexWebsocketConnectedWithReused(sess *codexWebsocketSession, sessionID string, authID string, wsURL string, reused bool) {
	sessionStr := strings.TrimSpace(sessionID)
	sessionKind := sessionObjectKind(sess)
	if reused {
		log.Infof("codex websockets: upstream connected session=%s auth=%s url=%s session_object=%s reused=true", sessionStr, strings.TrimSpace(authID), strings.TrimSpace(wsURL), sessionKind)
		return
	}
	log.Infof("codex websockets: upstream connected session=%s auth=%s url=%s session_object=%s reused=false", sessionStr, strings.TrimSpace(authID), strings.TrimSpace(wsURL), sessionKind)
}

func logCodexWebsocketDisconnected(sessionID string, authID string, wsURL string, reason string, err error) {
	logCodexWebsocketDisconnectedWithLastEvent(nil, sessionID, authID, wsURL, reason, "", err)
}

func isTerminalEvent(eventType string) bool {
	switch eventType {
	case "response.completed", "response.done", "response.incomplete", "response.failed", "error":
		return true
	default:
		return false
	}
}

func logCodexWebsocketDisconnectedWithLastEvent(sess *codexWebsocketSession, sessionID string, authID string, wsURL string, reason string, lastEvent string, err error) {
	sessionStr := strings.TrimSpace(sessionID)
	sessionKind := sessionObjectKind(sess)
	terminalStatus := isTerminalEvent(lastEvent)
	if err != nil {
		if lastEvent != "" {
			log.Infof("codex websockets: upstream disconnected session=%s auth=%s url=%s session_object=%s reason=%s last_event=%s is_terminal=%t err=%v", sessionStr, strings.TrimSpace(authID), strings.TrimSpace(wsURL), sessionKind, strings.TrimSpace(reason), lastEvent, terminalStatus, err)
			return
		}
		log.Infof("codex websockets: upstream disconnected session=%s auth=%s url=%s session_object=%s reason=%s is_terminal=false err=%v", sessionStr, strings.TrimSpace(authID), strings.TrimSpace(wsURL), sessionKind, strings.TrimSpace(reason), err)
		return
	}
	if lastEvent != "" {
		log.Infof("codex websockets: upstream disconnected session=%s auth=%s url=%s session_object=%s reason=%s last_event=%s is_terminal=%t", sessionStr, strings.TrimSpace(authID), strings.TrimSpace(wsURL), sessionKind, strings.TrimSpace(reason), lastEvent, terminalStatus)
		return
	}
	log.Infof("codex websockets: upstream disconnected session=%s auth=%s url=%s session_object=%s reason=%s is_terminal=false", sessionStr, strings.TrimSpace(authID), strings.TrimSpace(wsURL), sessionKind, strings.TrimSpace(reason))
}

// CloseCodexWebsocketSessionsForAuthID closes all active Codex upstream websocket sessions
// associated with the supplied auth ID.
func CloseCodexWebsocketSessionsForAuthID(authID string, reason string) {
	closeCodexWebsocketSessionsInStoreForAuthID(globalCodexWebsocketSessionStore, authID, reason)
}

func closeCodexWebsocketSessionsInStoreForAuthID(store *codexWebsocketSessionStore, authID string, reason string) {
	authID = strings.TrimSpace(authID)
	if authID == "" || store == nil {
		return
	}
	reason = strings.TrimSpace(reason)
	if reason == "" {
		reason = "auth_removed"
	}

	type sessionItem struct {
		sessionID string
		sess      *codexWebsocketSession
	}

	store.mu.Lock()
	items := make([]sessionItem, 0, len(store.sessions))
	for sessionID, sess := range store.sessions {
		items = append(items, sessionItem{sessionID: sessionID, sess: sess})
	}
	store.mu.Unlock()

	matches := make([]sessionItem, 0)
	for i := range items {
		sess := items[i].sess
		if sess == nil {
			continue
		}
		sess.connMu.Lock()
		sessAuthID := strings.TrimSpace(sess.authID)
		sess.connMu.Unlock()
		if sessAuthID == authID {
			matches = append(matches, items[i])
		}
	}
	if len(matches) == 0 {
		return
	}

	toClose := make([]*codexWebsocketSession, 0, len(matches))
	store.mu.Lock()
	for i := range matches {
		current, ok := store.sessions[matches[i].sessionID]
		if !ok || current == nil || current != matches[i].sess {
			continue
		}
		delete(store.sessions, matches[i].sessionID)
		toClose = append(toClose, current)
	}
	store.mu.Unlock()

	for i := range toClose {
		closeCodexWebsocketSession(toClose[i], reason)
	}
}

// 握手头属于连接 generation，不属于每轮准备的 headers。读取时同时核对
// 指针与 generation，避免重连或迟到回调借用另一条连接的身份。
func (s *codexWebsocketSession) affinityHeader(connection codexWebsocketConnectionRef) (string, bool) {
	if s == nil || connection.conn == nil {
		return "", false
	}
	s.connMu.Lock()
	defer s.connMu.Unlock()
	if s.conn != connection.conn || s.connGen != connection.generation {
		return "", false
	}
	return s.connSessionHeader, true
}
