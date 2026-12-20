package pluginhost

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"time"

	"github.com/MoeForge/moego/ojson"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/auth/copilot"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/kvstore"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/registry"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/runtime/executor/helps"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/thinking"
	coreauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	x "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/usage"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginapi"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/translator"
)

func (a *executorAdapter) hasCopilotEngine() bool {
	// Discovery strips valid -v<version> suffixes. Keep the actual file ID
	// for ownership, configuration, Home grants and usage attribution.
	return a != nil && (a.pluginID == "cpa-provider-copilot" || a.pluginID == "copilot") &&
		a.provider == copilot.Provider && a.copilotV1 != nil
}

func (a *executorAdapter) copilotHome(ctx context.Context, auth *coreauth.Auth) bool {
	return a.hasCopilotEngine() && auth != nil && auth.Provider == copilot.Provider && (a.homeAuthProvider == copilot.Provider || usage.HomeSelectionFromContext(ctx) != nil)
}

func (a *executorAdapter) copilotHomeLookup(ctx context.Context) bool {
	if !a.hasCopilotEngine() {
		return false
	}
	if a.homeAuthProvider == copilot.Provider || usage.HomeSelectionFromContext(ctx) != nil {
		return true
	}
	cfg := a.host.currentRuntimeConfig()
	return cfg != nil && cfg.Home.Enabled
}

func (a *executorAdapter) useCopilotEngine(ctx context.Context, auth *coreauth.Auth, name string, wire translator.Format, count bool) bool {
	if !a.hasCopilotEngine() || auth == nil {
		return false
	}
	model := strings.TrimPrefix(thinking.ParseSuffix(name).ModelName, copilot.ModelPrefix)
	return count || a.copilotHome(ctx, auth) || copilot.ModelTier(copilot.ModelPrefix+model) != "" || wire == translator.FormatOpenAIDecisions || wire == translator.FormatOpenAIResponse && (model == "grok-4.6" || model == "grok-4.7")
}

func copilotSession(headers http.Header, payload []byte, metadata map[string]any) string {
	if id := coreauth.ExplicitRequestSessionID(headers, payload, metadata); id != "" {
		return id
	}
	return executorExecutionSessionID(metadata)
}

func (a *executorAdapter) ContinuationAuth(ctx context.Context, req x.Request, opts x.Options) (id string, err error) {
	if !a.hasCopilotEngine() || a.host.isPluginFused(a.pluginID) || !a.host.pluginIdentityCurrent(a.pluginID, a.path, a.version) {
		return "", nil
	}
	defer func() {
		if recovered := recover(); recovered != nil {
			a.fuseCurrentPlugin("Executor.CopilotContinuationOwner", recovered)
			id = ""
			err = nil
		}
	}()
	refs := helps.CopilotContinuationRefs(req, opts)
	if refs == nil {
		return "", nil
	}
	meta := mergeExecutorMetadata(req.Metadata, opts.Metadata)
	refs.Model = req.Model
	refs.CallerScope = executorMetadataID(meta, x.CallerScopeMetadataKey)
	refs.WorkspaceIdentity = executorMetadataID(meta, x.WorkspaceIdentityMetadataKey)
	refs.SessionID = copilotSession(opts.Headers, req.Payload, meta)
	if refs.CallerScope == "" && refs.SessionID == "" {
		return "", nil
	}
	if a.copilotHomeLookup(ctx) {
		refs.Home = true
		ctx = context.WithValue(ctx, copilotHomeKVKey{}, true)
	}
	owner, errOwner := a.copilotV1.CopilotContinuationOwner(ctx, *refs)
	if errOwner != nil {
		if refs.Home {
			return "", errOwner
		}
		return "", nil
	}
	return owner.AuthID, nil
}

