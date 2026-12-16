package executor

import (
	"bytes"
	"context"
	"io"
	"net/http"
	"strings"

	"github.com/MoeForge/moego/ojson"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/codexvideo"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/runtime/executor/helps"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/thinking"
	cliproxyauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	cliproxyexecutor "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/usage"
	sdktranslator "github.com/router-for-me/CLIProxyAPI/v8/sdk/translator"
	log "github.com/sirupsen/logrus"
)

type codexCompactionSummaryContextKey struct{}

type codexCompactionSummaryState struct {
	provider       string
	baseModel      string
	compactionOpts cliproxyexecutor.Options
	decision       cliproxyexecutor.CompactionHookResponse
}

func withCodexCompactionSummary(ctx context.Context, provider, baseModel string, compactionOpts cliproxyexecutor.Options, decision cliproxyexecutor.CompactionHookResponse) context.Context {
	if ctx == nil {
		ctx = context.Background()
	}
	decisionCopy := decision
	decisionCopy.Headers = decision.Headers.Clone()
	return context.WithValue(ctx, codexCompactionSummaryContextKey{}, &codexCompactionSummaryState{
		provider:       provider,
		baseModel:      baseModel,
		compactionOpts: compactionOpts,
		decision:       decisionCopy,
	})
}

func withoutCodexCompactionSummary(ctx context.Context) context.Context {
	if ctx == nil {
		ctx = context.Background()
	}
	return context.WithValue(ctx, codexCompactionSummaryContextKey{}, (*codexCompactionSummaryState)(nil))
}

func codexCompactionSummaryStateFromContext(ctx context.Context) *codexCompactionSummaryState {
	if ctx == nil {
		return nil
	}
	state, _ := ctx.Value(codexCompactionSummaryContextKey{}).(*codexCompactionSummaryState)
	return state
}

func codexCompactionSummaryFromContext(ctx context.Context) bool {
	return codexCompactionSummaryStateFromContext(ctx) != nil
}

func rejectSyntheticCompactionPreviousResponseID(ctx context.Context, payload []byte) error {
	prevID := strings.TrimSpace(ojson.GetBytesNoCopy(payload, "previous_response_id").String())
	if !helps.RecognizedResponsesCompactionResponseID(prevID) {
		return nil
	}
	if cliproxyexecutor.DownstreamWebsocket(ctx) {
		return &cliproxyexecutor.UpstreamWebsocketTurnError{
			FullContextRequired: true,
			EventID:             strings.Clone(strings.TrimSpace(ojson.GetBytesNoCopy(payload, "event_id").String())),
		}
	}
	return statusErr{
		code: http.StatusBadRequest,
		msg:  "previous_response_id references a local compaction response; resend full conversation input without previous_response_id",
	}
}

func validateCodexLocalCompactionSource(ctx context.Context, payload []byte) error {
	prevID := strings.TrimSpace(ojson.GetBytesNoCopy(payload, "previous_response_id").String())
	reqType := strings.TrimSpace(ojson.GetBytesNoCopy(payload, "type").String())
	if prevID != "" || reqType == "response.append" {
		if cliproxyexecutor.DownstreamWebsocket(ctx) {
			return &cliproxyexecutor.UpstreamWebsocketTurnError{
				FullContextRequired: true,
				EventID:             strings.Clone(strings.TrimSpace(ojson.GetBytesNoCopy(payload, "event_id").String())),
			}
		}
		return statusErr{
			code: http.StatusBadRequest,
			msg:  "local summary compaction requires full conversation input without previous_response_id",
		}
	}
	if !helps.HasResponsesCompactionConversationInput(payload) {
		return statusErr{
			code: http.StatusBadRequest,
			msg:  "local summary compaction requires non-empty conversation input",
		}
	}
	return nil
}

func (e *CodexExecutor) expandCodexResponsesCompaction(ctx context.Context, auth *cliproxyauth.Auth, req *cliproxyexecutor.Request, opts *cliproxyexecutor.Options, baseModel string) (bool, error) {
	if req == nil || opts == nil {
		return false, nil
	}
	isCompat := e.resolveCodexModelIsCompat(auth, *req, baseModel)
	if isCompat && opts.SourceFormat == sdktranslator.FormatOpenAIResponse && opts.Alt != "responses/compact" {
		return true, helps.ResolveCompactionPromptSpec(e.cfg).ExpandResponsesCompactionCapsulesWithContext(ctx, req, opts, e.Identifier())
	}
	return isCompat, helps.ResolveCompactionPromptSpec(e.cfg).ExpandRecognizedResponsesCompactionCapsulesWithContext(ctx, req, opts, e.Identifier())
}

func (e *CodexExecutor) shouldCompactCompatResponsesTrigger(isCompat bool, req cliproxyexecutor.Request, opts cliproxyexecutor.Options) bool {
	return isCompat && opts.SourceFormat == sdktranslator.FormatOpenAIResponse && opts.Alt != "responses/compact" && helps.HasResponsesCompactionTriggerRequest(req, opts)
}

