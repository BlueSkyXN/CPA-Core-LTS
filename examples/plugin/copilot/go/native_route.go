package main

import (
	"bufio"
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"slices"
	"strings"

	"github.com/MoeForge/moego/ojson"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/auth/copilot"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/runtime/executor/helps"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/translator/common"
	cliproxyexecutor "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginapi"
	sdktranslator "github.com/router-for-me/CLIProxyAPI/v8/sdk/translator"
)

// 宿主路由协议：宿主按账号 supported_endpoints（或官方目录预设）为每次调用选定
// 协议，并把客户端请求翻成该协议；插件把这份 wire 发到对应端点，再把上游 SSE
// 原样交回宿主翻译给客户端。Chat 路径仍在 native_direct.go。

const copilotRouteMetadataKey = "copilot_route"

const (
	copilotCannotResolvePrevious = "Copilot cannot resolve previous_response_id for this model and protocol; resend the full conversation history without previous_response_id"
	copilotRouteStreamTruncated  = "Copilot stream ended before a terminal event"
	copilotRouteStreamFailed     = "Copilot reported an upstream error during the stream"
)

var copilotRouteEndpoints = map[sdktranslator.Format]string{
	sdktranslator.FormatOpenAI:         copilot.Chat,
	sdktranslator.FormatClaude:         copilot.Messages,
	sdktranslator.FormatOpenAIResponse: copilot.Responses,
}

type copilotRoutePlan struct {
	format             sdktranslator.Format
	endpoint           string
	model              string
	nonStreamingOutput int
	anthropicBetas     []string
}

func (p copilotRoutePlan) route() copilot.Route {
	return copilot.Route{Format: p.format, Endpoint: p.endpoint, AnthropicBetas: p.anthropicBetas}
}

// normalizePluginFormat maps the host's format names onto translator formats.
func normalizePluginFormat(raw string) sdktranslator.Format {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "", "chat-completions", "chat_completions", "openai":
		return sdktranslator.FormatOpenAI
	case "claude", "anthropic":
		return sdktranslator.FormatClaude
	case "openai-response", "responses", "openai-responses", "openai_responses":
		return sdktranslator.FormatOpenAIResponse
	default:
		return sdktranslator.FromString(strings.TrimSpace(raw))
	}
}

func routeMetadataString(value any) string {
	switch typed := value.(type) {
	case string:
		return strings.TrimSpace(typed)
	case json.RawMessage:
		return strings.TrimSpace(strings.Trim(string(typed), `"`))
	}
	return ""
}

func routeMetadataInt(value any) int {
	switch typed := value.(type) {
	case float64:
		return int(typed)
	case int:
		return typed
	}
	return 0
}

func routeMetadataStrings(value any) []string {
	items, _ := value.([]any)
	var out []string
	for _, item := range items {
		if text := routeMetadataString(item); text != "" {
			out = append(out, text)
		}
	}
	return out
}

// parseCopilotRoute 读取宿主计划；没有计划时（例如插件跑在不能规划的旧宿主上）
// 只有 Chat 协议是合法的，其余协议直接拒绝而不是猜端点。
func parseCopilotRoute(req pluginapi.ExecutorRequest) (copilotRoutePlan, bool, error) {
	plan := copilotRoutePlan{model: strings.TrimSpace(req.Model)}
	raw, planned := req.Metadata[copilotRouteMetadataKey].(map[string]any)
	if planned {
		plan.endpoint = routeMetadataString(raw["endpoint"])
		if format := routeMetadataString(raw["format"]); format != "" {
			plan.format = normalizePluginFormat(format)
		}
		if model := routeMetadataString(raw["model"]); model != "" {
			plan.model = model
		}
		plan.nonStreamingOutput = routeMetadataInt(raw["non_streaming_output"])
		plan.anthropicBetas = routeMetadataStrings(raw["anthropic_betas"])
	}
	if plan.format == "" {
		plan.format = normalizePluginFormat(req.Format)
	}
	expected, routed := copilotRouteEndpoints[plan.format]
	if !routed {
		return plan, planned, newPluginCallError("unsupported_format", "Copilot accepts Chat Completions, Messages and Responses wires", http.StatusBadRequest, false)
	}
	if !planned && plan.format != sdktranslator.FormatOpenAI {
		// 没有宿主计划的 Messages/Responses 请求无法确认端点，按不支持的入口处理。
		return plan, false, newPluginCallError("unsupported_format", "Copilot Messages and Responses wires require a host route plan", http.StatusBadRequest, false)
	}
	if plan.endpoint == "" {
		plan.endpoint = expected
	}
	if plan.endpoint != expected {
		return plan, planned, newPluginCallError("route_mismatch", "Copilot route endpoint does not match the request protocol", http.StatusBadRequest, false)
	}
	if err := validateCanonicalModel(plan.model); err != nil {
		return plan, planned, err
	}
	return plan, planned, nil
}

