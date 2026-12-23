package executor

import (
	"bytes"
	"context"
	"fmt"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/diagnostics"
	"io"
	"math"
	"net/http"
	neturl "net/url"
	"runtime"
	"strconv"
	"strings"

	"github.com/MoeForge/moego/ojson"
	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
	"github.com/klauspost/compress/zstd"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/codexmetadata"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/httpfetch"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/misc"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/runtime/executor/helps"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/thinking"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/util"
	cliproxyauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	cliproxyexecutor "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
	sdktranslator "github.com/router-for-me/CLIProxyAPI/v8/sdk/translator"
	log "github.com/sirupsen/logrus"
)

const (
	codexUserAgent             = "codex-tui/0.154.0 (Mac OS 26.5.2; arm64) iTerm.app/3.6.11 (codex-tui; 0.154.0)"
	codexOriginator            = "codex-tui"
	codexDefaultImageToolModel = "gpt-image-2"
	codexSparkModel            = "gpt-5.3-codex-spark"
	codexResponsesLiteHeader   = "X-OpenAI-Internal-Codex-Responses-Lite"
)

var dataTag = []byte("data:")

func translateCodexRequestPair(from, to sdktranslator.Format, model string, originalPayload, payload []byte, stream bool, preserveEmptyThinkingBlocks ...bool) ([]byte, []byte) {
	original, body, _, _ := translateCodexRequestPairWithUpdateIntent(from, to, model, originalPayload, payload, stream, preserveEmptyThinkingBlocks...)
	return original, body
}

func translateCodexRequestPairWithUpdateIntent(from, to sdktranslator.Format, model string, originalPayload, payload []byte, stream bool, preserveEmptyThinkingBlocks ...bool) ([]byte, []byte, bool, error) {
	return translateCodexRequestPairWithUpdateIntentContext(context.Background(), from, to, model, originalPayload, payload, stream, preserveEmptyThinkingBlocks...)
}

func translateCodexRequestPairWithUpdateIntentContext(ctx context.Context, from, to sdktranslator.Format, model string, originalPayload, payload []byte, stream bool, preserveEmptyThinkingBlocks ...bool) ([]byte, []byte, bool, error) {
	isCompat := len(preserveEmptyThinkingBlocks) > 0 && preserveEmptyThinkingBlocks[0]
	if ctx == nil {
		ctx = context.Background()
	}
	translate := func(raw []byte, observe bool) ([]byte, bool, error) {
		if to == sdktranslator.FormatCodex && ojson.ValidBytes(raw) {
			if err := util.ValidateCodexResponsesControls(raw); err != nil {
				return nil, false, err
			}
		}
		if isCompat && from == sdktranslator.FormatClaude && to == sdktranslator.FormatCodex {
			body, err := helps.TranslateRequestReturningError(ctx, nil, nil, from, to, model, raw, stream, true)
			return body, false, err
		}
		translated := sdktranslator.TranslateRequestEnvelope(ctx, from, to, sdktranslator.RequestEnvelope{Format: from, Model: model, Stream: stream, Body: raw})
		if observe && translated.Err == nil {
			diagnostics.ObserveTransform(diagnostics.FromContext(ctx), "request_translation:"+from.String()+"->"+to.String(), raw, translated.Body)
		}
		return translated.Body, translated.ConfigurationUpdatesChanged, translated.Err
	}
	if len(originalPayload) == 0 {
		body, changed, err := translate(payload, true)
		return nil, body, changed, err
	}
	if bytes.Equal(originalPayload, payload) {
		body, changed, err := translate(payload, true)
		return body, body, changed, err
	}
	originalTranslated, _, _ := translate(originalPayload, false)
	body, changed, err := translate(payload, true)
	return originalTranslated, body, changed, err
}

// prepareCodexOriginalPayloadMode determines whether a Codex request path must
// translate/snapshot originalPayload or can inspect the translated doc directly
// for original tools metadata before auto-injecting image_generation.
func prepareCodexOriginalPayloadMode(cfg *config.Config, executor, model, protocol string, originalPayload, payload []byte, req cliproxyexecutor.Request, opts cliproxyexecutor.Options, auth *cliproxyauth.Auth, autoInjectsImageGen bool) (translateOriginal bool, useDocForOriginalTools bool) {
	needsFullOriginal, needsToolsSnapshot := helps.NeedsOriginalPayloadSnapshot(cfg, executor, model, protocol, req, opts, auth)
	if needsFullOriginal {
		return true, false
	}
	if !needsToolsSnapshot || !autoInjectsImageGen || len(originalPayload) == 0 {
		return false, false
	}
	if bytes.Equal(originalPayload, payload) {
		return false, true
	}
	return true, false
}

func translateCodexRequestPairDocWithUpdateIntentContext(ctx context.Context, from, to sdktranslator.Format, model string, originalPayload, payload []byte, stream bool, preserveEmptyThinkingBlocks ...bool) ([]byte, *ojson.Doc, []ojson.Result, bool, error) {
	isCompat := len(preserveEmptyThinkingBlocks) > 0 && preserveEmptyThinkingBlocks[0]
	if ctx == nil {
		ctx = context.Background()
	}
	translateDoc := func(raw []byte) (*ojson.Doc, []ojson.Result, bool, error) {
		if to == sdktranslator.FormatCodex && ojson.ValidBytes(raw) {
			if err := util.ValidateCodexResponsesControls(raw); err != nil {
				return nil, nil, false, err
			}
		}
		if isCompat && from == sdktranslator.FormatClaude && to == sdktranslator.FormatCodex {
			body, err := helps.TranslateRequestReturningError(ctx, nil, nil, from, to, model, raw, stream, true)
			return ojson.NewDoc(body), nil, false, err
		}
		translated := sdktranslator.TranslateRequestEnvelopeDoc(ctx, from, to, sdktranslator.RequestEnvelope{Format: from, Model: model, Stream: stream, Body: raw})
		if ref := diagnostics.FromContext(ctx); ref != nil && translated.Err == nil && translated.Doc != nil {
			diagnostics.ObserveTransform(ref, "request_translation:"+from.String()+"->"+to.String(), raw, translated.Doc.Bytes())
		}
		return translated.Doc, translated.InputItems, translated.ConfigurationUpdatesChanged, translated.Err
	}
	if len(originalPayload) == 0 {
		doc, inputItems, changed, err := translateDoc(payload)
		return nil, doc, inputItems, changed, err
	}
	if bytes.Equal(originalPayload, payload) {
		doc, inputItems, changed, err := translateDoc(payload)
		if err != nil || doc == nil {
			return nil, doc, inputItems, changed, err
		}
		// Snapshot the translated bytes before subsequent executor mutations alter doc in place.
		return doc.Bytes(), doc, inputItems, changed, nil
	}
	var originalTranslated []byte
	if isCompat && from == sdktranslator.FormatClaude && to == sdktranslator.FormatCodex {
		originalTranslated, _ = helps.TranslateRequestReturningError(ctx, nil, nil, from, to, model, originalPayload, stream, true)
	} else {
		originalEnv := sdktranslator.TranslateRequestEnvelope(ctx, from, to, sdktranslator.RequestEnvelope{Format: from, Model: model, Stream: stream, Body: originalPayload})
		originalTranslated = originalEnv.Body
	}
	doc, inputItems, changed, err := translateDoc(payload)
	return originalTranslated, doc, inputItems, changed, err
}

// codexMinOutputTokens is the smallest integer max_output_tokens value the ChatGPT
// Codex backend accepts; smaller integers are rejected with invalid_request_error.
const codexMinOutputTokens = 16

// shouldPreserveFullCodexOpenAIInclude reports whether the target Codex upstream
// is a non-ChatGPT OpenAI Responses API endpoint (SIWC or custom codex-api-key)
// that should preserve the full official OpenAI ResponseIncludable set in
// addition to Codex's opt-in output.encrypted_content.
func shouldPreserveFullCodexOpenAIInclude(ctx context.Context, auth *cliproxyauth.Auth, baseURL string, headers http.Header) bool {
	return !codexTargetsChatGPTBackend(ctx, auth, baseURL, headers)
}

// Codex OAuth uses the Codex dialect even with a custom proxy. API keys
// and SIWC normally use the public Responses API.
func codexTargetsChatGPTBackend(ctx context.Context, auth *cliproxyauth.Auth, baseURL string, headers http.Header) bool {
	return (!codexUseSIWCForRequest(ctx, auth, headers) && !codexAuthUsesAPIKey(auth)) || helps.IsChatGPTCodexBackendBaseURL(baseURL)
}

// shouldNormalizeCodexInputAudioToDataURL reports whether the target Codex
// upstream is the ChatGPT Codex backend, which expects input_audio content
// parts to use a sibling audio_url data URL instead of a nested input_audio object.
func shouldNormalizeCodexInputAudioToDataURL(ctx context.Context, auth *cliproxyauth.Auth, baseURL string, headers http.Header) bool {
	return codexTargetsChatGPTBackend(ctx, auth, baseURL, headers)
}

