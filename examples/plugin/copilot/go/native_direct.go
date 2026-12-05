package main

import (
	"bufio"
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"strings"

	"github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginapi"
)

const maxNativeResponseBytes = 4 * 1024 * 1024

type nativeReader struct {
	caller    hostCaller
	execution *nativeExecution
	id        string
	buffer    []byte
	done      bool
	err       error
}

func (reader *nativeReader) Read(out []byte) (int, error) {
	for len(reader.buffer) == 0 {
		if reader.execution != nil && reader.execution.isCanceled() {
			return 0, nativeCanceled()
		}
		if reader.err != nil {
			return 0, reader.err
		}
		if reader.done {
			return 0, io.EOF
		}
		chunk, err := readHostHTTPStream(reader.caller, reader.id)
		if err != nil || chunk.Error != "" {
			reader.err = newPluginCallError("connection_lifecycle", "Copilot upstream stream failed", 0, true)
		}
		reader.buffer, reader.done = chunk.Payload, chunk.Done
	}
	n := copy(out, reader.buffer)
	reader.buffer = reader.buffer[n:]
	return n, nil
}

func nativeRequestPayload(req pluginapi.ExecutorRequest, cacheBreakpoints bool) ([]byte, error) {
	return configuredNativePayload(req, pluginConfig{ChatCacheBreakpoints: cacheBreakpoints})
}

func configuredNativePayload(req pluginapi.ExecutorRequest, cfg pluginConfig) ([]byte, error) {
	if req.Format != "" && req.Format != "chat-completions" && req.Format != "openai" {
		return nil, newPluginCallError("unsupported_format", "Copilot accepts host-translated Chat Completions only", http.StatusBadRequest, false)
	}
	if err := validateCanonicalModel(req.Model); err != nil {
		return nil, err
	}
	if len(req.Payload) == 0 || len(req.Payload) > maxExecutorBodyBytes {
		return nil, newPluginCallError("invalid_request", "Copilot request is empty or oversized", http.StatusBadRequest, false)
	}
	var body map[string]any
	if json.Unmarshal(req.Payload, &body) != nil || body == nil {
		return nil, newPluginCallError("invalid_request", "Copilot requires a JSON object payload", http.StatusBadRequest, false)
	}
	messages, ok := body["messages"].([]any)
	if !ok || len(messages) == 0 {
		return nil, newPluginCallError("invalid_request", "Copilot requires messages", http.StatusBadRequest, false)
	}
	if n, exists := body["n"]; exists && n != nil && n != float64(1) {
		return nil, newPluginCallError("invalid_request", "Copilot supports only n=1", http.StatusBadRequest, false)
	}
	body["model"], body["stream"] = req.Model, true
	options, _ := body["stream_options"].(map[string]any)
	if options == nil {
		options = map[string]any{}
	}
	options["include_usage"] = true
	body["stream_options"] = options
	if cfg.CarbonImageBudget && req.Model == carbonImageModel {
		if err := fitCarbonImages(req, messages); err != nil {
			return nil, err
		}
	}
	if cfg.ChatCacheBreakpoints {
		addChatCacheBreakpoints(body, messages, req.OriginalRequest)
	}
	raw, err := json.Marshal(body)
	if err != nil || len(raw) > maxExecutorBodyBytes {
		return nil, newPluginCallError("direct_request_too_large", "Copilot request exceeds the body limit", http.StatusRequestEntityTooLarge, false)
	}
	return raw, nil
}

