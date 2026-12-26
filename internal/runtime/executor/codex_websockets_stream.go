package executor

import (
	"bytes"
	"context"
	"fmt"
	"net/http"
	"strings"
	"time"

	"github.com/MoeForge/moego/ojson"
	"github.com/gorilla/websocket"
	multiagentv2 "github.com/router-for-me/CLIProxyAPI/v8/internal/client/codex/optimize-multi-agent-v2"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/runtime/executor/helps"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/thinking"
	cliproxyauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	cliproxyexecutor "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
	sdktranslator "github.com/router-for-me/CLIProxyAPI/v8/sdk/translator"
	log "github.com/sirupsen/logrus"
)

func (e *CodexWebsocketsExecutor) ExecuteStream(ctx context.Context, auth *cliproxyauth.Auth, req cliproxyexecutor.Request, opts cliproxyexecutor.Options) (_ *cliproxyexecutor.StreamResult, err error) {
	authID := ""
	if auth != nil {
		authID = auth.ID
	}
	log.Debugf("Executing Codex Websockets stream request with auth ID: %s, model: %s", authID, req.Model)
	ctx = e.withCodexExtraUserAgents(ctx)
	ctx = helps.EnsureSessionContext(ctx, opts, req.Payload)
	ctx = helps.WithCodexCommentaryPolicy(ctx, e.cfg)
	ctx = helps.WithCompactionLogPolicy(ctx, opts.Alt, req.Payload, opts.OriginalRequest)
	if opts.Alt == "responses/compact" {
		return nil, statusErr{code: http.StatusBadRequest, msg: "streaming not supported for /responses/compact"}
	}

	baseModel := thinking.ParseSuffix(req.Model).ModelName
	modelHeaderProfile := resolveCodexModelHeaderProfile(baseModel)
	isCompat, errExpand := e.expandCodexResponsesCompaction(ctx, auth, &req, &opts, baseModel)
	if errExpand != nil {
		return nil, compactionExpandError(errExpand)
	}
	if e.shouldCompactCompatResponsesTrigger(isCompat, req, opts) {
		executionSessionID := executionSessionIDFromOptions(opts)
		var sess *codexWebsocketSession
		if executionSessionID != "" {
			sess = e.getOrCreateSession(executionSessionID)
			if sess != nil {
				sess.reqMu.Lock()
				defer sess.reqMu.Unlock()
			}
		}
		res, errCompact := e.CodexExecutor.executeCodexResponsesCompactionStream(ctx, auth, req, opts)
		if errCompact == nil && sess != nil {
			sess.connMu.Lock()
			existingConn := codexWebsocketConnectionRef{conn: sess.conn, generation: sess.connGen}
			sess.connMu.Unlock()
			if existingConn.conn != nil {
				e.invalidateUpstreamConnWithoutDisconnectNotify(sess, existingConn, "local_compaction", nil)
			}
		}
		return res, errCompact
	}

	reporter := helps.NewExecutorUsageReporter(ctx, e, baseModel, auth)
	ctx = reporter.DiagnosticsContext(ctx)
	var replayScope codexReasoningReplayScope
	fellBackToHTTP := false
	defer func() {
		if !fellBackToHTTP && !isCodexModelFallbackBlockedError(err) {
			reporter.TrackFailure(ctx, &err)
		}
	}()
	defer func() { err = withCodexReasoningReplayScope(err, replayScope) }()

	executionSessionID := executionSessionIDFromOptions(opts)
	var sess *codexWebsocketSession
	isEphemeralSession := false
	if executionSessionID != "" {
		sess = e.getOrCreateSession(executionSessionID)
		if sess != nil {
			sess.reqMu.Lock()
		}
	} else {
		isEphemeralSession = true
		sess = newEphemeralCodexWebsocketSession()
	}
	if sess != nil {
		sess.connMu.Lock()
		sess.recoverTransport = cliproxyexecutor.DownstreamWebsocket(ctx)
		sess.turnContext = ctx
		sess.connMu.Unlock()
	}
	streamSessionLocked := sess != nil && !isEphemeralSession
	unlockStreamSession := func() {
		if sess != nil && streamSessionLocked {
			sess.reqMu.Unlock()
			streamSessionLocked = false
		}
	}

	prepared, err := e.prepareCodexWebsocketStream(ctx, auth, req, opts, sess)
	if err != nil {
		unlockStreamSession()
		return nil, codexWebsocketTurnEventID(err, req.Payload)
	}
	if prepared.upstreamModel != "" && prepared.upstreamModel != baseModel {
		reporter.SetUpstreamModel(prepared.upstreamModel)
	}
	from := prepared.from
	responseFormat := prepared.responseFormat
	to := prepared.to
	preserveNativeOutput := prepared.preserveNativeOutput
	originalPayload := prepared.originalPayload
	clientBody := prepared.clientBody
	upstreamBody := prepared.upstreamBody
	wsURL := prepared.wsURL
	wsHeaders := prepared.wsHeaders
	useSIWC := prepared.useSIWC
	identityState := prepared.identityState
	replayScope = prepared.replayScope
	optimizeMultiAgentV2 := prepared.optimizeMultiAgentV2
	multiAgentV2Conflict := prepared.multiAgentV2Conflict
	reporter.EnableSemanticTiming(to.String())
	reporter.SetCodexWebsocketMetadata(clientBody)
	reporter.SetTranslatedReasoningEffort(clientBody, to.String())
	reporter.SetOutboundServiceTier(upstreamBody)
	affinityGuard := newCodexAffinityGuard(&identityState)
	defer affinityGuard.Close()

	var authLabel, authType, authValue string
	if auth != nil {
		authLabel = auth.Label
		authType, authValue = auth.AccountInfo()
	}

	wsReqBody := frameCodexWebsocketRequestBody(upstreamBody)
	wsReqLog := helps.UpstreamRequestLog{
		URL:       wsURL,
		Method:    "WEBSOCKET",
		Headers:   wsHeaders.Clone(),
		Body:      prepared.sessionInstructions.LogBody(wsReqBody),
		Provider:  e.Identifier(),
		AuthID:    authID,
		AuthLabel: authLabel,
		AuthType:  authType,
		AuthValue: authValue,
	}
	helps.RecordAPIWebsocketRequest(ctx, e.cfg, wsReqLog)

	connectionKey := newCodexWebsocketConnectionKey(authID, wsURL, baseModel, modelHeaderProfile.digest)
	connectionKey.useSIWC = useSIWC
	connectionKey.proxyURL = executionProxyURL(ctx, sess.effectiveConfig(authID, e.cfg), auth)
	var connection codexWebsocketConnectionRef
	var closer *websocketConnectionCloser
	var respHS *http.Response
	var errDial error
	// Include cold connection setup, as the HTTP attempt timer does.
	reporter.StartResponseTiming()
	dialCtx := ctx
	if cliproxyexecutor.RequiredUpstreamWebsocket(ctx) || prepared.sessionInstructions.ConnectionBound() {
		connection, closer = existingCodexWebsocketSessionConnection(sess, connectionKey)
		if connection.conn == nil {
			unlockStreamSession()
			if errConn := prepared.sessionInstructions.OnConnection(nil); errConn != nil {
				return nil, codexWebsocketTurnEventID(errConn, originalPayload)
			}
			if cliproxyexecutor.DownstreamWebsocket(ctx) && sess != nil {
				sess.activeMu.Lock()
				lost := cliproxyexecutor.IsUpstreamWebsocketTurnError(sess.terminalErr)
				sess.activeMu.Unlock()
				if lost {
					// The socket this continuation refers to was lost, not replaced.
					return nil, &cliproxyexecutor.UpstreamWebsocketTurnError{FullContextRequired: true}
				}
			}
			return nil, cliproxyexecutor.NewUpstreamWebsocketReplayRequiredError()
		}
	} else {
		dialCtx = cliproxyexecutor.WithUpstreamAttemptTracker(ctx)
		connection, closer, respHS, errDial = e.ensureUpstreamConn(dialCtx, auth, sess, connectionKey, wsHeaders)
	}
	var upstreamHeaders http.Header
	if respHS != nil {
		upstreamHeaders = respHS.Header.Clone()
		if !cliproxyexecutor.DownstreamWebsocket(ctx) {
			stripWebsocketUpgradeResponseHeaders(upstreamHeaders)
		}
	}
	if errDial != nil {
		if cliproxyexecutor.IsUpstreamWebsocketTurnError(errDial) {
			unlockStreamSession()
			return nil, codexWebsocketTurnEventID(errDial, originalPayload)
		}
		status, handshakeErr := codexWebsocketHandshakeFailure(ctx, e.cfg, wsReqLog, respHS, errDial, "dial")
		if sess != nil {
			sess.cancelActiveConnection(handshakeErr)
		}
		if opts.ExecutionLifecycle == nil && !cliproxyexecutor.DownstreamWebsocket(ctx) && shouldFallbackCodexHTTPOnDialFailure(respHS) {
			fellBackToHTTP = true
			unlockStreamSession()
			return e.CodexExecutor.ExecuteStream(ctx, auth, req, opts)
		}
		unlockStreamSession()
		if status == http.StatusUpgradeRequired {
			if cliproxyexecutor.UpstreamAttempted(dialCtx) {
				cliproxyexecutor.MarkUpstreamAttempt(ctx)
			}
			return nil, handshakeErr
		}
		if cliproxyexecutor.UpstreamAttempted(dialCtx) {
			cliproxyexecutor.MarkUpstreamAttempt(ctx)
		}
		return nil, handshakeErr
	}
	if errConn := prepared.sessionInstructions.OnConnection(connection.conn); errConn != nil {
		unlockStreamSession()
		return nil, codexWebsocketTurnEventID(errConn, originalPayload)
	}
	actualSessionHeader, actualSessionHeaderKnown := sess.affinityHeader(connection)
	if errBind := sess.bindExecutionLifecycle(opts, connection.conn, closer, req.Model); errBind != nil {
		unlockStreamSession()
		closeWebsocketAfterBindFailure(sess, connection.conn, closer)
		return nil, errBind
	}
	recordAPIWebsocketHandshake(ctx, e.cfg, respHS)

	if sess == nil {
		logCodexWebsocketConnected(executionSessionID, authID, wsURL)
	}

	var readCh chan codexWebsocketRead
	var requestSignal *codexWebsocketRequestSignal
	if sess != nil {
		readCh = make(chan codexWebsocketRead, 4096)
		var errActive error
		requestSignal, errActive = sess.setActiveConnection(connection, readCh)
		if errActive != nil {
			unlockStreamSession()
			return nil, errActive
		}
	}
	restoreMultiAgentV2 := !multiAgentV2Conflict && (optimizeMultiAgentV2 || sess.isMultiAgentV2Optimized(connection))

	if sess != nil && !isEphemeralSession && cliproxyexecutor.DownstreamWebsocket(ctx) {
		if errLoss := cliproxyexecutor.WebsocketInputLossError(ctx); errLoss != nil {
			sess.clearActiveConnection(connection, readCh)
			unlockStreamSession()
			return nil, codexWebsocketTurnEventID(errLoss, originalPayload)
		}
	}
	effortUpdate := sess.inheritEffort(reporter, clientBody)
	prepared.sessionReceipt = sess.sessionInstructions.Sent(connection.conn, prepared.sessionInstructions)
	cliproxyexecutor.MarkUpstreamAttempt(ctx)
	reporter.ObserveUpstreamWebsocketRequestTo(wsReqBody, wsURL, actualSessionHeader)
	if errSend := writeCodexWebsocketRequest(ctx, sess, connection.conn, closer, wsReqBody); errSend != nil {
		reporter.ObserveWebsocketSendFailure()
		errSend = mapCodexWebsocketWriteError(sess, connection.conn, errSend)
		helps.RecordAPIWebsocketError(ctx, e.cfg, "send", errSend)
		if sess != nil && !isEphemeralSession && cliproxyexecutor.DownstreamWebsocket(ctx) {
			// A failed write may still have delivered the create: never send it again.
			errSend = codexWebsocketTurnEventID(codexWebsocketTurnTransportError(errSend), originalPayload)
			if cliproxyexecutor.IsUpstreamWebsocketTurnError(errSend) {
				// The reader may not see the failure before the invalidation: record the loss
				// so the next continuation answers 409 instead of requiring a replay.
				sess.markTerminalError(connection.conn, errSend)
				e.invalidateUpstreamConn(sess, connection, "send_error", errSend)
				sess.clearActiveConnection(connection, readCh)
				sess.reqMu.Unlock()
				return nil, errSend
			}
		}
		if sess != nil && !isEphemeralSession {
			if cliproxyexecutor.RequiredUpstreamWebsocket(ctx) {
				e.invalidateUpstreamConnWithoutDisconnectNotify(sess, connection, "send_error", errSend)
				sess.clearActiveConnection(connection, readCh)
				unlockStreamSession()
				if !shouldRetryCodexWebsocketSend(errSend) {
					return nil, errSend
				}
				return nil, cliproxyexecutor.NewUpstreamWebsocketReplayRequiredError()
			}
			e.invalidateUpstreamConn(sess, connection, "send_error", errSend)
			if !shouldRetryCodexWebsocketSend(errSend) {
				sess.clearActiveConnection(connection, readCh)
				sess.reqMu.Unlock()
				return nil, errSend
			}

			if errConn := prepared.sessionInstructions.OnConnection(nil); errConn != nil {
				sess.clearActiveConnection(connection, readCh)
				unlockStreamSession()
				return nil, codexWebsocketTurnEventID(errConn, originalPayload)
			}

			// Retry once with a new websocket connection for the same execution session.
			reporter.BeginResponseTiming()
			connectionRetry, closerRetry, respHSRetry, errDialRetry := e.ensureUpstreamConn(ctx, auth, sess, connectionKey, wsHeaders)
			if errDialRetry != nil || connectionRetry.conn == nil {
				status, handshakeErr := codexWebsocketHandshakeFailure(ctx, e.cfg, wsReqLog, respHSRetry, errDialRetry, "dial_retry")
				sess.clearActiveConnection(connection, readCh)
				unlockStreamSession()
				if status == http.StatusUpgradeRequired {
					return e.CodexExecutor.ExecuteStream(ctx, auth, req, opts)
				}
				return nil, handshakeErr
			}
			reporter.SetCodexWebsocketMetadata(clientBody)
			effortUpdate = sess.inheritEffort(reporter, clientBody)
			if errBind := sess.bindExecutionLifecycle(opts, connectionRetry.conn, closerRetry, req.Model); errBind != nil {
				sess.clearActiveConnection(connection, readCh)
				unlockStreamSession()
				closeWebsocketAfterBindFailure(sess, connectionRetry.conn, closerRetry)
				return nil, errBind
			}
			closer = closerRetry
			// 传输重试复用首发帧，保持请求内容和诊断计数一致。
			helps.RecordAPIWebsocketRequest(ctx, e.cfg, helps.UpstreamRequestLog{
				URL:       wsURL,
				Method:    "WEBSOCKET",
				Headers:   wsHeaders.Clone(),
				Body:      prepared.sessionInstructions.LogBody(wsReqBody),
				Provider:  e.Identifier(),
				AuthID:    authID,
				AuthLabel: authLabel,
				AuthType:  authType,
				AuthValue: authValue,
			})
			recordAPIWebsocketHandshake(ctx, e.cfg, respHSRetry)
			retrySignal, errActive := sess.setActiveConnection(connectionRetry, readCh)
			if errActive != nil {
				sess.clearActiveConnection(connection, readCh)
				sess.reqMu.Unlock()
				return nil, errActive
			}
			connection = connectionRetry
			actualSessionHeader, actualSessionHeaderKnown = sess.affinityHeader(connection)
			requestSignal = retrySignal
			restoreMultiAgentV2 = !multiAgentV2Conflict && (optimizeMultiAgentV2 || sess.isMultiAgentV2Optimized(connection))
			prepared.sessionReceipt = sess.sessionInstructions.Sent(connection.conn, prepared.sessionInstructions)
			cliproxyexecutor.MarkUpstreamAttempt(ctx)
			reporter.ObserveUpstreamWebsocketRequestTo(wsReqBody, wsURL, actualSessionHeader)
			if errSendRetry := writeCodexWebsocketMessage(sess, connection.conn, wsReqBody); errSendRetry != nil {
				reporter.ObserveWebsocketSendFailure()
				errSendRetry = mapCodexWebsocketWriteError(sess, connection.conn, errSendRetry)
				helps.RecordAPIWebsocketError(ctx, e.cfg, "send_retry", errSendRetry)
				e.invalidateUpstreamConn(sess, connection, "send_error", errSendRetry)
				sess.clearActiveConnection(connection, readCh)
				sess.reqMu.Unlock()
				return nil, errSendRetry
			}
		} else {
			if sess != nil {
				e.invalidateUpstreamConn(sess, connection, "send_error", errSend)
				sess.clearActiveConnection(connection, readCh)
				if isEphemeralSession {
					closeCodexWebsocketSession(sess, "send_error")
				}
			} else {
				logCodexWebsocketDisconnected(executionSessionID, authID, wsURL, "send_error", errSend)
				if closer != nil {
					_ = closer.Close()
				}
			}
			return nil, errSend
		}
	}

	identityState.affinity.verifySessionHeader(actualSessionHeader, actualSessionHeaderKnown)

	if optimizeMultiAgentV2 || multiAgentV2Conflict {
		sess.setMultiAgentV2Optimized(connection, optimizeMultiAgentV2 && !multiAgentV2Conflict)
	}

	if input := cliproxyexecutor.WebsocketInputFromContext(ctx); input != nil && e.cfg != nil && (e.cfg.Codex.ResponseSteering || e.cfg.CodexResponseSteering) {
		if proof, ok := multiagentv2.InitialPlaintextToolProvenance(ctx); ok {
			prepared.plaintextTools = proof
		}
		affinityGuard.HandOff()
		return e.streamCodexDuplex(ctx, auth, req, opts, sess, connection, readCh, requestSignal, input, prepared, reporter, effortUpdate, upstreamHeaders, unlockStreamSession), nil
	}

	buffering := e.cfg != nil && e.cfg.Codex.StreamBootstrapBuffering
	var bootstrapTimeout time.Duration
	var bootstrapStart time.Time
	var exhaustionLogged bool
	if buffering {
		bootstrapTimeout = e.cfg.Codex.StreamBootstrapTimeoutDuration()
		bootstrapStart = nowCodexBootstrap()
	}

	claudeInputTokens := helps.NewClaudeInputTokenState(from, to, responseFormat, originalPayload)
	var param any
	outputItemsByIndex := make(map[int64][]byte)
	var outputItemsFallback [][]byte

	var bufferedChunks [][]byte
	// bufferedFrames counts every websocket message read during bootstrap, including the ones the
	// loop skips, so a peer that only sends frames the loop ignores cannot keep the window open.
	bufferedFrames := 0
	bufferedBytes := 0
	var initialChunks [][]byte
	immediateTerminal := false
	immediateIncomplete := false
	// bootstrapTerminalErr holds a non-overload terminal failure seen while buffering. It is
	// delivered as an in-stream chunk after the buffered handshake so downstream behaviour stays
	// identical to the unbuffered path instead of silently turning into a credential failover.
	var bootstrapTerminalErr error
	var bootstrapDisconnectErr error
	sawOutputDelta := false

	if buffering {
		for {
			if ctx != nil && ctx.Err() != nil {
				if sess != nil {
					sess.clearActiveConnection(connection, readCh)
					unlockStreamSession()
					if isEphemeralSession {
						closeCodexWebsocketSession(sess, "context_done")
					}
				} else {
					_ = closer.Close()
				}
				return nil, ctx.Err()
			}
			msgType, payload, errRead := readCodexWebsocketMessage(ctx, sess, connection, readCh, requestSignal)
			if errRead != nil {
				mappedErr := codexWebsocketTurnEventID(mapCodexWebsocketReadError(errRead), originalPayload)
				if sess != nil {
					e.invalidateUpstreamConn(sess, connection, "read_error", mappedErr)
					sess.clearActiveConnection(connection, readCh)
					unlockStreamSession()
					if isEphemeralSession {
						closeCodexWebsocketSession(sess, "read_error")
					}
				} else {
					logCodexWebsocketDisconnected(executionSessionID, authID, wsURL, "read_error", mappedErr)
					_ = closer.Close()
				}
				helps.RecordAPIWebsocketError(ctx, e.cfg, "read", mappedErr)
				reporter.PublishFailure(ctx, mappedErr)
				return nil, mappedErr
			}
			// Count every message ReadMessage returns, including the ones this loop goes on to skip,
			// so a peer sending only skippable text frames still closes the window. Control frames
			// are not counted: the websocket library answers ping and pong inside ReadMessage and
			// never returns them, so only the read deadline bounds a peer that sends nothing else.
			// windowOpen is carried into the skip branches below rather than breaking here, because
			// this message has not been processed yet and dropping it would lose a token, or a
			// terminal event, from the turn.
			bufferedFrames++
			timeSinceStart := nowCodexBootstrap().Sub(bootstrapStart)
			timeoutReached := bootstrapTimeout > 0 && timeSinceStart >= bootstrapTimeout
			windowOpen := bufferedFrames <= codexBootstrapMaxBufferedFrames && !timeoutReached
			if !windowOpen && !exhaustionLogged {
				exhaustionLogged = true
				exhausted := "frame budget"
				if timeoutReached {
					exhausted = "time budget"
				}
				helps.LogWithRequestID(ctx).Debugf("codex websockets executor: bootstrap %s exhausted after %d messages read / %v; this message will be released", exhausted, bufferedFrames, timeSinceStart)
			}
			if msgType != websocket.TextMessage {
				if msgType == websocket.BinaryMessage {
					errBinary := fmt.Errorf("codex websockets executor: unexpected binary message")
					if sess != nil {
						e.invalidateUpstreamConn(sess, connection, "unexpected_binary", errBinary)
						sess.clearActiveConnection(connection, readCh)
						unlockStreamSession()
						if isEphemeralSession {
							closeCodexWebsocketSession(sess, "unexpected_binary")
						}
					} else {
						logCodexWebsocketDisconnected(executionSessionID, authID, wsURL, "unexpected_binary", errBinary)
						_ = closer.Close()
					}
					helps.RecordAPIWebsocketError(ctx, e.cfg, "unexpected_binary", errBinary)
					reporter.PublishFailure(ctx, errBinary)
					return nil, errBinary
				}
				// No window check here: ReadMessage only ever returns text or binary, and binary
				// returned just above, so nothing reaches this line. The empty-payload skip below
				// is the reachable one and does consult the window.
				continue
			}

			payload = bytes.TrimSpace(payload)
			if len(payload) == 0 {
				if !windowOpen {
					break
				}
				continue
			}
			reporter.MarkFirstResponseByte()
			reporter.ObserveUpstreamResponseBytes(len(payload))
			reporter.ObserveWebsocketDiagnostics(payload)
			reporter.ObserveTimingMessage(to.String(), payload)
			observeCodexTokenEvent(reporter, payload)
			payload = applyCodexIdentityConfuseResponsePayload(payload, identityState)
			helps.AppendCodexAPIWebsocketResponse(ctx, e.cfg, payload)
			helps.EmitWebSocketResponseEvent(ctx, opts, auth, e.Identifier(), req.Model, payload)
			payload = helps.RestoreCodexMultiAgentV2Response(payload, restoreMultiAgentV2)
			reporter.ObserveResponseModel(payload)

			if wsErr, ok := parseCodexWebsocketErrorWithCooling(payload, e.modelLevelCooling()); ok {
				if sess != nil {
					e.invalidateUpstreamConnWithoutDisconnectNotify(sess, connection, "upstream_error", wsErr)
					if timeoutReached && len(bufferedChunks) > 0 {
						bootstrapDisconnectErr = wsErr
					}
					sess.clearActiveConnection(connection, readCh)
					unlockStreamSession()
				} else {
					logCodexWebsocketDisconnected(executionSessionID, authID, wsURL, "upstream_error", wsErr)
					_ = closer.Close()
				}
				if errClearReplay := clearCodexReasoningReplayOnWebsocketError(ctx, replayScope, payload); errClearReplay != nil {
					if isEphemeralSession {
						closeCodexWebsocketSession(sess, "replay_clear_error")
					}
					helps.RecordAPIWebsocketError(ctx, e.cfg, "replay_clear_error", errClearReplay)
					reporter.PublishFailure(ctx, errClearReplay)
					return nil, errClearReplay
				}
				helps.RecordAPIWebsocketError(ctx, e.cfg, "upstream_error", wsErr)
				reporter.PublishFailure(ctx, wsErr)
				if timeoutReached {
					helps.LogWithRequestID(ctx).Debugf("codex websockets executor: bootstrap error after %d messages read / %v, time budget exhausted; delivering in-stream", bufferedFrames, timeSinceStart)
					bootstrapTerminalErr = wsErr
					break
				}
				if isEphemeralSession {
					closeCodexWebsocketSession(sess, "upstream_error")
				}
				return nil, wsErr
			}
			if streamErr, terminalBody, ok := codexTerminalFailureErrWithCooling(payload, e.modelLevelCooling()); ok {
				// A transient capacity or usage-limit rejection during bootstrap is retried on
				// another credential, so the downstream websocket session must survive this
				// upstream teardown. Notifying the disconnect here (or when no buffered payload
				// chunk precedes the error) would close the client connection before the retry
				// can deliver anything.
				overloadFailover := isCodexOverloadBootstrapFailure(terminalBody)
				usageLimitFailover := isCodexUsageLimitError(terminalBody)
				accountQuotaFailover := isCodexAccountQuotaError(terminalBody)
				failoverPending := overloadFailover || usageLimitFailover || accountQuotaFailover
				if failoverPending && timeoutReached {
					failoverPending = false
					helps.LogWithRequestID(ctx).Debugf("codex websockets executor: bootstrap overload rejection after %d messages read / %v, time budget exhausted; delivering in-stream", bufferedFrames, timeSinceStart)
				}
				notifyDisconnect := !failoverPending && len(bufferedChunks) > 0
				if sess != nil {
					if notifyDisconnect && !timeoutReached {
						e.invalidateUpstreamConn(sess, connection, "terminal_failure", streamErr)
					} else {
						e.invalidateUpstreamConnWithoutDisconnectNotify(sess, connection, "terminal_failure", streamErr)
						if notifyDisconnect {
							bootstrapDisconnectErr = streamErr
						}
					}
					sess.clearActiveConnection(connection, readCh)
					unlockStreamSession()
				} else {
					logCodexWebsocketDisconnected(executionSessionID, authID, wsURL, "terminal_failure", streamErr)
					_ = closer.Close()
				}
				if errClearReplay := clearCodexReasoningReplayOnInvalidSignature(ctx, replayScope, streamErr.StatusCode(), terminalBody); errClearReplay != nil {
					if isEphemeralSession {
						closeCodexWebsocketSession(sess, "replay_clear_error")
					}
					helps.RecordAPIWebsocketError(ctx, e.cfg, "replay_clear_error", errClearReplay)
					reporter.PublishFailure(ctx, errClearReplay)
					return nil, errClearReplay
				}
				helps.RecordAPIWebsocketError(ctx, e.cfg, "upstream_error", streamErr)
				reporter.PublishFailure(ctx, streamErr)
				if failoverPending {
					if isEphemeralSession {
						closeCodexWebsocketSession(sess, "bootstrap_overload")
					}
					// Fail the attempt before the downstream headers are committed so the
					// conductor can transparently retry on another credential, and report the
					// status the upstream refused to put on the wire.
					if accountQuotaFailover || usageLimitFailover {
						helps.LogWithRequestID(ctx).Debugf("codex websockets executor: bootstrap quota rejection after %d messages read, failing over", bufferedFrames)
						return nil, streamErr
					}
					helps.LogWithRequestID(ctx).Debugf("codex websockets executor: bootstrap overload rejection after %d messages read, failing over", bufferedFrames)
					if overloadFailover {
						if streamErr.StatusCode() == http.StatusTooManyRequests && streamErr.RetryAfter() != nil {
							return nil, streamErr
						}
						return nil, newCodexBootstrapOverloadErrWithRetryAfter(terminalBody, streamErr.RetryAfter())
					}
					return nil, streamErr
				}
				bootstrapTerminalErr = streamErr
				break
			}

			prepared.sessionReceipt.Observe(payload)
			eventType := ojson.GetBytesNoCopy(payload, "type").String()
			isTerminalEvent := eventType == "response.completed" || eventType == "response.done" || eventType == "response.incomplete" || eventType == "response.failed" || eventType == "error"
			if helps.HasMeaningfulCodexOutputDelta(payload) {
				sawOutputDelta = true
			}
			if helps.IsCodexTerminalEmptyIncomplete(payload, len(outputItemsByIndex)+len(outputItemsFallback), sawOutputDelta) {
				streamErr := newCodexEmptyIncompleteStreamError()
				helps.RecordAPIWebsocketError(ctx, e.cfg, "upstream_error", streamErr)
				detail, _ := helps.ParseCodexUsage(payload)
				reporter.PublishFailureWithDetail(ctx, detail, streamErr)
				if sess != nil {
					e.invalidateUpstreamConn(sess, connection, "terminal_empty_incomplete", streamErr)
					sess.clearActiveConnection(connection, readCh)
					unlockStreamSession()
				} else if closer != nil {
					_ = closer.Close()
				}
				bootstrapTerminalErr = streamErr
				break
			}
			if eventType == "response.output_item.done" {
				collectCodexOutputItemDone(payload, outputItemsByIndex, &outputItemsFallback)
			}
			completedPayload := payload
			if eventType == "response.completed" || eventType == "response.done" || eventType == "response.incomplete" {
				sess.rememberEffort(payload, effortUpdate)
				completedPayload = normalizeCodexWebsocketCompletion(completedPayload)
				if !preserveNativeOutput {
					completedPayload = patchCodexCompletedOutput(completedPayload, outputItemsByIndex, outputItemsFallback)
				}
				if eventType != "response.incomplete" {
					identityState.affinity.complete(completedPayload)
					cacheCodexReasoningReplayFromCompleted(replayScope, completedPayload)
				}
				if detail, ok := helps.ParseCodexUsageWithOutputItems(completedPayload, outputItemsByIndex, outputItemsFallback); ok {
					reporter.Publish(ctx, detail)
				} else {
					reporter.EnsurePublished(ctx)
				}
				publishCodexImageToolUsageWithOutputItems(ctx, reporter, clientBody, completedPayload, outputItemsByIndex, outputItemsFallback)
			}

			var currentChunks [][]byte
			if cliproxyexecutor.DownstreamWebsocket(ctx) {
				if eventType == "response.completed" || eventType == "response.done" || eventType == "response.incomplete" {
					payload = completedPayload
				}
				clientPayload := applyCodexIdentityExposeResponsePayload(payload, identityState)
				downstreamPayload := helps.EnsureResponsesUsageDetails(clientPayload)
				currentChunks = [][]byte{downstreamPayload}
			} else {
				payload = normalizeCodexWebsocketCompletion(payload)
				if eventType == "response.completed" || eventType == "response.done" || eventType == "response.incomplete" {
					payload = completedPayload
				}
				clientPayload := applyCodexIdentityExposeResponsePayload(payload, identityState)
				line := encodeCodexWebsocketAsSSE(clientPayload)
				currentChunks = helps.TranslateStreamWithClaudeInputTokens(ctx, to, responseFormat, req.Model, originalPayload, clientBody, line, &param, claudeInputTokens)
			}

			// !isTerminalEvent is redundant against the closed allow-list, which admits no terminal
			// type, and the empty-payload rule cannot fire on a payload already known non-empty. It
			// stays as the guard a reader expects to find, and its SSE counterpart is !terminalSuccess.
			if windowOpen && isCodexBootstrapBufferableEvent(eventType, payload) && !isTerminalEvent {
				frameBytes := len(payload)
				for i := range currentChunks {
					frameBytes += len(currentChunks[i])
				}
				if bufferedBytes+frameBytes <= codexBootstrapMaxBufferedBytes {
					bufferedBytes += frameBytes
					bufferedChunks = append(bufferedChunks, currentChunks...)
					continue
				}
				helps.LogWithRequestID(ctx).Debugf("codex websockets executor: bootstrap byte limit reached after %d messages / %d bytes, releasing stream without overload probing", bufferedFrames, bufferedBytes)
			}

			initialChunks = currentChunks
			if isTerminalEvent {
				immediateTerminal = true
				immediateIncomplete = eventType == "response.incomplete"
			}
			break
		}
	}

	chanCapacity := len(bufferedChunks) + len(initialChunks)
	if bootstrapTerminalErr != nil || (immediateIncomplete && len(initialChunks) == 0) {
		chanCapacity++
	}
	out := make(chan cliproxyexecutor.StreamChunk, chanCapacity)
	for _, chunk := range bufferedChunks {
		out <- cliproxyexecutor.StreamChunk{Payload: chunk}
	}
	for _, chunk := range initialChunks {
		out <- cliproxyexecutor.StreamChunk{Payload: chunk, Incomplete: immediateIncomplete}
	}
	if immediateIncomplete && len(initialChunks) == 0 {
		out <- cliproxyexecutor.StreamChunk{Incomplete: true}
	}
	if bootstrapTerminalErr != nil {
		if isEphemeralSession {
			closeCodexWebsocketSession(sess, "bootstrap_terminal_error")
		}
		if bootstrapDisconnectErr != nil && sess != nil {
			// Deliver the buffered payloads and terminal error to the conductor before
			// notifying the downstream websocket disconnect; otherwise the disconnect can
			// cancel the request context before the conductor reads the terminal error.
			errCh := make(chan cliproxyexecutor.StreamChunk)
			go func() {
				defer close(errCh)
				sendChunk := func(chunk cliproxyexecutor.StreamChunk) bool {
					if ctx == nil {
						errCh <- chunk
						return true
					}
					select {
					case errCh <- chunk:
						return true
					case <-ctx.Done():
						return false
					}
				}
				for _, chunk := range bufferedChunks {
					if !sendChunk(cliproxyexecutor.StreamChunk{Payload: chunk}) {
						sess.notifyUpstreamDisconnect(bootstrapDisconnectErr)
						return
					}
				}
				_ = sendChunk(cliproxyexecutor.StreamChunk{Err: bootstrapTerminalErr})
				sess.notifyUpstreamDisconnect(bootstrapDisconnectErr)
			}()
			return &cliproxyexecutor.StreamResult{Headers: upstreamHeaders, Chunks: errCh}, nil
		}
		// The upstream connection was already invalidated and released in the terminal-failure
		// branch above, so only the buffered payloads plus the in-stream error remain to emit.
		out <- cliproxyexecutor.StreamChunk{Err: bootstrapTerminalErr}
		close(out)
		return &cliproxyexecutor.StreamResult{Headers: upstreamHeaders, Chunks: out}, nil
	}
	if immediateTerminal {
		if sess != nil {
			sess.clearActiveConnection(connection, readCh)
			unlockStreamSession()
			if isEphemeralSession {
				closeCodexWebsocketSession(sess, "completed")
			}
		} else {
			logCodexWebsocketDisconnected(executionSessionID, authID, wsURL, "completed", nil)
			if errClose := closer.Close(); errClose != nil {
				log.Errorf("codex websockets executor: close websocket error: %v", errClose)
			}
		}
		close(out)
		return &cliproxyexecutor.StreamResult{Headers: upstreamHeaders, Chunks: out}, nil
	}

	affinityGuard.HandOff()
	emittedPayload := len(bufferedChunks) > 0 || len(initialChunks) > 0

	go func() {
		defer close(out)
		defer identityState.affinity.close()
		terminateReason := "completed"
		var terminateErr error

		defer func() {
			if sess != nil {
				sess.clearActiveConnection(connection, readCh)
				unlockStreamSession()
				if isEphemeralSession {
					closeCodexWebsocketSession(sess, terminateReason)
				}
				return
			}
			logCodexWebsocketDisconnected(executionSessionID, authID, wsURL, terminateReason, terminateErr)
			if errClose := closer.Close(); errClose != nil {
				log.Errorf("codex websockets executor: close websocket error: %v", errClose)
			}
		}()

		send := func(chunk cliproxyexecutor.StreamChunk) bool {
			if chunk.Err != nil {
				chunk.Err = withCodexReasoningReplayScope(chunk.Err, replayScope)
			}
			if ctx == nil {
				out <- chunk
				return true
			}
			select {
			case out <- chunk:
				return true
			case <-ctx.Done():
				return false
			}
		}

		for {
			if ctx != nil && ctx.Err() != nil {
				terminateReason = "context_done"
				terminateErr = ctx.Err()
				_ = send(cliproxyexecutor.StreamChunk{Err: ctx.Err()})
				return
			}
			msgType, payload, errRead := readCodexWebsocketMessage(ctx, sess, connection, readCh, requestSignal)
			if errRead != nil {
				if sess != nil && ctx != nil && ctx.Err() != nil {
					terminateReason = "context_done"
					terminateErr = ctx.Err()
					_ = send(cliproxyexecutor.StreamChunk{Err: ctx.Err()})
					return
				}
				mappedErr := codexWebsocketTurnEventID(mapCodexWebsocketReadError(errRead), originalPayload)
				terminateReason = "read_error"
				terminateErr = mappedErr
				helps.RecordAPIWebsocketError(ctx, e.cfg, "read", mappedErr)
				reporter.PublishFailure(ctx, mappedErr)
				_ = send(cliproxyexecutor.StreamChunk{Err: mappedErr})
				return
			}
			if msgType != websocket.TextMessage {
				if msgType == websocket.BinaryMessage {
					unexpectedErr := fmt.Errorf("codex websockets executor: unexpected binary message")
					terminateReason = "unexpected_binary"
					terminateErr = unexpectedErr
					helps.RecordAPIWebsocketError(ctx, e.cfg, "unexpected_binary", unexpectedErr)
					reporter.PublishFailure(ctx, unexpectedErr)
					if sess != nil {
						e.invalidateUpstreamConn(sess, connection, "unexpected_binary", unexpectedErr)
					}
					_ = send(cliproxyexecutor.StreamChunk{Err: unexpectedErr})
					return
				}
				continue
			}

			payload = bytes.TrimSpace(payload)
			if len(payload) == 0 {
				continue
			}
			reporter.MarkFirstResponseByte()
			reporter.ObserveUpstreamResponseBytes(len(payload))
			reporter.ObserveWebsocketDiagnostics(payload)
			reporter.ObserveTimingMessage(to.String(), payload)
			observeCodexTokenEvent(reporter, payload)
			payload = applyCodexIdentityConfuseResponsePayload(payload, identityState)
			helps.AppendCodexAPIWebsocketResponse(ctx, e.cfg, payload)
			helps.EmitWebSocketResponseEvent(ctx, opts, auth, e.Identifier(), req.Model, payload)
			payload = helps.RestoreCodexMultiAgentV2Response(payload, restoreMultiAgentV2)
			reporter.ObserveResponseModel(payload)

			if wsErr, ok := parseCodexWebsocketErrorWithCooling(payload, e.modelLevelCooling()); ok {
				terminateReason = "upstream_error"
				terminateErr = wsErr
				// The disconnect notification makes the downstream handler close the client and
				// cancel the request context, so it must follow delivery of the error to the
				// conductor; otherwise the cancellation can drop the error and its cooldown.
				// When no payload chunk has been emitted yet, the conductor may still fail over
				// to another credential on the same downstream websocket, so do not notify disconnect.
				if sess != nil {
					e.invalidateUpstreamConnWithoutDisconnectNotify(sess, connection, "upstream_error", wsErr)
					sess.clearActiveConnection(connection, readCh)
					unlockStreamSession()
				}
				if errClearReplay := clearCodexReasoningReplayOnWebsocketError(ctx, replayScope, payload); errClearReplay != nil {
					terminateErr = errClearReplay
					helps.RecordAPIWebsocketError(ctx, e.cfg, "replay_clear_error", errClearReplay)
					reporter.PublishFailure(ctx, errClearReplay)
					_ = send(cliproxyexecutor.StreamChunk{Err: errClearReplay})
					if emittedPayload {
						sess.notifyUpstreamDisconnect(wsErr)
					}
					return
				}
				helps.RecordAPIWebsocketError(ctx, e.cfg, "upstream_error", wsErr)
				reporter.PublishFailure(ctx, wsErr)
				_ = send(cliproxyexecutor.StreamChunk{Err: wsErr})
				if emittedPayload {
					sess.notifyUpstreamDisconnect(wsErr)
				}
				return
			}
			if streamErr, terminalBody, ok := codexTerminalFailureErrWithCooling(payload, e.modelLevelCooling()); ok {
				terminateReason = "upstream_error"
				terminateErr = streamErr
				// Publish the downstream disconnect only after an in-stream error was delivered,
				// see the upstream error branch above.
				if sess != nil {
					e.invalidateUpstreamConnWithoutDisconnectNotify(sess, connection, "terminal_failure", streamErr)
					sess.clearActiveConnection(connection, readCh)
					unlockStreamSession()
				}
				if errClearReplay := clearCodexReasoningReplayOnInvalidSignature(ctx, replayScope, streamErr.StatusCode(), terminalBody); errClearReplay != nil {
					terminateErr = errClearReplay
					helps.RecordAPIWebsocketError(ctx, e.cfg, "replay_clear_error", errClearReplay)
					reporter.PublishFailure(ctx, errClearReplay)
					_ = send(cliproxyexecutor.StreamChunk{Err: errClearReplay})
					if emittedPayload {
						sess.notifyUpstreamDisconnect(streamErr)
					}
					return
				}
				helps.RecordAPIWebsocketError(ctx, e.cfg, "upstream_error", streamErr)
				reporter.PublishFailure(ctx, streamErr)
				_ = send(cliproxyexecutor.StreamChunk{Err: streamErr})
				if emittedPayload {
					sess.notifyUpstreamDisconnect(streamErr)
				}
				return
			}

			prepared.sessionReceipt.Observe(payload)
			eventType := ojson.GetBytesNoCopy(payload, "type").String()
			isTerminalEvent := eventType == "response.completed" || eventType == "response.done" || eventType == "response.incomplete" || eventType == "response.failed" || eventType == "error"
			if helps.HasMeaningfulCodexOutputDelta(payload) {
				sawOutputDelta = true
			}
			if helps.IsCodexTerminalEmptyIncomplete(payload, len(outputItemsByIndex)+len(outputItemsFallback), sawOutputDelta) {
				streamErr := newCodexEmptyIncompleteStreamError()
				helps.RecordAPIResponseError(ctx, e.cfg, streamErr)
				detail, _ := helps.ParseCodexUsage(payload)
				reporter.PublishFailureWithDetail(ctx, detail, streamErr)
				if sess != nil {
					e.invalidateUpstreamConn(sess, connection, "terminal_empty_incomplete", streamErr)
					unlockStreamSession()
				}
				_ = send(cliproxyexecutor.StreamChunk{Err: streamErr})
				terminateReason = "terminal_empty_incomplete"
				terminateErr = streamErr
				return
			}
			if eventType == "response.output_item.done" {
				collectCodexOutputItemDone(payload, outputItemsByIndex, &outputItemsFallback)
			}
			completedPayload := payload
			if eventType == "response.completed" || eventType == "response.done" || eventType == "response.incomplete" {
				sess.rememberEffort(payload, effortUpdate)
				completedPayload = normalizeCodexWebsocketCompletion(completedPayload)
				if !preserveNativeOutput {
					completedPayload = patchCodexCompletedOutput(completedPayload, outputItemsByIndex, outputItemsFallback)
				}
				if eventType != "response.incomplete" {
					identityState.affinity.complete(completedPayload)
					cacheCodexReasoningReplayFromCompleted(replayScope, completedPayload)
				}
				if detail, ok := helps.ParseCodexUsageWithOutputItems(completedPayload, outputItemsByIndex, outputItemsFallback); ok {
					reporter.Publish(ctx, detail)
				} else {
					reporter.EnsurePublished(ctx)
				}
				publishCodexImageToolUsageWithOutputItems(ctx, reporter, clientBody, completedPayload, outputItemsByIndex, outputItemsFallback)
			}

			if cliproxyexecutor.DownstreamWebsocket(ctx) {
				if eventType == "response.completed" || eventType == "response.done" || eventType == "response.incomplete" {
					payload = completedPayload
				}
				clientPayload := applyCodexIdentityExposeResponsePayload(payload, identityState)
				downstreamPayload := helps.EnsureResponsesUsageDetails(clientPayload)
				if !send(cliproxyexecutor.StreamChunk{Payload: downstreamPayload, Incomplete: eventType == "response.incomplete"}) {
					terminateReason = "context_done"
					terminateErr = ctx.Err()
					return
				}
				emittedPayload = true
				if isTerminalEvent {
					return
				}
				continue
			}

			payload = normalizeCodexWebsocketCompletion(payload)
			if eventType == "response.completed" || eventType == "response.done" || eventType == "response.incomplete" {
				payload = completedPayload
			}
			eventType = ojson.GetBytesNoCopy(payload, "type").String()
			isIncomplete := eventType == "response.incomplete"
			clientPayload := applyCodexIdentityExposeResponsePayload(payload, identityState)
			line := encodeCodexWebsocketAsSSE(clientPayload)
			chunks := helps.TranslateStreamWithClaudeInputTokens(ctx, to, responseFormat, req.Model, originalPayload, clientBody, line, &param, claudeInputTokens)
			for i := range chunks {
				if !send(cliproxyexecutor.StreamChunk{Payload: chunks[i], Incomplete: isIncomplete}) {
					terminateReason = "context_done"
					terminateErr = ctx.Err()
					return
				}
				emittedPayload = true
			}
			if isIncomplete && len(chunks) == 0 {
				if !send(cliproxyexecutor.StreamChunk{Incomplete: true}) {
					terminateReason = "context_done"
					terminateErr = ctx.Err()
					return
				}
			}
			if isTerminalEvent || eventType == "response.completed" || eventType == "response.done" || eventType == "response.incomplete" {
				return
			}
		}
	}()

	return &cliproxyexecutor.StreamResult{Headers: upstreamHeaders, Chunks: out}, nil
}