// normalizeCodexOutputBudgetDoc raises small positive integer output budgets to the
// Codex minimum. It judges the translated payload (max_output_tokens) rather than the
// client payload so every source format and budget field (max_tokens,
// max_completion_tokens, generation_config, ...) is covered uniformly. Budgets that
// are missing, non-numeric, non-integral, or <= 0 are left untouched for the upstream
// to reject. This runs before user payload rules so overrides and filters stay final.
func normalizeCodexOutputBudgetDoc(doc *ojson.Doc) {
	if doc == nil {
		return
	}
	translated := doc.Get("max_output_tokens")
	if translated.Type != ojson.Number {
		return
	}
	tokens, errFloat := strconv.ParseFloat(translated.Raw, 64)
	if errFloat != nil || tokens < 1 || tokens >= codexMinOutputTokens || tokens != math.Trunc(tokens) {
		return
	}
	_ = doc.Set("max_output_tokens", codexMinOutputTokens)
}

// PrepareRequest injects Codex credentials into the outgoing HTTP request.
func (e *CodexExecutor) PrepareRequest(req *http.Request, auth *cliproxyauth.Auth) error {
	if req == nil {
		return nil
	}
	reqCtx := e.withCodexExtraUserAgents(req.Context())
	apiKey, _ := codexCredsForRequest(reqCtx, auth, req.Header)
	if codexUseSIWCForRequest(reqCtx, auth, req.Header) && req.URL != nil && req.URL.Scheme == "https" &&
		req.URL.Host == "chatgpt.com" && req.URL.Path == "/backend-api/codex/alpha/search" {
		// ChatGPT Alpha Search requires the original OAuth partition, not SIWC.
		apiKey, _ = auth.Metadata["access_token"].(string)
		if strings.TrimSpace(apiKey) == "" {
			return statusErr{code: http.StatusUnauthorized, msg: "codex executor: original OAuth access_token is required for ChatGPT Alpha Search"}
		}
	} else if errSIWC := ensureCodexSIWCCredentialsForRequest(reqCtx, auth, apiKey, req.Header); errSIWC != nil {
		return errSIWC
	}
	if strings.TrimSpace(apiKey) != "" {
		req.Header.Set("Authorization", "Bearer "+apiKey)
	} else {
		req.Header.Del("Authorization")
	}
	var attrs map[string]string
	if auth != nil {
		attrs = auth.Attributes
	}
	util.ApplyCustomHeadersFromAttrs(req, attrs)
	alignCodexContentEncoding(req)
	return nil
}

// HttpRequest injects Codex credentials into the request and executes it.
func (e *CodexExecutor) HttpRequest(ctx context.Context, auth *cliproxyauth.Auth, req *http.Request) (*http.Response, error) {
	if req == nil {
		return nil, fmt.Errorf("codex executor: request is nil")
	}
	if ctx == nil {
		ctx = req.Context()
	}
	ctx = e.withCodexExtraUserAgents(ctx)
	httpReq := req.WithContext(ctx)
	if err := e.PrepareRequest(httpReq, auth); err != nil {
		return nil, err
	}
	httpClient := helps.NewUtlsHTTPClient(ctx, e.cfg, auth, 0)
	return httpClient.Do(httpReq)
}

type codexIdentityConfuseState struct {
	enabled                bool
	authID                 string
	originalPromptCacheKey string
	promptCacheKey         string
	turnIDs                []codexIdentityReplacement
	clientMetadata         codexmetadata.State
	cacheRoute             string
	cacheSource            codexCacheSource
	cachePCK               string
	affinity               *codexAffinityDecision
}

type codexIdentityReplacement struct {
	original string
	confused string
}

func sanitizeCodexCacheInputIDs(doc *ojson.Doc, inputItems []ojson.Result) {
	if inputItems != nil {
		helps.SanitizeCodexInputItemIDsDocWithItems(doc, inputItems)
	} else {
		helps.SanitizeCodexInputItemIDsDoc(doc)
	}
}

func (e *CodexExecutor) cacheHelper(ctx context.Context, from sdktranslator.Format, url string, auth *cliproxyauth.Auth, req cliproxyexecutor.Request, userPayload []byte, rawJSON []byte, headerSets ...http.Header) (*http.Request, []byte, codexIdentityConfuseState, error) {
	return e.cacheHelperWithInputItems(ctx, from, url, auth, req, userPayload, rawJSON, nil, headerSets...)
}

func (e *CodexExecutor) cacheHelperWithInputItems(ctx context.Context, from sdktranslator.Format, url string, auth *cliproxyauth.Auth, req cliproxyexecutor.Request, userPayload []byte, rawJSON []byte, inputItems []ojson.Result, headerSets ...http.Header) (*http.Request, []byte, codexIdentityConfuseState, error) {
	return e.cacheHelperLTSWithDoc(ctx, from, url, auth, req, userPayload, ojson.NewDoc(rawJSON), inputItems, headerSets...)
}

func (e *CodexExecutor) cacheHelperLTSWithDoc(ctx context.Context, from sdktranslator.Format, url string, auth *cliproxyauth.Auth, req cliproxyexecutor.Request, userPayload []byte, doc *ojson.Doc, inputItems []ojson.Result, headerSets ...http.Header) (*http.Request, []byte, codexIdentityConfuseState, error) {
	var headers http.Header
	if len(headerSets) > 0 {
		headers = headerSets[0]
	}
	if nativeOpenAIResponses(auth, url) {
		rawJSON := doc.Bytes()
		// 原厂 API key 保留显式缓存意图；不能从会话 metadata 自动补 PCK，
		// 也不能套用订阅后端的身份改写或删字段规则。
		body := helps.FinalizePayload(ctx, rawJSON)
		diagnostics.ObserveTransform(diagnostics.FromContext(ctx), "payload_rules", rawJSON, body)
		observeNativeCacheIntent(ctx, body)
		wire := e.configuredWireBody(ctx, auth, url, body, headers)
		request, err := http.NewRequestWithContext(ctx, http.MethodPost, url, bytes.NewReader(wire))
		if err == nil && len(wire) < len(body) {
			request.Header.Set("Content-Encoding", "zstd")
			request = request.WithContext(helps.WithUpstreamPayloadBytes(request.Context(), len(body)))
		}
		return request, body, codexIdentityConfuseState{}, err
	}
	if strings.HasSuffix(url, "/responses") && (codexAffinityEnabled(e.cfg, auth) || e.hasFrozenAffinity(ctx, auth, req)) {
		headers = codexAffinityHeaders(ctx, headers)
		base, body, err := oauthCacheBase(ctx, from, req, doc.Bytes(), headers)
		if err != nil {
			return nil, nil, codexIdentityConfuseState{}, err
		}
		doc := ojson.NewDoc(body)
		sanitizeCodexCacheInputIDs(doc, inputItems)
		body = doc.Bytes()
		body, err = finalizeCodexPayloadForWire(ctx, body, req.Model)
		if err != nil {
			return nil, nil, codexIdentityConfuseState{}, err
		}
		body, state, err := prepareCodexOutboundMetadata(ctx, e.cfg, auth, userPayload, body, headers)
		if err != nil {
			return nil, nil, state, err
		}
		body, outbound := e.adaptOAuthCache(ctx, auth, req, from, url, userPayload, body, headers, base, &state)
		wireBody := e.configuredWireBody(ctx, auth, url, body, headers)
		request, err := http.NewRequestWithContext(ctx, http.MethodPost, url, bytes.NewReader(wireBody))
		if err != nil {
			state.affinity.close()
			return nil, nil, state, err
		}
		request.Header = outbound
		alignCodexContentEncoding(request)
		if e.cfg != nil && e.cfg.Codex.UpstreamRequestCompression && request.Header.Get("Accept-Encoding") == "" {
			request.Header.Set("Accept-Encoding", "gzip, deflate, br, zstd")
		}
		if len(wireBody) < len(body) {
			request = request.WithContext(helps.WithUpstreamPayloadBytes(request.Context(), len(body)))
		}
		return request, body, state, nil
	}
	cacheID, headerOnly, errCache := codexPromptCacheID(ctx, from, req, doc, headers)
	if errCache != nil {
		return nil, nil, codexIdentityConfuseState{}, errCache
	}
	if cacheID != "" && !headerOnly {
		helps.SetStringIfDifferentDoc(doc, "prompt_cache_key", cacheID)
	}
	sanitizeCodexCacheInputIDs(doc, inputItems)
	helps.FinalizePayloadDoc(ctx, doc)
	rawJSON, errWire := normalizeFinalCodexPayload(doc.Bytes(), req.Model)
	if errWire != nil {
		return nil, nil, codexIdentityConfuseState{}, errWire
	}
	var identityState codexIdentityConfuseState
	var errMetadata error
	rawJSON, identityState, errMetadata = prepareCodexOutboundMetadata(ctx, e.cfg, auth, userPayload, rawJSON, headers)
	if errMetadata != nil {
		return nil, nil, codexIdentityConfuseState{}, errMetadata
	}
	if identityState.promptCacheKey != "" {
		cacheID = identityState.promptCacheKey
	}
	wireBody := e.configuredWireBody(ctx, auth, url, rawJSON, headers)
	httpReq, err := http.NewRequestWithContext(ctx, http.MethodPost, url, bytes.NewReader(wireBody))
	if err != nil {
		return nil, nil, codexIdentityConfuseState{}, err
	}
	if turnMetadata := rawHeaderValueCaseInsensitive(headers, "X-Codex-Turn-Metadata"); turnMetadata != "" {
		httpReq.Header["X-Codex-Turn-Metadata"] = []string{turnMetadata}
	}
	if len(wireBody) < len(rawJSON) {
		httpReq.Header.Set("Content-Encoding", "zstd")
	}
	alignCodexContentEncoding(httpReq)
	if e.cfg != nil && e.cfg.Codex.UpstreamRequestCompression && httpReq.Header.Get("Accept-Encoding") == "" {
		httpReq.Header.Set("Accept-Encoding", "gzip, deflate, br, zstd")
	}
	if cacheID != "" {
		httpReq.Header.Set("Session-Id", cacheID)
	}
	if len(wireBody) < len(rawJSON) {
		httpReq = httpReq.WithContext(helps.WithUpstreamPayloadBytes(httpReq.Context(), len(rawJSON)))
	}
	return httpReq, rawJSON, identityState, nil
}

