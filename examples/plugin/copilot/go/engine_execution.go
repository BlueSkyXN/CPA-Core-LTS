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
	"github.com/router-for-me/CLIProxyAPI/v8/internal/kvstore"
	runtimeexecutor "github.com/router-for-me/CLIProxyAPI/v8/internal/runtime/executor"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/runtime/executor/helps"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/thinking"
	_ "github.com/router-for-me/CLIProxyAPI/v8/internal/translator/claude/gemini"
	_ "github.com/router-for-me/CLIProxyAPI/v8/internal/translator/claude/openai/chat-completions"
	_ "github.com/router-for-me/CLIProxyAPI/v8/internal/translator/claude/openai/responses"
	_ "github.com/router-for-me/CLIProxyAPI/v8/internal/translator/codex/claude"
	_ "github.com/router-for-me/CLIProxyAPI/v8/internal/translator/codex/gemini"
	_ "github.com/router-for-me/CLIProxyAPI/v8/internal/translator/codex/openai/chat-completions"
	_ "github.com/router-for-me/CLIProxyAPI/v8/internal/translator/codex/openai/responses"
	_ "github.com/router-for-me/CLIProxyAPI/v8/internal/translator/openai/claude"
	_ "github.com/router-for-me/CLIProxyAPI/v8/internal/translator/openai/gemini"
	_ "github.com/router-for-me/CLIProxyAPI/v8/internal/translator/openai/openai/chat-completions"
	_ "github.com/router-for-me/CLIProxyAPI/v8/internal/translator/openai/openai/responses"
	coreauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	x "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/usage"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginabi"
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
	return model, req.Copilot != nil || wire == translator.FormatOpenAIDecisions || wire == translator.FormatOpenAIResponse && (model == "grok-4.6" || model == "grok-4.7")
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
	var stored copilotAuth
	var err error
	var account *copilot.Catalog
	var token string
	home := req.Copilot != nil && req.Copilot.Home
	if home {
		account, token, err = homeCatalog(req.Copilot, req.AuthID, model, req.AuthMetadata)
		if err != nil {
			return nil, err
		}
		stored = copilotAuth{GitHubToken: sessionDigest([]string{req.Copilot.BaseURL, token})}
	} else {
		stored, err = parseStoredAuth(req.StorageJSON)
	}
	if err != nil {
		return nil, newPluginCallError("invalid_auth", "Copilot credential is invalid", 401, false)
	}
	exec, err := r.registerExecution(req, stored, true)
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
	wire := normalizePluginFormat(req.Format)
	fusion := copilot.ModelTier(model) != ""
	transport := engineTransport{caller: r.caller, callback: req.HostCallbackID, cfg: cfg, exec: exec}
	if home {
		transport.cfg.CopilotAPIEndpoint = req.Copilot.BaseURL
		transport.homeOrigin = strings.TrimRight(req.Copilot.BaseURL, "/")
		ctx = kvstore.WithHomeKVClient(ctx, r.homeKVClient(req.HostCallbackID))
	} else {
		catalog, err := r.nativeCatalog(stored.forCatalog(req.AuthID, req.AuthIndex), req.HostCallbackID, cfg)
		if err != nil {
			return nil, err
		}
		account = catalog.account.Active(time.Now())
		allowed := account.AllowsPublicModel(model)
		if fusion {
			allowed = account.HasTier(copilot.ModelTier(model)) && catalogAllowsEndpoint(catalog, model, copilot.Chat)
		} else if wire == translator.FormatOpenAIDecisions {
			allowed = catalogAllowsEndpoint(catalog, model, copilot.Decisions)
		} else if wire == translator.FormatOpenAIResponse && (model == "grok-4.6" || model == "grok-4.7") {
			allowed = catalogAllowsEndpoint(catalog, model, copilot.Responses)
		}
		if !allowed {
			return nil, newPluginCallError("unsupported_model", "Copilot model is unavailable for the selected account and protocol", 404, false)
		}
		state, err := r.cachedCopilotToken(stored, req.HostCallbackID, cfg, "")
		if err != nil {
			return nil, err
		}
		token = state.Token
		transport.accountToken = func(rejected string) (copilotTokenState, error) {
			return r.cachedCopilotToken(stored, req.HostCallbackID, cfg, rejected)
		}
	}
	ctx = context.WithValue(ctx, "cliproxy.roundtripper", http.RoundTripper(transport))
	meter := x.NewUsageAccumulator(usage.Detail{})
	ctx = helps.WithExecutionUsageSink(ctx, func(record usage.Record) { meter.Add(record.Detail) })
	authID := exec.replayAccount
	authBaseURL := sharedCopilotOrigin
	var registrationEpoch, credentialVersion uint64
	if home {
		authID = req.AuthID
		authBaseURL = strings.TrimRight(req.Copilot.BaseURL, "/")
		registrationEpoch = req.Copilot.RegistrationEpoch
		credentialVersion = req.Copilot.CredentialVersion
	}
	auth := &coreauth.Auth{
		ID:                authID,
		Index:             req.AuthIndex,
		Provider:          copilot.Provider,
		Status:            coreauth.StatusActive,
		RegistrationEpoch: registrationEpoch,
		CredentialVersion: credentialVersion,
		CopilotCatalog:    account,
		Metadata:          map[string]any{"access_token": token, "base_url": authBaseURL},
	}
	opts := x.Options{SourceFormat: wire, ResponseFormat: wire, OriginalRequest: req.Payload, Stream: req.Stream, Alt: req.Alt, Headers: req.Headers.Clone(), Metadata: maps.Clone(req.Metadata)}
	session := exec.identity.executionSessionID
	var policy runtimeexecutor.CopilotPhasePolicy
	if req.Copilot != nil {
		session = req.Copilot.SessionID
		opts.SourceFormat = normalizePluginFormat(req.SourceFormat)
		if len(req.OriginalRequest) > 0 {
			opts.OriginalRequest = req.OriginalRequest
		}
		if req.Copilot.PhasePolicy {
			policy = r.phaseCallback(req.HostCallbackID)
		}
	}
	bindEngineNamespace(&opts, req, session)
	exec.engine = exec.engine.WithPluginRequest(policy, session).WithPluginHome(home)
	executionModel := model
	if suffix, ok := strings.CutPrefix(req.Model, thinking.ParseSuffix(req.Model).ModelName); ok {
		executionModel += suffix
	}
	request := x.Request{Model: executionModel, Payload: req.Payload}
	if !fusion && opts.SourceFormat == translator.FormatOpenAIResponse {
		previous := ojson.GetBytesNoCopy(req.Payload, "previous_response_id").String()
		if previous != "" && !exec.engine.OwnsResponse(auth.ID, opts, previous) {
			return nil, newPluginCallError("invalid_request", copilotCannotResolvePrevious, http.StatusBadRequest, false)
		}
	}
	owner, err := exec.engine.ContinuationAuth(ctx, request, opts)
	if err != nil {
		return nil, engineFailure(err, meter.Snapshot())
	}
	if owner != "" && owner != auth.ID {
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
			switch code {
			case http.StatusBadRequest:
				// Return only fixed explanations. Upstream error text may contain request data.
				for _, why := range []string{
					"needs a user message or a known continuation",
					"unsupported Fusion request protocol",
					"unsupported request or response protocol",
					"payload rules cannot change",
					"invalid Responses input",
					"unknown response",
					"unsupported request format",
					"cannot identify the originating tool turn",
					"found conflicting originating turns",
					"tool turn token expired",
					"turn token expired",
					"cannot recover the full conversation on this route",
					"Decisions requires the non-streaming Decisions protocol",
				} {
					if strings.Contains(err.Error(), why) {
						mapped = newPluginCallError("invalid_request", "Copilot: "+why, code, false)
						break
					}
				}
			case http.StatusConflict:
				if strings.Contains(err.Error(), "the original tool-result reply is no longer available for replay") {
					mapped = newPluginCallError("continuation_conflict", "Copilot: the original tool-result reply is no longer available for replay", code, false)
				}
			case http.StatusServiceUnavailable:
				if strings.Contains(err.Error(), "continuation state is temporarily unavailable") {
					mapped = newPluginCallError("continuation_unavailable", "Copilot: continuation state is temporarily unavailable", code, false)
				}
			}
		}
		callErr = mapped.(*pluginCallError)
	}
	if coreauth.IsRequestStopError(err) {
		stopped := *callErr
		stopped.code, stopped.retryable = pluginabi.ErrorCodeRequestStop, false
		callErr = &stopped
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