func (r *pluginRuntime) openNative(req rpcExecutorRequest) (*nativeExecution, hostHTTPStreamResponse, error) {
	auth, err := parseStoredAuth(req.StorageJSON)
	if err != nil {
		return nil, hostHTTPStreamResponse{}, newPluginCallError("invalid_auth", "Copilot credential is invalid", http.StatusUnauthorized, false)
	}
	exec, err := r.registerNative(req, auth)
	if err != nil {
		return nil, hostHTTPStreamResponse{}, err
	}
	failed := true
	defer func() {
		if failed {
			r.releaseNative(exec)
		}
	}()
	if err := exec.validatePreviousResponse(req.ExecutorRequest, normalizePluginFormat(req.Format)); err != nil {
		return nil, hostHTTPStreamResponse{}, err
	}
	cfg := exec.config
	body, err := configuredNativePayload(req.ExecutorRequest, cfg)
	if err != nil {
		return nil, hostHTTPStreamResponse{}, err
	}
	if cfg.CopilotAPIEndpoint == "" || validateDirectURL(cfg.CopilotAPIEndpoint, "copilot_api_endpoint") != nil {
		return nil, hostHTTPStreamResponse{}, newPluginCallError("direct_endpoint_required", "Copilot API endpoint is not configured", http.StatusServiceUnavailable, false)
	}
	catalog, err := r.nativeCatalog(auth.forCatalog(req.AuthID, req.AuthIndex), req.HostCallbackID, cfg)
	if err != nil {
		return nil, hostHTTPStreamResponse{}, err
	}
	// The Chat path only serves models that advertise Chat; Messages- and
	// Responses-only models are reached through their routed protocol instead.
	if !catalogAllowsEndpoint(catalog, req.Model, "/chat/completions") {
		return nil, hostHTTPStreamResponse{}, newPluginCallError("unsupported_model", "Copilot model is unavailable for chat", http.StatusBadRequest, false)
	}
	if exec.isCanceled() {
		return nil, hostHTTPStreamResponse{}, nativeCanceled()
	}
	body, err = r.restoreNativeReasoning(exec, req.Model, body, req.OriginalRequest)
	if err != nil {
		return nil, hostHTTPStreamResponse{}, err
	}
	exec.open = func() (hostHTTPStreamResponse, error) {
		return r.openNativeAttempt(req, exec, auth, cfg, body)
	}
	response, err := exec.open()
	if err != nil {
		return nil, response, err
	}
	failed = false
	return exec, response, nil
}

func (r *pluginRuntime) openNativeAttempt(req rpcExecutorRequest, exec *nativeExecution, auth copilotAuth, cfg pluginConfig, body []byte) (hostHTTPStreamResponse, error) {
	state, err := r.cachedCopilotToken(auth, req.HostCallbackID, cfg, "")
	if err != nil {
		return hostHTTPStreamResponse{}, err
	}
	// 401 只重试一次：输出开始前带 rejectedToken 强制重换短时 token 并重放。
	for attempt := 0; attempt < 2; attempt++ {
		if exec.isCanceled() {
			return hostHTTPStreamResponse{}, nativeCanceled()
		}
		response, errStream := openHostHTTPStream(r.caller, hostHTTPRequest{
			HostCallbackID: req.HostCallbackID, Method: http.MethodPost,
			URL: cfg.CopilotAPIEndpoint + "/chat/completions", Headers: copilotChatHeaders(cfg, state.Token, req.RequestID), Body: body,
		})
		if errStream != nil {
			return hostHTTPStreamResponse{}, newPluginCallError("connection_lifecycle", "Copilot direct connection failed", 0, true)
		}
		if !exec.bind(r.caller, response.StreamID) {
			return response, nativeCanceled()
		}
		if response.StatusCode < 200 || response.StatusCode >= 300 {
			raw, _ := io.ReadAll(io.LimitReader(&nativeReader{caller: r.caller, execution: exec, id: response.StreamID}, 8192))
			exec.closeUpstream(r.caller, false)
			if exec.isCanceled() {
				return response, nativeCanceled()
			}
			if attempt == 0 && response.StatusCode == http.StatusUnauthorized {
				state, err = r.cachedCopilotToken(auth, req.HostCallbackID, cfg, state.Token)
				if err != nil {
					return response, err
				}
				continue
			}
			return response, copilotChatRefusal(req.Model, response.StatusCode, raw)
		}
		contentType := strings.ToLower(response.Headers.Get("Content-Type"))
		if !strings.Contains(contentType, "text/event-stream") && !strings.Contains(contentType, "application/json") {
			return response, newPluginCallError("invalid_upstream_response", "Copilot returned an unsupported content type", http.StatusBadGateway, false)
		}
		return response, nil
	}
	return hostHTTPStreamResponse{}, newPluginCallError("auth_expired", "Copilot authentication was rejected", http.StatusUnauthorized, false)
}

func (r *pluginRuntime) executeNative(req rpcExecutorRequest) (pluginapi.ExecutorResponse, error) {
	exec, upstream, err := r.openNative(req)
	if err != nil {
		return pluginapi.ExecutorResponse{}, err
	}
	defer r.releaseNative(exec)
	decoder, err := r.consumeNativeAttempts(req, exec, upstream, nil)
	if err != nil {
		return pluginapi.ExecutorResponse{}, withPartialUsage(err, decoder.projection.usage)
	}
	if exec.isCanceled() {
		return pluginapi.ExecutorResponse{}, withPartialUsage(nativeCanceled(), decoder.projection.usage)
	}
	if err := decoder.finish(); err != nil {
		return pluginapi.ExecutorResponse{}, withPartialUsage(err, decoder.projection.usage)
	}
	r.rememberNativeReasoning(exec, req.Model, decoder.projection)
	return decoder.projection.nonStreamResponse()
}