// routedNativePayload 校验宿主已翻好的 wire，并把模型与流式开关定为插件的上游形态。
func routedNativePayload(req pluginapi.ExecutorRequest, plan copilotRoutePlan) ([]byte, error) {
	if len(req.Payload) == 0 || len(req.Payload) > maxExecutorBodyBytes {
		return nil, newPluginCallError("invalid_request", "Copilot request is empty or oversized", http.StatusBadRequest, false)
	}
	var body map[string]any
	if json.Unmarshal(req.Payload, &body) != nil || body == nil {
		return nil, newPluginCallError("invalid_request", "Copilot requires a JSON object payload", http.StatusBadRequest, false)
	}
	switch plan.format {
	case sdktranslator.FormatClaude:
		if _, ok := body["messages"].([]any); !ok {
			return nil, newPluginCallError("invalid_request", "Copilot Messages wire requires messages", http.StatusBadRequest, false)
		}
		// 非流式输出上限是官方目录按模型声明的硬限制。
		if !req.Stream && plan.nonStreamingOutput > 0 {
			if maxTokens, ok := body["max_tokens"].(float64); ok && int64(maxTokens) > int64(plan.nonStreamingOutput) {
				return nil, newPluginCallError("invalid_request", "Copilot max_tokens exceeds this model's non-streaming limit; lower max_tokens or enable streaming", http.StatusBadRequest, false)
			}
		}
	case sdktranslator.FormatOpenAIResponse:
		if _, ok := body["input"]; !ok {
			return nil, newPluginCallError("invalid_request", "Copilot Responses wire requires input", http.StatusBadRequest, false)
		}
	}
	body["model"] = plan.model
	body["stream"] = true
	delete(body, "stream_options")
	raw, err := json.Marshal(body)
	if err != nil || len(raw) > maxExecutorBodyBytes {
		return nil, newPluginCallError("direct_request_too_large", "Copilot request exceeds the body limit", http.StatusRequestEntityTooLarge, false)
	}
	return raw, nil
}

// routeOptions 重建宿主侧的调用选项，供 helps/copilot 的会话与回放助手使用。
func routeOptions(req pluginapi.ExecutorRequest) cliproxyexecutor.Options {
	opts := cliproxyexecutor.Options{Headers: req.Headers, Metadata: req.Metadata}
	if req.SourceFormat != "" {
		opts.SourceFormat = normalizePluginFormat(req.SourceFormat)
	}
	return opts
}

// Bind a continuation to the account, caller/session and protocol that produced it.
func (exec *nativeExecution) validatePreviousResponse(req pluginapi.ExecutorRequest, target sdktranslator.Format) error {
	source := normalizePluginFormat(req.SourceFormat)
	wireID := ojson.GetBytesNoCopy(req.Payload, "previous_response_id").String()
	if source == sdktranslator.FormatOpenAIResponse || source == sdktranslator.FormatCodex {
		id := ojson.GetBytesNoCopy(req.OriginalRequest, "previous_response_id").String()
		if id != "" && (target != sdktranslator.FormatOpenAIResponse || wireID != id) {
			return newPluginCallError("invalid_request", copilotCannotResolvePrevious, http.StatusBadRequest, false)
		}
	}
	if target == sdktranslator.FormatOpenAIResponse && wireID != "" && !exec.turns.OwnsResponse(exec.replayAccount, routeOptions(req), wireID) {
		return newPluginCallError("invalid_request", copilotCannotResolvePrevious, http.StatusBadRequest, false)
	}
	return nil
}

