package main

import (
	"bytes"
	"context"
	"crypto/rand"
	"errors"
	"maps"
	"net/http"
	"strings"
	"time"

	"github.com/MoeForge/moego/ojson"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/auth/copilot"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/runtime/executor/helps"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/thinking"
	_ "github.com/router-for-me/CLIProxyAPI/v8/internal/translator"
	coreauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	x "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/usage"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginapi"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/translator"
)

// A fresh owner ID fences closed or replaced credentials out of the shared engine's bounded replay caches.
type engineSession struct {
	identity executionIdentity
	owner    string
	lastUsed time.Time
}

func (r *pluginRuntime) engineOwnerLocked(id executionIdentity) string {
	const maxSessions = 128
	now := time.Now()
	if s := r.engineSessions[id.key]; s != nil && now.Sub(s.lastUsed) < time.Hour {
		s.lastUsed = now
		return s.owner
	}
	var oldestKey string
	for key, s := range r.engineSessions {
		if now.Sub(s.lastUsed) >= time.Hour {
			delete(r.engineSessions, key)
		} else if oldestKey == "" || s.lastUsed.Before(r.engineSessions[oldestKey].lastUsed) {
			oldestKey = key
		}
	}
	if len(r.engineSessions) >= maxSessions {
		delete(r.engineSessions, oldestKey)
	}
	owner := rand.Text()
	r.engineSessions[id.key] = &engineSession{identity: id, owner: owner, lastUsed: now}
	return owner
}

func engineModel(req rpcExecutorRequest) (string, bool) {
	model := thinking.ParseSuffix(req.Model).ModelName
	model = strings.TrimPrefix(model, copilot.ModelPrefix)
	if copilot.ModelTier(copilot.ModelPrefix+model) != "" {
		return copilot.ModelPrefix + model, true
	}
	wire := normalizePluginFormat(req.Format)
	return model, wire == translator.FormatOpenAIDecisions || wire == translator.FormatOpenAIResponse && (model == "grok-4.6" || model == "grok-4.7")
}

type copilotEngineCall struct {
	exec    *nativeExecution
	auth    *coreauth.Auth
	request x.Request
	opts    x.Options
	ctx     context.Context
	cancel  context.CancelFunc
	meter   *x.UsageAccumulator
	fusion  bool
}

func (r *pluginRuntime) prepareEngine(req rpcExecutorRequest, model string) (*copilotEngineCall, error) {
	stored, err := parseStoredAuth(req.StorageJSON)
	if err != nil {
		return nil, newPluginCallError("invalid_auth", "Copilot credential is invalid", 401, false)
	}
	exec, err := r.registerNative(req, stored)
	if err != nil {
		return nil, err
	}
	ctx, cancel := context.WithCancel(context.Background())
	exec.mu.Lock()
	exec.cancelContext = cancel
	if exec.canceled {
		cancel()
	}
	exec.mu.Unlock()
	ok := false
	defer func() {
		if !ok {
			cancel()
			r.releaseNative(exec)
		}
	}()
	cfg := exec.config
	catalog, err := r.nativeCatalog(stored, req.HostCallbackID, cfg)
	if err != nil {
		return nil, err
	}
	wire := normalizePluginFormat(req.Format)
	fusion := copilot.ModelTier(model) != ""
	if fusion {
		if !catalog.account.HasTier(copilot.ModelTier(model)) || !catalogAllowsEndpoint(catalog, model, copilot.Chat) {
			return nil, newPluginCallError("unsupported_model", "Fusion tier is unavailable on the selected account", 404, false)
		}
	} else {
		expected := copilot.Responses
		if wire == translator.FormatOpenAIDecisions {
			expected = copilot.Decisions
		}
		if !catalogAllowsEndpoint(catalog, model, expected) {
			return nil, newPluginCallError("unsupported_model", "Copilot model is unavailable for the requested protocol", 404, false)
		}
	}
	token, err := r.cachedCopilotToken(stored, req.HostCallbackID, cfg, "")
	if err != nil {
		return nil, err
	}
	transport := engineTransport{caller: r.caller, callback: req.HostCallbackID, cfg: cfg, exec: exec,
		accountToken: func(rejected string) (copilotTokenState, error) {
			return r.cachedCopilotToken(stored, req.HostCallbackID, cfg, rejected)
		},
	}
	ctx = context.WithValue(ctx, "cliproxy.roundtripper", http.RoundTripper(transport))
	meter := x.NewUsageAccumulator(usage.Detail{})
	ctx = helps.WithExecutionUsageSink(ctx, func(record usage.Record) { meter.Add(record.Detail) })
	auth := &coreauth.Auth{ID: exec.replayAccount, Index: req.AuthIndex, Provider: copilot.Provider, Status: coreauth.StatusActive, CopilotCatalog: catalog.account, Metadata: map[string]any{"access_token": token.Token, "base_url": sharedCopilotOrigin}}
	opts := x.Options{SourceFormat: wire, ResponseFormat: wire, OriginalRequest: req.Payload, Stream: req.Stream, Alt: req.Alt, Headers: req.Headers.Clone(), Metadata: maps.Clone(req.Metadata)}
	// Keep the same opaque namespace across account selection without sharing a turn between callers or workspaces.
	if opts.Metadata == nil {
		opts.Metadata = make(map[string]any)
	}
	if session := exec.identity.executionSessionID; session != "" {
		scope := sessionDigest([]string{req.CallerScope, req.WorkspaceIdentity, session})
		opts.Metadata[x.CallerScopeMetadataKey] = scope
		opts.Metadata[x.ExecutionSessionMetadataKey] = scope
	}
	executionModel := model
	if suffix, ok := strings.CutPrefix(req.Model, thinking.ParseSuffix(req.Model).ModelName); ok {
		executionModel += suffix
	}
	request := x.Request{Model: executionModel, Payload: req.Payload}
	if !fusion && wire == translator.FormatOpenAIResponse {
		previous := ojson.GetBytesNoCopy(req.Payload, "previous_response_id").String()
		if previous != "" && !exec.engine.OwnsResponse(auth.ID, opts, previous) {
			return nil, newPluginCallError("invalid_request", copilotCannotResolvePrevious, http.StatusBadRequest, false)
		}
	}
	if owner := exec.engine.ContinuationAuth(request, opts); owner != "" && owner != auth.ID {
		return nil, newPluginCallError("continuation_account", "Copilot continuation belongs to another account; resend the full conversation history", http.StatusConflict, false)
	}
	ok = true
	return &copilotEngineCall{exec: exec, auth: auth, request: request, opts: opts, ctx: ctx, cancel: cancel, meter: meter, fusion: fusion}, nil
}