func (e *CodexExecutor) Execute(ctx context.Context, auth *cliproxyauth.Auth, req cliproxyexecutor.Request, opts cliproxyexecutor.Options) (resp cliproxyexecutor.Response, err error) {
	if codexvideo.File(ctx) == nil {
		return e.executeTurn(ctx, auth, req, opts, nil)
	}
	// Bind upload, viewing and inference to this exact OAuth selection. In
	// particular, never forward a video to a configured OpenAI-compatible URL.
	if !cliproxyauth.SupportsCodexVideo(ctx, auth, opts.Headers) || opts.SourceFormat != sdktranslator.FormatOpenAIResponse {
		return resp, codexvideo.ErrUnsupported
	}
	token, _ := codexCredsForRequest(ctx, auth, opts.Headers)
	account, _ := auth.Metadata["account_id"].(string)
	if strings.TrimSpace(token) == "" || strings.TrimSpace(account) == "" {
		return resp, codexvideo.ErrUnsupported
	}
	remote := codexvideo.Remote{Client: helps.NewUtlsHTTPClient(ctx, e.cfg, auth, 0), Token: token, AccountID: account}
	payload, err := codexvideo.Run(ctx, req.Payload, remote, func(body []byte, video *codexvideo.Turn) ([]byte, error) {
		req.Payload, opts.OriginalRequest = body, body
		turn, errTurn := e.executeTurn(ctx, auth, req, opts, video)
		resp = turn
		return turn.Payload, errTurn
	})
	if err != nil {
		return cliproxyexecutor.Response{}, err
	}
	resp.Payload = payload
	return resp, nil
}