type routedReplay struct {
	responses *helps.CopilotResponsesCapture
	messages  *helps.CopilotMessagesCapture
}

func (exec *nativeExecution) prepareRoutedReplay(req pluginapi.ExecutorRequest, plan copilotRoutePlan, body []byte) ([]byte, routedReplay) {
	var capture routedReplay
	from := normalizePluginFormat(req.SourceFormat)
	if from != sdktranslator.FormatOpenAI {
		return body, capture
	}
	doc := ojson.NewDoc(body)
	opts := routeOptions(req)
	switch plan.format {
	case sdktranslator.FormatClaude:
		capture.messages, _ = exec.turns.PrepareMessagesReplay(doc, ojson.ParseBytes(req.OriginalRequest), exec.replayAccount, opts, false)
	case sdktranslator.FormatOpenAIResponse:
		exec.turns.RestoreResponsesReplay(doc, exec.replayAccount, opts, ojson.Result{})
		capture.responses = exec.turns.NewResponsesCapture(exec.replayAccount, opts, ojson.ParseBytes(doc.Bytes()))
	}
	return doc.Bytes(), capture
}

// routedHeaders 组合插件身份头与官方 CLI 的推理会话头；X-Initiator 固定为 user，
// 与 Chat 路径一致。
func routedHeaders(cfg pluginConfig, token string, plan copilotRoutePlan, req pluginapi.ExecutorRequest, body []byte, exec *nativeExecution) (http.Header, helps.CopilotTurn, error) {
	wire := ojson.ParseBytes(body)
	input := helps.ParseCopilotTurnInput(req.OriginalRequest, normalizePluginFormat(req.SourceFormat), helps.CopilotFixedModel)
	turn := exec.turns.Resolve(exec.replayAccount, input, routeOptions(req), plan.format, wire)
	headers := copilotIdentityHeaders(cfg)
	helps.SetCopilotInferenceHeaders(headers, plan.route(), wire, "user", turn)
	headers.Set("Authorization", "Bearer "+token)
	headers.Set("Content-Type", "application/json")
	if req.RequestID != "" {
		headers.Set("X-Request-Id", req.RequestID)
	}
	return headers, turn, nil
}

// openRouted 打开上游流；401 只重试一次并强制重换短时 token。
func (r *pluginRuntime) openRouted(req rpcExecutorRequest, exec *nativeExecution, auth copilotAuth, cfg pluginConfig, plan copilotRoutePlan, body []byte) (hostHTTPStreamResponse, helps.CopilotTurn, error) {
	state, err := r.cachedCopilotToken(auth, req.HostCallbackID, cfg, "")
	if err != nil {
		return hostHTTPStreamResponse{}, helps.CopilotTurn{}, err
	}
	var turn helps.CopilotTurn
	for attempt := 0; attempt < 2; attempt++ {
		if exec.isCanceled() {
			return hostHTTPStreamResponse{}, turn, nativeCanceled()
		}
		headers, resolved, errHeaders := routedHeaders(cfg, state.Token, plan, req.ExecutorRequest, body, exec)
		if errHeaders != nil {
			return hostHTTPStreamResponse{}, turn, errHeaders
		}
		turn = resolved
		response, errStream := openHostHTTPStream(r.caller, hostHTTPRequest{
			HostCallbackID: req.HostCallbackID, Method: http.MethodPost,
			URL: cfg.CopilotAPIEndpoint + plan.endpoint, Headers: headers, Body: body,
		})
		if errStream != nil {
			return hostHTTPStreamResponse{}, turn, newPluginCallError("connection_lifecycle", "Copilot direct connection failed", 0, true)
		}
		if !exec.bind(r.caller, response.StreamID) {
			return response, turn, nativeCanceled()
		}
		if response.StatusCode < 200 || response.StatusCode >= 300 {
			raw, _ := io.ReadAll(io.LimitReader(&nativeReader{caller: r.caller, execution: exec, id: response.StreamID}, 8192))
			exec.closeUpstream(r.caller, false)
			if exec.isCanceled() {
				return response, turn, nativeCanceled()
			}
			if attempt == 0 && response.StatusCode == http.StatusUnauthorized {
				if state, err = r.cachedCopilotToken(auth, req.HostCallbackID, cfg, state.Token); err != nil {
					return response, turn, err
				}
				continue
			}
			return response, turn, copilotUpstreamError(response.StatusCode, raw)
		}
		contentType := strings.ToLower(response.Headers.Get("Content-Type"))
		if !strings.Contains(contentType, "text/event-stream") && !strings.Contains(contentType, "application/json") {
			return response, turn, newPluginCallError("invalid_upstream_response", "Copilot returned an unsupported content type", http.StatusBadGateway, false)
		}
		return response, turn, nil
	}
	return hostHTTPStreamResponse{}, turn, newPluginCallError("auth_expired", "Copilot authentication was rejected", http.StatusUnauthorized, false)
}

