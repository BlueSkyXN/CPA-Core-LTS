package executor

import (
	"bytes"
	"context"
	"io"
	"net/http"
	"strings"
	"time"

	"github.com/MoeForge/moego/ojson"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/client/grokbuild"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/runtime/executor/helps"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/thinking"
	translatorcommon "github.com/router-for-me/CLIProxyAPI/v8/internal/translator/common"
	cliproxyauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	cliproxyexecutor "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/usage"
	sdktranslator "github.com/router-for-me/CLIProxyAPI/v8/sdk/translator"
	log "github.com/sirupsen/logrus"
)

func (e *CodexExecutor) ExecuteStream(ctx context.Context, auth *cliproxyauth.Auth, req cliproxyexecutor.Request, opts cliproxyexecutor.Options) (_ *cliproxyexecutor.StreamResult, err error) {
	ctx = e.withCodexExtraUserAgents(ctx)
	ctx = helps.EnsureSessionContext(ctx, opts, req.Payload)
	ctx = helps.WithCodexCommentaryPolicy(ctx, e.cfg)
	if opts.Alt == "responses/compact" {
		return nil, statusErr{code: http.StatusBadRequest, msg: "streaming not supported for /responses/compact"}
	}
	if isCodexOpenAIImageRequest(opts) {
		if errExpand := helps.ResolveCompactionPromptSpec(e.cfg).ExpandRecognizedResponsesCompactionCapsulesWithContext(ctx, &req, &opts, e.Identifier()); errExpand != nil {
			return nil, compactionExpandError(errExpand)
		}
		return e.executeOpenAIImageStream(ctx, auth, req, opts)
	}
	baseModel := thinking.ParseSuffix(req.Model).ModelName
	modelHeaderProfile := resolveCodexModelHeaderProfile(baseModel)
	isCompat, errExpand := e.expandCodexResponsesCompaction(ctx, auth, &req, &opts, baseModel)
	if errExpand != nil {
		return nil, compactionExpandError(errExpand)
	}
	if e.shouldCompactCompatResponsesTrigger(isCompat, req, opts) {
		return e.executeCodexResponsesCompactionStream(ctx, auth, req, opts)
	}
	if errPrev := helps.RejectSyntheticCompactionPreviousResponseID(ctx, req.Payload); errPrev != nil {
		return nil, errPrev
	}

	apiKey, baseURL := codexCredsForRequest(ctx, auth, opts.Headers)
	if errSIWC := ensureCodexSIWCCredentialsForRequest(ctx, auth, apiKey, opts.Headers); errSIWC != nil {
		return nil, errSIWC
	}
	if baseURL == "" {
		baseURL = "https://chatgpt.com/backend-api/codex"
	}

	reporter := helps.NewExecutorUsageReporter(ctx, e, baseModel, auth)
	ctx = reporter.DiagnosticsContext(ctx)
	var replayScope codexReasoningReplayScope
	defer func() {
		if !isRetryWithoutPenaltyError(err) && !isCodexModelFallbackBlockedError(err) {
			reporter.TrackFailure(ctx, &err)
		}
	}()
	defer func() { err = withCodexReasoningReplayScope(err, replayScope) }()

	req, _ = e.prepareCodexAffinityRequest(ctx, auth, req, opts)
	from := opts.SourceFormat
	responseFormat := cliproxyexecutor.ResponseFormatOrSource(opts)
	preserveNativeOutput := helps.IsNativeCodexRequest(req.Payload, opts)
	isGrokClient := grokbuild.IsGrokClientContext(ctx, opts.Headers)
	nativeAPI := nativeOpenAIResponses(auth, baseURL)
	to := sdktranslator.FromString("codex")
	reporter.EnableSemanticTiming(to.String())
	originalPayload := req.Payload
	if len(opts.OriginalRequest) > 0 {
		originalPayload = opts.OriginalRequest
	}
	useSIWC := codexUseSIWCForRequest(ctx, auth, opts.Headers)
	translateOriginal, useDocForOriginalTools := prepareCodexOriginalPayloadMode(e.cfg, e.Identifier(), baseModel, to.String(), originalPayload, req.Payload, req, opts, auth, !useSIWC)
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

	requestedModel := helps.PayloadRequestedModel(opts, req.Model)
	abnormalRetry := newCodexAbnormalReasoningRetryPolicy(e.cfg, auth, requestedModel, req.Model, baseModel)
	persistent, inputItems, err := helps.ApplyCodexRequestThinkingDocWithItemsContext(ctx, doc, inputItems, req, opts, to, codexTargetsChatGPTBackend(ctx, auth, baseURL, opts.Headers), updatesChanged)
	if err != nil {
		return nil, err
	}

	var originalDoc *ojson.Doc
	if useDocForOriginalTools {
		originalDoc = doc
	}
	requestCtx := helps.WithPayloadFinalizer(ctx, helps.NewPayloadFinalizerWithOriginalDoc(e.cfg, e.Identifier(), baseModel, to.String(), "", originalTranslated, originalDoc, req, opts, auth))
	if !nativeAPI {
		_ = doc.Delete("previous_response_id")
		normalizeCodexHTTPOptionsDoc(doc, true)
	}
	helps.SetStringIfDifferentDoc(doc, "model", baseModel)
	if !nativeAPI {
		instructionsResult := ojson.GetBytesNoCopy(req.Payload, "instructions")
		hasExplicitInstructions := instructionsResult.Exists() && strings.TrimSpace(instructionsResult.String()) != ""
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
		} else {
			inputItems, _ = applyCodexSIWCRequestBodyRulesDocWithItems(doc, inputItems, hasExplicitInstructions, cliproxyexecutor.Options{KeepTopLevelEffort: thinking.HasThinkingSuffix(req.Model)})
		}
		normalizeCodexParallelToolCallsDoc(doc, opts.Headers)
		helps.NormalizeCodexToolSchemasDoc(doc)
	}
	inputItems, optimizeMultiAgentV2, err := optimizeCodexMultiAgentV2Doc(ctx, doc, inputItems, opts.Headers, e.cfg, auth, isCompat)
	if err != nil {
		return nil, err
	}
	inputItems, replayScope, injectedReplay, err := prepareCodexReplayDoc(ctx, from, req, opts, doc, inputItems)
	if err != nil {
		return nil, err
	}
	inputItems, _ = sanitizeOpenAIResponsesReasoningEncryptedContentWithCompatModelAndBaseURLItemsDocWithItems(ctx, "codex executor", doc, inputItems, isCompat, targetModel, baseURL)
	if err = normalizeCodexWireEffortDoc(doc, baseModel); err != nil {
		return nil, err
	}
	replayScope.persistent = persistent
	sessionInstructions, errSession := helps.PrepareCodexSessionInstructions(ctx, doc, req, opts, nil, nil, codexCompactionSummaryFromContext(ctx))
	if errSession != nil {
		return nil, errSession
	}
	if !codexCompactionSummaryFromContext(ctx) {
		if err = persistent.Apply(ctx, doc, req, opts, false); err != nil {
			return nil, err
		}
	}
	// Developer messages can shift the indices used for input ID normalization.
	if sessionInstructions.Managed() || persistent != nil {
		inputItems = nil
	}
	url := strings.TrimSuffix(baseURL, "/") + "/responses"
	var identityState codexIdentityConfuseState
	httpReq, upstreamBody, identityState, err := e.prepareCodexUpload(requestCtx, from, url, auth, req, originalPayload, doc, inputItems, opts.Headers)
	if err != nil {
		return nil, err
	}
	affinityGuard := newCodexAffinityGuard(&identityState)
	defer affinityGuard.Close()
	if errMarker := helps.ValidateCodexSessionInstructionMarkerDoc(doc, from); errMarker != nil {
		return nil, errMarker
	}
	if errFinal := sessionInstructions.CheckFinalDoc(doc); errFinal != nil {
		return nil, errFinal
	}
	if upstreamBody != nil || helps.PayloadFinalizerMutated(requestCtx) {
		inputItems = nil
	}
	// 释放请求级 payload finalizer，同时保留压缩前的字节数供 usage 统计。
	uploadCtx := ctx
	if httpReq.Header.Get("Content-Encoding") == "zstd" {
		uploadCtx = helps.WithUpstreamPayloadBytes(ctx, doc.Len())
	}
	httpReq = httpReq.WithContext(uploadCtx)
	upstreamModel := strings.Clone(strings.TrimSpace(doc.Get("model").String()))
	if upstreamModel != "" && upstreamModel != baseModel {
		reporter.SetUpstreamModel(upstreamModel)
	}
	reporter.SetTranslatedCodexRequestMetadataDoc(doc, inputItems, to.String())
	serviceTier := codexRoutingServiceTierDoc(doc)
	prepareHeaders := func(request *http.Request) {
		applyCodexHeaders(request, auth, apiKey, true, e.cfg, opts.Headers)
		applyCodexRoutingHintWithServiceTier(ctx, request.Header, auth, upstreamModel, serviceTier, opts.Headers)
		applyFinalCodexClientHeaders(request.Header, modelHeaderProfile, auth)
		applyCodexOutboundMetadataHeaders(request.Header, &identityState)
		alignCodexContentEncoding(request)
	}
	prepareHeaders(httpReq)
	if errValidate := helps.ValidateCodexHostedImageGenerationDocWithItems(doc, inputItems, httpReq.Header, e.cfg, !useSIWC && !codexAuthUsesAPIKey(auth)); errValidate != nil {
		return nil, errValidate
	}
	identityState.verifyAffinityHeader(httpReq.Header)
	httpReq, _ = prepareCodexOutboundHTTPRequest(e.cfg, auth, url, httpReq, upstreamBody, true)
	var authID, authLabel, authType, authValue string
	if auth != nil {
		authID = auth.ID
		authLabel = auth.Label
		authType, authValue = auth.AccountInfo()
	}
	logReq := helps.UpstreamRequestLog{
		URL:       url,
		Method:    http.MethodPost,
		Headers:   httpReq.Header.Clone(),
		Provider:  e.Identifier(),
		AuthID:    authID,
		AuthLabel: authLabel,
		AuthType:  authType,
		AuthValue: authValue,
	}
	if upstreamBody != nil {
		logReq.Body = sessionInstructions.LogBody(upstreamBody)
	} else if !sessionInstructions.Managed() {
		logReq.BodyWriter = doc
		logReq.BodyLen = doc.Len()
	}
	helps.RecordAPIRequest(ctx, e.cfg, logReq)

	model := req.Model
	var modelOnly sdktranslator.ResponseStreamTransform
	var imageModel string
	var imageDetails *usage.ImageDetails
	if !abnormalRetry.StreamBuffer() && from == sdktranslator.FormatOpenAIResponse && responseFormat == from {
		modelOnly = sdktranslator.Default().ModelOnlyStream(to, responseFormat)
	}
	if modelOnly != nil {
		// Extract model fallback and image accounting from doc before upload so
		// no Doc.Get runs concurrently with upload and no inline inputs stay live.
		if requested := requestModelNameWithDoc(originalPayload, doc); requested != "" {
			model = requested
		}
		imageModel = codexImageGenerationToolModelDoc(doc)
		imageDetails = helps.ParseRequestImageDetailsDoc(doc)
	}
	inputItems = nil

	httpClient := helps.NewUtlsHTTPClient(ctx, e.cfg, auth, 0)
	httpClient = reporter.TrackHTTPClientRoundTripOnly(httpClient)
	buffering := e.cfg != nil && e.cfg.Codex.StreamBootstrapBuffering
	var bootstrapTimeout time.Duration
	var bootstrapStart time.Time
	if buffering {
		bootstrapTimeout = e.cfg.Codex.StreamBootstrapTimeoutDuration()
	}
	// Start the bootstrap clock at response headers, before decoding may read body bytes.
	responseReady := func(response *http.Response) {
		if buffering && response.StatusCode >= 200 && response.StatusCode < 300 {
			bootstrapStart = nowCodexBootstrap()
		}
	}
	httpResp, err := doCodexRequestWithDoc(helps.StreamRequestClient{Client: httpClient}, httpReq, doc, prepareHeaders, responseReady)
	if err != nil {
		helps.RecordAPIResponseError(ctx, e.cfg, err)
		return nil, err
	}
	helps.RecordAPIResponseMetadata(ctx, e.cfg, httpResp.StatusCode, httpResp.Header.Clone())
	if httpResp.StatusCode < 200 || httpResp.StatusCode >= 300 {
		data, readErr := io.ReadAll(httpResp.Body)
		if errClose := httpResp.Body.Close(); errClose != nil {
			log.Errorf("codex executor: close response body error: %v", errClose)
		}
		helps.AppendAPIResponseChunk(ctx, e.cfg, data)
		if readErr != nil {
			helps.RecordAPIResponseError(ctx, e.cfg, readErr)
			return nil, readErr
		}
		data = applyCodexIdentityConfuseResponsePayload(data, identityState)
		if errClearReplay := clearCodexReasoningReplayOnInvalidSignature(ctx, replayScope, httpResp.StatusCode, data); errClearReplay != nil {
			return nil, errClearReplay
		}
		if shouldSelfHealReplayRetry(replayScope, injectedReplay, httpResp.StatusCode, data) {
			firstErr := newCodexStatusErrWithHeadersAndCooling(httpResp.StatusCode, httpResp.Header, data, e.modelLevelCooling())
			return e.retryStreamOnceWithoutReplay(ctx, reporter, firstErr, auth, req, opts)
		}
		helps.AppendAPIResponseChunk(ctx, e.cfg, data)
		helps.LogWithRequestID(ctx).Debugf("request error, error status: %d, error message: %s", httpResp.StatusCode, helps.SummarizeErrorBody(httpResp.Header.Get("Content-Type"), data))
		err = newCodexStatusErrWithHeadersAndCooling(httpResp.StatusCode, httpResp.Header, data, e.modelLevelCooling())
		return nil, err
	}
	var body []byte
	if modelOnly == nil {
		body = upstreamBody
		if body == nil {
			body = docBytes(doc)
		}
	}
	doc = nil
	abnormalStreamBuffering := abnormalRetry.StreamBuffer()
	bufferMaxBytes := abnormalRetry.StreamBufferMaxBytes()
	scannerMaxTokenBytes := int64(52_428_800) // 50 MiB compatibility ceiling.
	if abnormalStreamBuffering && bufferMaxBytes > 0 && bufferMaxBytes < scannerMaxTokenBytes {
		scannerMaxTokenBytes = bufferMaxBytes + 1
		if scannerMaxTokenBytes < 64<<10 {
			scannerMaxTokenBytes = 64 << 10
		}
	}
	var bufferedChunks [][]byte
	var initialChunks [][]byte
	immediateTerminal := false
	immediateIncomplete := false
	// bootstrapTerminalErr holds a non-overload terminal failure seen while buffering. It is
	// delivered as an in-stream chunk after the buffered handshake so downstream behaviour stays
	// identical to the unbuffered path instead of silently turning into a credential failover.
	var bootstrapTerminalErr error

	responseBody := httpResp.Body
	responseHeaders := httpResp.Header.Clone()
	closeResponseBody := func() {
		if errClose := responseBody.Close(); errClose != nil {
			log.Errorf("codex executor: close response body error: %v", errClose)
		}
	}
	scanner := helps.NewCodexSSEScanner(ctx, responseBody, int(scannerMaxTokenBytes))
	scanner.SetOnLine(func(line []byte) {
		helps.AppendAPIResponseChunk(ctx, e.cfg, applyCodexIdentityConfuseResponsePayload(line, identityState))
	})

	sawOutputDelta := false
	var bootstrapLines [][]byte
	if buffering {
		bootstrapClaudeInputTokens := helps.NewClaudeInputTokenState(from, to, responseFormat, originalPayload)
		var bootstrapParam any
		bootstrapReleased := false
		bufferedFrames := 0
		bufferedBytes := 0
		budgetExhausted := false
		scanner.SetBudgetChecker(func(_ []byte, heldLines, heldBytes int) bool {
			budgetExhausted = (bootstrapTimeout > 0 && nowCodexBootstrap().Sub(bootstrapStart) >= bootstrapTimeout) || bufferedFrames+heldLines >= codexBootstrapMaxBufferedFrames || bufferedBytes+heldBytes >= codexBootstrapMaxBufferedBytes
			return budgetExhausted
		})
		for scanner.Scan() {
			if budgetExhausted {
				bootstrapReleased = true
				break
			}

			rawLine := bytes.Clone(scanner.Bytes())
			bootstrapLines = append(bootstrapLines, rawLine)
			line := applyCodexIdentityConfuseResponsePayload(rawLine, identityState)
			var translatedLine []byte
			bufferable := false
			if transformedLine, transformed := grokbuild.TransformKeepaliveSSELine(line, isGrokClient); transformed {
				translatedLine = transformedLine
				bufferable = true
			} else if !bytes.HasPrefix(line, dataTag) {
				translatedLine = bytes.Clone(line)
				// SSE comments, event/id/retry lines and blank separators are held
				// with the data frame they describe and spend the same budgets.
				bufferable = true
			} else {
				data := bytes.TrimSpace(line[5:])
				data = helps.RestoreCodexMultiAgentV2Response(data, optimizeMultiAgentV2)
				translatedLine = append([]byte("data: "), data...)
				eventType := ojson.GetBytesNoCopy(data, "type").String()
				reporter.SetUpstreamModel(helps.CodexUpstreamResponseModel(data))
				observeCodexTokenEvent(reporter, data)
				if streamErr, terminalBody, ok := codexTerminalFailureErrWithCooling(data, e.modelLevelCooling()); ok {
					overloadFailover := isCodexOverloadBootstrapFailure(terminalBody)
					accountQuotaFailover := isCodexAccountQuotaError(terminalBody)
					if overloadFailover || accountQuotaFailover {
						timeSinceStart := nowCodexBootstrap().Sub(bootstrapStart)
						timeoutReached := bootstrapTimeout > 0 && timeSinceStart >= bootstrapTimeout
						if !timeoutReached {
							closeResponseBody()
							if errClearReplay := clearCodexReasoningReplayOnInvalidSignature(ctx, replayScope, streamErr.StatusCode(), terminalBody); errClearReplay != nil {
								helps.RecordAPIResponseError(ctx, e.cfg, errClearReplay)
								reporter.PublishFailure(ctx, errClearReplay)
								return nil, errClearReplay
							}
							if accountQuotaFailover {
								helps.RecordAPIResponseError(ctx, e.cfg, streamErr)
								reporter.PublishFailure(ctx, streamErr)
								helps.LogWithRequestID(ctx).Debugf("codex executor: bootstrap account quota rejection after %d buffered lines, failing over", bufferedFrames)
								return nil, streamErr
							}
							overloadErr := newCodexBootstrapOverloadErrWithRetryAfter(terminalBody, streamErr.RetryAfter())
							if streamErr.StatusCode() == http.StatusTooManyRequests && streamErr.RetryAfter() != nil {
								overloadErr = streamErr
							}
							helps.RecordAPIResponseError(ctx, e.cfg, overloadErr)
							reporter.PublishFailure(ctx, overloadErr)
							helps.LogWithRequestID(ctx).Debugf("codex executor: bootstrap overload rejection after %d buffered frames, failing over", bufferedFrames)
							return nil, overloadErr
						}
						helps.LogWithRequestID(ctx).Debugf("codex executor: bootstrap overload rejection after %d frames / %v, time budget exhausted; delivering in-stream", bufferedFrames, timeSinceStart)
					}
					// Bootstrap holds only handshake frames and has delivered
					// nothing to the client, so a signature rejection of a
					// CPA-injected replay can still be retried before the
					// stream is released. The poisoned entry must be cleared
					// first; a delete failure surfaces instead of retrying
					// with a known-poisoned cache left behind.
					if shouldSelfHealReplayRetry(replayScope, injectedReplay, streamErr.StatusCode(), terminalBody) {
						closeResponseBody()
						if errClearReplay := clearCodexReasoningReplayOnInvalidSignature(ctx, replayScope, streamErr.StatusCode(), terminalBody); errClearReplay != nil {
							helps.RecordAPIResponseError(ctx, e.cfg, errClearReplay)
							reporter.PublishFailure(ctx, errClearReplay)
							return nil, errClearReplay
						}
						return e.retryStreamOnceWithoutReplay(ctx, reporter, streamErr, auth, req, opts)
					}
					// Only overload/capacity rejections are converted into a request-level
					// failover above. Other terminal failures keep their ordinary in-stream
					// delivery, so the downstream observes the same result as an unbuffered
					// stream and an unrelated credential is not burned.
					bootstrapReleased = true
					break
				}

				// Bootstrap has only retained non-generated frames; any prior output
				// would already have released this stream to the delivery path.
				if helps.IsCodexTerminalEmptyIncomplete(data, 0, false) {
					closeResponseBody()
					streamErr := newCodexEmptyIncompleteStreamError()
					helps.RecordAPIResponseError(ctx, e.cfg, streamErr)
					detail, _ := helps.ParseCodexUsage(data)
					reporter.PublishFailureWithDetail(ctx, detail, streamErr)
					return nil, streamErr
				}
				bufferable = isCodexBootstrapBufferableEvent(eventType, data)
				if !bufferable {
					bootstrapReleased = true
					break
				}
			}

			translatedLine = applyCodexIdentityExposeResponsePayload(translatedLine, identityState)
			var translatedChunks [][]byte
			if modelOnly != nil {
				translatedChunks = modelOnly(ctx, model, nil, nil, translatedLine, &bootstrapParam)
				translatedChunks = bootstrapClaudeInputTokens.FinalizeTranslatedUsage(ctx, responseFormat, translatedChunks, &bootstrapParam)
			} else {
				translatedChunks = helps.TranslateStreamWithClaudeInputTokens(ctx, to, responseFormat, model, originalPayload, body, translatedLine, &bootstrapParam, bootstrapClaudeInputTokens)
			}
			frameBytes := scanner.RawBytes()
			for i := range translatedChunks {
				frameBytes += len(translatedChunks[i])
			}
			timeSinceStart := nowCodexBootstrap().Sub(bootstrapStart)
			timeoutReached := bootstrapTimeout > 0 && timeSinceStart >= bootstrapTimeout
			if !timeoutReached && bufferedFrames+scanner.HeldLines()+scanner.RawLines() <= codexBootstrapMaxBufferedFrames && bufferedBytes+scanner.HeldBytes()+frameBytes <= codexBootstrapMaxBufferedBytes {
				bufferedFrames += scanner.RawLines()
				bufferedBytes += frameBytes
				continue
			}
			exhausted := "frame budget"
			if timeoutReached {
				exhausted = "time budget"
			} else if bufferedFrames < codexBootstrapMaxBufferedFrames {
				exhausted = "byte budget"
			}
			helps.LogWithRequestID(ctx).Debugf("codex executor: bootstrap %s exhausted after %d frames / %d bytes / %v, releasing stream without overload probing", exhausted, bufferedFrames, bufferedBytes, timeSinceStart)
			bootstrapReleased = true
			break
		}
		scanner.SetBudgetChecker(nil)
		if !bootstrapReleased {
			closeResponseBody()
			if len(bootstrapLines) == 0 && ctx.Err() == nil {
				emptyErr := statusErr{code: http.StatusBadGateway, msg: "upstream stream closed before first payload"}
				helps.RecordAPIResponseError(ctx, e.cfg, emptyErr)
				reporter.PublishFailure(ctx, emptyErr)
				return nil, emptyErr
			}
			if errScan := scanner.Err(); errScan != nil {
				if ctx.Err() != nil {
					return nil, ctx.Err()
				}
				helps.RecordAPIResponseError(ctx, e.cfg, errScan)
				reporter.PublishFailure(ctx, errScan)
				return nil, errScan
			}
			if ctx.Err() != nil {
				return nil, ctx.Err()
			}

			streamErr := newCodexIncompleteStreamError()
			helps.RecordAPIResponseError(ctx, e.cfg, streamErr)
			reporter.PublishFailure(ctx, streamErr)
			return nil, streamErr
		}
	}

	chanCapacity := len(bufferedChunks) + len(initialChunks)
	if bootstrapTerminalErr != nil || (immediateIncomplete && len(initialChunks) == 0) {
		chanCapacity++
	}
	out := make(chan cliproxyexecutor.StreamChunk, chanCapacity)
	streamUsage := &cliproxyexecutor.RetryWithoutPenaltyStreamUsage{}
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
		// Buffered handshake payloads are flushed first so the conductor observes a committed
		// stream and delivers this failure in-stream, exactly as the unbuffered path would.
		out <- cliproxyexecutor.StreamChunk{Err: bootstrapTerminalErr}
		close(out)
		return &cliproxyexecutor.StreamResult{Headers: responseHeaders.Clone(), Chunks: out}, nil
	}
	if immediateTerminal {
		closeResponseBody()
		close(out)
		return &cliproxyexecutor.StreamResult{Headers: responseHeaders.Clone(), Chunks: out}, nil
	}

	emittedCount := 0
	for _, chunk := range bufferedChunks {
		if len(chunk) > 0 {
			emittedCount++
		}
	}
	for _, chunk := range initialChunks {
		if len(chunk) > 0 {
			emittedCount++
		}
	}
	if modelOnly != nil {
		originalPayload, body = nil, nil
	}
	streamMetadata := opts.Metadata
	var qualityRecorder *codexAbnormalReasoningRetryStreamRecorder
	if abnormalStreamBuffering {
		qualityRecorder = newCodexAbnormalReasoningRetryStreamRecorder(bufferMaxBytes)
	}
	streamFinalizer := cliproxyexecutor.RetryWithoutPenaltyStreamFinalizer(func(headers http.Header, chunks []cliproxyexecutor.StreamChunk, previous cliproxyexecutor.RetryWithoutPenaltyUsageSnapshot) *cliproxyexecutor.StreamResult {
		if result := finalizeCodexAbnormalReasoningRetryStreamFromRaw(ctx, to, responseFormat, model, originalPayload, body, identityState, qualityRecorder, headers, previous, abnormalRetry.clientUsageAggregation); result != nil {
			return result
		}
		return finalizeCodexAbnormalReasoningRetryStream(headers, chunks, previous, abnormalRetry.clientUsageAggregation)
	})
	affinityGuard.HandOff()
	go func() {
		defer close(out)
		defer identityState.affinity.close()
		defer closeResponseBody()
		buffering := abnormalStreamBuffering
		claudeInputTokens := helps.NewClaudeInputTokenState(from, to, responseFormat, originalPayload)
		var param any
		outputItemsByIndex := make(map[int64][]byte)
		var outputItemsFallback [][]byte
		publishImageUsage := func(data []byte) {
			if modelOnly == nil {
				publishCodexImageToolUsage(ctx, reporter, body, data)
			} else if detail, ok := helps.ParseCodexImageToolUsageWithOutputItems(nil, data, outputItemsByIndex, outputItemsFallback); ok {
				detail.RequestedImageDetails = imageDetails
				reporter.EnsurePublished(ctx)
				reporter.PublishAdditionalModel(ctx, imageModel, detail)
			}
		}
		var outputItemsBytes int64
		var bufferedBytes int64
		var bufferedChunks []cliproxyexecutor.StreamChunk
		var bufferLimitErr error
		bufferLimitExceeded := false
		reconstructionCapExceeded := false
		var flushBuffered func() bool
		exceedBufferLimit := func() {
			if bufferLimitExceeded {
				return
			}
			bufferLimitErr = newCodexStreamBufferLimitError(bufferMaxBytes)
			log.WithField("stream_buffer_max_bytes", bufferMaxBytes).Warn("codex abnormal reasoning retry stream buffer exceeded; failing closed for current stream")
			bufferLimitExceeded = true
			bufferedChunks = nil
			bufferedBytes = 0
			outputItemsByIndex = nil
			outputItemsFallback = nil
			outputItemsBytes = 0
			qualityRecorder.drop()
		}
		emitChunk := func(chunk cliproxyexecutor.StreamChunk) bool {
			if buffering {
				if bufferLimitExceeded {
					return true
				}
				if len(chunk.Payload) > 0 {
					chunk.Payload = bytes.Clone(chunk.Payload)
				}
				if bufferMaxBytes > 0 && bufferedBytes+outputItemsBytes+int64(len(chunk.Payload)) > bufferMaxBytes {
					exceedBufferLimit()
					return true
				}
				bufferedChunks = append(bufferedChunks, chunk)
				bufferedBytes += int64(len(chunk.Payload))
				return true
			}
			select {
			case out <- chunk:
				return true
			case <-ctx.Done():
				return false
			}
		}
		flushBuffered = func() bool {
			if bufferLimitExceeded {
				return true
			}
			buffering = false
			for i := range bufferedChunks {
				select {
				case out <- bufferedChunks[i]:
				case <-ctx.Done():
					return false
				}
			}
			bufferedChunks = nil
			bufferedBytes = 0
			return true
		}
		emitError := func(err error) {
			select {
			case out <- cliproxyexecutor.StreamChunk{Err: withCodexReasoningReplayScope(err, replayScope)}:
			case <-ctx.Done():
			}
		}
		rawLinesSeen := 0
		bootstrapLineIndex := 0
		nextLine := func() ([]byte, bool) {
			if bootstrapLineIndex < len(bootstrapLines) {
				line := bootstrapLines[bootstrapLineIndex]
				bootstrapLineIndex++
				return line, true
			}
			if scanner.Scan() {
				return scanner.Bytes(), true
			}
			return nil, false
		}
		nativeResponses := responseFormat == sdktranslator.FormatOpenAIResponse
		nativeHTTPResponses := nativeResponses && from == sdktranslator.FormatOpenAIResponse && !cliproxyexecutor.DownstreamWebsocket(ctx)
		var sentResponseData bool
		if nativeResponses {
			nextLine = codexResponsesTerminalLines(nextLine)
		}
		var eventName string
		var pendingFields bool
		for {
			rawLine, ok := nextLine()
			if !ok {
				break
			}
			rawLinesSeen++
			line := applyCodexIdentityConfuseResponsePayload(rawLine, identityState)
			if nativeResponses && codexEmptyDataField(line) {
				// 空 data 只给同一事件的 JSON 增加空白，不会结束事件或清除失败头。
				pendingFields = true
				if !emitChunk(cliproxyexecutor.StreamChunk{Payload: append(bytes.Clone(line), '\n')}) {
					return
				}
				continue
			}
			if nativeResponses && !bytes.HasPrefix(line, dataTag) {
				if len(line) == 0 && (rawLinesSeen == 1 || pendingFields) {
					// 保留流首空行和仅有控制字段的事件边界，避免下游重认 BOM 或沿用上一个失败头。
					eventName, pendingFields = "", false
					if !emitChunk(cliproxyexecutor.StreamChunk{Payload: []byte("\n")}) {
						return
					}
					continue
				}
				if name, ok := helps.ResponsesSSEEventField(line); ok {
					eventName = name
				}
				pendingFields = len(line) > 0
			}
			var translatedLine []byte
			flushAfterLine := false
			var completedData []byte
			var usageDetail usage.Detail
			var usageDetailOK bool
			var retryErr error
			stopAfterLine := false
			cacheReasoningReplay := false
			isIncompleteEvent := false

			if transformed, ok := grokbuild.TransformKeepaliveSSELine(line, isGrokClient); ok {
				translatedLine = transformed
			} else if bytes.HasPrefix(line, dataTag) {
				failedHeader := helps.ResponsesSSEErrorEvent(eventName)
				eventName, pendingFields = "", false
				data := bytes.TrimSpace(line[5:])
				data = helps.RestoreCodexMultiAgentV2Response(data, optimizeMultiAgentV2)
				reporter.SetUpstreamModel(helps.CodexUpstreamResponseModel(data))
				observeCodexTokenEvent(reporter, data)
				translatedLine = append([]byte("data: "), data...)
				eventType := ojson.GetBytesNoCopy(data, "type").String()
				if streamErr, terminalBody, ok := codexTerminalFailureErrWithCooling(data, e.modelLevelCooling()); ok {
					if errClearReplay := clearCodexReasoningReplayOnInvalidSignature(ctx, replayScope, streamErr.StatusCode(), terminalBody); errClearReplay != nil {
						helps.RecordAPIResponseError(ctx, e.cfg, errClearReplay)
						reporter.PublishFailure(ctx, errClearReplay)
						emitError(errClearReplay)
						return
					}
					helps.RecordAPIResponseError(ctx, e.cfg, streamErr)
					if sentResponseData && eventType == "response.failed" && ojson.ValidBytes(data) {
						// 单独的服务等级也会使解析器返回成功。只保留终帧明确上报的 token，包括显式零值。
						if detail, ok := helps.ParseCodexUsageWithOutputItems(data, outputItemsByIndex, outputItemsFallback); ok && detail.TokenBreakdown.Valid() {
							usageDetail = detail
						}
					}
					reporter.PublishFailureWithDetail(ctx, usageDetail, streamErr)
					emitError(streamErr)
					return
				}
				if helps.HasMeaningfulCodexOutputDelta(data) {
					sawOutputDelta = true
				}
				if helps.IsCodexTerminalEmptyIncomplete(data, len(outputItemsByIndex)+len(outputItemsFallback), sawOutputDelta) {
					streamErr := newCodexEmptyIncompleteStreamError()
					helps.RecordAPIResponseError(ctx, e.cfg, streamErr)
					detail, _ := helps.ParseCodexUsage(data)
					reporter.PublishFailureWithDetail(ctx, detail, streamErr)
					emitError(streamErr)
					return
				}
				switch eventType {
				case "response.output_item.done":
					if !bufferLimitExceeded && !reconstructionCapExceeded {
						candidateBytes := outputItemsBytes + int64(len(data))
						if buffering {
							candidateBytes += bufferedBytes
						}
						if bufferMaxBytes > 0 && candidateBytes > bufferMaxBytes {
							if buffering {
								exceedBufferLimit()
							} else {
								// Deltas have already reached the client. Drop only optional
								// completion reconstruction state instead of turning the
								// delivered response into a terminal buffer-limit error.
								reconstructionCapExceeded = true
								outputItemsByIndex = nil
								outputItemsFallback = nil
								outputItemsBytes = 0
							}
						} else {
							collectCodexOutputItemDone(data, outputItemsByIndex, &outputItemsFallback)
							outputItemsBytes += int64(len(data))
						}
					}
				case "response.completed", "response.incomplete", "response.done":
					stopAfterLine = true
					if failedHeader {
						// 与公开 Responses 交付层保持一致，不缓存失败结果或补成功的工具输出。
						detail, _ := helps.ParseCodexUsageWithOutputItems(data, outputItemsByIndex, outputItemsFallback)
						reporter.PublishFailureWithDetail(ctx, detail, statusErr{code: http.StatusBadGateway, msg: "upstream Responses event reported failure"})
						flushAfterLine = buffering
						break
					}
					isIncompleteEvent = eventType == "response.incomplete"
					data = normalizeCodexWebsocketCompletion(data)
					if detail, ok := helps.ParseCodexUsageWithOutputItems(data, outputItemsByIndex, outputItemsFallback); ok {
						usageDetail = detail
						usageDetailOK = true
						if buffering {
							retryErr = abnormalRetry.RetryError(detail, reporter.ReasoningEffort())
						} else if abnormalRetry.ObserveOnly() {
							_ = abnormalRetry.RetryError(detail, reporter.ReasoningEffort())
						}
					}
					completedData = data
					if !preserveNativeOutput {
						completedData = patchCodexCompletedOutput(data, outputItemsByIndex, outputItemsFallback)
					}
					outputItemsByIndex = nil
					outputItemsFallback = nil
					outputItemsBytes = 0
					data = patchCodexAbnormalReasoningClientUsage(completedData, streamMetadata, abnormalRetry.clientUsageAggregation)
					cacheReasoningReplay = eventType == "response.completed" || eventType == "response.done"
					translatedLine = append([]byte("data: "), data...)
					flushAfterLine = buffering
				}
			} else {
				translatedLine = bytes.Clone(line)
			}

			translatedLine = applyCodexIdentityExposeResponsePayload(translatedLine, identityState)
			if len(completedData) > 0 {
				qualityRecorder.recordCompleted(completedData)
			} else {
				qualityRecorder.recordLine(translatedLine)
			}
			var chunks [][]byte
			if modelOnly != nil {
				chunks = modelOnly(ctx, model, nil, nil, translatedLine, &param)
				chunks = claudeInputTokens.FinalizeTranslatedUsage(ctx, responseFormat, chunks, &param)
			} else {
				chunks = helps.TranslateStreamWithClaudeInputTokens(ctx, to, responseFormat, model, originalPayload, body, translatedLine, &param, claudeInputTokens)
			}
			if retryErr != nil {
				var fallbackChunks []cliproxyexecutor.StreamChunk
				if !bufferLimitExceeded {
					fallbackChunks = cloneCodexAbnormalReasoningRetryStreamChunks(bufferedChunks)
					for i := range chunks {
						fallbackChunks = append(fallbackChunks, cliproxyexecutor.StreamChunk{Payload: bytes.Clone(chunks[i])})
					}
				}
				if usageDetailOK {
					if errWithFallback := abnormalRetry.RetryErrorWithFallbackStreamChunksAndFinalizer(usageDetail, reporter.ReasoningEffort(), responseHeaders.Clone(), fallbackChunks, streamFinalizer); errWithFallback != nil {
						retryErr = errWithFallback
					}
					reporter.PublishFailureWithDetail(ctx, usageDetail, retryErr)
					if len(completedData) > 0 {
						publishImageUsage(completedData)
					}
				}
				bufferedChunks = nil
				emitError(retryErr)
				return
			}
			if usageDetailOK {
				streamUsage.Detail = normalizeCodexUsageDetail(usageDetail)
				streamUsage.HedgeScore = usageDetail.OutputTokens
				streamUsage.CandidatePolicy = codexAbnormalReasoningRetryCandidatePolicy(usageDetail, abnormalRetry.deliveryPolicy, abnormalRetry.fallbackPolicy, cliproxyexecutor.RetryWithoutPenaltyCandidateKindNonSpecial)
				streamUsage.OK = true
				if bufferLimitExceeded {
					reporter.PublishFailureWithDetail(ctx, usageDetail, bufferLimitErr)
				} else if nativeResponses && !isIncompleteEvent && !cliproxyexecutor.DownstreamWebsocket(ctx) && codexResponsesCompletionHasError(completedData) {
					// HTTP 交付层已将正文中的明确错误判为失败。只同步统计结果，保留原用量和交付路径。
					reporter.PublishFailureWithDetail(ctx, usageDetail)
				} else {
					reporter.Publish(ctx, usageDetail)
				}
			}
			if len(completedData) > 0 {
				publishImageUsage(completedData)
				if cacheReasoningReplay {
					if !bufferLimitExceeded {
						identityState.affinity.complete(completedData)
					}
					cacheCodexReasoningReplayFromCompleted(replayScope, completedData)
				}
			}
			if bufferLimitExceeded && len(completedData) > 0 {
				helps.RecordAPIResponseError(ctx, e.cfg, bufferLimitErr)
				emitError(bufferLimitErr)
				return
			}
			// 原生 HTTP 的非终态 data 后仍可能有 event、id 等字段。去掉逐行转换
			// 为 data 补的空行，保留字段顺序，等扫描器读到实际空行再结束该事件。
			// 终态已由 codexResponsesTerminalLines 读到事件末尾。
			if nativeHTTPResponses && !stopAfterLine && len(chunks) == 1 && bytes.HasPrefix(line, dataTag) {
				if chunk := chunks[0]; bytes.HasPrefix(chunk, dataTag) && bytes.HasSuffix(chunk, []byte("\n\n")) {
					chunks[0] = chunk[:len(chunk)-1]
					pendingFields = true
				}
			}
			for i := range chunks {
				if ok := emitChunk(cliproxyexecutor.StreamChunk{Payload: chunks[i], Incomplete: isIncompleteEvent}); !ok {
					return
				}
				if len(chunks[i]) > 0 {
					emittedCount++
					// 首个数据帧发出前仍可能重试或换账号，控制行和内部缓冲都不算交付。
					if nativeHTTPResponses && !sentResponseData && !buffering {
						payload, _ := helps.ResponsesSSEData(chunks[i])
						sentResponseData = len(payload) > 0
					}
				}
			}
			if flushAfterLine {
				if ok := flushBuffered(); !ok {
					return
				}
			}
			if stopAfterLine {
				if isIncompleteEvent && len(chunks) == 0 {
					select {
					case out <- cliproxyexecutor.StreamChunk{Incomplete: true}:
					case <-ctx.Done():
					}
				}
				return
			}
		}
		if errScan := scanner.Err(); errScan != nil {
			if ctx.Err() != nil {
				return
			}
			if buffering && bufferMaxBytes > 0 && strings.Contains(errScan.Error(), "token too long") {
				exceedBufferLimit()
				helps.RecordAPIResponseError(ctx, e.cfg, bufferLimitErr)
				reporter.PublishFailure(ctx, bufferLimitErr)
				emitError(bufferLimitErr)
				return
			}
			helps.RecordAPIResponseError(ctx, e.cfg, errScan)
		}
		if bufferLimitExceeded {
			helps.RecordAPIResponseError(ctx, e.cfg, bufferLimitErr)
			reporter.PublishFailure(ctx, bufferLimitErr)
			emitError(bufferLimitErr)
			return
		}
		if rawLinesSeen == 0 {
			emptyErr := statusErr{code: http.StatusBadGateway, msg: "upstream stream closed before first payload"}
			helps.RecordAPIResponseError(ctx, e.cfg, emptyErr)
			reporter.PublishFailure(ctx, emptyErr)
			emitError(emptyErr)
			return
		}
		streamErr := newCodexIncompleteStreamError()
		helps.RecordAPIResponseError(ctx, e.cfg, streamErr)
		reporter.PublishFailure(ctx, streamErr)
		emitError(streamErr)
	}()
	return &cliproxyexecutor.StreamResult{
		Headers:  responseHeaders.Clone(),
		Chunks:   out,
		Metadata: codexAbnormalReasoningRetryStreamMetadata(streamUsage, streamFinalizer),
	}, nil
}