func (e *CodexExecutor) executeTurn(ctx context.Context, auth *cliproxyauth.Auth, req cliproxyexecutor.Request, opts cliproxyexecutor.Options, video *codexvideo.Turn) (resp cliproxyexecutor.Response, err error) {
	ctx = helps.EnsureSessionContext(ctx, opts, req.Payload)
	ctx = helps.WithCodexCommentaryPolicy(ctx, e.cfg)
	if opts.Alt == "responses/compact" {
		return e.executeCompact(ctx, auth, req, opts)
	}
	if isCodexOpenAIImageRequest(opts) {
		if errExpand := helps.ResolveCompactionPromptSpec(e.cfg).ExpandRecognizedResponsesCompactionCapsulesWithContext(ctx, &req, &opts, e.Identifier()); errExpand != nil {
			return resp, compactionExpandError(errExpand)
		}
		return e.executeOpenAIImage(ctx, auth, req, opts)
	}
	baseModel := thinking.ParseSuffix(req.Model).ModelName
	modelHeaderProfile := resolveCodexModelHeaderProfile(baseModel)
	isCompat, errExpand := e.expandCodexResponsesCompaction(ctx, auth, &req, &opts, baseModel)
	if errExpand != nil {
		return resp, compactionExpandError(errExpand)
	}
	if !codexCompactionSummaryFromContext(ctx) && e.shouldCompactCompatResponsesTrigger(isCompat, req, opts) {
		return e.executeCodexResponsesCompaction(ctx, auth, req, opts)
	}
	if errPrev := rejectSyntheticCompactionPreviousResponseID(ctx, req.Payload); errPrev != nil {
		return resp, errPrev
	}

	apiKey, baseURL := codexCredsForRequest(ctx, auth, opts.Headers)
	if errSIWC := ensureCodexSIWCCredentialsForRequest(ctx, auth, apiKey, opts.Headers); errSIWC != nil {
		return resp, errSIWC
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
	nativeAPI := nativeOpenAIResponses(auth, baseURL)
	to := sdktranslator.FromString("codex")
	originalPayloadSource := req.Payload
	if len(opts.OriginalRequest) > 0 {
		originalPayloadSource = opts.OriginalRequest
	}
	originalPayload := originalPayloadSource
	targetModel := resolveResponsesSignatureTargetModel(baseModel, req, opts)
	requestedModel := helps.PayloadRequestedModel(opts, req.Model)
	abnormalRetry := newCodexAbnormalReasoningRetryPolicy(e.cfg, auth, requestedModel, req.Model, baseModel)
	originalTranslated, body, updatesChanged, err := translateCodexRequestPairWithUpdateIntentContext(ctx, from, codexRequestTarget(from, nativeAPI), targetModel, originalPayload, req.Payload, false, isCompat)
	if err != nil {
		return resp, err
	}
	originalTranslated = helps.SetStringIfDifferent(originalTranslated, "model", baseModel)
	doc := ojson.NewDoc(body)
	if shouldPreserveFullCodexOpenAIInclude(ctx, auth, baseURL, opts.Headers) {
		originalTranslated = helps.PreserveCodexOpenAIResponsesInclude(originalTranslated, originalPayload, from)
		helps.PreserveCodexOpenAIResponsesIncludeDoc(doc, req.Payload, from)
	}
	if shouldNormalizeCodexInputAudioToDataURL(ctx, auth, baseURL, opts.Headers) {
		originalTranslated = helps.NormalizeCodexInputAudio(originalTranslated)
		helps.NormalizeCodexInputAudioDoc(doc)
	}
	if !nativeAPI {
		normalizeCodexOutputBudgetDoc(doc)
	}
	helps.SetStringIfDifferentDoc(doc, "model", baseModel)

	if err = helps.ApplyRequestThinkingDoc(doc, req, opts, from.String(), to.String(), e.Identifier(), updatesChanged); err != nil {
		return resp, err
	}

	ctx = helps.WithPayloadFinalizer(ctx, helps.NewPayloadFinalizer(e.cfg, e.Identifier(), baseModel, to.String(), "", originalTranslated, req, opts, auth))
	helps.SetStringIfDifferentDoc(doc, "model", baseModel)
	helps.SetBoolIfDifferentDoc(doc, "stream", true)
	if !nativeAPI {
		_ = doc.Delete("previous_response_id")
		normalizeCodexHTTPOptionsDoc(doc, false)
	}
	useSIWC := codexUseSIWCForRequest(ctx, auth, opts.Headers)
	if !nativeAPI {
		_ = doc.Delete("previous_response_id")
		_ = doc.Delete("generate")
		_ = doc.Delete("prompt_cache_retention")
		_ = doc.Delete("safety_identifier")
		_ = doc.Delete("stream_options")
		instructionsResult := ojson.GetBytesNoCopy(req.Payload, "instructions")
		hasExplicitInstructions := instructionsResult.Exists() && strings.TrimSpace(instructionsResult.String()) != ""
		isCompactionSummary := codexCompactionSummaryFromContext(ctx)
		if !isCompactionSummary {
			ensureWebSearchToolForHistoryDoc(doc, opts.Headers)
		}
		if !useSIWC {
			normalizeCodexInstructionsDoc(doc, helps.IsNativeCodexRequest(req.Payload, opts))
			if video == nil && !isCompactionSummary && helps.ResolveCodexDisableImageGenerationMode(e.cfg, auth) == config.DisableImageGenerationOff {
				checkModel := req.Model
				if strings.TrimSpace(checkModel) == "" {
					checkModel = baseModel
				}
				ensureImageGenerationToolDoc(doc, checkModel, auth, opts.Headers)
				if !codexAuthUsesAPIKey(auth) {
					normalizeCodexImageGenerationToolsDoc(doc)
				}
			}
		} else {
			applyCodexSIWCRequestBodyRulesDoc(doc, hasExplicitInstructions, cliproxyexecutor.Options{KeepTopLevelEffort: thinking.HasThinkingSuffix(req.Model)})
		}
		if video == nil {
			normalizeCodexParallelToolCallsDoc(doc, opts.Headers)
		}
		helps.NormalizeCodexToolSchemasDoc(doc)
	}
	var optimizeMultiAgentV2 bool
	body, optimizeMultiAgentV2, err = optimizeCodexMultiAgentV2Doc(ctx, doc, opts.Headers, e.cfg, auth, isCompat)
	if err != nil {
		return resp, err
	}
	var skipReplay bool
	body, replayScope, skipReplay, err = prepareCodexModelFallbackBody(ctx, from, req, opts, body)
	if err != nil {
		return resp, err
	}
	// injectedReplay records whether this attempt inserted CPA-owned replay
	// items into the upstream body — the injection helper's changed outcome, not
	// mere cache presence: a present entry can be filtered out entirely. Only an
	// actual injection may be retried without it on a signature rejection; the
	// removed content is proxy-owned, never client ciphertext. A self-heal retry
	// skips the injection itself but still resolves the scope so a successful
	// response stores fresh replay content.
	selfHealRetry := req.Metadata != nil && req.Metadata[cliproxyexecutor.CodexReplaySelfHealMetadataKey] == true
	injectedReplay := false
	if selfHealRetry {
		replayScope = resolveCodexReasoningReplayScopeOnly(ctx, from, req, opts, body)
	} else if !skipReplay {
		var errReplay error
		var replayResult applyCodexReasoningReplayCacheResult
		body, replayResult, errReplay = applyCodexReasoningReplayCacheWithResult(ctx, from, req, opts, body)
		if errReplay != nil {
			return resp, errReplay
		}
		replayScope = replayResult.scope
		injectedReplay = replayResult.injected
	}
	body = sanitizeOpenAIResponsesReasoningEncryptedContentWithCompatModelAndBaseURL(ctx, "codex executor", body, isCompat, targetModel, baseURL)
	body, err = thinking.NormalizeCodexReasoningEffortForWire(body, baseModel)
	if err != nil {
		return resp, err
	}

	doc = ojson.NewDoc(body)
	sessionInstructions, errSession := helps.PrepareCodexSessionInstructions(ctx, doc, req, opts, nil, nil, codexCompactionSummaryFromContext(ctx))
	if errSession != nil {
		return resp, errSession
	}
	body = doc.Bytes()
	url := strings.TrimSuffix(baseURL, "/") + "/responses"
	var identityState codexIdentityConfuseState
	httpReq, upstreamBody, identityState, err := e.cacheHelper(ctx, from, url, auth, req, originalPayloadSource, body, opts.Headers)
	if err != nil {
		return resp, err
	}
	defer identityState.affinity.close()
	reporter.SetOutboundServiceTier(upstreamBody)
	if errFinal := sessionInstructions.ValidateFinal(upstreamBody, from); errFinal != nil {
		return resp, errFinal
	}
	body = upstreamBody
	upstreamModel := strings.TrimSpace(ojson.GetBytesNoCopy(upstreamBody, "model").String())
	if upstreamModel == "" {
		upstreamModel = strings.TrimSpace(doc.Get("model").String())
	}
	if upstreamModel != "" && upstreamModel != baseModel {
		reporter.SetUpstreamModel(upstreamModel)
	}
	reporter.SetTranslatedReasoningEffort(upstreamBody, to.String())
	prepareHeaders := func(request *http.Request) {
		applyCodexHeaders(request, auth, apiKey, true, e.cfg, opts.Headers)
		applyCodexRoutingHint(ctx, request.Header, auth, upstreamModel, upstreamBody, opts.Headers)
		applyFinalCodexClientHeaders(request.Header, modelHeaderProfile, auth)
		applyCodexOutboundMetadataHeaders(request.Header, &identityState)
		alignCodexContentEncoding(request)
	}
	prepareHeaders(httpReq)
	// Validate the final wire payload: payload rules applied in cacheHelper may
	// strip or filter the hosted image tool before this point.
	if bytes.Contains(upstreamBody, []byte(`"image_generation"`)) {
		if errValidate := helps.ValidateCodexHostedImageGenerationDoc(ojson.NewDoc(upstreamBody), httpReq.Header, e.cfg, !useSIWC && !codexAuthUsesAPIKey(auth)); errValidate != nil {
			return resp, errValidate
		}
	}
	identityState.verifyAffinityHeader(httpReq.Header)
	httpReq, _ = prepareCodexOutboundHTTPRequest(e.cfg, auth, url, httpReq, upstreamBody, true)
	var authID, authLabel, authType, authValue string
	if auth != nil {
		authID = auth.ID
		authLabel = auth.Label
		authType, authValue = auth.AccountInfo()
	}
	var logBody []byte
	if video != nil {
		// Custom auth headers and model overrides must not move frames to another account.
		account, _ := auth.Metadata["account_id"].(string)
		if httpReq.Host != "chatgpt.com" || httpReq.Header.Get("Authorization") != "Bearer "+strings.TrimSpace(apiKey) ||
			httpReq.Header.Get("ChatGPT-Account-ID") != strings.TrimSpace(account) {
			return resp, codexvideo.ErrUnsupported
		}
		if errPrepare := video.Prepare(ctx, ojson.NewDoc(upstreamBody)); errPrepare != nil {
			return resp, errPrepare
		}
		// The uncompressed retry clones the verified headers. Do not reapply overrides.
		prepareHeaders = nil
	} else {
		logBody = sessionInstructions.LogBody(upstreamBody)
	}
	helps.RecordAPIRequest(ctx, e.cfg, helps.UpstreamRequestLog{
		URL:       url,
		Method:    http.MethodPost,
		Headers:   httpReq.Header.Clone(),
		Body:      logBody,
		Provider:  e.Identifier(),
		AuthID:    authID,
		AuthLabel: authLabel,
		AuthType:  authType,
		AuthValue: authValue,
	})
	httpClient := helps.NewUtlsHTTPClient(ctx, e.cfg, auth, 0)
	httpClient = reporter.TrackHTTPClient(httpClient)
	if video != nil {
		httpClient.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	}
	httpResp, err := doCodexRequest(httpClient, httpReq, upstreamBody, prepareHeaders, nil)
	if err != nil {
		helps.RecordAPIResponseError(ctx, e.cfg, err)
		return resp, err
	}
	defer func() {
		if errClose := httpResp.Body.Close(); errClose != nil {
			log.Errorf("codex executor: close response body error: %v", errClose)
		}
	}()
	helps.RecordAPIResponseMetadata(ctx, e.cfg, httpResp.StatusCode, httpResp.Header.Clone())
	if httpResp.StatusCode < 200 || httpResp.StatusCode >= 300 {
		b, errRead := io.ReadAll(httpResp.Body)
		_ = httpResp.Body.Close()
		b = applyCodexIdentityConfuseResponsePayload(b, identityState)
		if video != nil {
			return resp, statusErr{code: httpResp.StatusCode, msg: http.StatusText(httpResp.StatusCode)}
		}
		if errClearReplay := clearCodexReasoningReplayOnInvalidSignature(ctx, replayScope, httpResp.StatusCode, b); errClearReplay != nil {
			return resp, errClearReplay
		}
		if shouldSelfHealReplayRetry(replayScope, injectedReplay, httpResp.StatusCode, b) {
			firstErr := newCodexStatusErrWithHeadersAndCooling(httpResp.StatusCode, httpResp.Header, b, e.modelLevelCooling())
			resp, err = e.retryOnceWithoutReplay(ctx, reporter, firstErr, auth, req, opts)
			return resp, err
		}
		helps.AppendAPIResponseChunk(ctx, e.cfg, b)
		if errRead != nil {
			helps.RecordAPIResponseError(ctx, e.cfg, errRead)
		}
		helps.LogWithRequestID(ctx).Debugf("request error, error status: %d, error message: %s", httpResp.StatusCode, helps.SummarizeErrorBody(httpResp.Header.Get("Content-Type"), b))
		err = newCodexStatusErrWithHeadersAndCooling(httpResp.StatusCode, httpResp.Header, b, e.modelLevelCooling())
		return resp, err
	}
	data, errRead := io.ReadAll(httpResp.Body)
	upstreamData := applyCodexIdentityConfuseResponsePayload(data, identityState)
	if video == nil {
		helps.AppendAPIResponseChunk(ctx, e.cfg, upstreamData)
	}

	events := helps.NewCodexSSEScanner(ctx, bytes.NewReader(upstreamData), len(upstreamData)+1)
	outputItemsByIndex := make(map[int64][]byte)
	var outputItemsFallback [][]byte
	sawOutputDelta := false
	for events.Scan() {
		line := events.Bytes()
		if !bytes.HasPrefix(line, dataTag) {
			continue
		}

		eventData := bytes.TrimSpace(line[5:])
		eventData = helps.RestoreCodexMultiAgentV2Response(eventData, optimizeMultiAgentV2)
		reporter.ObserveResponseModel(eventData)
		eventType := ojson.GetBytesNoCopy(eventData, "type").String()

		if helps.HasMeaningfulCodexOutputDelta(eventData) {
			sawOutputDelta = true
		}

		if streamErr, terminalBody, ok := codexTerminalFailureErrWithCooling(eventData, e.modelLevelCooling()); ok {
			if errClearReplay := clearCodexReasoningReplayOnInvalidSignature(ctx, replayScope, streamErr.StatusCode(), terminalBody); errClearReplay != nil {
				if detail, hasDetail := helps.ParseCodexUsageWithOutputItems(eventData, outputItemsByIndex, outputItemsFallback); hasDetail {
					reporter.PublishFailureWithDetail(ctx, detail, errClearReplay)
				}
				return resp, errClearReplay
			}
			if video == nil && shouldSelfHealReplayRetry(replayScope, injectedReplay, streamErr.StatusCode(), terminalBody) {
				resp, err = e.retryOnceWithoutReplay(ctx, reporter, streamErr, auth, req, opts)
				return resp, err
			}
			err = streamErr
			if detail, hasDetail := helps.ParseCodexUsageWithOutputItems(eventData, outputItemsByIndex, outputItemsFallback); hasDetail {
				reporter.PublishFailureWithDetail(ctx, detail, err)
			}
			return resp, err
		}

		if eventType == "response.output_item.done" {
			itemResult := ojson.GetBytesNoCopy(eventData, "item")
			if !itemResult.Exists() || itemResult.Type != ojson.JSON {
				continue
			}
			outputIndexResult := ojson.GetBytesNoCopy(eventData, "output_index")
			if outputIndexResult.Exists() {
				outputItemsByIndex[outputIndexResult.Int()] = []byte(itemResult.Raw)
			} else {
				outputItemsFallback = append(outputItemsFallback, []byte(itemResult.Raw))
			}
			continue
		}

		if eventType != "response.completed" && eventType != "response.incomplete" {
			continue
		}

		if helps.IsCodexTerminalEmptyIncomplete(eventData, len(outputItemsByIndex)+len(outputItemsFallback), sawOutputDelta) {
			err = newCodexEmptyIncompleteStreamError()
			if detail, hasDetail := helps.ParseCodexUsageWithOutputItems(eventData, outputItemsByIndex, outputItemsFallback); hasDetail {
				reporter.PublishFailureWithDetail(ctx, detail, err)
			}
			return resp, err
		}

		completedData := patchCodexCompletedOutput(eventData, outputItemsByIndex, outputItemsFallback)
		var completedUsage usage.Detail
		var completedUsageOK bool
		var responseFinalizer cliproxyexecutor.RetryWithoutPenaltyResponseFinalizer
		if detail, ok := helps.ParseCodexUsage(eventData); ok {
			completedUsage = detail
			completedUsageOK = true
			responseFinalizer = cliproxyexecutor.RetryWithoutPenaltyResponseFinalizer(func(base cliproxyexecutor.Response, previous cliproxyexecutor.RetryWithoutPenaltyUsageSnapshot) cliproxyexecutor.Response {
				finalCompletedData := patchCodexAbnormalReasoningClientUsageWithSnapshot(completedData, previous, abnormalRetry.clientUsageAggregation)
				finalCompletedData = applyCodexIdentityExposeResponsePayload(finalCompletedData, identityState)
				// base already carries a validated translation; keep it rather than
				// delivering an empty or partially converted aggregate.
				if out, ok := translateCodexNonStreamChecked(ctx, to, responseFormat, req.Model, originalPayload, body, finalCompletedData); ok {
					base.Payload = out
				}
				return base
			})
			if errRetry := abnormalRetry.RetryError(detail, reporter.ReasoningEffort()); video == nil && errRetry != nil {
				clientCompletedData := patchCodexAbnormalReasoningClientUsage(completedData, opts.Metadata, abnormalRetry.clientUsageAggregation)
				clientCompletedData = applyCodexIdentityExposeResponsePayload(clientCompletedData, identityState)
				// Only a validated translation may become a pass-through fallback;
				// otherwise exhaustion must surface an error, not an empty success.
				if out, ok := translateCodexNonStreamChecked(ctx, to, responseFormat, req.Model, originalPayload, body, clientCompletedData); ok {
					fallbackResp := cliproxyexecutor.Response{
						Payload:  out,
						Headers:  httpResp.Header.Clone(),
						Metadata: codexAbnormalReasoningRetryResponseMetadata(detail, responseFinalizer, abnormalRetry),
					}
					if errWithFallback := abnormalRetry.RetryErrorWithFallbackResponse(detail, reporter.ReasoningEffort(), fallbackResp); errWithFallback != nil {
						errRetry = errWithFallback
					}
				}
				reporter.PublishFailureWithDetail(ctx, detail, errRetry)
				// The image tool ran upstream regardless of the reasoning retry.
				publishCodexImageToolUsage(ctx, reporter, body, eventData)
				err = errRetry
				return resp, err
			}
		}

		if eventType == "response.completed" {
			identityState.affinity.complete(completedData)
			cacheCodexReasoningReplayFromCompleted(replayScope, completedData)
		}

		clientCompletedData := patchCodexAbnormalReasoningClientUsage(completedData, opts.Metadata, abnormalRetry.clientUsageAggregation)
		clientCompletedData = applyCodexIdentityExposeResponsePayload(clientCompletedData, identityState)
		out, translated := translateCodexNonStreamChecked(ctx, to, responseFormat, req.Model, originalPayload, body, clientCompletedData)
		if !translated {
			err = statusErr{code: http.StatusBadGateway, msg: helps.ApplyPatchUpstreamErrorMessage}
			reporter.PublishFailureWithDetail(ctx, completedUsage, err)
			publishCodexImageToolUsage(ctx, reporter, body, eventData)
			return cliproxyexecutor.Response{}, err
		}
		detail, hasDetail := helps.ParseCodexUsageWithOutputItems(completedData, outputItemsByIndex, outputItemsFallback)
		if responseFormat == sdktranslator.FormatOpenAIResponse {
			out = helps.EnsureResponsesUsageDetails(out)
		}
		if summaryState := codexCompactionSummaryStateFromContext(ctx); summaryState != nil {
			if eventType == "response.incomplete" {
				err = statusErr{code: http.StatusBadGateway, msg: "compaction summary response status is \"incomplete\", want \"completed\""}
				if hasDetail {
					reporter.PublishFailureWithDetail(ctx, detail, err)
				} else {
					reporter.PublishFailure(ctx, err)
				}
				return cliproxyexecutor.Response{}, err
			}
			compactedPayload, errBuild := helps.BuildResponsesCompactionResponseFromSummaryWithHooks(withoutCodexCompactionSummary(ctx), summaryState.provider, req.Model, summaryState.baseModel, summaryState.compactionOpts, summaryState.decision, out)
			if errBuild != nil {
				err = statusErr{code: http.StatusBadGateway, msg: errBuild.Error()}
				if hasDetail {
					reporter.PublishFailureWithDetail(ctx, detail, err)
				} else {
					reporter.PublishFailure(ctx, err)
				}
				return cliproxyexecutor.Response{}, err
			}
			if hasDetail {
				reporter.Publish(ctx, detail)
			} else {
				reporter.EnsurePublished(ctx)
			}
			publishCodexImageToolUsageWithOutputItems(ctx, reporter, body, completedData, outputItemsByIndex, outputItemsFallback)
			resp = cliproxyexecutor.Response{
				Payload: compactedPayload,
				Headers: helps.MergeCompactionHeaders(httpResp.Header.Clone(), summaryState.decision.Headers),
			}
			return resp, nil
		}
		if hasDetail {
			reporter.Publish(ctx, detail)
		} else if completedUsageOK {
			reporter.Publish(ctx, completedUsage)
		} else {
			// A completed response without usage is still a successful request.
			reporter.EnsurePublished(ctx)
		}
		publishCodexImageToolUsageWithOutputItems(ctx, reporter, body, completedData, outputItemsByIndex, outputItemsFallback)
		resp = cliproxyexecutor.Response{Payload: out, Incomplete: eventType == "response.incomplete", Headers: httpResp.Header.Clone()}
		if video == nil && completedUsageOK {
			resp.Metadata = codexAbnormalReasoningRetryResponseMetadata(completedUsage, responseFinalizer, abnormalRetry)
		}
		return resp, nil
	}
	if errRead != nil {
		if errCtx := ctx.Err(); errCtx != nil {
			helps.RecordAPIResponseError(ctx, e.cfg, errCtx)
			err = errCtx
			return resp, err
		}
		helps.RecordAPIResponseError(ctx, e.cfg, errRead)
	}
	err = newCodexIncompleteStreamError()
	return resp, err
}

func (e *CodexExecutor) executeCodexResponsesCompaction(ctx context.Context, auth *cliproxyauth.Auth, req cliproxyexecutor.Request, opts cliproxyexecutor.Options) (cliproxyexecutor.Response, error) {
	var resp cliproxyexecutor.Response
	sourcePayload := helps.ResponsesCompactionSourcePayload(req, opts)
	if errValidate := validateCodexLocalCompactionSource(ctx, sourcePayload); errValidate != nil {
		return resp, errValidate
	}
	baseModel := thinking.ParseSuffix(req.Model).ModelName
	decision := helps.ResolveCompactionPromptSpec(e.cfg).EvaluatePluginCompaction(ctx, e.Identifier(), req, opts, baseModel, sourcePayload)
	if errReject := helps.PluginCompactionRejectionError(decision); errReject != nil {
		return resp, errReject
	}
	if helps.PluginCompactionHasTakeover(decision) {
		return helps.BuildPluginCompactionResponse(ctx, nil, auth, e.Identifier(), req, opts, baseModel, decision)
	}

	summaryPayload, errPrep := helps.ResolveCompactionPromptSpec(e.cfg).PreparePluginOrDefaultCompactionSummaryPayload(sourcePayload, baseModel, decision, false)
	if errPrep != nil {
		return resp, statusErr{code: http.StatusBadRequest, msg: errPrep.Error()}
	}
	summaryReq := req
	summaryReq.Payload = summaryPayload
	summaryOpts := opts
	summaryOpts.Alt = ""
	summaryOpts.Stream = false
	summaryOpts.OriginalRequest = nil
	summaryOpts.SourceFormat = sdktranslator.FormatOpenAIResponse
	summaryOpts.ResponseFormat = sdktranslator.FormatOpenAIResponse
	summaryOpts.CompactionHooks = nil

	return e.Execute(withCodexCompactionSummary(ctx, e.Identifier(), baseModel, opts, decision), auth, summaryReq, summaryOpts)
}

func (e *CodexExecutor) executeCodexResponsesCompactionStream(ctx context.Context, auth *cliproxyauth.Auth, req cliproxyexecutor.Request, opts cliproxyexecutor.Options) (*cliproxyexecutor.StreamResult, error) {
	baseModel := thinking.ParseSuffix(req.Model).ModelName
	summaryResp, errSummary := e.executeCodexResponsesCompaction(ctx, auth, req, opts)
	if errSummary != nil {
		return nil, errSummary
	}
	stream, errChunks := helps.LocalCompactionStream(ctx, baseModel, summaryResp)
	if errChunks != nil {
		return nil, statusErr{code: http.StatusBadGateway, msg: errChunks.Error()}
	}
	return stream, nil
}

func (e *CodexExecutor) executeCompact(ctx context.Context, auth *cliproxyauth.Auth, req cliproxyexecutor.Request, opts cliproxyexecutor.Options) (resp cliproxyexecutor.Response, err error) {
	if errExpand := helps.ResolveCompactionPromptSpec(e.cfg).ExpandRecognizedResponsesCompactionCapsulesWithContext(ctx, &req, &opts, e.Identifier()); errExpand != nil {
		return resp, compactionExpandError(errExpand)
	}
	baseModel := thinking.ParseSuffix(req.Model).ModelName
	modelHeaderProfile := resolveCodexModelHeaderProfile(baseModel)

	apiKey, baseURL := codexCredsForRequest(ctx, auth, opts.Headers)
	if errSIWC := ensureCodexSIWCCredentialsForRequest(ctx, auth, apiKey, opts.Headers); errSIWC != nil {
		return resp, errSIWC
	}
	if baseURL == "" {
		baseURL = "https://chatgpt.com/backend-api/codex"
	}

	reporter := helps.NewExecutorUsageReporter(ctx, e, baseModel, auth)
	ctx = reporter.DiagnosticsContext(ctx)
	defer func() {
		if !isRetryWithoutPenaltyError(err) && !isCodexModelFallbackBlockedError(err) {
			reporter.TrackFailure(ctx, &err)
		}
	}()

	from := opts.SourceFormat
	responseFormat := cliproxyexecutor.ResponseFormatOrSource(opts)
	to := sdktranslator.FromString("openai-response")
	originalPayloadSource := req.Payload
	if len(opts.OriginalRequest) > 0 {
		originalPayloadSource = opts.OriginalRequest
	}
	originalPayload := originalPayloadSource
	isCompat := e.resolveCodexModelIsCompat(auth, req, baseModel)
	targetModel := resolveResponsesSignatureTargetModel(baseModel, req, opts)
	originalTranslated, body, updatesChanged, err := translateCodexRequestPairWithUpdateIntentContext(ctx, from, to, targetModel, originalPayload, req.Payload, false, isCompat)
	if err != nil {
		return resp, err
	}
	originalTranslated = helps.SetStringIfDifferent(originalTranslated, "model", baseModel)

	doc := ojson.NewDoc(body)
	if shouldNormalizeCodexInputAudioToDataURL(ctx, auth, baseURL, opts.Headers) {
		originalTranslated = helps.NormalizeCodexInputAudio(originalTranslated)
		helps.NormalizeCodexInputAudioDoc(doc)
	}
	if err = helps.ApplyRequestThinkingDoc(doc, req, opts, from.String(), to.String(), e.Identifier(), updatesChanged); err != nil {
		return resp, err
	}

	ctx = helps.WithPayloadFinalizer(ctx, helps.NewPayloadFinalizer(e.cfg, e.Identifier(), baseModel, to.String(), "", originalTranslated, req, opts, auth))
	helps.SetStringIfDifferentDoc(doc, "model", baseModel)
	_ = doc.Delete("stream")
	if !codexUseSIWCForRequest(ctx, auth, opts.Headers) {
		normalizeCodexInstructionsDoc(doc, helps.IsNativeCodexRequest(req.Payload, opts))
	} else {
		instructionsResult := ojson.GetBytesNoCopy(req.Payload, "instructions")
		hasExplicitInstructions := instructionsResult.Exists() && strings.TrimSpace(instructionsResult.String()) != ""
		applyCodexSIWCCompactBodyRulesDoc(doc, hasExplicitInstructions, cliproxyexecutor.Options{KeepTopLevelEffort: thinking.HasThinkingSuffix(req.Model)})
	}
	ensureWebSearchToolForHistoryDoc(doc, opts.Headers)
	sanitizeOpenAIResponsesReasoningEncryptedContentWithCompatModelAndBaseURLDoc(ctx, "codex executor", doc, isCompat, resolveResponsesSignatureTargetModel(baseModel, req, opts), baseURL)
	normalizeCodexParallelToolCallsDoc(doc, opts.Headers)
	helps.NormalizeCodexToolSchemasDoc(doc)
	helps.StripCodexSessionInstructionMarker(doc, from)
	var optimizeMultiAgentV2 bool
	body, optimizeMultiAgentV2, err = optimizeCodexMultiAgentV2Doc(ctx, doc, opts.Headers, e.cfg, auth, isCompat)
	if err != nil {
		return resp, err
	}
	body, err = thinking.NormalizeCodexReasoningEffortForWire(body, baseModel)
	if err != nil {
		return resp, err
	}

	url := strings.TrimSuffix(baseURL, "/") + "/responses/compact"
	var identityState codexIdentityConfuseState
	httpReq, upstreamBody, identityState, err := e.cacheHelper(ctx, from, url, auth, req, originalPayloadSource, body, opts.Headers)
	if err != nil {
		return resp, err
	}
	defer newCodexAffinityGuard(&identityState).Close()
	if errMarker := helps.ValidateCodexSessionInstructionMarker(upstreamBody, from); errMarker != nil {
		return resp, errMarker
	}
	reporter.SetOutboundServiceTier(upstreamBody)
	reporter.SetTranslatedReasoningEffort(upstreamBody, to.String())
	prepareHeaders := func(request *http.Request) {
		applyCodexHeaders(request, auth, apiKey, false, e.cfg, opts.Headers)
		applyCodexRoutingHint(ctx, request.Header, auth, baseModel, upstreamBody, opts.Headers)
		applyFinalCodexClientHeaders(request.Header, modelHeaderProfile, auth)
		applyCodexOutboundMetadataHeaders(request.Header, &identityState)
		alignCodexContentEncoding(request)
	}
	prepareHeaders(httpReq)
	httpReq, _ = prepareCodexOutboundHTTPRequest(e.cfg, auth, url, httpReq, upstreamBody, false)
	var authID, authLabel, authType, authValue string
	if auth != nil {
		authID = auth.ID
		authLabel = auth.Label
		authType, authValue = auth.AccountInfo()
	}
	helps.RecordAPIRequest(ctx, e.cfg, helps.UpstreamRequestLog{
		URL:       url,
		Method:    http.MethodPost,
		Headers:   httpReq.Header.Clone(),
		Body:      upstreamBody,
		Provider:  e.Identifier(),
		AuthID:    authID,
		AuthLabel: authLabel,
		AuthType:  authType,
		AuthValue: authValue,
	})
	httpClient := helps.NewUtlsHTTPClient(ctx, e.cfg, auth, 0)
	httpClient = reporter.TrackHTTPClient(httpClient)
	httpResp, err := doCodexRequest(httpClient, httpReq, upstreamBody, prepareHeaders, nil)
	if err != nil {
		helps.RecordAPIResponseError(ctx, e.cfg, err)
		return resp, err
	}
	defer func() {
		if errClose := httpResp.Body.Close(); errClose != nil {
			log.Errorf("codex executor: close response body error: %v", errClose)
		}
	}()
	helps.RecordAPIResponseMetadata(ctx, e.cfg, httpResp.StatusCode, httpResp.Header.Clone())
	if httpResp.StatusCode < 200 || httpResp.StatusCode >= 300 {
		b, errRead := io.ReadAll(httpResp.Body)
		b = applyCodexIdentityConfuseResponsePayload(b, identityState)
		helps.AppendAPIResponseChunk(ctx, e.cfg, b)
		if errRead != nil {
			helps.RecordAPIResponseError(ctx, e.cfg, errRead)
		}
		helps.LogWithRequestID(ctx).Debugf("request error, error status: %d, error message: %s", httpResp.StatusCode, helps.SummarizeErrorBody(httpResp.Header.Get("Content-Type"), b))
		err = newCodexStatusErrWithHeadersAndCooling(httpResp.StatusCode, httpResp.Header, b, e.modelLevelCooling())
		return resp, err
	}
	data, err := io.ReadAll(httpResp.Body)
	helps.AppendAPIResponseChunk(ctx, e.cfg, data)
	if err != nil {
		helps.RecordAPIResponseError(ctx, e.cfg, err)
		return resp, err
	}
	upstreamData := applyCodexIdentityConfuseResponsePayload(data, identityState)
	upstreamData = helps.RestoreCodexMultiAgentV2Response(upstreamData, optimizeMultiAgentV2)
	var param any
	clientData := applyCodexIdentityExposeResponsePayload(upstreamData, identityState)
	out := sdktranslator.TranslateNonStream(ctx, to, responseFormat, req.Model, originalPayload, body, clientData, &param)
	if helps.ApplyPatchTranslationError(param) != nil || len(out) == 0 {
		err = statusErr{code: http.StatusBadGateway, msg: helps.ApplyPatchUpstreamErrorMessage}
		reporter.PublishFailureWithDetail(ctx, helps.ParseOpenAIUsage(upstreamData), err)
		return cliproxyexecutor.Response{}, err
	}
	reporter.Publish(ctx, helps.ParseOpenAIUsage(upstreamData))
	if responseFormat == sdktranslator.FormatOpenAIResponse {
		out = helps.EnsureResponsesUsageDetails(out)
	}
	resp = cliproxyexecutor.Response{Payload: out, Headers: httpResp.Header.Clone()}
	return resp, nil
}

// translateCodexNonStreamChecked converts a completed Codex response and
// reports whether the result is deliverable. Empty output or a translator
// tool-input failure means the conversion must not be treated as success.
func translateCodexNonStreamChecked(ctx context.Context, from, to sdktranslator.Format, model string, originalPayload, body, completed []byte) ([]byte, bool) {
	var param any
	out := sdktranslator.TranslateNonStream(ctx, from, to, model, originalPayload, body, completed, &param)
	if helps.ApplyPatchTranslationError(param) != nil || len(out) == 0 {
		return nil, false
	}
	return out, true
}