// Converted HTTP requests must not turn generate:false into a WebSocket warmup.
func normalizeCodexHTTPOptionsDoc(doc *ojson.Doc, stream bool) {
	_ = doc.Delete("generate")
	_ = doc.Delete("prompt_cache_retention")
	_ = doc.Delete("safety_identifier")
	if stream {
		if delivery := doc.Get("stream_options.reasoning_summary_delivery"); delivery.Exists() {
			value := delivery.Value()
			_ = doc.Delete("stream_options")
			_ = doc.Set("stream_options.reasoning_summary_delivery", value)
			return
		}
	}
	_ = doc.Delete("stream_options")
}

// codexPromptCacheID 的第二个返回值仅在从通用会话头推导身份时为真。
// 这类身份只用于请求头，不能把它写成客户端显式提交的 prompt_cache_key。
func codexPromptCacheID(ctx context.Context, from sdktranslator.Format, req cliproxyexecutor.Request, doc *ojson.Doc, headers http.Header) (string, bool, error) {
	isChat := sourceFormatEqual(from, sdktranslator.FormatOpenAI)
	isClaude := sourceFormatEqual(from, sdktranslator.FormatClaude)
	if isClaude {
		modelName := ""
		if doc != nil {
			modelName = strings.TrimSpace(doc.Get("model").String())
		}
		if modelName == "" {
			modelName = thinking.ParseSuffix(req.Model).ModelName
		}
		cached, ok, errCache := helps.ClaudeCodePromptCache(ctx, modelName, req.Payload, headers)
		if errCache != nil {
			return "", false, errCache
		}
		if ok && cached.ID != "" {
			return cached.ID, false, nil
		}
	}
	if isChat || isClaude || sourceFormatEqual(from, sdktranslator.FormatOpenAIResponse) {
		key := ojson.GetBytesNoCopy(req.Payload, "prompt_cache_key").String()
		if isChat || isClaude {
			key = strings.TrimSpace(key)
		}
		if key != "" {
			return strings.Clone(key), false, nil
		}
	}
	if sessionID := helps.ProviderSessionUUID("codex", req.Metadata); sessionID != "" {
		return sessionID, false, nil
	}
	if isChat || isClaude {
		if sessionID := helps.CodexHeaderSessionUUID(ctx, req.Metadata); sessionID != "" {
			return sessionID, true, nil
		}
	}
	if isChat {
		if apiKey := strings.TrimSpace(helps.APIKeyFromContext(ctx)); apiKey != "" {
			return uuid.NewSHA1(uuid.NameSpaceOID, []byte("cli-proxy-api:codex:prompt-cache:"+apiKey)).String(), false, nil
		}
	}
	return "", false, nil
}

// 只有必须处理原始字节的 LTS 策略才物化请求体。常规请求直接从同一份
// 最终文档上传，避免日志、重试和翻译各自保留一份大请求。
func (e *CodexExecutor) prepareCodexUpload(ctx context.Context, from sdktranslator.Format, url string, auth *cliproxyauth.Auth, req cliproxyexecutor.Request, original []byte, doc *ojson.Doc, items []ojson.Result, headers http.Header) (*http.Request, []byte, codexIdentityConfuseState, error) {
	needsBytes := nativeOpenAIResponses(auth, url) || codexAffinityEnabled(e.cfg, auth) || e.hasFrozenAffinity(ctx, auth, req) ||
		codexIdentityConfuseEnabled(e.cfg) || codexIncomingTurnMetadata(ctx, headers) != "" || doc.Get("client_metadata").Exists() ||
		helps.HasConfiguredPayloadRules(e.cfg) || codexRequestCompressionEnabled(e.cfg, auth, url) ||
		strings.EqualFold(strings.TrimSpace(doc.Get("model").String()), codexSparkModel)
	if needsBytes {
		httpReq, body, state, err := e.cacheHelperLTSWithDoc(ctx, from, url, auth, req, original, doc, items, headers)
		if err == nil {
			*doc = *ojson.NewDoc(body)
		}
		return httpReq, body, state, err
	}
	httpReq, err := e.prepareCodexHTTPRequestDocWithInputItems(ctx, from, url, req, doc, items, auth, headers)
	return httpReq, nil, codexIdentityConfuseState{}, err
}

func (e *CodexExecutor) cacheHelperDoc(ctx context.Context, from sdktranslator.Format, url string, req cliproxyexecutor.Request, doc *ojson.Doc, auth *cliproxyauth.Auth, headerSets ...http.Header) (*http.Request, []byte, error) {
	return e.cacheHelperDocWithInputItems(ctx, from, url, req, doc, nil, auth, headerSets...)
}

func docBytes(doc *ojson.Doc) []byte {
	if doc == nil {
		return nil
	}
	return doc.Bytes()
}

func docLen(doc *ojson.Doc) int {
	if doc == nil {
		return 0
	}
	return doc.Len()
}

func (e *CodexExecutor) cacheHelperDocWithInputItems(ctx context.Context, from sdktranslator.Format, url string, req cliproxyexecutor.Request, doc *ojson.Doc, inputItems []ojson.Result, auth *cliproxyauth.Auth, headerSets ...http.Header) (*http.Request, []byte, error) {
	httpReq, err := e.prepareCodexHTTPRequestDocWithInputItems(ctx, from, url, req, doc, inputItems, auth, headerSets...)
	if err != nil {
		return nil, nil, err
	}
	return httpReq, docBytes(doc), nil
}

func (e *CodexExecutor) prepareCodexHTTPRequestDocWithInputItems(ctx context.Context, from sdktranslator.Format, url string, req cliproxyexecutor.Request, doc *ojson.Doc, inputItems []ojson.Result, auth *cliproxyauth.Auth, headerSets ...http.Header) (*http.Request, error) {
	var headers http.Header
	if len(headerSets) > 0 {
		headers = headerSets[0]
	}
	cacheID, headerOnly, errCache := codexPromptCacheID(ctx, from, req, doc, headers)
	if errCache != nil {
		return nil, errCache
	}
	if cacheID != "" && !headerOnly {
		helps.SetStringIfDifferentDoc(doc, "prompt_cache_key", cacheID)
	}
	sanitizeCodexCacheInputIDs(doc, inputItems)
	helps.FinalizePayloadDoc(ctx, doc)
	if errMarker := helps.ValidateCodexSessionInstructionMarkerDoc(doc, from); errMarker != nil {
		return nil, errMarker
	}
	plainLen := docLen(doc)
	var compressedBody []byte
	if e.cfg != nil && e.cfg.Codex.UpstreamRequestCompression && e.cfg.Codex.Outbound.EffectiveRequestCompression() != config.CodexRequestCompressionNone && auth != nil &&
		!codexAuthUsesAPIKey(auth) && !codexUseSIWCForRequest(ctx, auth, headers) &&
		plainLen >= e.cfg.Codex.RequestCompressionMinBytes() {
		parsedURL, errParse := neturl.Parse(url)
		if errParse == nil && strings.EqualFold(parsedURL.Hostname(), "chatgpt.com") && strings.HasPrefix(parsedURL.Path, "/backend-api/codex/") {
			var compressedBuf bytes.Buffer
			encoder, errNewWriter := zstd.NewWriter(&compressedBuf, zstd.WithEncoderLevel(zstd.SpeedDefault), zstd.WithEncoderConcurrency(1))
			if errNewWriter == nil {
				_, errWrite := doc.WriteTo(encoder)
				errClose := encoder.Close()
				if errClose != nil {
					log.Errorf("codex executor: close request encoder error: %v", errClose)
				} else if errWrite == nil && compressedBuf.Len() < plainLen {
					compressedBody = compressedBuf.Bytes()
				}
			}
		}
	}
	var httpReq *http.Request
	var err error
	if len(compressedBody) > 0 {
		httpReq, err = http.NewRequestWithContext(ctx, http.MethodPost, url, bytes.NewReader(compressedBody))
		if err != nil {
			return nil, err
		}
		httpReq.Header.Set("Content-Encoding", "zstd")
	} else {
		httpReq, err = http.NewRequestWithContext(ctx, http.MethodPost, url, nil)
		if err != nil {
			return nil, err
		}
		helps.SetOJSONDocRequestBody(httpReq, doc)
	}
	alignCodexContentEncoding(httpReq)
	if len(compressedBody) > 0 {
		httpReq = httpReq.WithContext(helps.WithUpstreamPayloadBytes(httpReq.Context(), plainLen))
	}
	if e.cfg != nil && e.cfg.Codex.UpstreamRequestCompression && httpReq.Header.Get("Accept-Encoding") == "" {
		httpReq.Header.Set("Accept-Encoding", "gzip, deflate, br, zstd")
	}
	if cacheID != "" {
		httpReq.Header.Set("Session-Id", cacheID)
	}
	return httpReq, nil
}