// Native errors can carry the code directly on the event, inside error, or on the failed response.
func routedUpstreamError(root ojson.Result) error {
	kind := root.Get("type").String()
	if kind != "error" && kind != "response.failed" && root.Get("status").String() != "failed" &&
		!root.Get("error").IsObject() && !root.Get("response.error").IsObject() {
		return nil
	}
	for _, path := range []string{"code", "error.code", "error.type", "response.error.code", "response.error.type"} {
		switch root.Get(path).String() {
		case "rate_limit_exceeded", "rate_limit_error":
			return copilotUpstreamError(http.StatusTooManyRequests, nil)
		}
	}
	return newPluginCallError("upstream_error", copilotRouteStreamFailed, http.StatusBadGateway, true)
}

// routedAggregator 把非流式调用的上游 SSE 还原成单份协议响应。
type routedAggregator struct {
	format   sdktranslator.Format
	items    common.ResponsesOutputItems
	response ojson.Result
	message  map[string]any
	blocks   map[int]map[string]any
	order    []int
	complete bool
}

func newRoutedAggregator(format sdktranslator.Format) *routedAggregator {
	return &routedAggregator{format: format, blocks: map[int]map[string]any{}}
}

func (a *routedAggregator) observe(event ojson.Result) {
	switch a.format {
	case sdktranslator.FormatOpenAIResponse:
		switch event.Get("type").String() {
		case "response.output_item.done":
			a.items.RecordDone(event)
		case "response.completed", "response.incomplete":
			a.response, a.complete = event.Get("response"), true
			if a.response.IsObject() {
				terminal := a.items.RestoreTerminal([]byte(event.Raw))
				a.response = ojson.GetBytesNoCopy(terminal, "response")
			}
		}
	case sdktranslator.FormatClaude:
		index := int(event.Get("index").Int())
		switch event.Get("type").String() {
		case "message_start":
			a.message = map[string]any{}
			_ = json.Unmarshal([]byte(event.Get("message").Raw), &a.message)
		case "content_block_start":
			block := map[string]any{}
			_ = json.Unmarshal([]byte(event.Get("content_block").Raw), &block)
			a.blocks[index] = block
			a.order = append(a.order, index)
		case "content_block_delta":
			if a.blocks[index] == nil {
				return
			}
			switch event.Get("delta.type").String() {
			case "text_delta":
				block := a.blocks[index]
				current, _ := block["text"].(string)
				block["text"] = current + event.Get("delta.text").String()
			case "input_json_delta":
				current, _ := a.blocks[index]["input"].(string)
				a.blocks[index]["input"] = current + event.Get("delta.partial_json").String()
			case "thinking_delta":
				current, _ := a.blocks[index]["thinking"].(string)
				a.blocks[index]["thinking"] = current + event.Get("delta.thinking").String()
			case "signature_delta":
				current, _ := a.blocks[index]["signature"].(string)
				a.blocks[index]["signature"] = current + event.Get("delta.signature").String()
			case "citations_delta":
				if citation := event.Get("delta.citation"); citation.IsObject() {
					citations, _ := a.blocks[index]["citations"].([]any)
					a.blocks[index]["citations"] = append(citations, json.RawMessage(citation.Raw))
				}
			}
		case "content_block_stop":
			if block := a.blocks[index]; block != nil {
				if raw, ok := block["input"].(string); ok {
					var parsed any
					if json.Unmarshal([]byte(raw), &parsed) == nil {
						block["input"] = parsed
					}
				}
			}
		case "message_delta":
			if a.message != nil {
				delta := map[string]any{}
				_ = json.Unmarshal([]byte(event.Get("delta").Raw), &delta)
				for key, value := range delta {
					a.message[key] = value
				}
				// message_delta.usage carries cumulative counters; keep the input
				// counters reported at message_start and overlay the non-zero updates.
				usage := map[string]any{}
				if existing, ok := a.message["usage"].(map[string]any); ok {
					for key, value := range existing {
						usage[key] = value
					}
				}
				update := map[string]any{}
				_ = json.Unmarshal([]byte(event.Get("usage").Raw), &update)
				for key, value := range update {
					if number, ok := value.(float64); !ok || number != 0 {
						usage[key] = value
					}
				}
				a.message["usage"] = usage
			}
		case "message_stop":
			a.complete = true
		}
	}
}