func (a *executorAdapter) copilotDispatch(auth *coreauth.Auth, req x.Request) *pluginapi.CopilotExecutionContext {
	base, _ := auth.Metadata["base_url"].(string)
	base = strings.TrimRight(base, "/")
	state := &pluginapi.CopilotExecutionContext{
		Home:              true,
		BaseURL:           base,
		RegistrationEpoch: auth.RegistrationEpoch,
		CredentialVersion: auth.CredentialVersion,
	}
	now := time.Now()
	token, _ := auth.Metadata["access_token"].(string)
	if !copilot.TrustedAPI(base) || !auth.HasValidAccessToken(now) || token == auth.RejectedAccessToken {
		return state
	}
	name := thinking.ParseSuffix(req.Model).ModelName
	model := strings.TrimPrefix(name, copilot.ModelPrefix)
	name = copilot.ModelPrefix + model
	catalog := auth.CopilotCatalog
	if catalog == nil && copilot.ModelTier(name) == "" {
		// Older Home dispatches grant exactly one concrete model with its selected protocol.
		info, _ := coreauth.ResolvedModelInfo(req)
		route, ok := copilot.PluginRoute(model, info)
		if !ok {
			route, ok = catalog.HomeRoute(model, info)
		}
		if ok {
			catalog = copilot.NewCatalog([]copilot.Model{{ID: model, Endpoints: []string{route.Endpoint}, DefaultEffort: route.DefaultEffort}}, now)
		}
	}
	if snap := catalog.SnapshotForDispatch(auth.ID, base, name, now); snap != nil {
		state.Catalog, _ = json.Marshal(snap)
	}
	return state
}

type copilotPhaseKey struct{}
type copilotHomeKVKey struct{}
type copilotPhaseBinding struct {
	cfg                               *config.Config
	auth                              *coreauth.Auth
	requested, selected, source, path string
	headers                           http.Header
	home                              bool
	count                             bool
}

func (a *executorAdapter) bindCopilotExecution(ctx context.Context, auth *coreauth.Auth, call preparedExecutorCall, req *pluginapi.ExecutorRequest) context.Context {
	if !call.copilotEngine {
		return ctx
	}
	// Only host-prepared summaries may skip the virtual model planner.
	delete(req.Metadata, copilot.HostSummaryMetadataKey)
	if ctx != nil && ctx.Value(copilotSummaryKey{}) == true {
		if req.Metadata == nil {
			req.Metadata = make(map[string]any)
		}
		// An older engine does not know the marker. Keep the compact route
		// explicit so it rejects this call before planning or generating.
		req.Alt = "responses/compact"
		req.Metadata[copilot.HostSummaryMetadataKey] = true
	}
	state := &pluginapi.CopilotExecutionContext{}
	if a.copilotHome(ctx, auth) {
		state = a.copilotDispatch(auth, call.req)
		req.StorageJSON = nil
		req.AuthMetadata = map[string]any{"access_token": auth.Metadata["access_token"]}
		ctx = context.WithValue(ctx, copilotHomeKVKey{}, true)
	}
	state.SessionID = copilotSession(req.Headers, req.Payload, req.Metadata)
	req.Copilot = state
	cfg := a.host.currentRuntimeConfig()
	if cfg == nil {
		return ctx
	}
	p := &cfg.Payload
	if len(p.Default)+len(p.DefaultRaw)+len(p.Override)+len(p.OverrideRaw)+len(p.Replace)+len(p.Filter) == 0 {
		return ctx
	}
	state.PhasePolicy = true
	selected := strings.TrimPrefix(thinking.ParseSuffix(req.Model).ModelName, copilot.ModelPrefix)
	return context.WithValue(ctx, copilotPhaseKey{}, copilotPhaseBinding{cfg: cfg, auth: auth, selected: selected, requested: helps.PayloadRequestedModel(call.opts, req.Model), source: call.inputRequested.String(), path: helps.PayloadRequestPath(call.opts), headers: req.Headers, home: state.Home, count: call.copilotCount})
}