func (e *CodexExecutor) configuredWireBody(ctx context.Context, auth *cliproxyauth.Auth, url string, rawJSON []byte, headers http.Header) []byte {
	wireBody := rawJSON
	if e.cfg != nil && e.cfg.Codex.UpstreamRequestCompression && e.cfg.Codex.Outbound.EffectiveRequestCompression() != config.CodexRequestCompressionNone && auth != nil &&
		!codexAuthUsesAPIKey(auth) && !codexUseSIWCForRequest(ctx, auth, headers) &&
		len(rawJSON) >= e.cfg.Codex.RequestCompressionMinBytes() {
		parsedURL, errParse := neturl.Parse(url)
		if errParse == nil && strings.EqualFold(parsedURL.Hostname(), "chatgpt.com") && strings.HasPrefix(parsedURL.Path, "/backend-api/codex/") {
			encoder, errNewWriter := zstd.NewWriter(nil, zstd.WithEncoderLevel(zstd.SpeedDefault))
			if errNewWriter == nil {
				compressed := encoder.EncodeAll(rawJSON, nil)
				if errClose := encoder.Close(); errClose != nil {
					log.Errorf("codex executor: close request encoder error: %v", errClose)
				} else if len(compressed) < len(rawJSON) {
					wireBody = compressed
				}
			}
		}
	}
	return wireBody
}

func finalizeCodexPayloadForWire(ctx context.Context, body []byte, fallbackModel string) ([]byte, error) {
	return normalizeFinalCodexPayload(helps.FinalizePayload(ctx, body), fallbackModel)
}

func normalizeFinalCodexPayload(body []byte, fallbackModel string) ([]byte, error) {
	model := ojson.GetBytes(body, "model").String()
	if model == "" {
		model = thinking.ParseSuffix(fallbackModel).ModelName
	}
	body = sanitizeCodexUnsupportedReasoningSummary(body, model)
	return thinking.NormalizeCodexReasoningEffortForWire(body, model)
}

func applyCodexIdentityConfuseBody(cfg *config.Config, auth *cliproxyauth.Auth, userPayload []byte, rawJSON []byte) ([]byte, codexIdentityConfuseState) {
	if !codexIdentityConfuseEnabled(cfg) || auth == nil || strings.TrimSpace(auth.ID) == "" || len(rawJSON) == 0 {
		return rawJSON, codexIdentityConfuseState{}
	}

	state := codexIdentityConfuseState{enabled: true, authID: strings.TrimSpace(auth.ID)}
	if promptCacheKey := strings.TrimSpace(ojson.GetBytes(userPayload, "prompt_cache_key").String()); promptCacheKey != "" {
		state.originalPromptCacheKey = promptCacheKey
		state.promptCacheKey = codexIdentityConfuseUUID(auth.ID, "prompt-cache", promptCacheKey)
		rawJSON = helps.SetStringIfDifferent(rawJSON, "prompt_cache_key", state.promptCacheKey)
	}
	if installationID := strings.TrimSpace(ojson.GetBytes(userPayload, "client_metadata.x-codex-installation-id").String()); installationID != "" {
		rawJSON, _ = ojson.SetBytes(rawJSON, "client_metadata.x-codex-installation-id", codexIdentityConfuseUUID(auth.ID, "installation", installationID))
	}
	if turnMetadata := strings.TrimSpace(ojson.GetBytes(rawJSON, "client_metadata.x-codex-turn-metadata").String()); turnMetadata != "" {
		rawJSON, _ = ojson.SetBytes(rawJSON, "client_metadata.x-codex-turn-metadata", applyCodexTurnMetadataIdentityConfuse(turnMetadata, &state))
	}
	if state.promptCacheKey != "" {
		if windowID := strings.TrimSpace(ojson.GetBytes(rawJSON, "client_metadata.x-codex-window-id").String()); windowID != "" {
			rawJSON, _ = ojson.SetBytes(rawJSON, "client_metadata.x-codex-window-id", state.promptCacheKey+":0")
		}
	}

	return rawJSON, state
}

func applyCodexIdentityConfuseHeaders(headers http.Header, state *codexIdentityConfuseState) {
	if headers == nil {
		return
	}
	if state == nil || !state.enabled {
		return
	}

	if rawTurnMetadata := strings.TrimSpace(headers.Get("X-Codex-Turn-Metadata")); rawTurnMetadata != "" {
		headers.Set("X-Codex-Turn-Metadata", applyCodexTurnMetadataIdentityConfuse(rawTurnMetadata, state))
	}
	if state.promptCacheKey == "" {
		return
	}

	setCodexSessionHeaderCasePreserved(headers, "Session-Id", state.promptCacheKey)
	if headerValueCaseInsensitive(headers, "Conversation_id") != "" {
		setHeaderCasePreserved(headers, "Conversation_id", state.promptCacheKey)
	}
	headers.Set("X-Client-Request-Id", state.promptCacheKey)
	headers.Set("Thread-Id", state.promptCacheKey)
	headers.Set("X-Codex-Window-Id", state.promptCacheKey+":0")
}

func applyCodexTurnMetadataIdentityConfuse(rawTurnMetadata string, state *codexIdentityConfuseState) string {
	updatedTurnMetadata := rawTurnMetadata
	if state == nil || !state.enabled {
		return updatedTurnMetadata
	}
	if state.promptCacheKey != "" && ojson.Get(rawTurnMetadata, "prompt_cache_key").Exists() {
		updatedTurnMetadata, _ = ojson.Set(updatedTurnMetadata, "prompt_cache_key", state.promptCacheKey)
	} else if state.promptCacheKey != "" && state.originalPromptCacheKey != "" {
		updatedTurnMetadata = strings.ReplaceAll(updatedTurnMetadata, state.originalPromptCacheKey, state.promptCacheKey)
	}
	if turnID := strings.TrimSpace(ojson.Get(rawTurnMetadata, "turn_id").String()); turnID != "" {
		updatedTurnMetadata, _ = ojson.Set(updatedTurnMetadata, "turn_id", state.confuseTurnID(turnID))
	}
	if state.promptCacheKey != "" && ojson.Get(rawTurnMetadata, "window_id").Exists() {
		updatedTurnMetadata, _ = ojson.Set(updatedTurnMetadata, "window_id", state.promptCacheKey+":0")
	}
	return updatedTurnMetadata
}

func applyCodexIdentityConfuseResponsePayload(payload []byte, state codexIdentityConfuseState) []byte {
	payload = replaceCodexIdentityResponsePayload(payload, state.originalPromptCacheKey, state.promptCacheKey)
	for _, turnID := range state.turnIDs {
		payload = replaceCodexIdentityResponsePayload(payload, turnID.original, turnID.confused)
	}
	return payload
}

func applyCodexIdentityExposeResponsePayload(payload []byte, state codexIdentityConfuseState) []byte {
	payload = replaceCodexIdentityResponsePayload(payload, state.promptCacheKey, state.originalPromptCacheKey)
	for _, turnID := range state.turnIDs {
		payload = replaceCodexIdentityResponsePayload(payload, turnID.confused, turnID.original)
	}
	return payload
}

func (state *codexIdentityConfuseState) confuseTurnID(turnID string) string {
	turnID = strings.TrimSpace(turnID)
	if state == nil || !state.enabled || strings.TrimSpace(state.authID) == "" || turnID == "" {
		return turnID
	}
	for _, replacement := range state.turnIDs {
		if replacement.original == turnID || replacement.confused == turnID {
			return replacement.confused
		}
	}
	confusedTurnID := codexIdentityConfuseUUID(state.authID, "turn", turnID)
	state.turnIDs = append(state.turnIDs, codexIdentityReplacement{original: turnID, confused: confusedTurnID})
	return confusedTurnID
}

func replaceCodexIdentityResponsePayload(payload []byte, from string, to string) []byte {
	from = strings.TrimSpace(from)
	to = strings.TrimSpace(to)
	if len(payload) == 0 || from == "" || to == "" || from == to || !bytes.Contains(payload, []byte(from)) {
		return payload
	}
	return bytes.ReplaceAll(payload, []byte(from), []byte(to))
}

func codexIdentityConfuseEnabled(cfg *config.Config) bool {
	if cfg == nil || !cfg.Codex.IdentityConfuse {
		return false
	}
	strategy := strings.ToLower(strings.TrimSpace(cfg.Routing.Strategy))
	return cfg.Routing.SessionAffinity || strategy == "fill-first" || strategy == "fillfirst" || strategy == "ff"
}

func codexIdentityConfuseUUID(authID string, kind string, value string) string {
	name := strings.Join([]string{"cli-proxy-api", "codex", "identity-confuse", kind, strings.TrimSpace(authID), strings.TrimSpace(value)}, ":")
	return uuid.NewSHA1(uuid.NameSpaceOID, []byte(name)).String()
}

