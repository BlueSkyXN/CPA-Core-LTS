package executor

import (
	"bytes"
	"context"
	"fmt"
	"net/http"
	"strings"

	"github.com/MoeForge/moego/ojson"
	"github.com/gorilla/websocket"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/runtime/executor/helps"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/thinking"
	cliproxyauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	cliproxyexecutor "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
	sdktranslator "github.com/router-for-me/CLIProxyAPI/v8/sdk/translator"
)

func (e *CodexWebsocketsExecutor) Execute(ctx context.Context, auth *cliproxyauth.Auth, req cliproxyexecutor.Request, opts cliproxyexecutor.Options) (resp cliproxyexecutor.Response, err error) {
	ctx = e.withCodexExtraUserAgents(ctx)
	ctx = helps.EnsureSessionContext(ctx, opts, req.Payload)
	ctx = helps.WithCodexCommentaryPolicy(ctx, e.cfg)
	if opts.Alt == "responses/compact" {
		return e.CodexExecutor.executeCompact(ctx, auth, req, opts)
	}

	baseModel := thinking.ParseSuffix(req.Model).ModelName
	modelHeaderProfile := resolveCodexModelHeaderProfile(baseModel)
	isCompat, errExpand := e.expandCodexResponsesCompaction(ctx, auth, &req, &opts, baseModel)
	if errExpand != nil {
		return resp, compactionExpandError(errExpand)
	}
	if e.shouldCompactCompatResponsesTrigger(isCompat, req, opts) {
		return e.CodexExecutor.executeCodexResponsesCompaction(ctx, auth, req, opts)
	}
	if errPrev := helps.RejectSyntheticCompactionPreviousResponseID(ctx, req.Payload); errPrev != nil {
		return resp, errPrev
	}
	apiKey, baseURL := codexCredsForRequest(ctx, auth, opts.Headers)
	if errSIWC := ensureCodexSIWCCredentialsForRequest(ctx, auth, apiKey, opts.Headers); errSIWC != nil {
		return resp, errSIWC
	}
	useSIWC := codexUseSIWCForRequest(ctx, auth, opts.Headers)
	if baseURL == "" {
		if useSIWC {
			baseURL = defaultOpenAISIWCBaseURL
		} else {
			baseURL = "https://chatgpt.com/backend-api/codex"
		}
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

	req, affinityActive := e.prepareCodexAffinityRequest(ctx, auth, req, opts)
	from := opts.SourceFormat
	responseFormat := cliproxyexecutor.ResponseFormatOrSource(opts)
	nativeRequest := helps.IsNativeCodexRequest(req.Payload, opts)
	nativeAPI := nativeOpenAIResponses(auth, baseURL)
	to := sdktranslator.FromString("codex")
	reporter.EnableSemanticTiming(to.String())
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
	originalTranslated, doc, inputItems, updatesChanged, err := translateCodexRequestPairDocWithUpdateIntentContext(ctx, from, codexRequestTarget(from, nativeAPI), targetModel, translateOriginalPayload, req.Payload, false, isCompat)
	if err != nil {
		return resp, err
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
		return resp, err
	}

	instructionsResult := ojson.GetBytesNoCopy(req.Payload, "instructions")
	hasExplicitInstructions := instructionsResult.Exists() && strings.TrimSpace(instructionsResult.String()) != ""
	var originalDoc *ojson.Doc
	if useDocForOriginalTools {
		originalDoc = doc
	}
	ctx = helps.WithPayloadFinalizer(ctx, helps.NewPayloadFinalizerWithOriginalDoc(e.cfg, "codex-websockets", baseModel, to.String(), "", originalTranslated, originalDoc, req, opts, auth))
	helps.SetStringIfDifferentDoc(doc, "model", baseModel)
	helps.SetBoolIfDifferentDoc(doc, "stream", true)
	if !nativeAPI {
		if !cliproxyexecutor.DownstreamWebsocket(ctx) && codexHTTPToWebsocketsEnabled(auth) {
			normalizeCodexHTTPOptionsDoc(doc, false)
		} else {
			_ = doc.Delete("prompt_cache_retention")
			_ = doc.Delete("safety_identifier")
		}
		inputItems, _ = ensureWebSearchToolForHistoryDocWithItems(doc, inputItems, opts.Headers)
		if !useSIWC {
			normalizeCodexInstructionsDoc(doc, nativeRequest)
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
	inputItems, optimizeMultiAgentV2, err := optimizeCodexMultiAgentV2Doc(ctx, doc, inputItems, opts.Headers, e.cfg, auth, isCompat)
	if err != nil {
		return resp, err
	}
	inputItems, replayScope, _, err = prepareCodexReplayDoc(ctx, from, req, opts, doc, inputItems)
	if err != nil {
		return resp, err
	}
	inputItems, _ = sanitizeOpenAIResponsesReasoningEncryptedContentWithCompatModelAndBaseURLItemsDocWithItems(ctx, "codex websockets executor", doc, inputItems, isCompat, targetModel, baseURL)

	httpURL := strings.TrimSuffix(baseURL, "/") + "/responses"
	wsURL, err := buildCodexResponsesWebsocketURL(httpURL)
	if err != nil {
		return resp, err
	}

	base, wsHeaders, errPromptCache := prepareCodexWebsocketPromptCacheDoc(ctx, from, req, doc, opts.Headers, affinityActive, nativeAPI)
	if errPromptCache != nil {
		return resp, errPromptCache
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
	if useSIWC {
		inputItems, _ = applyCodexSIWCWebsocketBodyRulesDocWithItems(doc, inputItems, hasExplicitInstructions, cliproxyexecutor.Options{KeepTopLevelEffort: thinking.HasThinkingSuffix(req.Model)})
	}
	executionSessionID := executionSessionIDFromOptions(opts)
	var sess *codexWebsocketSession
	isEphemeralSession := false
	sessionLocked := false
	unlockSession := func() {
		if sess != nil && sessionLocked {
			sess.reqMu.Unlock()
			sessionLocked = false
		}
	}
	if executionSessionID != "" {
		sess = e.getOrCreateSession(executionSessionID)
		if sess != nil {
			sess.reqMu.Lock()
			sessionLocked = true
			defer unlockSession()
		}
	} else {
		isEphemeralSession = true
		sess = newEphemeralCodexWebsocketSession()
	}

	sessionInstructions, errSession := e.prepareSessionInstructions(ctx, doc, auth, req, opts, sess, wsURL, useSIWC)
	if errSession != nil {
		return resp, errSession
	}
	if err = persistent.Apply(ctx, doc, req, opts, false); err != nil {
		return resp, err
	}
	body := doc.Bytes()
	body, err = finalizeCodexPayloadForWire(ctx, body, baseModel)
	if err != nil {
		return resp, err
	}
	replayScope = codexReasoningReplayScopeFromRequest(ctx, from, req, opts, body)
	replayScope.persistent = persistent
	clientBody := body
	upstreamBody, wsHeaders, identityState, affinityGuard, err := e.prepareCodexWebsocketUpstreamIdentity(ctx, auth, req, from, httpURL, originalPayload, body, opts.Headers, wsHeaders, base, affinityActive, nativeAPI)
	if err != nil {
		return resp, err
	}
	defer affinityGuard.Close()
	if errFinal := sessionInstructions.ValidateFinal(upstreamBody, from); errFinal != nil {
		return resp, errFinal
	}
	upstreamModel := strings.TrimSpace(ojson.GetBytesNoCopy(upstreamBody, "model").String())
	if upstreamModel == "" {
		upstreamModel = strings.TrimSpace(doc.Get("model").String())
	}
	if upstreamModel != "" && upstreamModel != baseModel {
		reporter.SetUpstreamModel(upstreamModel)
	}
	reporter.SetCodexWebsocketMetadata(clientBody)
	reporter.SetTranslatedReasoningEffort(clientBody, to.String())
	reporter.SetOutboundServiceTier(upstreamBody)
	wsHeaders = finalizeCodexWebsocketHeaders(ctx, wsHeaders, auth, apiKey, e.cfg, nativeRequest, upstreamModel, upstreamBody, opts.Headers, modelHeaderProfile, &identityState)
	// Validate the final wire payload: payload rules applied during the wire
	// finalize may strip or filter the hosted image tool before this point.
	if bytes.Contains(upstreamBody, []byte(`"image_generation"`)) {
		if errValidate := helps.ValidateCodexHostedImageGenerationDoc(ojson.NewDoc(upstreamBody), wsHeaders, e.cfg, !useSIWC && !codexAuthUsesAPIKey(auth)); errValidate != nil {
			return resp, errValidate
		}
	}

	var authID, authLabel, authType, authValue string
	if auth != nil {
		authID = auth.ID
		authLabel = auth.Label
		authType, authValue = auth.AccountInfo()
	}

	wsReqBody := frameCodexWebsocketRequestBody(upstreamBody)
	wsReqLog := helps.UpstreamRequestLog{
		URL:       wsURL,
		Method:    "WEBSOCKET",
		Headers:   wsHeaders.Clone(),
		Body:      sessionInstructions.LogBody(wsReqBody),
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
	if cliproxyexecutor.RequiredUpstreamWebsocket(ctx) || sessionInstructions.ConnectionBound() {
		connection, closer = existingCodexWebsocketSessionConnection(sess, connectionKey)
		if connection.conn == nil {
			if errConn := sessionInstructions.OnConnection(nil); errConn != nil {
				return resp, errConn
			}
			return resp, cliproxyexecutor.NewUpstreamWebsocketReplayRequiredError()
		}
	} else {
		dialCtx = cliproxyexecutor.WithUpstreamAttemptTracker(ctx)
		connection, closer, respHS, errDial = e.ensureUpstreamConn(dialCtx, auth, sess, connectionKey, wsHeaders)
	}
	if errDial != nil {
		status, handshakeErr := codexWebsocketHandshakeFailure(ctx, e.cfg, wsReqLog, respHS, errDial, "dial")
		if sess != nil {
			sess.cancelActiveConnection(handshakeErr)
		}
		if opts.ExecutionLifecycle == nil && !cliproxyexecutor.DownstreamWebsocket(ctx) && shouldFallbackCodexHTTPOnDialFailure(respHS) {
			fellBackToHTTP = true
			unlockSession()
			return e.CodexExecutor.Execute(ctx, auth, req, opts)
		}
		unlockSession()
		if status == http.StatusUpgradeRequired {
			if cliproxyexecutor.UpstreamAttempted(dialCtx) {
				cliproxyexecutor.MarkUpstreamAttempt(ctx)
			}
			return resp, handshakeErr
		}
		if cliproxyexecutor.UpstreamAttempted(dialCtx) {
			cliproxyexecutor.MarkUpstreamAttempt(ctx)
		}
		return resp, handshakeErr
	}
	if errConn := sessionInstructions.OnConnection(connection.conn); errConn != nil {
		return resp, errConn
	}
	actualSessionHeader, actualSessionHeaderKnown := sess.affinityHeader(connection)
	if errBind := sess.bindExecutionLifecycle(opts, connection.conn, closer, req.Model); errBind != nil {
		unlockSession()
		closeWebsocketAfterBindFailure(sess, connection.conn, closer)
		return resp, errBind
	}
	var upstreamHeaders http.Header
	if respHS != nil {
		upstreamHeaders = respHS.Header.Clone()
		if !cliproxyexecutor.DownstreamWebsocket(ctx) {
			stripWebsocketUpgradeResponseHeaders(upstreamHeaders)
		}
	}
	recordAPIWebsocketHandshake(ctx, e.cfg, respHS)
	if isEphemeralSession {
		defer func() {
			reason := "completed"
			if err != nil {
				reason = "error"
			}
			closeCodexWebsocketSession(sess, reason)
		}()
	}

	var readCh chan codexWebsocketRead
	var requestSignal *codexWebsocketRequestSignal
	releaseActiveConnection := func() {
		if sess != nil && readCh != nil {
			sess.clearActiveConnection(connection, readCh)
		}
	}
	if sess != nil {
		readCh = make(chan codexWebsocketRead, 4096)
		var errActive error
		requestSignal, errActive = sess.setActiveConnection(connection, readCh)
		if errActive != nil {
			return resp, errActive
		}
		defer func() { releaseActiveConnection() }()
	}
	restoreMultiAgentV2 := !multiAgentV2Conflict && (optimizeMultiAgentV2 || sess.isMultiAgentV2Optimized(connection))

	effortUpdate := sess.inheritEffort(reporter, clientBody)
	sessionReceipt := sess.sessionInstructions.Sent(connection.conn, sessionInstructions)
	cliproxyexecutor.MarkUpstreamAttempt(ctx)
	reporter.ObserveUpstreamWebsocketRequestTo(wsReqBody, wsURL, actualSessionHeader)
	if errSend := writeCodexWebsocketRequest(ctx, sess, connection.conn, closer, wsReqBody); errSend != nil {
		reporter.ObserveWebsocketSendFailure()
		errSend = mapCodexWebsocketWriteError(sess, connection.conn, errSend)
		if sess != nil && !isEphemeralSession {
			if cliproxyexecutor.RequiredUpstreamWebsocket(ctx) {
				e.invalidateUpstreamConnWithoutDisconnectNotify(sess, connection, "send_error", errSend)
				if !shouldRetryCodexWebsocketSend(errSend) {
					helps.RecordAPIWebsocketError(ctx, e.cfg, "send", errSend)
					return resp, errSend
				}
				return resp, cliproxyexecutor.NewUpstreamWebsocketReplayRequiredError()
			}
			helps.RecordAPIWebsocketError(ctx, e.cfg, "send", errSend)
			e.invalidateUpstreamConn(sess, connection, "send_error", errSend)
			if !shouldRetryCodexWebsocketSend(errSend) {
				return resp, errSend
			}

			if errConn := sessionInstructions.OnConnection(nil); errConn != nil {
				return resp, errConn
			}

			// Retry once with a fresh websocket connection. This is mainly to handle
			// upstream closing the socket between sequential requests within the same
			// execution session.
			reporter.BeginResponseTiming()
			connectionRetry, closerRetry, respHSRetry, errDialRetry := e.ensureUpstreamConn(ctx, auth, sess, connectionKey, wsHeaders)
			if errDialRetry == nil && connectionRetry.conn != nil {
				reporter.SetCodexWebsocketMetadata(clientBody)
				effortUpdate = sess.inheritEffort(reporter, clientBody)
				if errBind := sess.bindExecutionLifecycle(opts, connectionRetry.conn, closerRetry, req.Model); errBind != nil {
					releaseActiveConnection()
					unlockSession()
					closeWebsocketAfterBindFailure(sess, connectionRetry.conn, closerRetry)
					return resp, errBind
				}
				closer = closerRetry
				// 传输重试复用首发帧，保持请求内容和诊断计数一致。
				helps.RecordAPIWebsocketRequest(ctx, e.cfg, helps.UpstreamRequestLog{
					URL:       wsURL,
					Method:    "WEBSOCKET",
					Headers:   wsHeaders.Clone(),
					Body:      sessionInstructions.LogBody(wsReqBody),
					Provider:  e.Identifier(),
					AuthID:    authID,
					AuthLabel: authLabel,
					AuthType:  authType,
					AuthValue: authValue,
				})
				recordAPIWebsocketHandshake(ctx, e.cfg, respHSRetry)
				retrySignal, errActive := sess.setActiveConnection(connectionRetry, readCh)
				if errActive != nil {
					return resp, errActive
				}
				connection = connectionRetry
				actualSessionHeader, actualSessionHeaderKnown = sess.affinityHeader(connection)
				requestSignal = retrySignal
				restoreMultiAgentV2 = !multiAgentV2Conflict && (optimizeMultiAgentV2 || sess.isMultiAgentV2Optimized(connection))
				sessionReceipt = sess.sessionInstructions.Sent(connection.conn, sessionInstructions)
				cliproxyexecutor.MarkUpstreamAttempt(ctx)
				reporter.ObserveUpstreamWebsocketRequestTo(wsReqBody, wsURL, actualSessionHeader)
				if errSendRetry := writeCodexWebsocketMessage(sess, connection.conn, wsReqBody); errSendRetry != nil {
					reporter.ObserveWebsocketSendFailure()
					errSendRetry = mapCodexWebsocketWriteError(sess, connection.conn, errSendRetry)
					e.invalidateUpstreamConn(sess, connection, "send_error", errSendRetry)
					helps.RecordAPIWebsocketError(ctx, e.cfg, "send_retry", errSendRetry)
					return resp, errSendRetry
				}
			} else {
				status, handshakeErr := codexWebsocketHandshakeFailure(ctx, e.cfg, wsReqLog, respHSRetry, errDialRetry, "dial_retry")
				releaseActiveConnection()
				unlockSession()
				if status == http.StatusUpgradeRequired {
					return e.CodexExecutor.Execute(ctx, auth, req, opts)
				}
				return resp, handshakeErr
			}
		} else {
			if sess != nil {
				e.invalidateUpstreamConn(sess, connection, "send_error", errSend)
				releaseActiveConnection()
				if isEphemeralSession {
					closeCodexWebsocketSession(sess, "send_error")
				}
			}
			helps.RecordAPIWebsocketError(ctx, e.cfg, "send", errSend)
			return resp, errSend
		}
	}

	identityState.affinity.verifySessionHeader(actualSessionHeader, actualSessionHeaderKnown)

	if optimizeMultiAgentV2 || multiAgentV2Conflict {
		sess.setMultiAgentV2Optimized(connection, optimizeMultiAgentV2 && !multiAgentV2Conflict)
	}

	outputItemsByIndex := make(map[int64][]byte)
	var outputItemsFallback [][]byte
	sawOutputDelta := false
	for {
		if ctx != nil && ctx.Err() != nil {
			return resp, ctx.Err()
		}
		msgType, payload, errRead := readCodexWebsocketMessage(ctx, sess, connection, readCh, requestSignal)
		if errRead != nil {
			mappedErr := mapCodexWebsocketReadError(errRead)
			helps.RecordAPIWebsocketError(ctx, e.cfg, "read", mappedErr)
			return resp, mappedErr
		}
		if msgType != websocket.TextMessage {
			if msgType == websocket.BinaryMessage {
				err = fmt.Errorf("codex websockets executor: unexpected binary message")
				if sess != nil {
					e.invalidateUpstreamConn(sess, connection, "unexpected_binary", err)
				}
				helps.RecordAPIWebsocketError(ctx, e.cfg, "unexpected_binary", err)
				return resp, err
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
		reporter.ObserveResponseModel(payload)
		reporter.ObserveTimingMessage(to.String(), payload)
		observeCodexTokenEvent(reporter, payload)
		payload = applyCodexIdentityConfuseResponsePayload(payload, identityState)
		helps.AppendCodexAPIWebsocketResponse(ctx, e.cfg, payload)
		helps.EmitWebSocketResponseEvent(ctx, opts, auth, e.Identifier(), req.Model, payload)
		payload = helps.RestoreCodexMultiAgentV2Response(payload, restoreMultiAgentV2)
		reporter.SetUpstreamModel(helps.CodexUpstreamResponseModel(payload))

		if wsErr, ok := parseCodexWebsocketErrorWithCooling(payload, e.modelLevelCooling()); ok {
			if sess != nil {
				e.invalidateUpstreamConn(sess, connection, "upstream_error", wsErr)
			}
			if errClearReplay := clearCodexReasoningReplayOnWebsocketError(ctx, replayScope, payload); errClearReplay != nil {
				return resp, errClearReplay
			}
			helps.RecordAPIWebsocketError(ctx, e.cfg, "upstream_error", wsErr)
			return resp, wsErr
		}
		if streamErr, terminalBody, ok := codexTerminalFailureErrWithCooling(payload, e.modelLevelCooling()); ok {
			if sess != nil {
				unlockSession()
				e.invalidateUpstreamConn(sess, connection, "terminal_failure", streamErr)
			}
			if errClearReplay := clearCodexReasoningReplayOnInvalidSignature(ctx, replayScope, streamErr.StatusCode(), terminalBody); errClearReplay != nil {
				return resp, errClearReplay
			}
			return resp, streamErr
		}

		sessionReceipt.Observe(payload)
		payload = normalizeCodexWebsocketCompletion(payload)
		eventType := ojson.GetBytesNoCopy(payload, "type").String()
		if helps.HasMeaningfulCodexOutputDelta(payload) {
			sawOutputDelta = true
		}
		switch eventType {
		case "response.output_item.done":
			collectCodexOutputItemDone(payload, outputItemsByIndex, &outputItemsFallback)
		case "response.completed", "response.done", "response.incomplete":
			if helps.IsCodexTerminalEmptyIncomplete(payload, len(outputItemsByIndex)+len(outputItemsFallback), sawOutputDelta) {
				if sess != nil {
					e.invalidateUpstreamConn(sess, connection, "terminal_empty_incomplete", nil)
					unlockSession()
				}
				streamErr := newCodexEmptyIncompleteStreamError()
				helps.RecordAPIResponseError(ctx, e.cfg, streamErr)
				detail, _ := helps.ParseCodexUsage(payload)
				reporter.PublishFailureWithDetail(ctx, detail, streamErr)
				return resp, streamErr
			}
			sess.rememberEffort(payload, effortUpdate)
			payload = patchCodexCompletedOutput(payload, outputItemsByIndex, outputItemsFallback)
			if eventType != "response.incomplete" {
				identityState.affinity.complete(payload)
				cacheCodexReasoningReplayFromCompleted(replayScope, payload)
			}
			detail, hasUsage := helps.ParseCodexUsageWithOutputItems(payload, outputItemsByIndex, outputItemsFallback)
			var param any
			clientPayload := applyCodexIdentityExposeResponsePayload(payload, identityState)
			out := sdktranslator.TranslateNonStream(ctx, to, responseFormat, req.Model, originalPayload, clientBody, clientPayload, &param)
			if helps.ApplyPatchTranslationError(param) != nil || len(out) == 0 {
				err = statusErr{code: http.StatusBadGateway, msg: helps.ApplyPatchUpstreamErrorMessage}
				reporter.PublishFailureWithDetail(ctx, detail, err)
				return cliproxyexecutor.Response{}, err
			}
			if hasUsage {
				reporter.Publish(ctx, detail)
			} else {
				reporter.EnsurePublished(ctx)
			}
			publishCodexImageToolUsageWithOutputItems(ctx, reporter, body, payload, outputItemsByIndex, outputItemsFallback)
			if responseFormat == sdktranslator.FormatOpenAIResponse {
				out = helps.EnsureResponsesUsageDetails(out)
			}
			resp = cliproxyexecutor.Response{Payload: out, Incomplete: eventType == "response.incomplete", Headers: upstreamHeaders}
			return resp, nil
		}
	}
}