func (a *routedAggregator) finish() ([]byte, error) {
	if a.format == sdktranslator.FormatOpenAIResponse {
		if !a.complete || !a.response.Exists() {
			return nil, newPluginCallError("stream_truncated", copilotRouteStreamTruncated, http.StatusBadGateway, true)
		}
		return []byte(a.response.Raw), nil
	}
	if !a.complete || a.message == nil {
		return nil, newPluginCallError("stream_truncated", copilotRouteStreamTruncated, http.StatusBadGateway, true)
	}
	content := make([]any, 0, len(a.order))
	slices.Sort(a.order)
	for _, index := range a.order {
		if block := a.blocks[index]; block != nil {
			content = append(content, block)
		}
	}
	a.message["content"] = content
	a.message["type"] = "message"
	a.message["role"] = "assistant"
	if _, ok := a.message["stop_reason"]; !ok {
		a.message["stop_reason"] = "end_turn"
	}
	return json.Marshal(a.message)
}

// consumeRouted 读取上游 SSE：每个事件先交给会话链接观察，再交给 emit 转发；
// 非流式由 aggregator 汇总。上游直接返回 JSON 时按完整响应处理。
func (r *pluginRuntime) consumeRouted(exec *nativeExecution, upstream hostHTTPStreamResponse, plan copilotRoutePlan, turn helps.CopilotTurn, capture routedReplay, emit func([]byte) error) (_ []byte, resultErr error) {
	var usage pluginapi.AgentUsageV1
	defer func() {
		if exec.isCanceled() {
			resultErr = nativeCanceled()
		}
		if resultErr != nil {
			resultErr = withPartialUsage(resultErr, routedPartialUsage(plan.format, usage))
		}
	}()
	reader := &nativeReader{caller: r.caller, execution: exec, id: upstream.StreamID}
	if strings.Contains(strings.ToLower(upstream.Headers.Get("Content-Type")), "application/json") {
		raw, err := io.ReadAll(io.LimitReader(reader, maxNativeResponseBytes+1))
		if err != nil {
			return nil, err
		}
		if len(raw) > maxNativeResponseBytes {
			return nil, nativeResponseTooLarge()
		}
		if !json.Valid(raw) {
			return nil, nativeInvalidResponse()
		}
		root := ojson.ParseBytes(raw)
		usage = observeRoutedUsage(usage, root)
		if err := validateRoutedJSON(plan.format, root); err != nil {
			return nil, err
		}
		exec.turns.Observe(turn, plan.format, root)
		if capture.responses != nil {
			capture.responses.Observe(root, ojson.Result{})
		}
		if capture.messages != nil {
			capture.messages.Observe(root.Get("content"))
		}
		if emit != nil {
			return nil, emitRoutedJSON(plan.format, root, emit)
		}
		return raw, nil
	}
	scanner := bufio.NewScanner(reader)
	scanner.Buffer(make([]byte, 4096), maxSSEFrameBytes)
	aggregator := newRoutedAggregator(plan.format)
	var event bytes.Buffer
	total := 0
	flush := func() error {
		raw := event.Bytes()
		defer event.Reset()
		payload := common.SSEDataPayload(raw)
		if len(payload) == 0 || bytes.Equal(payload, []byte("[DONE]")) {
			return nil
		}
		if !json.Valid(payload) {
			return nativeInvalidResponse()
		}
		root := ojson.ParseBytes(payload)
		// A failed stream can close before any buffered content reaches the host.
		// Keep cumulative counters for the terminal error in that case as well.
		usage = observeRoutedUsage(usage, root)
		if err := routedUpstreamError(root); err != nil {
			return err
		}
		exec.turns.Observe(turn, plan.format, root)
		if capture.responses != nil {
			capture.responses.Observe(root, ojson.Result{})
		}
		aggregator.observe(root)
		if capture.messages != nil && aggregator.complete {
			message, err := aggregator.finish()
			if err != nil {
				return err
			}
			capture.messages.Observe(ojson.GetBytesNoCopy(message, "content"))
		}
		if emit != nil {
			// Scanner removed the blank line terminating this SSE event.
			return emit(append(bytes.Clone(raw), '\n'))
		}
		return nil
	}
	for scanner.Scan() {
		line := scanner.Bytes()
		total += len(line) + 1
		if total > maxNativeResponseBytes {
			return nil, nativeResponseTooLarge()
		}
		if len(line) == 0 {
			if err := flush(); err != nil {
				return nil, err
			}
			if aggregator.complete {
				return aggregator.finish()
			}
			continue
		}
		event.Write(line)
		event.WriteByte('\n')
	}
	if scanner.Err() != nil {
		if exec.isCanceled() {
			return nil, nativeCanceled()
		}
		return nil, newPluginCallError("connection_lifecycle", "Copilot upstream stream read failed", 0, true)
	}
	if err := flush(); err != nil {
		return nil, err
	}
	if !aggregator.complete {
		return nil, newPluginCallError("stream_truncated", copilotRouteStreamTruncated, http.StatusBadGateway, true)
	}
	return aggregator.finish()
}