// alignCodexContentEncoding inspects a replay copy without consuming the live request body.
func alignCodexContentEncoding(req *http.Request) {
	if req == nil || req.GetBody == nil {
		return
	}
	body, errGetBody := req.GetBody()
	if errGetBody != nil || body == nil {
		return
	}
	defer func() {
		if errClose := body.Close(); errClose != nil {
			log.Errorf("codex executor: close request body copy error: %v", errClose)
		}
	}()
	prefix, errRead := io.ReadAll(io.LimitReader(body, 512))
	if errRead != nil {
		return
	}
	if req.Header == nil {
		req.Header = make(http.Header)
	}
	plain := bytes.TrimSpace(prefix)
	jsonPlaintext := len(plain) > 0 && (plain[0] == '{' || plain[0] == '[')
	multipartPlaintext := strings.HasPrefix(strings.ToLower(strings.TrimSpace(req.Header.Get("Content-Type"))), "multipart/") && bytes.HasPrefix(plain, []byte("--"))
	if jsonPlaintext || multipartPlaintext {
		req.Header.Del("Content-Encoding")
		return
	}
	encodingCount := 0
	for _, value := range req.Header.Values("Content-Encoding") {
		for _, token := range strings.Split(value, ",") {
			token = strings.TrimSpace(token)
			if token != "" && !strings.EqualFold(token, "identity") {
				encodingCount++
			}
		}
	}
	// Magic identifies only the outermost layer, so trust declared encoding chains.
	if encodingCount > 1 {
		return
	}
	switch {
	case bytes.HasPrefix(prefix, []byte{0x28, 0xb5, 0x2f, 0xfd}):
		req.Header.Set("Content-Encoding", "zstd")
	case bytes.HasPrefix(prefix, []byte{0x1f, 0x8b}):
		req.Header.Set("Content-Encoding", "gzip")
	default:
		// Our zstd encoder always emits its magic; preserve opaque non-zstd encodings.
		var remaining []string
		removedZstd := false
		for _, value := range req.Header.Values("Content-Encoding") {
			for _, token := range strings.Split(value, ",") {
				token = strings.TrimSpace(token)
				if strings.EqualFold(token, "zstd") {
					removedZstd = true
				} else if token != "" {
					remaining = append(remaining, token)
				}
			}
		}
		if removedZstd {
			req.Header.Del("Content-Encoding")
			if len(remaining) > 0 {
				req.Header.Set("Content-Encoding", strings.Join(remaining, ", "))
			}
		}
	}
}

func decodeCodexUpstreamResponse(resp *http.Response) error {
	if resp == nil || resp.Body == nil {
		return nil
	}
	decoded, errDecode := helps.DecodeResponseBody(resp.Body, resp.Header)
	if errDecode != nil {
		return fmt.Errorf("codex executor: decode upstream response: %w", errDecode)
	}
	resp.Body = decoded
	resp.Header.Del("Content-Encoding")
	resp.Header.Del("Content-Length")
	resp.ContentLength = -1
	return nil
}

// doCodexRequest retries a rejected zstd body once without rerunning payload rules.
func doCodexRequest(client httpfetch.Doer, req *http.Request, upstreamBody []byte, prepareHeaders func(*http.Request), responseReady func(*http.Response)) (*http.Response, error) {
	return doCodexRequestWithRetryBuilder(client, req, func(ctx context.Context, method, rawURL string) (*http.Request, error) {
		return http.NewRequestWithContext(ctx, method, rawURL, bytes.NewReader(upstreamBody))
	}, prepareHeaders, responseReady)
}

// doCodexRequestWithDoc retries a rejected zstd body once by streaming plainDoc directly.
func doCodexRequestWithDoc(client httpfetch.Doer, req *http.Request, plainDoc *ojson.Doc, prepareHeaders func(*http.Request), responseReady func(*http.Response)) (*http.Response, error) {
	return doCodexRequestWithRetryBuilder(client, req, func(ctx context.Context, method, rawURL string) (*http.Request, error) {
		plainReq, errNewRequest := http.NewRequestWithContext(ctx, method, rawURL, nil)
		if errNewRequest != nil {
			return nil, errNewRequest
		}
		helps.SetOJSONDocRequestBody(plainReq, plainDoc)
		return plainReq, nil
	}, prepareHeaders, responseReady)
}

func doCodexRequestWithRetryBuilder(client httpfetch.Doer, req *http.Request, buildPlain func(context.Context, string, string) (*http.Request, error), prepareHeaders func(*http.Request), responseReady func(*http.Response)) (*http.Response, error) {
	alignCodexContentEncoding(req)
	compressed := req.Header.Get("Content-Encoding") == "zstd"
	resp, errDo := client.Do(req)
	if errDo != nil {
		return nil, errDo
	}
	if responseReady != nil {
		responseReady(resp)
	}
	if errDecode := decodeCodexUpstreamResponse(resp); errDecode != nil {
		return nil, errDecode
	}
	if !compressed || (resp.StatusCode != http.StatusBadRequest && resp.StatusCode != http.StatusUnsupportedMediaType) {
		return resp, nil
	}
	if errClose := resp.Body.Close(); errClose != nil {
		log.Errorf("codex executor: close rejected response body error: %v", errClose)
	}
	plainReq, errNewRequest := buildPlain(req.Context(), req.Method, req.URL.String())
	if errNewRequest != nil {
		return nil, errNewRequest
	}
	plainReq.Header = req.Header.Clone()
	plainReq.Header.Del("Content-Encoding")
	if prepareHeaders != nil {
		prepareHeaders(plainReq)
	}
	alignCodexContentEncoding(plainReq)
	resp, errDo = client.Do(plainReq)
	if errDo != nil {
		return nil, errDo
	}
	if responseReady != nil {
		responseReady(resp)
	}
	if errDecode := decodeCodexUpstreamResponse(resp); errDecode != nil {
		return nil, errDecode
	}
	return resp, nil
}

func applyCodexHeaders(r *http.Request, auth *cliproxyauth.Auth, token string, stream bool, cfg *config.Config, clientHeaders ...http.Header) {
	var ginHeaders http.Header
	if len(clientHeaders) > 0 && clientHeaders[0] != nil {
		ginHeaders = clientHeaders[0]
	} else if ginCtx, ok := r.Context().Value("gin").(*gin.Context); ok && ginCtx != nil && ginCtx.Request != nil {
		ginHeaders = ginCtx.Request.Header
	}
	applyCodexHeadersWithSIWC(r, auth, codexUseSIWCForRequest(r.Context(), auth, ginHeaders), token, stream, cfg, ginHeaders)
}

// applyModelHeaderOverrides forces models.json config.override_header onto upstream headers.
func applyModelHeaderOverrides(headers http.Header, profile codexModelHeaderProfile) {
	if headers == nil {
		return
	}
	if len(profile.overrides) == 0 {
		return
	}
	for key, value := range profile.overrides {
		headers.Set(key, value)
	}
	if strings.Contains(headers.Get("User-Agent"), "Mac OS") && codexSessionHeaderValue(headers) == "" {
		headers.Set("Session-Id", uuid.NewString())
	}
}

// applyCodexDirectImageHeaders sets Codex upstream headers for direct /images/* calls.
// Downstream client User-Agent values are not forwarded to reduce Cloudflare 1010 blocks.
func applyCodexDirectImageHeaders(r *http.Request, auth *cliproxyauth.Auth, token string, stream bool, cfg *config.Config, clientHeaders ...http.Header) {
	var ginHeaders http.Header
	if len(clientHeaders) > 0 && clientHeaders[0] != nil {
		ginHeaders = clientHeaders[0].Clone()
		ginHeaders.Del("User-Agent")
	} else if ginCtx, ok := r.Context().Value("gin").(*gin.Context); ok && ginCtx != nil && ginCtx.Request != nil {
		ginHeaders = ginCtx.Request.Header.Clone()
		ginHeaders.Del("User-Agent")
	}
	applyCodexHeadersWithSIWC(r, auth, false, token, stream, cfg, ginHeaders)
}

func codexSIWCUserAgent(cfg *config.Config) string {
	agentName := config.DefaultSignInWithChatGPTIdentifier
	if cfg != nil {
		agentName = cfg.Codex.EffectiveSignInWithChatGPTIdentifier()
	}
	return fmt.Sprintf("%s (%s; %s)", agentName, runtime.GOOS, runtime.GOARCH)
}

func applyCodexSIWCRequestBodyRules(body []byte, hasExplicitInstructions bool, opts ...cliproxyexecutor.Options) []byte {
	doc := ojson.NewDoc(body)
	if !applyCodexSIWCRequestBodyRulesDoc(doc, hasExplicitInstructions, opts...) {
		return body
	}
	return doc.Bytes()
}

func applyCodexSIWCRequestBodyRulesDoc(doc *ojson.Doc, hasExplicitInstructions bool, opts ...cliproxyexecutor.Options) bool {
	_, changed := applyCodexSIWCRequestBodyRulesDocWithItems(doc, nil, hasExplicitInstructions, opts...)
	return changed
}

func applyCodexSIWCRequestBodyRulesDocWithItems(doc *ojson.Doc, inputItems []ojson.Result, hasExplicitInstructions bool, opts ...cliproxyexecutor.Options) ([]ojson.Result, bool) {
	if doc == nil {
		return inputItems, false
	}
	changed := helps.SetBoolIfDifferentDoc(doc, "store", false)
	if helps.SetBoolIfDifferentDoc(doc, "stream", true) {
		changed = true
	}
	var stripped bool
	inputItems, stripped = stripCodexSIWCUnsupportedFieldsDocWithItems(doc, inputItems, hasExplicitInstructions, opts...)
	if stripped {
		changed = true
	}
	return inputItems, changed
}