func (p copilotPhaseBinding) allows(model string) bool {
	if model == p.selected {
		return true
	}
	if copilot.ModelTier(copilot.ModelPrefix+p.selected) == "" {
		return false
	}
	if p.home {
		return p.auth.ActiveCopilotCatalog(time.Now()).AllowsPublicModel(model)
	}
	for _, info := range registry.GetGlobalRegistry().GetModelsForClient(p.auth.ID) {
		source := info.SourceModelID
		if source == "" {
			source = info.ID
		}
		if strings.TrimPrefix(source, copilot.ModelPrefix) == model {
			return true
		}
	}
	return false
}

func (h *Host) callCopilotPhase(ctx context.Context, raw []byte) ([]byte, error) {
	var req pluginapi.CopilotPhaseRequest
	if err := json.Unmarshal(raw, &req); err != nil {
		return nil, errors.New("invalid Copilot phase request")
	}
	target, _, ok, err := h.resolveOwnedCallbackContext(ctx, req.HostCallbackID)
	if err != nil || !ok || target.Err() != nil {
		return nil, errors.New("Copilot phase context is unavailable")
	}
	binding, bound := target.Value(copilotPhaseKey{}).(copilotPhaseBinding)
	if !bound {
		return nil, errors.New("Copilot phase policy is unavailable")
	}
	source := req.SourceProtocol
	if source != binding.source && !(copilot.ModelTier(copilot.ModelPrefix+binding.selected) != "" && req.Protocol != copilot.Provider && source == translator.FormatOpenAI.String()) {
		return nil, errors.New("invalid Copilot phase source protocol")
	}
	model := strings.TrimPrefix(req.Model, copilot.ModelPrefix)
	var sources []string
	switch req.Protocol {
	case copilot.Provider:
		if req.Model != copilot.ModelPrefix+binding.selected || copilot.ModelTier(req.Model) == "" {
			return nil, errors.New("invalid Copilot planner phase")
		}
	case translator.FormatOpenAI.String(), translator.FormatOpenAIResponse.String(), translator.FormatClaude.String(), translator.FormatOpenAIDecisions.String():
		if !binding.allows(model) {
			// Cold Fusion counting may use a protocol-specific estimator without a physical grant.
			if binding.count && copilot.ModelTier(copilot.ModelPrefix+binding.selected) != "" && (model == "gpt-4.1" || model == "claude-sonnet-5" || model == "gpt-5.1-codex") {
				return marshalRPCResult(pluginapi.CopilotPhaseResponse{})
			}
			return nil, errors.New("Copilot phase model is outside the selected account")
		}
		sources = []string{copilot.ModelPrefix + binding.selected}
	default:
		return nil, errors.New("invalid Copilot phase protocol")
	}
	var result pluginapi.CopilotPhaseResponse
	if len(req.Fields) > 0 {
		result.MayWrite = helps.CopilotPayloadMayWrite(binding.cfg, req.Model, binding.requested, source, req.Protocol, binding.headers, sources, req.Fields...)
	} else {
		doc := ojson.NewDoc(req.Payload)
		var resolveToolName func(string) string
		if req.Protocol == translator.FormatOpenAIResponse.String() && len(req.GrokToolNames) > 0 {
			resolveToolName = func(wire string) string {
				if name := req.GrokToolNames[wire]; name != "" {
					return name
				}
				return wire
			}
		}
		helps.ApplyPayloadConfigWithRequestDocSourceModels(binding.cfg, copilot.Provider, req.Model, req.Protocol, source, "", doc, req.Original, binding.requested, binding.path, binding.headers, binding.auth.AuthKind(), sources, resolveToolName)
		if out := doc.Bytes(); !bytes.Equal(out, req.Payload) {
			result.Payload = out
		}
	}
	return marshalRPCResult(result)
}

const (
	copilotHomeKVPrefix    = "copilot:fusion:v1:"
	copilotHomeKVMaxKeyLen = 256
	copilotHomeKVMaxBytes  = 36 << 20
	copilotHomeKVMaxTTL    = 24 * time.Hour
)