// 与 responsesSSEPayloadHasErrorForEvent 对完成帧的显式错误判断一致。
func codexResponsesCompletionHasError(payload []byte) bool {
	var fields [2]ojson.Result
	for _, field := range ojson.GetManyBytesNoCopy(fields[:0], payload, "error", "response.error") {
		if field.Exists() && field.Type != ojson.Null {
			return true
		}
	}
	return false
}

func codexEmptyDataField(line []byte) bool {
	value, ok := bytes.CutPrefix(line, dataTag)
	return ok && len(bytes.Trim(value, " \t")) == 0
}

// 终态 data 后仍可有 event 字段。与多行 data 的扫描方式一致，先交付当前事件的
// 控制字段，再交付完整正文。读到空行即可结束，不等连接关闭或下一事件。
func codexResponsesTerminalLines(read func() ([]byte, bool)) func() ([]byte, bool) {
	var terminal []byte
	return func() ([]byte, bool) {
		line, ok := read()
		if terminal == nil && bytes.HasPrefix(line, dataTag) {
			switch ojson.GetBytesNoCopy(line[len(dataTag):], "type").String() {
			case "response.completed", "response.done", "response.incomplete":
				terminal = bytes.Clone(line)
				line, ok = read()
			}
		}
		if terminal != nil && (!ok || len(line) == 0 || (bytes.HasPrefix(line, dataTag) && !codexEmptyDataField(line))) {
			line, terminal = terminal, nil
			return line, true
		}
		return line, ok
	}
}

func requestModelNameWithDoc(originalPayload []byte, doc *ojson.Doc) string {
	if modelName := translatorcommon.RequestModelName(originalPayload, nil); modelName != "" {
		return modelName
	}
	if doc == nil || doc.Len() == 0 {
		return ""
	}
	for _, path := range []string{"model", "request.model"} {
		model := doc.Get(path)
		if model.Type == ojson.String && strings.TrimSpace(model.String()) != "" {
			return strings.Clone(model.String())
		}
	}
	return ""
}