// codexWebsocketPrepared contains the request pipeline output shared by the
// ordinary per-response stream and subsequent creates on a duplex connection.
type codexWebsocketPrepared struct {
	redactCompaction     bool
	requestServiceTier   string
	identityState        codexIdentityConfuseState
	upstreamBody         []byte
	from                 sdktranslator.Format
	responseFormat       sdktranslator.Format
	to                   sdktranslator.Format
	preserveNativeOutput bool
	originalPayload      []byte
	clientBody           []byte
	upstreamModel        string
	wsURL                string
	wsHeaders            http.Header
	useSIWC              bool
	replayScope          codexReasoningReplayScope
	plaintextTools       multiagentv2.PlaintextToolProvenance
	optimizeMultiAgentV2 bool
	multiAgentV2Conflict bool
	sessionInstructions  helps.CodexInstructionTurn
	sessionReceipt       helps.CodexInstructionReceipt

	// Immutable pre-payload JSON value for duplex inheritance; never rebuild from clientBody.
	// An empty Go string means absent, not an explicitly empty JSON string.
	unconfiguredInstructions string
}

func (e *CodexWebsocketsExecutor) prepareCodexWebsocketStream(ctx context.Context, auth *cliproxyauth.Auth, req cliproxyexecutor.Request, opts cliproxyexecutor.Options, sessions ...*codexWebsocketSession) (*codexWebsocketPrepared, error) {
	if errPrev := helps.RejectSyntheticCompactionPreviousResponseID(ctx, req.Payload); errPrev != nil {
		return nil, errPrev
	}
	baseModel := thinking.ParseSuffix(req.Model).ModelName
	modelHeaderProfile := resolveCodexModelHeaderProfile(baseModel)
	isCompat, errExpand := e.expandCodexResponsesCompaction(ctx, auth, &req, &opts, baseModel)
	if errExpand != nil {
		return nil, compactionExpandError(errExpand)
	}
	apiKey, baseURL := codexCredsForRequest(ctx, auth, opts.Headers)
	if errSIWC := ensureCodexSIWCCredentialsForRequest(ctx, auth, apiKey, opts.Headers); errSIWC != nil {
		return nil, errSIWC
	}
	useSIWC := codexUseSIWCForRequest(ctx, auth, opts.Headers)
	if baseURL == "" {
		if useSIWC {
			baseURL = defaultOpenAISIWCBaseURL
		} else {
			baseURL = "https://chatgpt.com/backend-api/codex"
		}
	}
	var err error
	req, affinityActive := e.prepareCodexAffinityRequest(ctx, auth, req, opts)
	from := opts.SourceFormat
	responseFormat := cliproxyexecutor.ResponseFormatOrSource(opts)
	preserveNativeOutput := helps.IsNativeCodexRequest(req.Payload, opts)
	nativeAPI := nativeOpenAIResponses(auth, baseURL)
	to := sdktranslator.FromString("codex")
	originalPayload := req.Payload
	if len(opts.OriginalRequest) > 0 {
		originalPayload = opts.OriginalRequest
	}
	translateOriginal, useDocForOriginalTools := prepareCodexOriginalPayloadMode(e.cfg, "codex-websockets", baseModel, to.String(), originalPayload, req.Payload, req, opts, auth, !useSIWC)
	var translateOriginalPayload []byte
	if translateOriginal {
		translateOriginalPayload = originalPayload
	}
	targetModel := resolveResponsesSignatureTargetModel(baseModel, req, opts)
	originalTranslated, doc, inputItems, updatesChanged, err := translateCodexRequestPairDocWithUpdateIntentContext(ctx, from, codexRequestTarget(from, nativeAPI), targetModel, translateOriginalPayload, req.Payload, true, isCompat)
	if err != nil {
		return nil, err
	}
	if translateOriginal {
		originalTranslated = helps.SetStringIfDifferent(originalTranslated, "model", baseModel)
	}
	if shouldPreserveFullCodexOpenAIInclude(ctx, auth, baseURL, opts.Headers) {
		if translateOriginal {
			originalTranslated = helps.PreserveCodexOpenAIResponsesInclude(originalTranslated, originalPayload, from)
		}
		helps.PreserveCodexOpenAIResponsesIncludeDoc(doc, req.Payload, from)
	}
	if shouldNormalizeCodexInputAudioToDataURL(ctx, auth, baseURL, opts.Headers) {
		if translateOriginal {
			originalTranslated = helps.NormalizeCodexInputAudio(originalTranslated)
		}
		inputItems, _ = helps.NormalizeCodexInputAudioDocWithItems(doc, inputItems)
	}
	if !nativeAPI {
		normalizeCodexOutputBudgetDoc(doc)
	}
	helps.SetStringIfDifferentDoc(doc, "model", baseModel)

	persistent, inputItems, err := helps.ApplyCodexRequestThinkingDocWithItemsContext(ctx, doc, inputItems, req, opts, to, codexTargetsChatGPTBackend(ctx, auth, baseURL, opts.Headers), updatesChanged)
	if err != nil {
		return nil, err
	}

	instructionsResult := ojson.GetBytesNoCopy(req.Payload, "instructions")
	hasExplicitInstructions := instructionsResult.Exists() && strings.TrimSpace(instructionsResult.String()) != ""
	var originalDoc *ojson.Doc
	if useDocForOriginalTools {
		originalDoc = doc
	}
	ctx = helps.WithPayloadFinalizer(ctx, helps.NewPayloadFinalizerWithOriginalDoc(e.cfg, "codex-websockets", baseModel, to.String(), "", originalTranslated, originalDoc, req, opts, auth))
	helps.SetStringIfDifferentDoc(doc, "model", baseModel)
	if !nativeAPI && !cliproxyexecutor.DownstreamWebsocket(ctx) && codexHTTPToWebsocketsEnabled(auth) {
		normalizeCodexHTTPOptionsDoc(doc, true)
	}
	// Do not let a built-in empty default become caller-provided on the next turn.
	hadUnconfiguredInstructions := doc.Get("instructions").Exists()
	if !nativeAPI {
		inputItems, _ = ensureWebSearchToolForHistoryDocWithItems(doc, inputItems, opts.Headers)
		if !useSIWC {
			normalizeCodexInstructionsDoc(doc, preserveNativeOutput)
			if helps.ResolveCodexDisableImageGenerationMode(e.cfg, auth) == config.DisableImageGenerationOff {
				checkModel := req.Model
				if strings.TrimSpace(checkModel) == "" {
					checkModel = baseModel
				}
				ensureImageGenerationToolDocWithItems(doc, inputItems, checkModel, auth, opts.Headers)
				if !codexAuthUsesAPIKey(auth) {
					inputItems, _ = normalizeCodexImageGenerationToolsDocWithItems(doc, inputItems)
				}
			}
		}
		normalizeCodexWebsocketParallelToolCallsDoc(doc, opts.Headers)
		helps.NormalizeCodexToolSchemasDoc(doc)
	}
	multiAgentV2Conflict := helps.HasCodexMultiAgentV2NamespaceConflictDocWithItems(doc, inputItems)
	var plaintextTools multiagentv2.PlaintextToolProvenance
	if e.cfg != nil && e.cfg.Client.Codex.OptimizeMultiAgentV2 {
		var prepared []byte
		prepared, plaintextTools = multiagentv2.PreparePlaintextTools(ctx, opts.Headers, doc.Bytes(), e.cfg)
		doc = ojson.NewDoc(prepared)
		inputItems = nil
	}
	inputItems, optimizeMultiAgentV2, err := optimizeCodexMultiAgentV2Doc(ctx, doc, inputItems, opts.Headers, e.cfg, auth, isCompat)
	if err != nil {
		return nil, err
	}
	var replayScope codexReasoningReplayScope
	inputItems, replayScope, _, err = prepareCodexReplayDoc(ctx, from, req, opts, doc, inputItems)
	if err != nil {
		return nil, err
	}
	inputItems, _ = sanitizeOpenAIResponsesReasoningEncryptedContentWithCompatModelAndBaseURLItemsDocWithItems(ctx, "codex websockets executor", doc, inputItems, isCompat, targetModel, baseURL)

	httpURL := strings.TrimSuffix(baseURL, "/") + "/responses"
	wsURL, err := buildCodexResponsesWebsocketURL(httpURL)
	if err != nil {
		return nil, err
	}

	base, wsHeaders, errPromptCache := prepareCodexWebsocketPromptCacheDoc(ctx, from, req, doc, opts.Headers, affinityActive, nativeAPI)
	if errPromptCache != nil {
		return nil, errPromptCache
	}
	var idsChanged bool
	if inputItems != nil {
		idsChanged = helps.SanitizeCodexInputItemIDsDocWithItems(doc, inputItems)
	} else {
		idsChanged = helps.SanitizeCodexInputItemIDsDoc(doc)
	}
	if idsChanged {
		inputItems = nil
	}
	// Retain explicit clearing intent before SIWC removes empty instructions.
	// The outbound body still follows SIWC cleanup; only inheritance keeps the value.
	var unconfiguredInstructions string
	if hadUnconfiguredInstructions {
		unconfiguredInstructions = strings.Clone(doc.Get("instructions").Raw)
	}
	if useSIWC {
		inputItems, _ = applyCodexSIWCWebsocketBodyRulesDocWithItems(doc, inputItems, hasExplicitInstructions, cliproxyexecutor.Options{KeepTopLevelEffort: thinking.HasThinkingSuffix(req.Model)})
	}
	var sess *codexWebsocketSession
	if len(sessions) > 0 {
		sess = sessions[0]
	}
	sessionInstructions, errSession := e.prepareSessionInstructions(ctx, doc, auth, req, opts, sess, wsURL, useSIWC)
	if errSession != nil {
		return nil, errSession
	}
	if err = persistent.Apply(ctx, doc, req, opts, false); err != nil {
		return nil, err
	}
	body := doc.Bytes()
	body, err = finalizeCodexPayloadForWire(ctx, body, baseModel)
	if err != nil {
		return nil, err
	}
	replayScope = codexReasoningReplayScopeFromRequest(ctx, from, req, opts, body)
	replayScope.persistent = persistent
	clientBody := body
	upstreamBody, wsHeaders, identityState, affinityGuard, err := e.prepareCodexWebsocketUpstreamIdentity(ctx, auth, req, from, httpURL, originalPayload, body, opts.Headers, wsHeaders, base, affinityActive, nativeAPI)
	if err != nil {
		return nil, err
	}
	defer affinityGuard.Close()
	if errFinal := sessionInstructions.ValidateFinal(upstreamBody, from); errFinal != nil {
		return nil, errFinal
	}
	upstreamModel := strings.TrimSpace(ojson.GetBytesNoCopy(upstreamBody, "model").String())
	if upstreamModel == "" {
		upstreamModel = strings.TrimSpace(doc.Get("model").String())
	}
	wsHeaders = finalizeCodexWebsocketHeaders(ctx, wsHeaders, auth, apiKey, e.cfg, preserveNativeOutput, upstreamModel, upstreamBody, opts.Headers, modelHeaderProfile, &identityState)
	// Validate the final wire payload: payload rules applied during the wire
	// finalize may strip or filter the hosted image tool before this point.
	if bytes.Contains(upstreamBody, []byte(`"image_generation"`)) {
		if errValidate := helps.ValidateCodexHostedImageGenerationDoc(ojson.NewDoc(upstreamBody), wsHeaders, e.cfg, !useSIWC && !codexAuthUsesAPIKey(auth)); errValidate != nil {
			return nil, errValidate
		}
	}

	affinityGuard.HandOff()
	return &codexWebsocketPrepared{
		from:                 from,
		responseFormat:       responseFormat,
		to:                   to,
		preserveNativeOutput: preserveNativeOutput,
		originalPayload:      originalPayload,
		clientBody:           clientBody,
		upstreamBody:         upstreamBody,
		identityState:        identityState,
		upstreamModel:        upstreamModel,
		wsURL:                wsURL,
		wsHeaders:            wsHeaders,
		useSIWC:              useSIWC,
		replayScope:          replayScope,
		plaintextTools:       plaintextTools,
		optimizeMultiAgentV2: optimizeMultiAgentV2,
		multiAgentV2Conflict: multiAgentV2Conflict,
		sessionInstructions:  sessionInstructions,

		unconfiguredInstructions: unconfiguredInstructions,
	}, nil
}