func engineFailure(err error, detail usage.Detail) *pluginCallError {
	var callErr *pluginCallError
	if !errors.As(err, &callErr) {
		mapped := nativeCanceled()
		if !errors.Is(err, context.Canceled) {
			var status interface{ StatusCode() int }
			code := http.StatusBadGateway
			if errors.As(err, &status) && status.StatusCode() >= 400 {
				code = status.StatusCode()
			}
			mapped = copilotUpstreamError(code, nil)
			if code == http.StatusBadRequest {
				// Return only fixed explanations. Upstream error text may contain request data.
				for _, why := range []string{"needs a user message or a known continuation", "unsupported Fusion request protocol", "unsupported request or response protocol", "payload rules cannot change", "invalid Responses input", "unknown response", "unsupported request format", "cannot identify the originating tool turn", "Decisions requires the non-streaming Decisions protocol"} {
					if strings.Contains(err.Error(), why) {
						mapped = newPluginCallError("invalid_request", "Copilot: "+why, code, false)
						break
					}
				}
			}
		}
		callErr = mapped.(*pluginCallError)
	}
	return withPartialUsage(callErr, engineAgentUsage(detail)).(*pluginCallError)
}

func (r *pluginRuntime) executeEngine(req rpcExecutorRequest, model string) (pluginapi.ExecutorResponse, error) {
	call, err := r.prepareEngine(req, model)
	if err != nil {
		return pluginapi.ExecutorResponse{}, err
	}
	defer r.releaseNative(call.exec)
	defer call.cancel()
	res, err := call.exec.engine.Execute(call.ctx, call.auth, call.request, call.opts)
	if err != nil {
		return pluginapi.ExecutorResponse{}, engineFailure(err, call.meter.Snapshot())
	}
	if call.fusion {
		res.Payload = engineUsageJSON(res.Payload, call.opts.ResponseFormat, call.meter.Snapshot())
	}
	return pluginapi.ExecutorResponse{Headers: res.Headers, Payload: res.Payload}, nil
}

func (r *pluginRuntime) streamEngine(req rpcExecutorRequest, model string) (rpcStreamResponse, error) {
	call, err := r.prepareEngine(req, model)
	if err != nil {
		return rpcStreamResponse{}, err
	}
	result, err := call.exec.engine.ExecuteStream(call.ctx, call.auth, call.request, call.opts)
	if err != nil {
		call.cancel()
		r.releaseNative(call.exec)
		return rpcStreamResponse{}, engineFailure(err, call.meter.Snapshot())
	}
	go func() {
		defer r.releaseNative(call.exec)
		defer call.cancel()
		var tail [][]byte
		var failure error
		for chunk := range result.Chunks {
			if chunk.Err != nil {
				failure = chunk.Err
				break
			}
			if call.fusion && (len(tail) != 0 || engineTerminal(chunk.Payload)) {
				tail = append(tail, bytes.Clone(chunk.Payload))
				continue
			}
			if err := emitPluginStream(r.caller, req.StreamID, chunk.Payload); err != nil {
				call.exec.closeUpstream(r.caller, true)
				for range result.Chunks {
				}
				failure = err
				break
			}
		}
		if failure == nil {
			failure = call.ctx.Err()
		}
		if failure == nil {
			for _, frame := range tail {
				if err := emitPluginStream(r.caller, req.StreamID, engineUsageFrame(frame, call.opts.ResponseFormat, call.meter.Snapshot())); err != nil {
					failure = err
					break
				}
			}
		}
		if failure != nil {
			call.cancel()
			callErr := engineFailure(failure, call.meter.Snapshot())
			closeRoutedStreamFailure(r.caller, req.StreamID, callErr)
		} else {
			closePluginStream(r.caller, req.StreamID, "", "", false, 0)
		}
	}()
	return rpcStreamResponse{Headers: result.Headers}, nil
}
