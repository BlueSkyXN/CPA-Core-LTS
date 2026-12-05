package main

import (
	"encoding/json"
	"net/http"
	"strings"
	"time"

	"github.com/router-for-me/CLIProxyAPI/v8/internal/auth/copilot"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/thinking"
	x "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginabi"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginapi"
)

func (r *pluginRuntime) continuationOwner(refs pluginapi.CopilotContinuationRequest) pluginapi.CopilotContinuationResponse {
	r.mu.Lock()
	defer r.mu.Unlock()
	if !r.accepting || r.engine == nil || (refs.SessionID == "" && refs.CallerScope == "") {
		return pluginapi.CopilotContinuationResponse{}
	}
	caller := sessionDigest([]string{refs.CallerScope, refs.WorkspaceIdentity, refs.SessionID})
	owner := r.engine.PluginContinuationOwner(caller, refs.SessionID, &refs)
	if owner != "" {
		for _, s := range r.engineSessions {
			if s.owner == owner && s.identity.callerScope == refs.CallerScope && s.identity.workspaceIdentity == refs.WorkspaceIdentity && time.Since(s.lastUsed) < time.Hour {
				return pluginapi.CopilotContinuationResponse{AuthID: s.identity.authID}
			}
		}
	}
	return pluginapi.CopilotContinuationResponse{}
}

func (r *pluginRuntime) phaseCallback(callback string) func(pluginapi.CopilotPhaseRequest) (pluginapi.CopilotPhaseResponse, error) {
	return func(req pluginapi.CopilotPhaseRequest) (pluginapi.CopilotPhaseResponse, error) {
		req.HostCallbackID = callback
		raw, err := r.caller.Call(pluginabi.MethodHostCopilotPhase, req)
		var result pluginapi.CopilotPhaseResponse
		if err != nil || json.Unmarshal(raw, &result) != nil {
			return result, newPluginCallError("copilot_phase_policy", "Copilot phase policy is unavailable", http.StatusServiceUnavailable, false)
		}
		return result, nil
	}
}

func homeCatalog(state *pluginapi.CopilotExecutionContext, authID, model string, metadata map[string]any) (*copilot.Catalog, string, error) {
	token, _ := metadata["access_token"].(string)
	if token == "" || !copilot.TrustedAPI(state.BaseURL) {
		return nil, "", newPluginCallError("invalid_auth", "Home returned an unusable Copilot credential", http.StatusUnauthorized, false)
	}
	var snapshot copilot.CatalogSnapshot
	if json.Unmarshal(state.Catalog, &snapshot) == nil {
		name := copilot.ModelPrefix + strings.TrimPrefix(thinking.ParseSuffix(model).ModelName, copilot.ModelPrefix)
		if catalog := snapshot.Restore(authID, state.BaseURL, name, time.Now()); catalog != nil {
			return catalog, token, nil
		}
	}
	return nil, "", newPluginCallError("unsupported_model", "Home Copilot model grant is unavailable or expired", http.StatusNotFound, false)
}

func (r *pluginRuntime) countTokens(req rpcExecutorRequest) (pluginapi.ExecutorResponse, error) {
	model, _ := engineModel(req)
	call, err := r.prepareEngine(req, model)
	if err != nil {
		return pluginapi.ExecutorResponse{}, err
	}
	defer call.cancel()
	defer r.releaseNative(call.exec)
	res, err := call.exec.engine.CountTokens(call.ctx, call.auth, call.request, call.opts)
	if err != nil {
		return pluginapi.ExecutorResponse{}, engineFailure(err, call.meter.Snapshot())
	}
	return pluginapi.ExecutorResponse{Headers: res.Headers, Payload: res.Payload}, nil
}

func bindEngineNamespace(opts *x.Options, req rpcExecutorRequest, session string) {
	if opts.Metadata == nil {
		opts.Metadata = make(map[string]any)
	}
	scope := sessionDigest([]string{req.CallerScope, req.WorkspaceIdentity, session})
	opts.Metadata[x.CallerScopeMetadataKey] = scope
	opts.Metadata[x.ExecutionSessionMetadataKey] = scope
}