func (r *pluginRuntime) executeNativeStream(req rpcExecutorRequest) (rpcStreamResponse, error) {
	exec, upstream, err := r.openNative(req)
	if err != nil {
		return rpcStreamResponse{}, err
	}
	go func() {
		decoder, err := r.consumeNativeAttempts(req, exec, upstream, func(raw []byte) error {
			if exec.isCanceled() {
				return nativeCanceled()
			}
			if err := emitPluginStream(r.caller, req.StreamID, raw); err != nil {
				exec.closeUpstream(r.caller, true)
				return nativeCanceled()
			}
			return nil
		})
		if err != nil && !exec.isCanceled() {
			// 上游失败但下游仍连接：先补发 usage-only 帧保证统计，再失败终结。
			_ = decoder.emitFailureUsage()
		}
		if exec.isCanceled() {
			err = nativeCanceled()
		}
		if err == nil {
			r.rememberNativeReasoning(exec, req.Model, decoder.projection)
		}
		// 先交接回放与在途批次，再公开终结帧，让客户端可以立即续调。
		r.finishNative(exec, err != nil)
		if err == nil {
			err = decoder.finish()
		}
		if err != nil {
			callErr, ok := err.(*pluginCallError)
			if !ok {
				callErr = &pluginCallError{code: "direct_upstream_error", message: "Copilot stream failed", statusCode: http.StatusBadGateway}
			}
			closePluginStream(r.caller, req.StreamID, callErr.message, callErr.code, callErr.retryable, callErr.statusCode)
		} else {
			closePluginStream(r.caller, req.StreamID, "", "", false, 0)
		}
	}()
	return rpcStreamResponse{Headers: http.Header{"Content-Type": {"text/event-stream"}}}, nil
}

func (r *pluginRuntime) consumeNative(exec *nativeExecution, upstream hostHTTPStreamResponse, decoder *nativeDecoder) error {
	reader := &nativeReader{caller: r.caller, execution: exec, id: upstream.StreamID}
	if strings.Contains(strings.ToLower(upstream.Headers.Get("Content-Type")), "application/json") {
		raw, err := io.ReadAll(io.LimitReader(reader, maxNativeResponseBytes+1))
		if err != nil {
			return err
		}
		if len(raw) > maxNativeResponseBytes {
			return nativeResponseTooLarge()
		}
		_, err = decoder.data(raw)
		if err == nil {
			return decoder.resultError()
		}
		return err
	}
	scanner := bufio.NewScanner(reader)
	scanner.Buffer(make([]byte, 4096), maxSSEFrameBytes)
	var event bytes.Buffer
	total := 0
	consume := func() (bool, error) {
		raw := bytes.TrimSpace(event.Bytes())
		if len(raw) == 0 {
			event.Reset()
			return false, nil
		}
		done, err := decoder.data(raw)
		event.Reset()
		return done, err
	}
	for scanner.Scan() {
		line := scanner.Bytes()
		total += len(line) + 1
		if total > maxNativeResponseBytes {
			return nativeResponseTooLarge()
		}
		if len(line) == 0 {
			done, err := consume()
			if done || err != nil {
				return err
			}
			continue
		}
		if bytes.HasPrefix(line, []byte("data:")) {
			if event.Len() > 0 {
				event.WriteByte('\n')
			}
			event.Write(bytes.TrimSpace(line[5:]))
		}
	}
	if scanner.Err() != nil {
		if exec.isCanceled() {
			return nativeCanceled()
		}
		return newPluginCallError("connection_lifecycle", "Copilot upstream stream read failed", 0, true)
	}
	done, err := consume()
	if err != nil {
		return err
	}
	if done {
		return nil
	}
	if !decoder.sawResult {
		if err := decoder.resultError(); err != nil {
			return err
		}
	}
	return newPluginCallError("stream_truncated", "Copilot stream ended before [DONE]", http.StatusBadGateway, true)
}

func nativeInvalidResponse() error {
	return newPluginCallError("invalid_upstream_response", "Copilot returned an invalid response", http.StatusBadGateway, false)
}

func nativeResponseTooLarge() error {
	return newPluginCallError("stream_too_large", "Copilot response exceeds the bounded limit", http.StatusBadGateway, false)
}
