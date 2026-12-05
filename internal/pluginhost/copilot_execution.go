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
	return a != nil && a.pluginID == copilot.Provider && a.provider == copilot.Provider && a.copilotV1 != nil
}

func (a *executorAdapter) copilotHome(ctx context.Context, auth *coreauth.Auth) bool {
	return a.hasCopilotEngine() && auth != nil && auth.Provider == copilot.Provider && (a.homeAuthProvider == copilot.Provider || usage.HomeSelectionFromContext(ctx) != nil)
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

func (a *executorAdapter) ContinuationAuthContext(ctx context.Context, req x.Request, opts x.Options) (id string) {
	if !a.hasCopilotEngine() || a.host.isPluginFused(a.pluginID) || !a.host.pluginIdentityCurrent(a.pluginID, a.path, a.version) {
		return ""
	}
	defer func() {
		if recovered := recover(); recovered != nil {
			a.fuseCurrentPlugin("Executor.CopilotContinuationOwner", recovered)
			id = ""
		}
	}()
	refs := helps.CopilotContinuationRefs(req, opts)
	if refs == nil {
		return ""
	}
	meta := mergeExecutorMetadata(req.Metadata, opts.Metadata)
	refs.Model = req.Model
	refs.CallerScope = executorMetadataID(meta, x.CallerScopeMetadataKey)
	refs.WorkspaceIdentity = executorMetadataID(meta, x.WorkspaceIdentityMetadataKey)
	refs.SessionID = copilotSession(opts.Headers, req.Payload, meta)
	if refs.CallerScope == "" && refs.SessionID == "" {
		return ""
	}
	owner, err := a.copilotV1.CopilotContinuationOwner(ctx, *refs)
	if err != nil {
		return ""
	}
	return owner.AuthID
}

func (a *executorAdapter) copilotDispatch(auth *coreauth.Auth, req x.Request) *pluginapi.CopilotExecutionContext {
	base, _ := auth.Metadata["base_url"].(string)
	base = strings.TrimRight(base, "/")
	state := &pluginapi.CopilotExecutionContext{Home: true, BaseURL: base}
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
	state := &pluginapi.CopilotExecutionContext{}
	if a.copilotHome(ctx, auth) {
		state = a.copilotDispatch(auth, call.req)
		req.StorageJSON = nil
		req.AuthMetadata = map[string]any{"access_token": auth.Metadata["access_token"]}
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
		helps.ApplyPayloadConfigWithRequestDocSourceModels(binding.cfg, req.Model, req.Protocol, source, "", doc, req.Original, binding.requested, binding.path, binding.headers, []string{binding.auth.AuthKind()}, sources)
		if out := doc.Bytes(); !bytes.Equal(out, req.Payload) {
			result.Payload = out
		}
	}
	return marshalRPCResult(result)
}