// executeRouted 是 Messages/Responses 协议的执行入口（流式与非流式）。
func (r *pluginRuntime) executeRouted(req rpcExecutorRequest) (pluginapi.ExecutorResponse, error) {
	exec, upstream, plan, turn, capture, err := r.openRoutedRequest(req)
	if err != nil {
		return pluginapi.ExecutorResponse{}, err
	}
	defer r.releaseNative(exec)
	raw, err := r.consumeRouted(exec, upstream, plan, turn, capture, nil)
	if err != nil {
		return pluginapi.ExecutorResponse{}, err
	}
	if exec.isCanceled() {
		usage := observeRoutedUsage(pluginapi.AgentUsageV1{}, ojson.ParseBytes(raw))
		return pluginapi.ExecutorResponse{}, withPartialUsage(nativeCanceled(), routedPartialUsage(plan.format, usage))
	}
	return pluginapi.ExecutorResponse{Payload: raw}, nil
}

func (r *pluginRuntime) executeRoutedStream(req rpcExecutorRequest) (rpcStreamResponse, error) {
	exec, upstream, plan, turn, capture, err := r.openRoutedRequest(req)
	if err != nil {
		return rpcStreamResponse{}, err
	}
	go func() {
		_, err := r.consumeRouted(exec, upstream, plan, turn, capture, func(raw []byte) error {
			if exec.isCanceled() {
				return nativeCanceled()
			}
			if err := emitPluginStream(r.caller, req.StreamID, raw); err != nil {
				exec.closeUpstream(r.caller, true)
				return nativeCanceled()
			}
			return nil
		})
		if exec.isCanceled() && err == nil {
			err = nativeCanceled()
		}
		r.finishNative(exec, err != nil)
		if err != nil {
			callErr, ok := err.(*pluginCallError)
			if !ok {
				callErr = &pluginCallError{code: "direct_upstream_error", message: "Copilot stream failed", statusCode: http.StatusBadGateway}
			}
			closeRoutedStreamFailure(r.caller, req.StreamID, callErr)
		} else {
			closePluginStream(r.caller, req.StreamID, "", "", false, 0)
		}
	}()
	return rpcStreamResponse{Headers: http.Header{"Content-Type": {"text/event-stream"}}}, nil
}