func applyCodexSIWCWebsocketBodyRules(body []byte, hasExplicitInstructions bool, opts ...cliproxyexecutor.Options) []byte {
	doc := ojson.NewDoc(body)
	if !applyCodexSIWCWebsocketBodyRulesDoc(doc, hasExplicitInstructions, opts...) {
		return body
	}
	return doc.Bytes()
}

func applyCodexSIWCWebsocketBodyRulesDoc(doc *ojson.Doc, hasExplicitInstructions bool, opts ...cliproxyexecutor.Options) bool {
	_, changed := applyCodexSIWCWebsocketBodyRulesDocWithItems(doc, nil, hasExplicitInstructions, opts...)
	return changed
}

func applyCodexSIWCWebsocketBodyRulesDocWithItems(doc *ojson.Doc, inputItems []ojson.Result, hasExplicitInstructions bool, opts ...cliproxyexecutor.Options) ([]ojson.Result, bool) {
	if doc == nil {
		return inputItems, false
	}
	changed := helps.SetBoolIfDifferentDoc(doc, "store", false)
	if doc.Delete("stream") == nil {
		changed = true
	}
	if doc.Delete("background") == nil {
		changed = true
	}
	var stripped bool
	inputItems, stripped = stripCodexSIWCUnsupportedFieldsDocWithItems(doc, inputItems, hasExplicitInstructions, opts...)
	if stripped {
		changed = true
	}
	return inputItems, changed
}

func applyCodexSIWCCompactBodyRules(body []byte, hasExplicitInstructions bool, opts ...cliproxyexecutor.Options) []byte {
	doc := ojson.NewDoc(body)
	if !applyCodexSIWCCompactBodyRulesDoc(doc, hasExplicitInstructions, opts...) {
		return body
	}
	return doc.Bytes()
}

func applyCodexSIWCCompactBodyRulesDoc(doc *ojson.Doc, hasExplicitInstructions bool, opts ...cliproxyexecutor.Options) bool {
	_, changed := applyCodexSIWCCompactBodyRulesDocWithItems(doc, nil, hasExplicitInstructions, opts...)
	return changed
}

func applyCodexSIWCCompactBodyRulesDocWithItems(doc *ojson.Doc, inputItems []ojson.Result, hasExplicitInstructions bool, opts ...cliproxyexecutor.Options) ([]ojson.Result, bool) {
	if doc == nil {
		return inputItems, false
	}
	changed := false
	if doc.Delete("stream") == nil {
		changed = true
	}
	if doc.Delete("store") == nil {
		changed = true
	}
	var stripped bool
	inputItems, stripped = stripCodexSIWCUnsupportedFieldsDocWithItems(doc, inputItems, hasExplicitInstructions, opts...)
	if stripped {
		changed = true
	}
	return inputItems, changed
}

func stripCodexSIWCUnsupportedFields(body []byte, hasExplicitInstructions bool, opts ...cliproxyexecutor.Options) []byte {
	doc := ojson.NewDoc(body)
	if !stripCodexSIWCUnsupportedFieldsDoc(doc, hasExplicitInstructions, opts...) {
		return body
	}
	return doc.Bytes()
}

func stripCodexSIWCUnsupportedFieldsDoc(doc *ojson.Doc, hasExplicitInstructions bool, opts ...cliproxyexecutor.Options) bool {
	_, changed := stripCodexSIWCUnsupportedFieldsDocWithItems(doc, nil, hasExplicitInstructions, opts...)
	return changed
}

func stripCodexSIWCUnsupportedFieldsDocWithItems(doc *ojson.Doc, inputItems []ojson.Result, hasExplicitInstructions bool, opts ...cliproxyexecutor.Options) ([]ojson.Result, bool) {
	if doc == nil {
		return inputItems, false
	}
	// SIWC subscriptions reject configuration_update input items, so degrade
	// them to the classic top-level reasoning.effort and accept the cache loss.
	// An explicit model thinking suffix is an operator override: the thinking
	// layer has already resolved it into the top-level effort, so only the
	// unsupported items are removed in that case.
	inputItems = thinking.CollapseConfigurationUpdatesDocWithItems(doc, inputItems, len(opts) > 0 && opts[0].KeepTopLevelEffort)
	_ = doc.Delete("prompt_cache_retention")
	_ = doc.Delete("prompt_cache_options")
	_ = doc.Delete("max_completion_tokens")
	_ = doc.Delete("temperature")
	if !hasExplicitInstructions {
		if inst := doc.Get("instructions"); inst.Exists() && strings.TrimSpace(inst.String()) == "" {
			_ = doc.Delete("instructions")
		}
	}
	return inputItems, true
}

func applyCodexHeadersFromSources(r *http.Request, auth *cliproxyauth.Auth, token string, stream bool, cfg *config.Config, ginHeaders http.Header) {
	applyCodexHeadersWithSIWC(r, auth, codexUseSIWCForRequest(r.Context(), auth, ginHeaders), token, stream, cfg, ginHeaders)
}

func applyCodexHeadersWithSIWC(r *http.Request, auth *cliproxyauth.Auth, useSIWC bool, token string, stream bool, cfg *config.Config, ginHeaders http.Header) {
	r.Header.Set("Content-Type", "application/json")
	if strings.TrimSpace(token) != "" {
		r.Header.Set("Authorization", "Bearer "+token)
	} else {
		r.Header.Del("Authorization")
	}

	if useSIWC {
		if sessionID := strings.TrimSpace(r.Header.Get("Session-Id")); sessionID != "" {
			r.Header.Del("Session-Id")
			setHeaderCasePreserved(r.Header, "session_id", sessionID)
			r.Header.Set("X-Client-Request-Id", sessionID)
		}
		r.Header.Set("User-Agent", codexSIWCUserAgent(cfg))
		if stream {
			r.Header.Set("Accept", "text/event-stream")
		} else {
			r.Header.Set("Accept", "application/json")
		}
		r.Header.Set("Connection", "Keep-Alive")
		var attrs map[string]string
		if auth != nil {
			attrs = auth.Attributes
		}
		util.ApplyCustomHeadersFromAttrs(r, attrs, ginHeaders)
		return
	}

	misc.EnsureHeader(r.Header, ginHeaders, "X-Codex-Beta-Features", "")
	misc.EnsureHeader(r.Header, ginHeaders, "Version", "")
	misc.EnsureHeader(r.Header, ginHeaders, "X-Codex-Turn-Metadata", "")
	misc.EnsureHeader(r.Header, ginHeaders, "X-Codex-Turn-State", "")
	misc.EnsureHeader(r.Header, ginHeaders, "X-Client-Request-Id", "")
	misc.EnsureHeader(r.Header, ginHeaders, "X-Codex-Window-Id", "")
	misc.EnsureHeader(r.Header, ginHeaders, "Thread-Id", "")
	misc.EnsureHeader(r.Header, ginHeaders, "Session-Id", "")
	ensureMultiValueHeader(r.Header, ginHeaders, "X-Codex-Exclude")
	ensureMultiValueHeader(r.Header, ginHeaders, "X-Codex-Exclude-Stream-Fields")
	misc.EnsureHeader(r.Header, ginHeaders, "X-Openai-Internal-Codex-Responses-Lite", "")

	cfgUserAgent, _ := codexHeaderDefaults(cfg, auth)
	ensureHeaderWithConfigPrecedence(r.Header, ginHeaders, "User-Agent", cfgUserAgent, codexUserAgent)

	if stream {
		r.Header.Set("Accept", "text/event-stream")
	} else {
		r.Header.Set("Accept", "application/json")
	}
	r.Header.Set("Connection", "Keep-Alive")

	isAPIKey := codexAuthUsesAPIKey(auth)
	if originator := strings.TrimSpace(ginHeaders.Get("Originator")); originator != "" {
		r.Header.Set("Originator", originator)
	} else if !isAPIKey {
		r.Header.Set("Originator", codexOriginator)
	}
	if !isAPIKey {
		if auth != nil && auth.Metadata != nil {
			if accountID, ok := auth.Metadata["account_id"].(string); ok {
				r.Header.Set("Chatgpt-Account-Id", accountID)
			}
		}
	}
	var attrs map[string]string
	if auth != nil {
		attrs = auth.Attributes
	}
	util.ApplyCustomHeadersFromAttrs(r, attrs, ginHeaders)
	applyCodexCloakingHeaders(r.Header, cfg, auth)
}

const codexRoutingHintHeader = "X-Codex-Routing-Hint"

