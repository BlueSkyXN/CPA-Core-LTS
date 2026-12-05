package main

import (
	"net/http"
	"strings"

	"github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginapi"
	sdktranslator "github.com/router-for-me/CLIProxyAPI/v8/sdk/translator"
)

func (r *pluginRuntime) execute(raw []byte) (pluginapi.ExecutorResponse, error) {
	var req rpcExecutorRequest
	if errDecode := decodeRequest(raw, &req); errDecode != nil {
		return pluginapi.ExecutorResponse{}, newPluginCallError("invalid_request", "Copilot executor request is invalid", http.StatusBadRequest, false)
	}
	if req.Stream {
		return pluginapi.ExecutorResponse{}, newPluginCallError("invalid_request", "Copilot non-stream executor received a streaming request", http.StatusBadRequest, false)
	}
	// embeddings 与 chat 走同一账号目录与生命周期，仅上游 wire 不同。
	if strings.EqualFold(strings.TrimSpace(req.Format), "embeddings") {
		return r.executeEmbeddings(req)
	}
	// 宿主规划的 Messages/Responses 协议走路由通道；Chat 保持原生直连路径。
	if model, ok := engineModel(req); ok {
		return r.executeEngine(req, model)
	}
	switch normalizePluginFormat(req.Format) {
	case sdktranslator.FormatClaude, sdktranslator.FormatOpenAIResponse:
		return r.executeRouted(req)
	}
	return r.executeNative(req)
}

func (r *pluginRuntime) executeStream(raw []byte) (rpcStreamResponse, error) {
	var req rpcExecutorRequest
	if errDecode := decodeRequest(raw, &req); errDecode != nil {
		return rpcStreamResponse{}, newPluginCallError("invalid_request", "Copilot executor request is invalid", http.StatusBadRequest, false)
	}
	if !req.Stream || strings.TrimSpace(req.StreamID) == "" {
		return rpcStreamResponse{}, newPluginCallError("invalid_stream", "Copilot stream requires stream=true and a stream ID", http.StatusBadRequest, false)
	}
	if model, ok := engineModel(req); ok {
		return r.streamEngine(req, model)
	}
	switch normalizePluginFormat(req.Format) {
	case sdktranslator.FormatClaude, sdktranslator.FormatOpenAIResponse:
		return r.executeRoutedStream(req)
	}
	return r.executeNativeStream(req)
}