func validCopilotHomeKVKey(key string) bool {
	if len(key) <= len(copilotHomeKVPrefix) || len(key) > copilotHomeKVMaxKeyLen || !strings.HasPrefix(key, copilotHomeKVPrefix) {
		return false
	}
	for i := 0; i < len(key); i++ {
		if key[i] <= 0x20 || key[i] == 0x7f {
			return false
		}
	}
	return true
}

func (h *Host) callCopilotKV(ctx context.Context, raw []byte) ([]byte, error) {
	var req pluginapi.CopilotKVRequest
	if err := json.Unmarshal(raw, &req); err != nil {
		return nil, errors.New("invalid Copilot KV request")
	}
	target, _, ok, err := h.resolveOwnedCallbackContext(ctx, req.HostCallbackID)
	if err != nil || !ok {
		return nil, errors.New("Copilot KV context is unavailable")
	}
	if allowed, _ := target.Value(copilotHomeKVKey{}).(bool); !allowed {
		return nil, errors.New("Copilot Home KV access is not enabled for this request")
	}
	if target.Err() != nil {
		return nil, target.Err()
	}
	if !validCopilotHomeKVKey(req.Key) {
		return nil, errors.New("invalid Copilot Home KV key")
	}
	if len(req.Value) > copilotHomeKVMaxBytes || len(req.Expected) > copilotHomeKVMaxBytes {
		return nil, errors.New("Copilot Home KV value exceeds limit")
	}
	var ttl time.Duration
	switch req.Op {
	case pluginapi.CopilotKVOpGet:
	case pluginapi.CopilotKVOpSet:
		ttl = time.Duration(req.PXMs) * time.Millisecond
		if req.PXMs <= 0 || ttl <= 0 || ttl > copilotHomeKVMaxTTL {
			return nil, errors.New("invalid Copilot Home KV TTL")
		}
	case pluginapi.CopilotKVOpCAS:
		ttl = time.Duration(req.TTLMs) * time.Millisecond
		if req.TTLMs <= 0 || ttl <= 0 || ttl > copilotHomeKVMaxTTL {
			return nil, errors.New("invalid Copilot Home KV CAS TTL")
		}
	default:
		return nil, errors.New("unsupported Copilot Home KV operation")
	}
	client, active, errHome := kvstore.CurrentHomeKVClient()
	if !active || client == nil || errHome != nil {
		return marshalRPCResult(pluginapi.CopilotKVResponse{Active: active, Unavailable: true})
	}
	switch req.Op {
	case pluginapi.CopilotKVOpGet:
		value, found, errGet := client.KVGet(target, req.Key)
		if errGet != nil {
			return marshalRPCResult(pluginapi.CopilotKVResponse{Active: true, Unavailable: true})
		}
		return marshalRPCResult(pluginapi.CopilotKVResponse{Active: true, Value: value, Found: found})
	case pluginapi.CopilotKVOpSet:
		written, errSet := client.KVSet(target, req.Key, req.Value, kvstore.KVSetOptions{NX: req.NX, PX: ttl})
		if errSet != nil {
			return marshalRPCResult(pluginapi.CopilotKVResponse{Active: true, Unavailable: true})
		}
		return marshalRPCResult(pluginapi.CopilotKVResponse{Active: true, OK: written})
	case pluginapi.CopilotKVOpCAS:
		swapped, errCAS := client.KVCompareAndSwap(target, req.Key, req.Expected, req.ExpectedExists, req.Value, ttl)
		if errCAS != nil {
			return marshalRPCResult(pluginapi.CopilotKVResponse{Active: true, Unavailable: true})
		}
		return marshalRPCResult(pluginapi.CopilotKVResponse{Active: true, OK: swapped})
	default:
		return nil, errors.New("unsupported Copilot Home KV operation")
	}
}