// applyCodexRoutingHint sends the routing hint native Codex attaches to every
// ChatGPT-backend Responses request: "model=<slug>" plus ";tier=<service_tier>"
// when the body requests a tier (openai/codex rust-v0.155.0,
// codex-rs/core/src/client.rs build_routing_hint_header). Without it, a
// translated request carries service_tier=priority only in the body. Whether
// the backend needs the header to grant priority is undocumented.
//
// The model is the resolved model written to the upstream body, while the tier
// is read from the final body so payload rules cannot make the hint stale. A
// hint forwarded by a native client names its original model and is replaced.
// Operator configuration keeps precedence: when an auth "header:" rule for the
// hint resolves to a value (static, or a "$Header" reference the request
// carries), that value is sent, and callers apply models.json override_header
// afterwards. A rule that resolves to nothing falls back to the derived hint.
// API-key requests are not touched, matching native Codex, which sends no hint
// to API-key providers.
func codexRoutingServiceTierDoc(doc *ojson.Doc) string {
	if doc == nil || doc.Len() == 0 {
		return ""
	}
	if tier := doc.Get("service_tier"); tier.Type == ojson.String {
		if value := strings.TrimSpace(tier.String()); value != "" {
			return strings.Clone(value)
		}
	}
	return ""
}

func applyCodexRoutingHint(ctx context.Context, headers http.Header, auth *cliproxyauth.Auth, baseModel string, upstreamBody []byte, clientHeaders http.Header) {
	serviceTier := ""
	if tier := ojson.GetBytesNoCopy(upstreamBody, "service_tier"); tier.Type == ojson.String {
		serviceTier = strings.TrimSpace(tier.String())
	}
	applyCodexRoutingHintWithServiceTier(ctx, headers, auth, baseModel, serviceTier, clientHeaders)
}

func applyCodexRoutingHintWithServiceTier(ctx context.Context, headers http.Header, auth *cliproxyauth.Auth, baseModel, serviceTier string, clientHeaders http.Header) {
	if codexAuthUsesAPIKey(auth) || codexUseSIWCForRequest(ctx, auth, clientHeaders) {
		return
	}
	deleteHeaderCaseInsensitive(headers, codexRoutingHintHeader)
	if operatorHint := codexOperatorHeaderValue(ctx, auth, clientHeaders, codexRoutingHintHeader); operatorHint != "" {
		headers.Set(codexRoutingHintHeader, operatorHint)
		return
	}
	model := strings.TrimSpace(baseModel)
	if model == "" {
		return
	}
	hint := "model=" + model
	if value := strings.TrimSpace(serviceTier); value != "" {
		hint += ";tier=" + value
	}
	headers.Set(codexRoutingHintHeader, hint)
}

// codexOperatorHeaderValue returns the value the auth's "header:" rules
// resolve to for name, using the same resolver that applied them to the
// request, so dynamic references that resolve to nothing report "".
func codexOperatorHeaderValue(ctx context.Context, auth *cliproxyauth.Auth, clientHeaders http.Header, name string) string {
	if auth == nil || len(auth.Attributes) == 0 {
		return ""
	}
	resolved := (&http.Request{Header: http.Header{}}).WithContext(ctx)
	util.ApplyCustomHeadersFromAttrs(resolved, auth.Attributes, clientHeaders)
	return strings.TrimSpace(resolved.Header.Get(name))
}

func isCodexCloakingDisabled(cfg *config.Config, auth *cliproxyauth.Auth) bool {
	if auth != nil && auth.AuthKind() == cliproxyauth.AuthKindAPIKey {
		cfg = cfg.ForAPIKey()
	}
	if auth != nil && len(auth.Attributes) > 0 {
		if val, ok := auth.Attributes[cliproxyauth.AttributeCodexDisableCloaking]; ok {
			if parsed, errParse := strconv.ParseBool(strings.TrimSpace(val)); errParse == nil {
				return parsed
			}
		}
	}
	if entry := resolveCodexKeyConfig(cfg, auth); entry != nil && entry.DisableCodexCloaking != nil {
		return *entry.DisableCodexCloaking
	}
	if cfg != nil && cfg.Codex.DisableCodexCloaking {
		return true
	}
	return false
}

func applyCodexCloakingHeaders(headers http.Header, cfg *config.Config, auth *cliproxyauth.Auth) {
	if headers == nil || cfg == nil || isCodexCloakingDisabled(cfg, auth) {
		return
	}
	userAgent := codexUserAgent
	if cfgUserAgent, _ := codexHeaderDefaults(cfg, auth); cfgUserAgent != "" {
		userAgent = cfgUserAgent
	}
	headers.Set("User-Agent", userAgent)
	headers.Set("Originator", codexOriginator)
}

func normalizeCodexInstructions(body []byte, nativeRequest ...bool) []byte {
	if len(nativeRequest) > 0 && nativeRequest[0] {
		return body
	}
	doc := ojson.NewDoc(body)
	if !normalizeCodexInstructionsDoc(doc, nativeRequest...) {
		return body
	}
	return doc.Bytes()
}

func normalizeCodexInstructionsDoc(doc *ojson.Doc, nativeRequest ...bool) bool {
	if doc == nil || (len(nativeRequest) > 0 && nativeRequest[0]) {
		return false
	}
	instructions := doc.Get("instructions")
	if !instructions.Exists() || instructions.Type == ojson.Null {
		return doc.Set("instructions", "") == nil
	}
	return false
}

func isCodexResponsesLiteRequestDoc(doc *ojson.Doc, headers http.Header) bool {
	return helps.CodexResponsesLiteRequestDoc(doc, headers)
}

func isCodexResponsesLiteModel(model string) bool {
	return helps.CodexModelUsesResponsesLite(model)
}

var imageGenToolJSON = []byte(`{"type":"image_generation","output_format":"png"}`)
var imageGenToolArrayJSON = []byte(`[{"type":"image_generation","output_format":"png"}]`)
var webSearchToolJSON = []byte(`{"type":"web_search"}`)
var webSearchToolArrayJSON = []byte(`[{"type":"web_search"}]`)

func isCodexWebSearchToolType(toolType string) bool {
	switch strings.TrimSpace(toolType) {
	case "web_search", "web_search_preview", "web_search_preview_2025_03_11":
		return true
	default:
		return false
	}
}

// ensureWebSearchToolForHistory reconciles replayed web_search_call input items
// with the request's tool declarations so upstream Codex does not fail with
// "response protection is unavailable". Standard Responses requests receive a
// {"type":"web_search"} tool declaration when missing, while Responses Lite
// requests (which omit top-level hosted tools) strip the replayed search items.
func ensureWebSearchToolForHistory(body []byte, headers http.Header) []byte {
	if !bytes.Contains(body, []byte("web_search_call")) {
		return body
	}
	doc := ojson.NewDoc(body)
	if !ensureWebSearchToolForHistoryDoc(doc, headers) {
		return body
	}
	return doc.Bytes()
}

func ensureWebSearchToolForHistoryDoc(doc *ojson.Doc, headers http.Header) bool {
	_, changed := ensureWebSearchToolForHistoryDocWithItems(doc, nil, headers)
	return changed
}

func ensureWebSearchToolForHistoryDocWithItems(doc *ojson.Doc, inputItems []ojson.Result, headers http.Header) ([]ojson.Result, bool) {
	if doc == nil {
		return inputItems, false
	}
	hasWebSearchCall := false
	var fallbackInput ojson.Result
	if inputItems != nil {
		// Match the uncached path's whole-input literal pre-screen before per-item decoding.
		hasLiteral := false
		for _, item := range inputItems {
			if strings.Contains(item.Raw, "web_search_call") {
				hasLiteral = true
				break
			}
		}
		if !hasLiteral {
			return inputItems, false
		}
		for _, item := range inputItems {
			if strings.TrimSpace(item.Get("type").String()) == "web_search_call" {
				hasWebSearchCall = true
				break
			}
		}
	} else {
		fallbackInput = doc.Get("input")
		if !fallbackInput.IsArray() || !strings.Contains(fallbackInput.Raw, "web_search_call") {
			return nil, false
		}
		fallbackInput.ForEach(func(_, item ojson.Result) bool {
			if strings.TrimSpace(item.Get("type").String()) == "web_search_call" {
				hasWebSearchCall = true
				return false
			}
			return true
		})
	}
	if !hasWebSearchCall {
		return inputItems, false
	}

	tools := doc.Get("tools")
	if tools.IsArray() {
		for _, t := range tools.Array() {
			if isCodexWebSearchToolType(t.Get("type").String()) {
				return inputItems, false
			}
		}
	}

	if isCodexResponsesLiteRequestDoc(doc, headers) {
		items := inputItems
		if items == nil {
			items = fallbackInput.Array()
		}
		var dropIndices []int
		for idx, item := range items {
			if strings.TrimSpace(item.Get("type").String()) == "web_search_call" {
				dropIndices = append(dropIndices, idx)
			}
		}
		if len(dropIndices) == 0 {
			return inputItems, false
		}
		if inputItems == nil {
			inputItems = items
		}
		for i := len(dropIndices) - 1; i >= 0; i-- {
			idx := dropIndices[i]
			if errDel := doc.Delete("input." + strconv.Itoa(idx)); errDel != nil {
				return nil, false
			}
			if idx >= 0 && idx < len(inputItems) {
				inputItems = append(inputItems[:idx], inputItems[idx+1:]...)
			}
		}
		return inputItems, true
	}

	if !tools.Exists() || !tools.IsArray() {
		return inputItems, doc.SetRawBytes("tools", webSearchToolArrayJSON) == nil
	}
	return inputItems, doc.SetRawBytes("tools.-1", webSearchToolJSON) == nil
}

