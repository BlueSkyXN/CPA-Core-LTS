package main

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"time"

	"github.com/router-for-me/CLIProxyAPI/v8/internal/auth/copilot"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/kvstore"
	runtimeexecutor "github.com/router-for-me/CLIProxyAPI/v8/internal/runtime/executor"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/thinking"
	x "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/usage"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginabi"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginapi"
)

type hostCopilotKVClient struct {
	caller   hostCaller
	callback string
}

var errHostCopilotKVUnavailable = errors.New("copilot home kv unavailable")
var errHostCopilotKVUnsupported = errors.New("unsupported copilot home kv operation")

func (r *pluginRuntime) homeKVClient(callback string) kvstore.KVClient {
	return hostCopilotKVClient{caller: r.caller, callback: callback}
}

func (c hostCopilotKVClient) call(ctx context.Context, req pluginapi.CopilotKVRequest) (pluginapi.CopilotKVResponse, error) {
	if ctx != nil {
		if err := ctx.Err(); err != nil {
			return pluginapi.CopilotKVResponse{}, err
		}
	}
	if c.caller == nil || strings.TrimSpace(c.callback) == "" {
		return pluginapi.CopilotKVResponse{}, errHostCopilotKVUnavailable
	}
	req.HostCallbackID = c.callback
	raw, err := c.caller.Call(pluginabi.MethodHostCopilotKV, req)
	if err != nil {
		return pluginapi.CopilotKVResponse{}, err
	}
	var resp pluginapi.CopilotKVResponse
	if errUnmarshal := json.Unmarshal(raw, &resp); errUnmarshal != nil {
		return pluginapi.CopilotKVResponse{}, errHostCopilotKVUnavailable
	}
	if !resp.Active || resp.Unavailable {
		return resp, errHostCopilotKVUnavailable
	}
	return resp, nil
}

func (c hostCopilotKVClient) KVGet(ctx context.Context, key string) ([]byte, bool, error) {
	resp, err := c.call(ctx, pluginapi.CopilotKVRequest{Op: pluginapi.CopilotKVOpGet, Key: key})
	if err != nil {
		return nil, false, err
	}
	return resp.Value, resp.Found, nil
}

func (c hostCopilotKVClient) KVSet(ctx context.Context, key string, value []byte, opts kvstore.KVSetOptions) (bool, error) {
	px := opts.PX
	if px <= 0 && opts.EX > 0 {
		px = opts.EX
	}
	resp, err := c.call(ctx, pluginapi.CopilotKVRequest{
		Op:    pluginapi.CopilotKVOpSet,
		Key:   key,
		Value: value,
		NX:    opts.NX,
		PXMs:  kvstore.DurationCeil(px, time.Millisecond),
	})
	if err != nil {
		return false, err
	}
	return resp.OK, nil
}

func (c hostCopilotKVClient) KVCompareAndSwap(ctx context.Context, key string, expected []byte, expectedExists bool, value []byte, ttl time.Duration) (bool, error) {
	resp, err := c.call(ctx, pluginapi.CopilotKVRequest{
		Op:             pluginapi.CopilotKVOpCAS,
		Key:            key,
		Expected:       expected,
		ExpectedExists: expectedExists,
		Value:          value,
		TTLMs:          kvstore.DurationCeil(ttl, time.Millisecond),
	})
	if err != nil {
		return false, err
	}
	return resp.OK, nil
}

func (hostCopilotKVClient) KVSetNX(context.Context, string, []byte, time.Duration) (bool, error) {
	return false, errHostCopilotKVUnsupported
}
func (hostCopilotKVClient) KVDel(context.Context, ...string) (int64, error) {
	return 0, errHostCopilotKVUnsupported
}
func (hostCopilotKVClient) KVExpire(context.Context, string, time.Duration) (bool, error) {
	return false, errHostCopilotKVUnsupported
}
func (hostCopilotKVClient) KVTTL(context.Context, string) (time.Duration, bool, error) {
	return 0, false, errHostCopilotKVUnsupported
}
func (hostCopilotKVClient) KVIncrBy(context.Context, string, int64) (int64, error) {
	return 0, errHostCopilotKVUnsupported
}
func (hostCopilotKVClient) KVMGet(context.Context, ...string) ([][]byte, []bool, error) {
	return nil, nil, errHostCopilotKVUnsupported
}
func (hostCopilotKVClient) KVMSet(context.Context, map[string][]byte) error {
	return errHostCopilotKVUnsupported
}

func (r *pluginRuntime) continuationOwner(refs pluginapi.CopilotContinuationRequest) (pluginapi.CopilotContinuationResponse, error) {
	r.mu.Lock()
	if !r.accepting || (refs.SessionID == "" && refs.CallerScope == "") {
		r.mu.Unlock()
		return pluginapi.CopilotContinuationResponse{}, nil
	}
	engine := r.engine
	if engine == nil && refs.Home {
		engine = runtimeexecutor.NewCopilotPluginExecutor()
		r.engine = engine
	}
	r.mu.Unlock()
	if engine == nil {
		return pluginapi.CopilotContinuationResponse{}, nil
	}
	caller := sessionDigest([]string{refs.CallerScope, refs.WorkspaceIdentity, refs.SessionID})
	if refs.Home {
		if strings.TrimSpace(refs.HostCallbackID) == "" || r.caller == nil {
			return pluginapi.CopilotContinuationResponse{}, newPluginCallError(pluginabi.ErrorCodeRequestStop, "Copilot: continuation state is temporarily unavailable", http.StatusServiceUnavailable, false)
		}
		ctx := kvstore.WithHomeKVClient(context.Background(), r.homeKVClient(refs.HostCallbackID))
		owner, err := engine.PluginContinuationOwnerContext(ctx, caller, refs.SessionID, &refs, true)
		if err != nil {
			return pluginapi.CopilotContinuationResponse{}, engineFailure(err, usage.Detail{})
		}
		return pluginapi.CopilotContinuationResponse{AuthID: owner}, nil
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if !r.accepting || r.engine != engine {
		return pluginapi.CopilotContinuationResponse{}, nil
	}
	owner := engine.PluginContinuationOwner(caller, refs.SessionID, &refs)
	if owner != "" {
		for _, s := range r.engineSessions {
			if s.owner == owner && s.identity.callerScope == refs.CallerScope && s.identity.workspaceIdentity == refs.WorkspaceIdentity && time.Since(s.lastUsed) < time.Hour {
				return pluginapi.CopilotContinuationResponse{AuthID: s.identity.authID}, nil
			}
		}
	}
	return pluginapi.CopilotContinuationResponse{}, nil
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