func (r *pluginRuntime) openRoutedRequest(req rpcExecutorRequest) (*nativeExecution, hostHTTPStreamResponse, copilotRoutePlan, helps.CopilotTurn, routedReplay, error) {
	plan, _, err := parseCopilotRoute(req.ExecutorRequest)
	if err != nil {
		return nil, hostHTTPStreamResponse{}, plan, helps.CopilotTurn{}, routedReplay{}, err
	}
	auth, err := parseStoredAuth(req.StorageJSON)
	if err != nil {
		return nil, hostHTTPStreamResponse{}, plan, helps.CopilotTurn{}, routedReplay{}, newPluginCallError("invalid_auth", "Copilot credential is invalid", http.StatusUnauthorized, false)
	}
	exec, err := r.registerNative(req, auth)
	if err != nil {
		return nil, hostHTTPStreamResponse{}, plan, helps.CopilotTurn{}, routedReplay{}, err
	}
	failed := true
	defer func() {
		if failed {
			r.releaseNative(exec)
		}
	}()
	if err := exec.validatePreviousResponse(req.ExecutorRequest, plan.format); err != nil {
		return nil, hostHTTPStreamResponse{}, plan, helps.CopilotTurn{}, routedReplay{}, err
	}
	cfg := exec.config
	if cfg.CopilotAPIEndpoint == "" || validateDirectURL(cfg.CopilotAPIEndpoint, "copilot_api_endpoint") != nil {
		return nil, hostHTTPStreamResponse{}, plan, helps.CopilotTurn{}, routedReplay{}, newPluginCallError("direct_endpoint_required", "Copilot API endpoint is not configured", http.StatusServiceUnavailable, false)
	}
	catalog, err := r.nativeCatalog(auth.forCatalog(req.AuthID, req.AuthIndex), req.HostCallbackID, cfg)
	if err != nil {
		return nil, hostHTTPStreamResponse{}, plan, helps.CopilotTurn{}, routedReplay{}, err
	}
	if !catalogAllowsEndpoint(catalog, plan.model, plan.endpoint) {
		return nil, hostHTTPStreamResponse{}, plan, helps.CopilotTurn{}, routedReplay{}, newPluginCallError("unsupported_model", "Copilot model is unavailable for this protocol on the account", http.StatusBadRequest, false)
	}
	body, err := routedNativePayload(req.ExecutorRequest, plan)
	if err != nil {
		return nil, hostHTTPStreamResponse{}, plan, helps.CopilotTurn{}, routedReplay{}, err
	}
	body, capture := exec.prepareRoutedReplay(req.ExecutorRequest, plan, body)
	response, turn, err := r.openRouted(req, exec, auth, cfg, plan, body)
	if err != nil {
		return nil, response, plan, turn, routedReplay{}, err
	}
	failed = false
	return exec, response, plan, turn, capture, nil
}

func observeRoutedUsage(previous pluginapi.AgentUsageV1, event ojson.Result) pluginapi.AgentUsageV1 {
	for _, path := range []string{"response.usage", "message.usage", "usage"} {
		if node := event.Get(path); node.IsObject() {
			var fields map[string]any
			if json.Unmarshal([]byte(node.Raw), &fields) == nil {
				return mergeCopilotUsage(previous, fields)
			}
		}
	}
	return previous
}

// Messages reports uncached input separately. The plugin ABI counts cache reads and writes inside input.
func routedPartialUsage(format sdktranslator.Format, usage pluginapi.AgentUsageV1) pluginapi.AgentUsageV1 {
	if format != sdktranslator.FormatClaude || usage.InputTokens == nil {
		return usage
	}
	input := *usage.InputTokens
	if usage.CacheReadTokens != nil {
		input += *usage.CacheReadTokens
	}
	if usage.CacheCreationTokens != nil {
		input += *usage.CacheCreationTokens
	}
	usage.InputTokens = &input
	if usage.OutputTokens != nil {
		total := input + *usage.OutputTokens
		usage.TotalTokens = &total
	}
	return usage
}