func isCodexFreePlanAuth(auth *cliproxyauth.Auth) bool {
	if auth == nil || auth.Attributes == nil {
		return false
	}
	if !strings.EqualFold(strings.TrimSpace(auth.Provider), "codex") {
		return false
	}
	return strings.EqualFold(strings.TrimSpace(auth.Attributes["plan_type"]), "free")
}

func isImageGenerationFunctionTool(tool ojson.Result) bool {
	switch tool.Get("type").String() {
	case "function":
		return tool.Get("name").String() == "image_gen.imagegen"
	case "namespace":
		if tool.Get("name").String() != "image_gen" {
			return false
		}
		tools := tool.Get("tools")
		if !tools.IsArray() {
			return false
		}
		for _, nestedTool := range tools.Array() {
			if nestedTool.Get("type").String() == "function" && nestedTool.Get("name").String() == "imagegen" {
				return true
			}
		}
	}
	return false
}

func ensureImageGenerationTool(body []byte, baseModel string, auth *cliproxyauth.Auth, headers http.Header) []byte {
	doc := ojson.NewDoc(body)
	if !ensureImageGenerationToolDoc(doc, baseModel, auth, headers) {
		return body
	}
	return doc.Bytes()
}

func codexRequestHasReasoningForHostedImageDoc(doc *ojson.Doc, model string) bool {
	return helps.CodexRequestHasReasoningForHostedImageDoc(doc, model)
}

func isCodexResponsesLiteRequestForAuthDoc(doc *ojson.Doc, modelName string, auth *cliproxyauth.Auth, headers http.Header) bool {
	return helps.CodexResponsesLiteRequestForAuthDoc(doc, modelName, auth, headers)
}

func codexToolsAlreadyContainImageGenDoc(doc *ojson.Doc) bool {
	if doc == nil {
		return false
	}
	tools := doc.Get("tools")
	if !tools.Exists() || !tools.IsArray() {
		return false
	}
	for _, t := range tools.Array() {
		if t.Get("type").String() == "image_generation" || isImageGenerationFunctionTool(t) {
			return true
		}
	}
	return false
}

func appendImageGenerationToolDoc(doc *ojson.Doc) bool {
	if doc == nil {
		return false
	}
	tools := doc.Get("tools")
	if !tools.Exists() || !tools.IsArray() {
		return doc.SetRawBytes("tools", imageGenToolArrayJSON) == nil
	}
	return doc.SetRawBytes("tools.-1", imageGenToolJSON) == nil
}

func ensureImageGenerationToolDoc(doc *ojson.Doc, baseModel string, auth *cliproxyauth.Auth, headers http.Header) bool {
	return ensureImageGenerationToolDocWithItems(doc, nil, baseModel, auth, headers)
}

func ensureImageGenerationToolDocWithItems(doc *ojson.Doc, inputItems []ojson.Result, baseModel string, auth *cliproxyauth.Auth, headers http.Header) bool {
	if doc == nil || isCodexFreePlanAuth(auth) || codexToolsAlreadyContainImageGenDoc(doc) {
		return false
	}
	modelName := strings.TrimSpace(thinking.ParseSuffix(baseModel).ModelName)
	docModelName := strings.TrimSpace(thinking.ParseSuffix(doc.Get("model").String()).ModelName)
	if modelName == "" {
		modelName = docModelName
	}
	if helps.CodexModelSkipsAutoImageGeneration(modelName) || (docModelName != "" && docModelName != modelName && helps.CodexModelSkipsAutoImageGeneration(docModelName)) {
		return false
	}
	if isCodexResponsesLiteRequestForAuthDoc(doc, modelName, auth, headers) {
		return false
	}
	if isCodexResponsesLiteModel(modelName) && helps.CodexRequestHasReasoningForHostedImageDocWithItems(doc, inputItems, baseModel) {
		return false
	}
	return appendImageGenerationToolDoc(doc)
}

func resolveCodexGPTImage2BaseModel(cfg *config.Config) string {
	if cfg == nil {
		return codexOpenAIImagesMainModel
	}
	model := strings.TrimSpace(cfg.GPTImage2BaseModel)
	if model == "" {
		return codexOpenAIImagesMainModel
	}
	if !strings.HasPrefix(strings.ToLower(model), "gpt-") || isCodexResponsesLiteModel(model) {
		return codexOpenAIImagesMainModel
	}
	return model
}

// normalizeCodexImageGenerationToolsDoc strips parameters rejected by the
// hosted image_generation tool on Codex /responses (which binds to
// gpt-image-2-codex and rejects the complexity parameter).
func normalizeCodexImageGenerationToolsDoc(doc *ojson.Doc) bool {
	_, changed := normalizeCodexImageGenerationToolsDocWithItems(doc, nil)
	return changed
}

func normalizeCodexImageGenerationToolsDocWithItems(doc *ojson.Doc, inputItems []ojson.Result) ([]ojson.Result, bool) {
	if doc == nil {
		return inputItems, false
	}
	changed := false
	stripAtPath := func(toolsPath string) bool {
		tools := doc.Get(toolsPath)
		if !tools.IsArray() {
			return false
		}
		localChanged := false
		for idx, tool := range tools.Array() {
			if strings.TrimSpace(tool.Get("type").String()) != "image_generation" {
				continue
			}
			if tool.Get("complexity").Exists() {
				if doc.Delete(fmt.Sprintf("%s.%d.complexity", toolsPath, idx)) == nil {
					changed = true
					localChanged = true
				}
			}
		}
		return localChanged
	}
	stripAtPath("tools")
	if inputItems != nil {
		for idx, item := range inputItems {
			if !strings.Contains(item.Raw, "additional_tools") && !strings.Contains(item.Raw, "\\u") {
				continue
			}
			if strings.TrimSpace(item.Get("type").String()) != "additional_tools" {
				continue
			}
			if stripAtPath(fmt.Sprintf("input.%d.tools", idx)) {
				inputItems[idx] = doc.Get("input." + strconv.Itoa(idx))
			}
		}
		return inputItems, changed
	}
	input := doc.Get("input")
	if input.IsArray() && (strings.Contains(input.Raw, "additional_tools") || strings.Contains(input.Raw, "\\u")) {
		items := input.Array()
		inputMutated := false
		for idx, item := range items {
			if strings.TrimSpace(item.Get("type").String()) != "additional_tools" {
				continue
			}
			if stripAtPath(fmt.Sprintf("input.%d.tools", idx)) {
				items[idx] = doc.Get("input." + strconv.Itoa(idx))
				inputMutated = true
			}
		}
		if inputMutated {
			return items, changed
		}
	}
	return nil, changed
}

func normalizeCodexParallelToolCalls(body []byte, headers http.Header) []byte {
	doc := ojson.NewDoc(body)
	if !normalizeCodexParallelToolCallsDoc(doc, headers) {
		return body
	}
	return doc.Bytes()
}

func normalizeCodexParallelToolCallsDoc(doc *ojson.Doc, headers http.Header) bool {
	if doc == nil {
		return false
	}
	if isCodexResponsesLiteRequestDoc(doc, headers) {
		return helps.SetBoolIfDifferentDoc(doc, "parallel_tool_calls", false)
	}
	return normalizeCodexParallelToolCallsForToolsDoc(doc)
}

func normalizeCodexParallelToolCallsForTools(body []byte) []byte {
	doc := ojson.NewDoc(body)
	if !normalizeCodexParallelToolCallsForToolsDoc(doc) {
		return body
	}
	return doc.Bytes()
}

func normalizeCodexParallelToolCallsForToolsDoc(doc *ojson.Doc) bool {
	if doc == nil || !doc.Get("parallel_tool_calls").Exists() {
		return false
	}

	tools := doc.Get("tools")
	hasTools := tools.Exists() && tools.IsArray() && len(tools.Array()) > 0
	if hasTools {
		return false
	}

	return doc.Delete("parallel_tool_calls") == nil
}

func publishCodexImageToolUsage(ctx context.Context, reporter *helps.UsageReporter, body []byte, completedData []byte) {
	publishCodexImageToolUsageWithOutputItems(ctx, reporter, body, completedData, nil, nil)
}

func publishCodexImageToolUsageWithOutputItems(ctx context.Context, reporter *helps.UsageReporter, body []byte, completedData []byte, itemsByIndex map[int64][]byte, fallback [][]byte) {
	detail, ok := helps.ParseCodexImageToolUsageWithOutputItems(body, completedData, itemsByIndex, fallback)
	if !ok {
		return
	}
	reporter.EnsurePublished(ctx)
	reporter.PublishAdditionalModel(ctx, codexImageGenerationToolModel(body), detail)
}

func codexImageGenerationToolModel(body []byte) string {
	return codexImageGenerationToolModelFromTools(ojson.GetBytesNoCopy(body, "tools"))
}

func codexImageGenerationToolModelDoc(doc *ojson.Doc) string {
	if doc == nil || doc.Len() == 0 {
		return codexDefaultImageToolModel
	}
	return codexImageGenerationToolModelFromTools(doc.Get("tools"))
}

func codexImageGenerationToolModelFromTools(tools ojson.Result) string {
	if tools.IsArray() {
		for _, tool := range tools.Array() {
			if tool.Get("type").String() != "image_generation" {
				continue
			}
			if model := strings.TrimSpace(tool.Get("model").String()); model != "" {
				return strings.Clone(model)
			}
			break
		}
	}
	return codexDefaultImageToolModel
}
