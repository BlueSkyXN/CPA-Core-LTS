package pluginhost

import (
	"bytes"
	"context"

	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"net/http"
	"sort"
	"strconv"
	"strings"

	"github.com/MoeForge/moego/json"
	"github.com/MoeForge/moego/ojson"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/auth/copilot"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/clienterror"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/homeplugins"
	internallogging "github.com/router-for-me/CLIProxyAPI/v8/internal/logging"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/registry"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/runtime/executor/helps"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/thinking"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/translator/common"
	coreauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	coreexecutor "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/usage"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginapi"
	sdktranslator "github.com/router-for-me/CLIProxyAPI/v8/sdk/translator"
	log "github.com/sirupsen/logrus"
	"gopkg.in/yaml.v3"
)

type executorManager interface {
	Executor(provider string) (coreauth.ProviderExecutor, bool)
	RegisterExecutor(coreauth.ProviderExecutor)
	UnregisterExecutor(provider string)
}

type executorRegistration struct {
	provider string
	adapter  *executorAdapter
}

func (h *Host) RegisterExecutors(manager executorManager, modelRegistry modelProviderRegistry) {
	if h == nil || manager == nil {
		return
	}

	snap := h.Snapshot()
	records := h.activeRecordsFromSnapshot(snap)
	registrations := h.snapshotModelRegistrations()
	selectedModels := make(map[string][]*registry.ModelInfo)
	providerModels := make(map[string][]*registry.ModelInfo)
	staticAppendProviderModels := make(map[string][]*registry.ModelInfo)
	claimedModels := make(map[string]struct{})
	claimedProviders := make(map[string]string)
	for _, registration := range registrations {
		if registration.hasExecutor {
			continue
		}
		appendModelsForProvider(providerModels, registration.provider, registration.models)
		appendModelsForProvider(staticAppendProviderModels, registration.provider, registration.models)
		// Reserve native catalog models before plugin arbitration, independently of
		// credential publication or exclusions. This preserves native priority without
		// publishing availability, which remains credential-bound.
		if h.providerHasNativeExecutor(manager, registration.provider) {
			for _, model := range registration.models {
				if model != nil {
					if modelID := strings.TrimSpace(model.ID); modelID != "" {
						claimedModels[modelID] = struct{}{}
					}
				}
			}
		}
	}
	for _, record := range records {
		executor := record.plugin.Capabilities.Executor
		if executor == nil || h.isPluginFused(record.id) {
			continue
		}
		provider, okProvider := h.executorProvider(record, executor)
		if !okProvider {
			continue
		}
		if !executorScopeAllowsStaticModels(record.plugin.Capabilities) {
			continue
		}
		registration := h.modelRegistration(record.id)
		if h.providerHasNativeExecutor(manager, provider) {
			appendModelsForProvider(providerModels, provider, registration.models)
			appendModelsForProvider(staticAppendProviderModels, provider, registration.models)
			continue
		}
		if len(registration.models) == 0 {
			continue
		}
		if owner := claimedProviders[provider]; owner != "" && owner != record.id {
			continue
		}
		for _, model := range registration.models {
			modelID := strings.TrimSpace(model.ID)
			if modelID == "" {
				continue
			}
			if _, claimed := claimedModels[modelID]; claimed {
				continue
			}
			if h.modelHasNativeExecutor(manager, modelRegistry, modelID) {
				continue
			}
			claimedModels[modelID] = struct{}{}
			claimedProviders[provider] = record.id
			selectedModels[record.id] = append(selectedModels[record.id], model)
		}
	}

	seenProviders := make(map[string]struct{})
	seenCatalogProviders := make(map[string]struct{})
	nextProviders := make(map[string]struct{})
	nextModelClients := make(map[string]struct{})
	executorRegistrations := make([]executorRegistration, 0)
	modelClientRegistrations := make([]modelClientRegistration, 0)
	for _, record := range records {
		executor := record.plugin.Capabilities.Executor
		if executor == nil || h.isPluginFused(record.id) {
			continue
		}

		allowsStatic := executorScopeAllowsStaticModels(record.plugin.Capabilities)
		registration := h.modelRegistration(record.id)
		if allowsStatic && len(registration.models) > 0 && len(selectedModels[record.id]) == 0 {
			continue
		}

		provider, okProvider := h.executorProvider(record, executor)
		if h.isPluginFused(record.id) {
			continue
		}
		if okProvider {
			if _, seenProvider := seenProviders[provider]; !seenProvider {
				seenProviders[provider] = struct{}{}
				if !h.providerHasNativeExecutor(manager, provider) {
					nextProviders[provider] = struct{}{}
					executorRegistrations = append(executorRegistrations, newExecutorAdapterRegistration(h, record, provider, executor))
					if allowsStatic {
						appendModelsForProvider(providerModels, provider, selectedModels[record.id])
						appendModelsForProvider(staticAppendProviderModels, provider, selectedModels[record.id])
						if len(selectedModels[record.id]) > 0 {
							clientID := pluginExecutorModelClientID(record.id, provider)
							modelClientRegistrations = append(modelClientRegistrations, modelClientRegistration{
								clientID: clientID,
								provider: provider,
								models:   selectedModels[record.id],
							})
							nextModelClients[clientID] = struct{}{}
						}
					}
				}
			}
		}
		if !allowsStatic {
			for _, reg := range h.pluginRegistrations(record.id) {
				if _, seenCatalog := seenCatalogProviders[reg.provider]; seenCatalog {
					continue
				}
				seenCatalogProviders[reg.provider] = struct{}{}
				appendModelsForProvider(providerModels, reg.provider, reg.models)
				if !reg.hasModelProvider {
					appendModelsForProvider(staticAppendProviderModels, reg.provider, reg.models)
				}
			}
		}
		for _, authID := range h.recordOAuthExecutorProviders(record) {
			if authID == "" || authID == provider {
				continue
			}
			if _, seenAuthProvider := seenProviders[authID]; seenAuthProvider {
				continue
			}
			seenProviders[authID] = struct{}{}
			if h.providerHasNativeExecutor(manager, authID) {
				continue
			}
			nextProviders[authID] = struct{}{}
			executorRegistrations = append(executorRegistrations, newExecutorAdapterRegistration(h, record, authID, executor))
		}
	}
	h.commitExecutorState(snap, manager, modelRegistry, providerModels, staticAppendProviderModels, executorRegistrations, nextProviders, modelClientRegistrations, nextModelClients)
}

func (h *Host) recordOAuthExecutorProviders(record capabilityRecord) []string {
	if h == nil || !executorScopeAllowsOAuthModels(record.plugin.Capabilities) || !hasRecordAuthProvider(record) {
		return nil
	}
	seen := make(map[string]struct{})
	var out []string
	appendProvider := func(raw string) {
		id := normalizeProviderID(raw)
		if id == "" {
			return
		}
		if _, exists := seen[id]; exists {
			return
		}
		seen[id] = struct{}{}
		out = append(out, id)
	}
	if authIDs, okAuthIDs := h.callRecordAuthProviderIdentifiers(record); okAuthIDs {
		for _, authID := range authIDs {
			appendProvider(authID)
		}
	}
	for _, prov := range recordAuthProviders(record) {
		if credIDs, okCredIDs := h.callAuthProviderCredentialProviders(record.id, prov); okCredIDs {
			for _, credID := range credIDs {
				appendProvider(credID)
			}
		}
	}
	return out
}

func pluginExecutorModelClientID(pluginID, provider string) string {
	return "plugin:" + pluginID + ":" + provider + ":executor"
}

func (h *Host) commitExecutorState(snap *Snapshot, manager executorManager, modelRegistry modelRegistry, providerModels, staticAppendProviderModels map[string][]*registry.ModelInfo, registrations []executorRegistration, nextProviders map[string]struct{}, modelClientRegistrations []modelClientRegistration, nextModelClients map[string]struct{}) {
	if h == nil || manager == nil {
		return
	}

	h.executorCommitMu.Lock()
	defer h.executorCommitMu.Unlock()

	h.mu.Lock()
	if h.Snapshot() != snap {
		h.mu.Unlock()
		return
	}

	h.providerModels = make(map[string][]*registryModelInfo, len(providerModels))
	for provider, models := range providerModels {
		h.providerModels[provider] = cloneRegistryModels(models)
	}
	h.staticAppendProviderModels = make(map[string][]*registryModelInfo, len(staticAppendProviderModels))
	for provider, models := range staticAppendProviderModels {
		h.staticAppendProviderModels[provider] = cloneRegistryModels(models)
	}

	staleProviders := make([]string, 0)
	for provider := range h.executorProviders {
		if _, okProvider := nextProviders[provider]; !okProvider {
			staleProviders = append(staleProviders, provider)
		}
	}
	h.executorProviders = nextProviders
	if nextModelClients == nil {
		nextModelClients = make(map[string]struct{})
	}
	staleModelClients := make([]string, 0)
	for clientID := range h.executorModelClientIDs {
		if _, okClient := nextModelClients[clientID]; !okClient {
			staleModelClients = append(staleModelClients, clientID)
		}
	}
	h.executorModelClientIDs = nextModelClients
	h.mu.Unlock()

	for _, registration := range registrations {
		if registration.adapter == nil || registration.provider == "" {
			continue
		}
		manager.RegisterExecutor(registration.adapter)
	}
	for _, provider := range staleProviders {
		existing, okExecutor := manager.Executor(provider)
		if !okExecutor || !h.ownsExecutor(existing) {
			continue
		}
		manager.UnregisterExecutor(provider)
	}

	if modelRegistry == nil {
		return
	}
	for _, registration := range modelClientRegistrations {
		modelRegistry.RegisterClient(registration.clientID, registration.provider, registration.models)
	}
	for _, clientID := range staleModelClients {
		modelRegistry.UnregisterClient(clientID)
	}
}

func newExecutorAdapterRegistration(h *Host, record capabilityRecord, provider string, executor pluginapi.ProviderExecutor) executorRegistration {
	return executorRegistration{
		provider: provider,
		adapter: &executorAdapter{
			host:              h,
			pluginID:          record.id,
			path:              record.path,
			version:           record.version,
			provider:          provider,
			executor:          executor,
			canceller:         record.plugin.Capabilities.ExecutionCanceller,
			sessionCloser:     record.plugin.Capabilities.ExecutionSessionCloser,
			readiness:         record.plugin.Capabilities.ProviderReadiness,
			copilotV1:         record.plugin.Capabilities.CopilotExecutionV1,
			inputFormats:      normalizeExecutorFormats(record.plugin.Capabilities.ExecutorInputFormats),
			outputFormats:     normalizeExecutorFormats(record.plugin.Capabilities.ExecutorOutputFormats),
			routeProtocols:    normalizeExecutorFormats(record.plugin.Capabilities.ExecutorRouteProtocols),
			usageExecutorType: helps.PluginExecutorType(record.id),
		},
	}
}

func (h *Host) snapshotModelRegistrations() []pluginModelRegistration {
	if h == nil {
		return nil
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.snapshotModelRegistrationsLocked()
}

func (h *Host) snapshotModelRegistrationsLocked() []pluginModelRegistration {
	if h == nil {
		return nil
	}
	pluginIDs := make([]string, 0, len(h.modelRegistrations)+len(h.pluginModelRegistrations))
	seenPlugins := make(map[string]struct{}, len(h.modelRegistrations)+len(h.pluginModelRegistrations))
	for pluginID := range h.modelRegistrations {
		seenPlugins[pluginID] = struct{}{}
		pluginIDs = append(pluginIDs, pluginID)
	}
	for pluginID := range h.pluginModelRegistrations {
		if _, exists := seenPlugins[pluginID]; !exists {
			seenPlugins[pluginID] = struct{}{}
			pluginIDs = append(pluginIDs, pluginID)
		}
	}
	sort.Strings(pluginIDs)

	registrations := make([]pluginModelRegistration, 0, len(pluginIDs))
	for _, pluginID := range pluginIDs {
		registrations = append(registrations, h.pluginRegistrationsLocked(pluginID)...)
	}
	sort.SliceStable(registrations, func(i, j int) bool {
		if registrations[i].priority == registrations[j].priority {
			return registrations[i].pluginID < registrations[j].pluginID
		}
		return registrations[i].priority > registrations[j].priority
	})
	return registrations
}

func (h *Host) pluginRegistrationsLocked(pluginID string) []pluginModelRegistration {
	regs := h.pluginModelRegistrations[pluginID]
	if len(regs) == 1 {
		if single, ok := h.modelRegistrations[pluginID]; ok && (single.pluginID != "" || single.provider != "" || len(single.models) > 0) {
			single.models = cloneRegistryModels(single.models)
			return []pluginModelRegistration{single}
		}
	}
	if len(regs) > 0 {
		out := make([]pluginModelRegistration, 0, len(regs))
		for _, reg := range regs {
			reg.models = cloneRegistryModels(reg.models)
			out = append(out, reg)
		}
		return out
	}
	if single, ok := h.modelRegistrations[pluginID]; ok && (single.pluginID != "" || single.provider != "" || len(single.models) > 0) {
		single.models = cloneRegistryModels(single.models)
		return []pluginModelRegistration{single}
	}
	return nil
}

func (h *Host) modelRegistration(pluginID string) pluginModelRegistration {
	if h == nil {
		return pluginModelRegistration{}
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	registration := h.modelRegistrations[pluginID]
	registration.models = cloneRegistryModels(registration.models)
	return registration
}

func (h *Host) pluginRegistrations(pluginID string) []pluginModelRegistration {
	if h == nil {
		return nil
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.pluginRegistrationsLocked(pluginID)
}

func (h *Host) executorProvider(record capabilityRecord, executor pluginapi.ProviderExecutor) (string, bool) {
	if h == nil || !h.recordCurrent(record) {
		return "", false
	}
	var provider string
	if executorScopeAllowsStaticModels(record.plugin.Capabilities) {
		provider = h.modelProvider(record.id)
	}
	if provider == "" {
		identifier, okIdentifier := h.callExecutorIdentifier(record.id, executor)
		if !okIdentifier {
			return "", false
		}
		provider = identifier
	}
	if provider == "" {
		provider = h.modelProvider(record.id)
	}
	provider = strings.ToLower(strings.TrimSpace(provider))
	return provider, provider != ""
}

func (h *Host) callExecutorIdentifier(pluginID string, executor pluginapi.ProviderExecutor) (provider string, ok bool) {
	if h == nil || executor == nil || h.isPluginFused(pluginID) {
		return "", false
	}
	defer func() {
		if recovered := recover(); recovered != nil {
			h.fusePlugin(pluginID, "Executor.Identifier", recovered)
			provider = ""
			ok = false
		}
	}()
	return executor.Identifier(), true
}

func (h *Host) providerHasNativeExecutor(manager executorManager, provider string) bool {
	if h == nil || manager == nil {
		return false
	}
	existing, okExecutor := manager.Executor(provider)
	return okExecutor && existing != nil && !h.ownsExecutor(existing)
}

func (h *Host) modelHasNativeExecutor(manager executorManager, modelRegistry modelProviderRegistry, modelID string) bool {
	if h == nil || manager == nil || modelRegistry == nil {
		return false
	}
	for _, provider := range modelRegistry.GetModelProviders(modelID) {
		if h.providerHasNativeExecutor(manager, provider) {
			return true
		}
	}
	return false
}

func appendModelsForProvider(out map[string][]*registry.ModelInfo, provider string, models []*registry.ModelInfo) {
	provider = strings.ToLower(strings.TrimSpace(provider))
	if provider == "" || len(models) == 0 {
		return
	}
	seen := make(map[string]struct{}, len(out[provider])+len(models))
	for _, model := range out[provider] {
		if model != nil && strings.TrimSpace(model.ID) != "" {
			seen[strings.TrimSpace(model.ID)] = struct{}{}
		}
	}
	for _, model := range models {
		if model == nil {
			continue
		}
		modelID := strings.TrimSpace(model.ID)
		if modelID == "" {
			continue
		}
		if _, exists := seen[modelID]; exists {
			continue
		}
		seen[modelID] = struct{}{}
		out[provider] = append(out[provider], cloneRegistryModels([]*registry.ModelInfo{model})...)
	}
}

func (h *Host) ModelsForProvider(provider string) []*registry.ModelInfo {
	if h == nil {
		return nil
	}
	provider = strings.ToLower(strings.TrimSpace(provider))
	if provider == "" {
		return nil
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	return cloneRegistryModels(h.providerModels[provider])
}

// StaticAppendModelsForProvider returns static plugin models eligible to be
// appended to credential registrations when per-auth ModelProvider did not handle them.
// OAuth-scoped ModelProvider executors keep their StaticModels catalog-only so
// unfiltered or unaliased static models are never appended onto credentials.
func (h *Host) StaticAppendModelsForProvider(provider string) []*registry.ModelInfo {
	if h == nil {
		return nil
	}
	provider = strings.ToLower(strings.TrimSpace(provider))
	if provider == "" {
		return nil
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	return cloneRegistryModels(h.staticAppendProviderModels[provider])
}

func (h *Host) HasExecutorCandidateProvider(provider string) bool {
	if h == nil {
		return false
	}
	provider = strings.ToLower(strings.TrimSpace(provider))
	if provider == "" {
		return false
	}
	for _, record := range h.activeRecords() {
		executor := record.plugin.Capabilities.Executor
		if executor == nil || h.isPluginFused(record.id) {
			continue
		}
		candidate, okCandidate := h.executorProvider(record, executor)
		if okCandidate && candidate == provider {
			return true
		}
		for _, authID := range h.recordOAuthExecutorProviders(record) {
			if authID == provider {
				return true
			}
		}
	}
	return false
}

// OwnsExecutor reports whether executor is an adapter managed by this host.
func (h *Host) OwnsExecutor(executor coreauth.ProviderExecutor) bool {
	return h.ownsExecutor(executor)
}

func (h *Host) ownsExecutor(executor coreauth.ProviderExecutor) bool {
	adapter, okAdapter := executor.(*executorAdapter)
	return okAdapter && adapter != nil && adapter.host == h
}

func (h *Host) modelProvider(pluginID string) string {
	if h == nil {
		return ""
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.modelProviders[pluginID]
}

func (h *Host) modelProvidersForPlugin(pluginID string) []string {
	if h == nil {
		return nil
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	list := h.modelProviderSets[pluginID]
	primary := strings.TrimSpace(h.modelProviders[pluginID])
	if len(list) == 1 && primary != "" {
		return []string{primary}
	}
	out := make([]string, 0, len(list)+1)
	seen := make(map[string]struct{}, len(list)+1)
	if primary != "" {
		seen[primary] = struct{}{}
		out = append(out, primary)
	}
	for _, item := range list {
		item = strings.TrimSpace(item)
		if item == "" {
			continue
		}
		if _, exists := seen[item]; exists {
			continue
		}
		seen[item] = struct{}{}
		out = append(out, item)
	}
	return out
}

type executorAdapter struct {
	host             *Host
	pluginID         string
	path             string
	version          string
	provider         string
	copilotV1        pluginapi.CopilotContinuationResolver
	homeAuthProvider string
	homePlugin       *loadedPlugin
	executor         pluginapi.ProviderExecutor
	canceller        pluginapi.ExecutionCanceller
	sessionCloser    pluginapi.ExecutionSessionCloser
	readiness        pluginapi.ProviderReadiness
	inputFormats     []sdktranslator.Format
	outputFormats    []sdktranslator.Format
	// routeProtocols are accepted only through a host route plan (see PlanRequestRoute).
	routeProtocols    []sdktranslator.Format
	usageExecutorType string
}

func (a *executorAdapter) Identifier() string {
	if a == nil {
		return ""
	}
	if a.homeAuthProvider != "" {
		return a.homeAuthProvider
	}
	return a.provider
}

func (a *executorAdapter) UsageExecutorType() string {
	if a == nil {
		return ""
	}
	if a.usageExecutorType != "" {
		return a.usageExecutorType
	}
	return helps.PluginExecutorType(a.pluginID)
}

type preparedExecutorCall struct {
	copilotEngine               bool
	copilotCount                bool
	req                         coreexecutor.Request
	opts                        coreexecutor.Options
	inputRequested              sdktranslator.Format
	requestedFormat             sdktranslator.Format
	inputFormat                 sdktranslator.Format
	outputFormat                sdktranslator.Format
	modelInfo                   *registry.ModelInfo
	zcodeReplay                 zcodeSearchReplay
	zcodeSignedReasoningHistory bool
}

func (a *executorAdapter) prepareExecutorCall(ctx context.Context, req coreexecutor.Request, opts coreexecutor.Options) (preparedExecutorCall, error) {
	return a.prepareExecutorCallForAuth(ctx, nil, req, opts)
}

func (a *executorAdapter) prepareExecutorCallForAuth(ctx context.Context, auth *coreauth.Auth, req coreexecutor.Request, opts coreexecutor.Options) (preparedExecutorCall, error) {
	return a.prepareExecutorCallForAuthMode(ctx, auth, req, opts, false)
}

// prepareExecutorCallForAuthMode prepares a plugin call; countTokens marks a
// token-count call, whose payload is never model-finalized (upstream contract:
// a Gemini count payload relies on the request model as its fallback).
func (a *executorAdapter) prepareExecutorCallForAuthMode(ctx context.Context, auth *coreauth.Auth, req coreexecutor.Request, opts coreexecutor.Options, countTokens bool) (preparedExecutorCall, error) {
	var runtimeCfg *config.Config
	if a.host != nil {
		runtimeCfg = a.host.currentRuntimeConfig()
	}
	inputRequested := executorInputFormat(req, opts)
	requestedFormat := executorRequestedFormat(req, opts)
	// A planned Copilot route speaks its protocol in both directions: the client
	// request is translated into it and the plugin reply is translated back.
	// The planned protocol never goes through the declared-format negotiation,
	// so a plugin that did not opt in keeps its negotiated Chat Completions.
	var inputFormat, outputFormat sdktranslator.Format
	plan, planned := copilotPluginRoutePlan(opts)
	planned = planned && a.acceptsRouteProtocol(plan.route.Format)
	if planned {
		inputFormat, outputFormat = plan.route.Format, plan.route.Format
	} else {
		var errInput, errOutput error
		if inputFormat, errInput = a.selectExecutorInputFormat(inputRequested); errInput != nil {
			return preparedExecutorCall{}, errInput
		}
		if outputFormat, errOutput = a.selectExecutorOutputFormat(requestedFormat, inputFormat); errOutput != nil {
			return preparedExecutorCall{}, errOutput
		}
	}
	if inputRequested == sdktranslator.FormatOpenAIResponse {
		if !countTokens && (a.hasCopilotEngine() || inputFormat != sdktranslator.FormatOpenAIResponse) {
			if errPrev := helps.RejectSyntheticCompactionPreviousResponseID(ctx, req.Payload); errPrev != nil {
				return preparedExecutorCall{}, errPrev
			}
		}
		if errExpand := a.expandResponsesCompactionCapsules(ctx, &req, &opts, inputFormat); errExpand != nil {
			return preparedExecutorCall{}, errExpand
		}
	}

	grant, local := homeplugins.ExecutorGrant(ctx)
	summary := a.hasCopilotEngine() && ctx != nil && ctx.Value(copilotSummaryKey{}) == true
	if !local && (summary || a.useCopilotEngine(ctx, auth, req.Model, outputFormat, countTokens)) {
		// The shared engine must see client evidence before translation and apply each phase's rules once.
		if countTokens || summary {
			outputFormat = requestedFormat
		}
		req.Format = outputFormat
		opts.SourceFormat = inputRequested
		opts.ResponseFormat = outputFormat
		return preparedExecutorCall{req: req, opts: opts, inputRequested: inputRequested, requestedFormat: requestedFormat, inputFormat: inputRequested, outputFormat: outputFormat, copilotEngine: true, copilotCount: countTokens}, nil
	}
	baseModel := strings.TrimSpace(req.Model)
	if local {
		baseModel = grant.Model
	}
	modelInfo := a.lookupPluginModelInfo(baseModel)
	if parsed := thinking.ParseSuffix(req.Model); !local && parsed.HasSuffix && modelInfo == nil {
		baseModel = strings.TrimSpace(parsed.ModelName)
		modelInfo = a.lookupPluginModelInfo(baseModel)
	}
	if baseModel == "" {
		baseModel = req.Model
	}
	if planned && plan.route.Info != nil {
		modelInfo = plan.route.Info
		if !local {
			baseModel = modelInfo.ID
		}
	}

	nativeReq := req
	nativeOpts := opts
	var updatesChanged bool
	translatedClaude := false
	var zcodeReplay zcodeSearchReplay
	if inputRequested != "" && inputRequested != inputFormat {
		if local {
			doc := ojson.NewDoc(req.Payload)
			if inner := doc.Get("request"); inputRequested == sdktranslator.FormatGemini && inner.IsObject() && !doc.Get("contents").Exists() {
				doc = ojson.NewDocString(inner.Raw)
			}
			setLocalExecutorBodyModel(doc, baseModel)
			req.Payload = doc.Bytes()
		}
		var envelope sdktranslator.RequestEnvelope
		var errEnvelope error
		envelope, modelInfo, translatedClaude, zcodeReplay, errEnvelope = a.prepareTranslatedExecutorEnvelope(
			ctx, runtimeCfg, auth, req, opts, inputRequested, inputFormat, baseModel, modelInfo,
		)
		if errEnvelope != nil {
			return preparedExecutorCall{}, errEnvelope
		}
		// Released Copilot Carbon plugins treat attribution labels as user
		// instructions and reject otherwise valid image-budget continuations.
		if inputRequested == sdktranslator.FormatOpenAIResponse && inputFormat == sdktranslator.FormatOpenAI &&
			a.isCopilotPlugin() &&
			strings.TrimPrefix(thinking.ParseSuffix(baseModel).ModelName, copilot.ModelPrefix) == "gemini-4-carbon" {
			ctx = context.WithValue(ctx, common.SeparateChatToolMediaKey{}, true)
		}
		var translated sdktranslator.RequestEnvelope
		if translators := executorTranslationRegistry(opts, inputRequested, inputFormat); translators != sdktranslator.Default() {
			translated = helps.TranslateCopilotResponsesEnvelope(ctx, translators, opts.Headers, runtimeCfg, inputRequested, envelope)
		} else {
			translated = helps.TranslateRequestEnvelopeWithCodexMultiAgentV2(ctx, opts.Headers, runtimeCfg, inputRequested, inputFormat, envelope)
		}
		if translated.Err != nil {
			return preparedExecutorCall{}, translated.Err
		}
		nativeReq.Payload = translated.Body
		updatesChanged = translated.ConfigurationUpdatesChanged
	}
	_, hasResolvedModelInfo := coreauth.ResolvedModelInfo(req)
	hasPluginThinkingTarget := hasResolvedModelInfo || modelInfo != nil ||
		registry.LookupModelInfo(baseModel, a.provider) != nil ||
		thinking.GetProviderApplier(a.provider) != nil
	if local || hasPluginThinkingTarget {
		nativeReq.Model = baseModel
	}
	originalTranslated := nativeReq.Payload
	doc := ojson.NewDoc(nativeReq.Payload)
	if local {
		setLocalExecutorBodyModel(doc, baseModel)
		original := ojson.NewDoc(opts.OriginalRequest)
		setLocalExecutorBodyModel(original, baseModel)
		nativeOpts.OriginalRequest = original.Bytes()
	} else if (hasPluginThinkingTarget || a.homeAuthProvider != "") && nativeReq.Model != "" && doc.Get("model").Exists() {
		_ = helps.SetStringIfDifferentDoc(doc, "model", nativeReq.Model)
	}
	// A Home-local Gemini call may wrap the body in a "request" envelope; thinking
	// and payload rules then address the inner document.
	innerRequest := doc.Get("request")
	wrappedGemini := inputFormat == sdktranslator.FormatGemini && innerRequest.IsObject() && !doc.Get("contents").Exists()
	thinkingDoc := doc
	if planned && plan.route.Format == sdktranslator.FormatClaude {
		helps.ApplyCopilotOutputLimit(thinkingDoc, plan.route, req.Payload, inputRequested, opts.Stream)
	}
	if local && wrappedGemini {
		thinkingDoc = ojson.NewDocString(innerRequest.Raw)
	}
	if thinkingDoc.Len() > 0 {
		var errThinking error
		thinkingDoc, errThinking = a.applyPreparedExecutorThinking(
			ctx, thinkingDoc, runtimeCfg, req, opts, nativeReq.Payload,
			inputRequested, inputFormat, modelInfo, translatedClaude, updatesChanged,
		)
		if errThinking != nil {
			return preparedExecutorCall{}, errThinking
		}
	}
	// LTS: the effort policy returns a rebuilt document instead of mutating in
	// place, so only the wrapped Gemini case writes back into the envelope.
	if local && wrappedGemini {
		if errSet := doc.SetRaw("request", thinkingDoc.String()); errSet != nil {
			return preparedExecutorCall{}, errSet
		}
	} else {
		doc = thinkingDoc
	}
	// Payload rules match the suffix-free model and canonical client format.
	// The approved model field is restored after these rules run.
	if a.host != nil {
		if cfg := runtimeCfg; cfg != nil {
			finalizeOpts := opts
			if inputRequested != "" {
				finalizeOpts.SourceFormat = inputRequested
			}
			if len(req.Metadata) > 0 {
				finalizeOpts.Metadata = mergeExecutorMetadata(req.Metadata, opts.Metadata)
			}
			root := ""
			if inputFormat == sdktranslator.FormatAntigravity || wrappedGemini {
				root = "request"
			}
			finalize := helps.NewPayloadFinalizer(cfg, a.provider, baseModel, inputFormat.String(), root, originalTranslated, req, finalizeOpts, auth)
			helps.FinalizePayloadDoc(helps.WithPayloadFinalizer(context.Background(), finalize), doc)
		}
	}
	if hasPluginThinkingTarget {
		nativeReq.Model = baseModel
	}
	// A Home-local payload rule that moved the body model away from the granted one is
	// left visible: upstream's grant validation rejects it (local_executor_model_changed)
	// instead of the LTS approved-model restore silently rewriting the request.
	restorePluginModel := true
	if local {
		if current := doc.Get("model"); current.Type == ojson.String && current.String() != "" && current.String() != nativeReq.Model {
			restorePluginModel = false
		}
	}
	if restorePluginModel && !countTokens {
		if err := finalizePluginModel(doc, inputFormat, nativeReq.Model, originalTranslated, auth != nil); err != nil {
			return preparedExecutorCall{}, err
		}
	}
	if doc.Len() > 0 {
		nativeReq.Payload = doc.Bytes()
	}
	nativeReq.Format = outputFormat
	nativeOpts.SourceFormat = inputFormat
	if a.routeProtocolsEnabled() {
		// Format describes Payload; SourceFormat describes OriginalRequest for replay.
		nativeOpts.SourceFormat = inputRequested
		if len(nativeOpts.OriginalRequest) == 0 {
			nativeOpts.OriginalRequest = req.Payload
		}
	}
	nativeOpts.ResponseFormat = outputFormat

	return preparedExecutorCall{
		req:                         nativeReq,
		opts:                        nativeOpts,
		inputRequested:              inputRequested,
		requestedFormat:             requestedFormat,
		inputFormat:                 inputFormat,
		outputFormat:                outputFormat,
		modelInfo:                   modelInfo,
		zcodeReplay:                 zcodeReplay,
		zcodeSignedReasoningHistory: a.zcodeResponsesSignedReasoningHistory(inputRequested, req.Payload),
	}, nil
}

func (a *executorAdapter) lookupPluginModelInfo(baseModel string) *registry.ModelInfo {
	baseModel = strings.TrimSpace(baseModel)
	if a == nil || a.host == nil || baseModel == "" {
		return nil
	}
	for _, model := range a.host.ModelsForProvider(a.provider) {
		if model != nil && strings.EqualFold(strings.TrimSpace(model.ID), baseModel) {
			return model
		}
	}
	for _, reg := range a.host.pluginRegistrations(a.pluginID) {
		for _, model := range reg.models {
			if model != nil && strings.EqualFold(strings.TrimSpace(model.ID), baseModel) {
				return model
			}
		}
	}
	return nil
}

func (a *executorAdapter) RequestToFormat(req coreexecutor.Request, opts coreexecutor.Options) sdktranslator.Format {
	if a == nil {
		return ""
	}
	if plan, ok := copilotPluginRoutePlan(opts); ok && a.acceptsRouteProtocol(plan.route.Format) {
		return plan.route.Format
	}
	inputRequested := executorInputFormat(req, opts)
	inputFormat, errInput := a.selectExecutorInputFormat(inputRequested)
	if errInput != nil {
		return ""
	}
	return inputFormat
}

func executorInputFormat(req coreexecutor.Request, opts coreexecutor.Options) sdktranslator.Format {
	if opts.SourceFormat != "" {
		return normalizeExecutorFormatName(opts.SourceFormat.String())
	}
	if req.Format != "" {
		return normalizeExecutorFormatName(req.Format.String())
	}
	return sdktranslator.FormatOpenAI
}

func executorRequestedFormat(req coreexecutor.Request, opts coreexecutor.Options) sdktranslator.Format {
	if format := coreexecutor.ResponseFormatOrSource(opts); format != "" {
		return normalizeExecutorFormatName(format.String())
	}
	if req.Format != "" {
		return normalizeExecutorFormatName(req.Format.String())
	}
	return sdktranslator.FormatOpenAI
}

func (a *executorAdapter) selectExecutorInputFormat(requested sdktranslator.Format) (sdktranslator.Format, error) {
	if len(a.inputFormats) == 0 {
		return "", fmt.Errorf("plugin executor %s declares no input formats", a.Identifier())
	}
	if executorFormatContains(a.inputFormats, requested) {
		return requested, nil
	}
	for _, format := range a.inputFormats {
		if requested == "" || sdktranslator.HasRequestTransformer(requested, format) {
			return format, nil
		}
	}
	return "", fmt.Errorf("plugin executor %s does not support input format %q", a.Identifier(), requested)
}

func (a *executorAdapter) selectExecutorOutputFormat(requested, inputFormat sdktranslator.Format) (sdktranslator.Format, error) {
	if len(a.outputFormats) == 0 {
		return "", fmt.Errorf("plugin executor %s declares no output formats", a.Identifier())
	}
	if executorFormatContains(a.outputFormats, requested) {
		return requested, nil
	}
	if executorFormatContains(a.outputFormats, inputFormat) && a.executorResponseTranslationAvailable(inputFormat, requested) {
		return inputFormat, nil
	}
	for _, format := range a.outputFormats {
		if requested == "" || a.executorResponseTranslationAvailable(format, requested) {
			return format, nil
		}
	}
	return "", fmt.Errorf("plugin executor %s does not support output format %q", a.Identifier(), requested)
}

func (a *executorAdapter) executorResponseTranslationAvailable(from, to sdktranslator.Format) bool {
	if from == "" || to == "" || from == to {
		return true
	}
	if sdktranslator.HasResponseTransformer(to, from) {
		return true
	}
	return a != nil && a.host.hasResponseTranslator()
}

func (h *Host) hasResponseTranslator() bool {
	for _, record := range h.activeRecords() {
		if h.isPluginFused(record.id) || record.plugin.Capabilities.ResponseTranslator == nil {
			continue
		}
		return true
	}
	return false
}

// hasResponseTranslationHooks reports whether any active plugin can rewrite a
// streaming response through the translator registry hooks (before/after
// normalizers or a response translator). When none exists, a same-format
// stream without a registered native translator is forwarded unchanged instead
// of entering TranslateStream only to fall back to the original payload.
func (h *Host) hasResponseTranslationHooks() bool {
	if h == nil {
		return false
	}
	for _, record := range h.activeRecords() {
		if h.isPluginFused(record.id) {
			continue
		}
		caps := record.plugin.Capabilities
		if caps.ResponseTranslator != nil || caps.ResponseBeforeTranslator != nil || caps.ResponseAfterTranslator != nil {
			return true
		}
	}
	return false
}

func executorNativeStreamResponseTranslatorExists(from, to sdktranslator.Format) bool {
	if from == "" || to == "" || from == to {
		return true
	}
	return sdktranslator.HasStreamResponseTransformer(to, from)
}

func (a *executorAdapter) translateExecutorResponse(ctx context.Context, prepared preparedExecutorCall, payload []byte, stream bool, param *any) []byte {
	if prepared.requestedFormat == "" || prepared.outputFormat == prepared.requestedFormat {
		out := adapterBody(payload, a.executor)
		if prepared.requestedFormat == sdktranslator.FormatOpenAIResponse {
			out = helps.EnsureResponsesUsageDetails(out)
		}
		return out
	}
	originalRequest := prepared.opts.OriginalRequest
	if len(originalRequest) == 0 {
		originalRequest = prepared.req.Payload
	}
	if stream {
		frames := a.translateExecutorStreamPayload(ctx, prepared, payload, param)
		if len(frames) == 0 {
			return nil
		}
		if len(frames) == 1 {
			return bytes.Clone(frames[0])
		}
		return bytes.Join(frames, nil)
	}
	translators := executorTranslationRegistry(prepared.opts, prepared.requestedFormat, prepared.outputFormat)
	if translators != sdktranslator.Default() && prepared.requestedFormat == sdktranslator.FormatClaude {
		payload = helps.CopilotVisibleResponsesForClaude(payload)
	}
	out := translators.TranslateNonStream(ctx, prepared.outputFormat, prepared.requestedFormat, prepared.req.Model, originalRequest, prepared.req.Payload, payload, param)
	if prepared.requestedFormat == sdktranslator.FormatOpenAIResponse {
		out = helps.EnsureResponsesUsageDetails(out)
	}
	return out
}

func (a *executorAdapter) translateExecutorStreamChunks(ctx context.Context, prepared preparedExecutorCall, in <-chan pluginapi.ExecutorStreamChunk) <-chan pluginapi.ExecutorStreamChunk {
	return a.translateExecutorStreamChunksWithUsage(ctx, prepared, in, nil, nil, nil)
}

func (a *executorAdapter) translateExecutorStreamPayload(ctx context.Context, prepared preparedExecutorCall, payload []byte, param *any) [][]byte {
	originalRequest := prepared.opts.OriginalRequest
	if len(originalRequest) == 0 {
		originalRequest = prepared.req.Payload
	}
	payload = normalizeClaudeChatStreamPayload(prepared, payload)
	translators := executorTranslationRegistry(prepared.opts, prepared.requestedFormat, prepared.outputFormat)
	if translators != sdktranslator.Default() {
		data := common.SSEDataPayload(payload)
		if prepared.requestedFormat == sdktranslator.FormatClaude {
			data = helps.CopilotVisibleResponsesForClaude(data)
		}
		if len(data) == 0 {
			return nil
		}
		// These translators consume one data line. Plugin chunks carry the complete SSE event.
		payload = append([]byte("data: "), data...)
	}
	frames := translators.TranslateStream(ctx, prepared.outputFormat, prepared.requestedFormat, prepared.req.Model, originalRequest, prepared.req.Payload, payload, param)
	if executorStreamTranslationFellBack(prepared, payload, frames) {
		return nil
	}
	if prepared.requestedFormat == sdktranslator.FormatOpenAIResponse {
		for i, frame := range frames {
			if prepared.outputFormat == sdktranslator.FormatOpenAIResponse && bytes.HasSuffix(frame, []byte("\n\n")) {
				frames[i] = helps.EnsureResponsesSSEUsageDetails(frame)
				continue
			}
			frames[i] = helps.EnsureResponsesUsageDetails(frame)
		}
	}
	return frames
}

func executorStreamTranslationFellBack(prepared preparedExecutorCall, payload []byte, frames [][]byte) bool {
	if prepared.requestedFormat == "" || prepared.outputFormat == "" || prepared.outputFormat == prepared.requestedFormat {
		return false
	}
	if len(frames) != 1 || !bytes.Equal(frames[0], payload) {
		return false
	}
	// A plugin executor only reaches this path after host-side response translation
	// has been selected. An unchanged single frame is the SDK registry fallback,
	// not a valid translated frame to send to the client.
	return executorNativeStreamResponseTranslatorExists(prepared.outputFormat, prepared.requestedFormat)
}

func executorStreamDonePayload(format sdktranslator.Format) []byte {
	switch format {
	case sdktranslator.FormatOpenAI:
		return []byte("data: [DONE]")
	default:
		return nil
	}
}

func sendExecutorPluginStreamChunk(ctx context.Context, out chan<- pluginapi.ExecutorStreamChunk, chunk pluginapi.ExecutorStreamChunk) bool {
	select {
	case out <- pluginapi.ExecutorStreamChunk{Payload: bytes.Clone(chunk.Payload), Err: chunk.Err}:
		return true
	case <-ctx.Done():
		return false
	}
}

// debugLogStaticSelection covers plugin routes that bypass credential selection.
func (a *executorAdapter) debugLogStaticSelection(ctx context.Context, auth *coreauth.Auth, model string) {
	if auth != nil || !log.IsLevelEnabled(log.DebugLevel) {
		return
	}
	entry := log.NewEntry(log.StandardLogger())
	if ctx != nil {
		if requestID := internallogging.GetRequestID(ctx); requestID != "" {
			entry = entry.WithField("request_id", requestID)
		}
	}
	entry.Debugf("Use plugin executor plugin=%s provider=%s for model %s", a.pluginID, a.Identifier(), model)
}

func (a *executorAdapter) Execute(ctx context.Context, auth *coreauth.Auth, req coreexecutor.Request, opts coreexecutor.Options) (coreexecutor.Response, error) {
	resp, _, err := a.executeWithAttribution(ctx, auth, req, opts)
	return resp, err
}

func (a *executorAdapter) executeWithAttribution(ctx context.Context, auth *coreauth.Auth, req coreexecutor.Request, opts coreexecutor.Options) (resp coreexecutor.Response, attribution *pluginapi.UsageAttribution, err error) {
	if errAvailable := a.executionAvailabilityError(auth); errAvailable != nil {
		if _, local := homeplugins.ExecutorGrant(ctx); local {
			errAvailable = a.homeExecutorUnavailableError()
		}
		return coreexecutor.Response{}, nil, errAvailable
	}
	if auth == nil {
		if errGrant := a.validateHomeLocalExecutorGrant(ctx); errGrant != nil {
			return coreexecutor.Response{}, nil, errGrant
		}
	}
	if opts.Alt == "responses/compact" || helps.HasResponsesCompactionTriggerRequest(req, opts) {
		useHostCompaction, errCompactionMode := a.usesHostResponsesCompaction(req, opts)
		if errCompactionMode != nil {
			return coreexecutor.Response{}, nil, errCompactionMode
		}
		if useHostCompaction {
			return a.executeHostResponsesCompaction(ctx, auth, req, opts)
		}
	}
	return a.executePreparedWithAttribution(ctx, auth, req, opts, nil)
}

func (a *executorAdapter) executePreparedWithAttribution(ctx context.Context, auth *coreauth.Auth, req coreexecutor.Request, opts coreexecutor.Options, finalize func(coreexecutor.Response) (coreexecutor.Response, error)) (resp coreexecutor.Response, attribution *pluginapi.UsageAttribution, err error) {
	var reporter *helps.UsageReporter
	defer func() {
		if recovered := recover(); recovered != nil {
			a.host.fusePlugin(a.pluginID, "Executor.Execute", recovered)
			resp = coreexecutor.Response{}
			attribution = nil
			if a.homeAuthProvider != "" {
				err = a.homeExecutorUnavailableError()
				return
			}
			err = fmt.Errorf("plugin executor %s panic: %v", a.Identifier(), recovered)
			if reporter != nil {
				reporter.PublishFailure(ctx, err)
			}
			return
		}
		if errLifecycle := a.homeExecutorLifecycleError(err); errLifecycle != nil {
			err = errLifecycle
			return
		}
		if err != nil && reporter != nil {
			reporter.PublishFailure(ctx, err)
		}
	}()

	a.debugLogStaticSelection(ctx, auth, req.Model)
	prepared, errPrepare := a.prepareExecutorCallForAuth(ctx, auth, req, opts)
	if errPrepare != nil {
		return coreexecutor.Response{}, nil, errPrepare
	}
	pluginReq := buildExecutorRequestForCall(ctx, a.host, a.Identifier(), auth, prepared.req, prepared.opts, binaryAdapter(a.executor))
	ctx = a.bindCopilotExecution(ctx, auth, prepared, &pluginReq)
	if !a.executionAdmitted(ctx, pluginReq) {
		if errReady := a.ensureReady(ctx, pluginReq); errReady != nil {
			return coreexecutor.Response{}, nil, errReady
		}
	}
	if auth == nil {
		if errLocal := a.validateHomeLocalExecutorRequest(ctx, pluginReq); errLocal != nil {
			return coreexecutor.Response{}, nil, errLocal
		}
	}
	if a.homeAuthProvider != "" {
		if errAvailable := a.executionAvailabilityError(auth); errAvailable != nil {
			return coreexecutor.Response{}, nil, errAvailable
		}
	}
	if ctx != nil && ctx.Err() != nil {
		return coreexecutor.Response{}, nil, ctx.Err()
	}
	stopCancellationWatch := a.watchExecutionCancellation(ctx, pluginReq)
	defer stopCancellationWatch()
	reporter = a.formalUsageReporter(ctx, auth, prepared)
	var partial executorPartialUsage
	if reporter != nil {
		reporter.StartResponseTiming()
		ctx = withExecutorUsage(ctx, &pluginReq, reporter)
		ctx = context.WithValue(ctx, partialUsageContextKey{}, &partial)
	}
	ctx = withPluginDiagnostics(ctx, a.pluginID, pluginReq.Payload)
	pluginResp, errExecute := a.executor.Execute(ctx, pluginReq)
	if ctx != nil && ctx.Err() != nil {
		errExecute = ctx.Err()
	}
	if errExecute != nil {
		errReturn := a.homeLocalExecutorError(ctx, errExecute)
		// A Home lifecycle rejection (quiesce / closed client) never reached the plugin
		// and settles no account usage; every other RPC failure is published here.
		if a.homeExecutorLifecycleError(errReturn) == nil && reporter != nil {
			partial.publishFailure(ctx, reporter, errExecute)
		}
		reporter = nil // The RPC failure path owns publication, including a deferred cancellation settlement.
		return coreexecutor.Response{}, nil, errReturn
	}
	internallogging.SetResponseHeaders(ctx, cloneHeader(pluginResp.Headers))
	if reporter != nil {
		reporter.ApplyPluginExecutorAttribution(a.pluginID, pluginResp.Attribution)
	} else {
		helps.ObservePluginUsageMeasurements(ctx, a.pluginID, pluginResp.UsageMeasurements)
	}
	if reporter != nil && len(pluginResp.Payload) > 0 {
		reporter.MarkFirstResponseByte()
		reporter.RecordFirstPacket()
	}
	translatedResp, errTranslate := a.settleAndTranslateExecutorResponseWithFinalize(ctx, prepared, pluginReq, pluginResp, reporter, finalize)
	reporter = nil // settleAndTranslateExecutorResponseWithFinalize owns usage publication.
	if errTranslate != nil {
		err = errTranslate
		return coreexecutor.Response{}, pluginResp.Attribution, err
	}
	return translatedResp, pluginResp.Attribution, nil
}

func (a *executorAdapter) ExecuteStream(ctx context.Context, auth *coreauth.Auth, req coreexecutor.Request, opts coreexecutor.Options) (*coreexecutor.StreamResult, error) {
	result, _, err := a.executeStreamWithAttribution(ctx, auth, req, opts)
	return result, err
}

func (a *executorAdapter) executeStreamWithAttribution(ctx context.Context, auth *coreauth.Auth, req coreexecutor.Request, opts coreexecutor.Options) (result *coreexecutor.StreamResult, attribution *pluginapi.UsageAttribution, err error) {
	if errAvailable := a.executionAvailabilityError(auth); errAvailable != nil {
		if _, local := homeplugins.ExecutorGrant(ctx); local {
			errAvailable = a.homeExecutorUnavailableError()
		}
		return nil, nil, errAvailable
	}
	if auth == nil {
		if errGrant := a.validateHomeLocalExecutorGrant(ctx); errGrant != nil {
			return nil, nil, errGrant
		}
	}
	if opts.Alt == "responses/compact" || helps.HasResponsesCompactionTriggerRequest(req, opts) {
		useHostCompaction, errCompactionMode := a.usesHostResponsesCompaction(req, opts)
		if errCompactionMode != nil {
			return nil, nil, errCompactionMode
		}
		if useHostCompaction {
			if opts.Alt == "responses/compact" {
				return nil, nil, &pluginCompactionStatusError{
					code: http.StatusBadRequest,
					msg:  "streaming not supported for /responses/compact",
				}
			}
			return a.executeHostResponsesCompactionStream(ctx, auth, req, opts)
		}
	}
	var reporter *helps.UsageReporter
	var streamCollector *helps.PluginUsageMeasurementCollector

	publishStreamSetupFailure := func(failureErr error) {
		measurements := streamCollector.Finalize()
		if reporter == nil {
			return
		}
		if len(measurements) > 0 {
			reporter.PublishFailureWithDetail(ctx, usage.Detail{Measurements: usage.MeasurementsPtr(measurements)}, failureErr)
			return
		}
		reporter.PublishFailure(ctx, failureErr)
	}
	defer func() {
		if recovered := recover(); recovered != nil {
			a.host.fusePlugin(a.pluginID, "Executor.ExecuteStream", recovered)
			result = nil
			attribution = nil
			if a.homeAuthProvider != "" {
				err = a.homeExecutorUnavailableError()
				return
			}
			err = fmt.Errorf("plugin executor %s stream panic: %v", a.Identifier(), recovered)
			publishStreamSetupFailure(err)
			return
		}
		if errLifecycle := a.homeExecutorLifecycleError(err); errLifecycle != nil {
			err = errLifecycle
			return
		}
		if err != nil {
			publishStreamSetupFailure(err)
		}
	}()

	a.debugLogStaticSelection(ctx, auth, req.Model)
	prepared, errPrepare := a.prepareExecutorCallForAuth(ctx, auth, req, opts)
	if errPrepare != nil {
		return nil, nil, errPrepare
	}
	pluginReq := buildExecutorRequestForCall(ctx, a.host, a.Identifier(), auth, prepared.req, prepared.opts, binaryAdapter(a.executor))
	ctx = a.bindCopilotExecution(ctx, auth, prepared, &pluginReq)
	if !a.executionAdmitted(ctx, pluginReq) {
		if errReady := a.ensureReady(ctx, pluginReq); errReady != nil {
			return nil, nil, errReady
		}
	}
	if auth == nil {
		if errLocal := a.validateHomeLocalExecutorRequest(ctx, pluginReq); errLocal != nil {
			return nil, nil, errLocal
		}
	}
	if a.homeAuthProvider != "" {
		if errAvailable := a.executionAvailabilityError(auth); errAvailable != nil {
			return nil, nil, errAvailable
		}
	}
	if ctx != nil && ctx.Err() != nil {
		return nil, nil, ctx.Err()
	}
	streamCtx, cancelStream, stopCallerBridge := a.prepareExecutorStreamExecutionContext(ctx, prepared)
	streamHandedOff := false
	if stopCallerBridge != nil {
		defer stopCallerBridge()
	}
	if cancelStream != nil {
		defer func() {
			if !streamHandedOff {
				cancelStream()
			}
		}()
	}
	// bootstrap watch 与后续流式 watch 共享同一请求级取消闭包：同一
	// streamCtx 的终止只向插件发一次 CancelExecution。
	cancelStreamToPlugin := a.pluginCancelOnce(streamCtx, pluginReq)
	stopBootstrapCancellationWatch := a.watchExecutionCancellationShared(streamCtx, pluginReq, cancelStreamToPlugin)
	defer stopBootstrapCancellationWatch()
	reporter = a.formalUsageReporter(ctx, auth, prepared)
	if reporter != nil {
		reporter.EnableSemanticTiming(prepared.outputFormat.String())
		reporter.StartResponseTiming()
		streamCtx = withExecutorUsage(streamCtx, &pluginReq, reporter)
		// Isolate per-stream measurements so async streamBridge callbacks record
		// accepted emit/close measurements before any failure or post-terminal abort.
		streamCtx, streamCollector = helps.WithPluginUsageMeasurementCollector(streamCtx)
	}
	streamCtx = withPluginDiagnostics(streamCtx, a.pluginID, pluginReq.Payload)
	pluginResp, errExecuteStream := a.executor.ExecuteStream(streamCtx, pluginReq)
	if ctx != nil && ctx.Err() != nil {
		publishStreamSetupFailure(ctx.Err())
		reporter = nil
		return nil, nil, ctx.Err()
	}
	if errExecuteStream != nil {
		errReturn := a.homeLocalExecutorError(ctx, errExecuteStream)
		// A Home lifecycle rejection (quiesce / closed client) never reached the plugin
		// and settles no account usage; every other RPC failure is published here.
		if a.homeExecutorLifecycleError(errReturn) == nil {
			publishStreamSetupFailure(errExecuteStream)
		}
		reporter = nil
		return nil, nil, errReturn
	}
	// 插件调用已返回，建流桥接解除；后续请求取消由跟随请求 ctx 的转换协程处理。
	if stopCallerBridge != nil {
		stopCallerBridge()
	}
	if reporter != nil {
		reporter.ApplyPluginExecutorAttribution(a.pluginID, pluginResp.Attribution)
		// Apply start-of-stream response measurements as defaults so any async
		// emit/close callbacks that already ran before ExecuteStream returned win.
		streamCollector.ObserveDefaults(a.pluginID, pluginResp.UsageMeasurements)
	} else {
		helps.ObservePluginUsageMeasurementDefaults(ctx, a.pluginID, pluginResp.UsageMeasurements)
	}
	internallogging.SetResponseHeaders(ctx, cloneHeader(pluginResp.Headers))
	if reporter != nil && !isClaudePluginOpenAI(prepared) {
		delivery := &pluginStreamDelivery{
			done: make(chan struct{}),
			stop: usage.SupportStreamDelivery(ctx),
			responsesHTTP: prepared.outputFormat == sdktranslator.FormatOpenAIResponse &&
				prepared.requestedFormat == sdktranslator.FormatOpenAIResponse &&
				!coreexecutor.DownstreamWebsocket(ctx) && usage.StreamDeliveryTracked(ctx),
		}
		ctx = context.WithValue(ctx, pluginStreamDeliveryKey{}, delivery)
		streamCtx = context.WithValue(streamCtx, pluginStreamDeliveryKey{}, delivery)
	}
	streamResult := a.settleAndTranslateExecutorStream(ctx, streamCtx, cancelStream, pluginReq, prepared, reporter, streamCollector, pluginResp, cancelStreamToPlugin)
	streamHandedOff = true
	return streamResult, pluginResp.Attribution, nil
}

func (a *executorAdapter) Refresh(ctx context.Context, auth *coreauth.Auth) (refreshed *coreauth.Auth, err error) {
	if a == nil || a.executor == nil || a.host.isPluginFused(a.pluginID) || !a.host.pluginIdentityCurrent(a.pluginID, a.path, a.version) {
		return nil, fmt.Errorf("plugin executor %s is unavailable", a.Identifier())
	}
	record, authProv := a.host.authProviderCredentialEntryForAuth(auth)
	if record == nil || authProv == nil {
		return auth.Clone(), nil
	}
	defer func() {
		if recovered := recover(); recovered != nil {
			a.host.fusePlugin(record.id, "AuthProvider.RefreshAuth", recovered)
			refreshed = nil
			err = fmt.Errorf("plugin executor %s refresh panic: %v", a.Identifier(), recovered)
		}
	}()

	pluginResp, errRefresh := authProv.RefreshAuth(ctx, pluginapi.AuthRefreshRequest{
		AuthID:       authID(auth),
		AuthProvider: authProvider(auth),
		StorageJSON:  storageJSONFromAuth(auth),
		Metadata:     cloneAnyMap(authMetadata(auth)),
		Attributes:   authAttributes(auth),
		Host:         a.host.hostConfigSummary(),
		HTTPClient:   a.host.newHTTPClient(auth),
	})
	if errRefresh != nil {
		return nil, errRefresh
	}
	data := pluginResp.Auth
	explicitPortalHint := authDataPortalHint(&data)
	if strings.TrimSpace(data.Provider) == "" {
		data.Provider = authProvider(auth)
	}
	if strings.TrimSpace(data.ID) == "" {
		data.ID = authID(auth)
	}
	if strings.TrimSpace(data.FileName) == "" && auth != nil {
		data.FileName = auth.FileName
	}
	if strings.TrimSpace(data.Label) == "" && auth != nil {
		data.Label = auth.Label
	}
	if strings.TrimSpace(data.Prefix) == "" && auth != nil {
		data.Prefix = auth.Prefix
	}
	if strings.TrimSpace(data.ProxyURL) == "" && auth != nil {
		data.ProxyURL = auth.ProxyURL
	}
	if len(data.Metadata) == 0 && auth != nil {
		data.Metadata = cloneAnyMap(auth.Metadata)
	}
	if len(data.Attributes) == 0 {
		if auth != nil {
			data.Attributes = cloneStringMap(auth.Attributes)
		}
	} else if auth != nil {
		attributes := cloneStringMap(data.Attributes)
		for key, value := range auth.Attributes {
			if _, exists := attributes[key]; !exists {
				attributes[key] = value
			}
		}
		data.Attributes = attributes
	}
	preserveAuthOAuthProviderMetadata(&data, auth, explicitPortalHint)
	preserveFileAuthPriority(&data, auth)
	preserveAuthDisabledState(&data, auth)
	if len(data.StorageJSON) == 0 {
		data.StorageJSON = storageJSONFromAuth(auth)
	}
	if pluginResp.NextRefreshAfter.IsZero() && auth != nil {
		data.NextRefreshAfter = auth.NextRefreshAfter
	}
	if !pluginResp.NextRefreshAfter.IsZero() {
		data.NextRefreshAfter = pluginResp.NextRefreshAfter
	}
	path := ""
	if auth != nil && auth.Attributes != nil {
		path = auth.Attributes[coreauth.AttributePath]
	}
	next := a.host.AuthDataToCoreAuth(data, path, data.FileName)
	if next == nil {
		return nil, fmt.Errorf("plugin executor %s refresh returned invalid auth data", a.Identifier())
	}
	if auth != nil {
		next.CreatedAt = auth.CreatedAt
		next.UpdatedAt = auth.UpdatedAt
	}
	return next, nil
}

func (a *executorAdapter) CountTokens(ctx context.Context, auth *coreauth.Auth, req coreexecutor.Request, opts coreexecutor.Options) (resp coreexecutor.Response, err error) {
	if errAvailable := a.executionAvailabilityError(auth); errAvailable != nil {
		if _, local := homeplugins.ExecutorGrant(ctx); local {
			errAvailable = a.homeExecutorUnavailableError()
		}
		return coreexecutor.Response{}, errAvailable
	}
	if auth == nil {
		if errGrant := a.validateHomeLocalExecutorGrant(ctx); errGrant != nil {
			return coreexecutor.Response{}, errGrant
		}
	}
	defer func() {
		if recovered := recover(); recovered != nil {
			a.host.fusePlugin(a.pluginID, "Executor.CountTokens", recovered)
			resp = coreexecutor.Response{}
			if a.homeAuthProvider != "" {
				err = a.homeExecutorUnavailableError()
				return
			}
			err = fmt.Errorf("plugin executor %s count tokens panic: %v", a.Identifier(), recovered)
		}
	}()

	a.debugLogStaticSelection(ctx, auth, req.Model)
	prepared, errPrepare := a.prepareExecutorCallForAuthMode(ctx, auth, req, opts, true)
	if errPrepare != nil {
		return coreexecutor.Response{}, errPrepare
	}
	var countTarget usage.UpstreamObserver
	if a.homeAuthProvider != "" {
		ctx = countTarget.WithContext(ctx)
	}
	pluginReq := buildExecutorRequestForCall(ctx, a.host, a.Identifier(), auth, prepared.req, prepared.opts, binaryAdapter(a.executor))
	ctx = a.bindCopilotExecution(ctx, auth, prepared, &pluginReq)
	if !a.executionAdmitted(ctx, pluginReq) {
		if errReady := a.ensureReady(ctx, pluginReq); errReady != nil {
			return coreexecutor.Response{}, errReady
		}
	}
	if auth == nil {
		if errLocal := a.validateHomeLocalExecutorRequest(ctx, pluginReq); errLocal != nil {
			return coreexecutor.Response{}, errLocal
		}
	}
	if a.homeAuthProvider != "" {
		if errAvailable := a.executionAvailabilityError(auth); errAvailable != nil {
			return coreexecutor.Response{}, errAvailable
		}
	}
	if ctx != nil && ctx.Err() != nil {
		return coreexecutor.Response{}, ctx.Err()
	}
	stopCancellationWatch := a.watchExecutionCancellation(ctx, pluginReq)
	defer stopCancellationWatch()
	pluginResp, errCountTokens := a.executor.CountTokens(ctx, pluginReq)
	if ctx != nil && ctx.Err() != nil {
		return coreexecutor.Response{}, ctx.Err()
	}
	if errCountTokens != nil {
		if errLifecycle := a.homeExecutorLifecycleError(errCountTokens); errLifecycle != nil {
			return coreexecutor.Response{}, errLifecycle
		}
		if a.homeAuthProvider != "" {
			switch clienterror.HTTPStatusFromError(errCountTokens) {
			case http.StatusUnauthorized, http.StatusTooManyRequests:
				usageCtx := usage.WithGenerate(ctx, false)
				reporter := a.newUsageReporter(usageCtx, auth, req.Model)
				if reporter != nil {
					reporter.Upstream = &countTarget
					reporter.PublishFailure(usageCtx, errCountTokens)
				}
			}
		}
		return coreexecutor.Response{}, a.homeLocalExecutorError(ctx, errCountTokens)
	}
	var payload []byte
	translatedTokenCount := false
	if prepared.outputFormat != prepared.requestedFormat {
		// A token-count reply is not a model response; translating it as one
		// wraps the count in a full completion message.
		if count, okCount := pluginExecutorTokenCount(prepared.outputFormat, pluginResp.Payload); okCount {
			if sdktranslator.HasTokenCountTransformer(prepared.outputFormat, prepared.requestedFormat) {
				translated := sdktranslator.TranslateTokenCount(ctx, prepared.outputFormat, prepared.requestedFormat, count, pluginResp.Payload)
				payload = translated
				translatedTokenCount = true
			}
		}
	}
	if !translatedTokenCount {
		payload = a.translateExecutorResponse(ctx, prepared, pluginResp.Payload, false, nil)
	}
	return coreexecutor.Response{
		Payload:  payload,
		Metadata: cloneAnyMap(pluginResp.Metadata),
		Headers:  cloneHeader(pluginResp.Headers),
	}, nil
}

func pluginExecutorTokenCount(format sdktranslator.Format, payload []byte) (int64, bool) {
	for _, path := range []string{"choices", "content", "candidates", "output", "response.output", "steps", "interaction"} {
		if ojson.GetBytesNoCopy(payload, path).Exists() {
			return 0, false
		}
	}
	// response.usage.input_tokens is the native Codex count shape.
	paths := []string{"usage.prompt_tokens", "input_tokens", "response.usage.input_tokens", "totalTokens", "total_tokens"}
	switch format {
	case sdktranslator.FormatGemini:
		paths = []string{"totalTokens", "usageMetadata.promptTokenCount", "input_tokens", "total_tokens"}
	case sdktranslator.FormatInteractions:
		paths = []string{"totalTokens", "usageMetadata.promptTokenCount", "total_input_tokens", "usage.total_input_tokens", "input_tokens", "usage.input_tokens", "total_tokens", "usage.total_tokens"}
	}
	for _, path := range paths {
		value := ojson.GetBytesNoCopy(payload, path)
		if value.Exists() && value.Type == ojson.Number {
			count, errParse := strconv.ParseInt(value.Raw, 10, 64)
			if errParse == nil && count >= 0 {
				return count, true
			}
		}
	}
	return 0, false
}

func (a *executorAdapter) HttpRequest(ctx context.Context, auth *coreauth.Auth, req *http.Request) (resp *http.Response, err error) {
	if a == nil || a.executor == nil || a.host.isPluginFused(a.pluginID) || !a.host.pluginIdentityCurrent(a.pluginID, a.path, a.version) {
		return nil, fmt.Errorf("plugin executor %s is unavailable", a.Identifier())
	}
	if req == nil {
		return nil, fmt.Errorf("plugin executor %s received nil HTTP request", a.Identifier())
	}
	defer func() {
		if recovered := recover(); recovered != nil {
			a.host.fusePlugin(a.pluginID, "Executor.HttpRequest", recovered)
			resp = nil
			err = fmt.Errorf("plugin executor %s http request panic: %v", a.Identifier(), recovered)
		}
	}()
	body, errReadAll := readAndRestoreRequestBody(req)
	if errReadAll != nil {
		return nil, fmt.Errorf("read plugin http request body: %w", errReadAll)
	}
	pluginResp, errHTTPRequest := a.executor.HttpRequest(ctx, pluginapi.ExecutorHTTPRequest{
		AuthID:       authID(auth),
		AuthProvider: authProvider(auth),
		Method:       req.Method,
		URL:          req.URL.String(),
		Headers:      cloneHeader(req.Header),
		Body:         adapterBody(body, a.executor),
		StorageJSON:  storageJSONFromAuth(auth),
		Metadata:     cloneAnyMap(authMetadata(auth)),
		Attributes:   authAttributes(auth),
		HTTPClient:   a.host.newHTTPClient(auth, a.provider),
	})
	if errHTTPRequest != nil {
		return nil, errHTTPRequest
	}
	status := pluginResp.StatusCode
	if status == 0 {
		status = http.StatusOK
	}
	resp = &http.Response{
		StatusCode: status,
		Status:     fmt.Sprintf("%d %s", status, http.StatusText(status)),
		Header:     cloneHeader(pluginResp.Headers),
		Body:       io.NopCloser(bytes.NewReader(adapterBody(pluginResp.Body, a.executor))),
		Request:    req,
	}
	return resp, nil
}

func buildExecutorRequest(host *Host, provider string, auth *coreauth.Auth, req coreexecutor.Request, opts coreexecutor.Options) pluginapi.ExecutorRequest {
	return buildExecutorRequestForCall(context.Background(), host, provider, auth, req, opts, false)
}

func buildExecutorRequestForCall(ctx context.Context, host *Host, provider string, auth *coreauth.Auth, req coreexecutor.Request, opts coreexecutor.Options, binary bool) pluginapi.ExecutorRequest {
	client := host.newHTTPClientWithProxy(auth, opts.ProxyURL, provider)
	client.upstream = usage.UpstreamObserverFromContext(ctx)
	metadata := copilotPluginRouteMetadata(mergeExecutorMetadata(req.Metadata, opts.Metadata))
	return pluginapi.ExecutorRequest{
		RequestID:          executorMetadataID(metadata, coreexecutor.RequestIDMetadataKey),
		ExecutionSessionID: executorExecutionSessionID(metadata),
		CallerScope:        executorMetadataID(metadata, coreexecutor.CallerScopeMetadataKey),
		WorkspaceIdentity:  executorMetadataID(metadata, coreexecutor.WorkspaceIdentityMetadataKey),
		AuthID:             authID(auth),
		AuthIndex:          authIndex(auth),
		AuthProvider:       authProvider(auth),
		Model:              req.Model,
		Format:             req.Format.String(),
		Stream:             opts.Stream,
		Alt:                opts.Alt,
		Headers:            cloneHeader(opts.Headers),
		Query:              cloneValues(opts.Query),
		OriginalRequest:    bodyForCall(opts.OriginalRequest, binary, true),
		SourceFormat:       opts.SourceFormat.String(),
		Payload:            bodyForCall(req.Payload, binary, true),
		Metadata:           metadata,
		StorageJSON:        storageJSONFromAuth(auth),
		AuthMetadata:       cloneAnyMap(authMetadata(auth)),
		AuthAttributes:     authAttributes(auth),
		HTTPClient:         client,
	}
}

func executorExecutionSessionID(metadata map[string]any) string {
	return executorMetadataID(metadata, coreexecutor.ExecutionSessionMetadataKey)
}

func executorMetadataID(metadata map[string]any, key string) string {
	if len(metadata) == 0 || key == "" {
		return ""
	}
	value, ok := metadata[key].(string)
	if !ok {
		return ""
	}
	return strings.TrimSpace(value)
}

func storageJSONFromAuth(auth *coreauth.Auth) []byte {
	if auth == nil {
		return nil
	}
	if rawProvider, okRaw := auth.Storage.(interface{ RawJSON() []byte }); okRaw {
		return bytes.Clone(rawProvider.RawJSON())
	}
	if len(auth.Metadata) == 0 {
		return nil
	}
	data, errMarshal := json.Marshal(auth.Metadata)
	if errMarshal != nil {
		return nil
	}
	return data
}

func authAttributes(auth *coreauth.Auth) map[string]string {
	if auth == nil {
		return nil
	}
	attrs := cloneStringMap(auth.Attributes)
	delete(attrs, coreauth.AttributeConfiguredAccountID)
	if len(attrs) == 0 {
		return nil
	}
	return attrs
}

func mergeExecutorMetadata(reqMetadata, optsMetadata map[string]any) map[string]any {
	if len(reqMetadata) == 0 && len(optsMetadata) == 0 {
		return nil
	}
	merged := make(map[string]any, len(reqMetadata)+len(optsMetadata))
	for key, value := range reqMetadata {
		merged[key] = value
	}
	for key, value := range optsMetadata {
		merged[key] = value
	}
	return merged
}

func (a *executorAdapter) tapExecutorStreamMeasurements(ctx context.Context, in <-chan pluginapi.ExecutorStreamChunk) <-chan pluginapi.ExecutorStreamChunk {
	if in == nil {
		return nil
	}
	out := make(chan pluginapi.ExecutorStreamChunk)
	go func() {
		defer close(out)
		for {
			select {
			case <-ctx.Done():
				return
			case chunk, ok := <-in:
				if !ok {
					return
				}
				if len(chunk.UsageMeasurements) > 0 {
					helps.ObservePluginUsageMeasurements(ctx, a.pluginID, chunk.UsageMeasurements)
				}
				if chunk.Err == nil && len(chunk.Payload) == 0 && len(chunk.UsageMeasurements) > 0 {
					continue
				}
				select {
				case out <- chunk:
				case <-ctx.Done():
					return
				}
			}
		}
	}()
	return out
}

func (a *executorAdapter) mapExecutorStreamChunks(ctx context.Context, in <-chan pluginapi.ExecutorStreamChunk) <-chan coreexecutor.StreamChunk {
	if ctx == nil {
		ctx = context.Background()
	}
	out := make(chan coreexecutor.StreamChunk)
	if in == nil {
		close(out)
		return out
	}
	go func() {
		delivery, _ := ctx.Value(pluginStreamDeliveryKey{}).(*pluginStreamDelivery)
		var terminalBuf []byte
		defer func() {
			if delivery != nil && !delivery.terminal {
				delivery.stop()
			}
			close(out)
			if delivery != nil {
				close(delivery.done)
			}
		}()
		for {
			var mapped coreexecutor.StreamChunk
			select {
			case <-ctx.Done():
				return
			case chunk, ok := <-in:
				if !ok {
					return
				}
				mapped = coreexecutor.StreamChunk{
					Payload: adapterBody(chunk.Payload, a.executor),
					Err:     a.homeLocalExecutorError(ctx, chunk.Err),
				}
			}
			isTerminal := false
			if delivery != nil {
				if mapped.Err != nil {
					delivery.stop()
				} else if !delivery.terminal {
					if delivery.responsesHTTP {
						isTerminal = responsesDeliveryTerminal(mapped.Payload)
					} else {
						isTerminal = helps.ObservePluginExecutorTerminalChunk(mapped.Payload, &terminalBuf)
					}
				}
			}
			select {
			case <-ctx.Done():
				return
			case out <- mapped:
				if isTerminal {
					delivery.terminal = true
				}
			}
		}
	}()
	return out
}

func (a *executorAdapter) executionAvailabilityError(auth *coreauth.Auth) error {
	if a != nil && a.homeAuthProvider != "" {
		if a.executor != nil && strings.EqualFold(strings.TrimSpace(authProvider(auth)), a.homeAuthProvider) &&
			a.host.homeExecutorAvailable(a.pluginID, a.homePlugin, a.homeAuthProvider) {
			return nil
		}
		return a.homeExecutorUnavailableError()
	}
	if a != nil && a.executor != nil && !a.host.isPluginFused(a.pluginID) && a.host.pluginIdentityCurrent(a.pluginID, a.path, a.version) {
		return nil
	}
	return fmt.Errorf("plugin executor %s is unavailable", a.Identifier())
}

func (a *executorAdapter) homeExecutorLifecycleError(err error) error {
	if err == nil || a.homeAuthProvider == "" {
		return nil
	}
	if localErr, ok := errors.AsType[*coreauth.Error](err); ok && localErr != nil && localErr.Code == coreauth.ErrorCodeHomeExecutorPluginUnavailable {
		return err
	}
	// Unload or quiesce can race with the last availability check before RPC.
	var pluginErr rpcError
	if errors.Is(err, errPluginClientClosed) || (errors.As(err, &pluginErr) && pluginErr.Code == "plugin_quiesced") {
		return coreauth.WithCause(a.homeExecutorUnavailableError(), err)
	}
	return nil
}

func (a *executorAdapter) homeExecutorUnavailableError() *coreauth.Error {
	message := fmt.Sprintf("plugin executor %q is unavailable", a.pluginID)
	if a.homeAuthProvider != "" {
		message = fmt.Sprintf("%s for Home credential provider %q", message, a.homeAuthProvider)
	}
	return &coreauth.Error{
		Code:       coreauth.ErrorCodeHomeExecutorPluginUnavailable,
		Message:    message,
		HTTPStatus: http.StatusServiceUnavailable,
	}
}

func (a *executorAdapter) validateHomeLocalExecutorGrant(ctx context.Context) error {
	grant, local := homeplugins.ExecutorGrant(ctx)
	if !local {
		return nil
	}
	a.host.mu.Lock()
	loaded := a.homePlugin
	matches := loaded != nil && a.host.loaded[a.pluginID] == loaded && !loaded.homeSuspended
	_, fused := a.host.fused[a.pluginID]
	var configYAML []byte
	if matches {
		configYAML = loaded.configYAML
	}
	a.host.mu.Unlock()

	var values map[string]any
	errDecode := yaml.Unmarshal(configYAML, &values)
	raw, errMarshal := yaml.Marshal(values)
	if !grant.Valid() || !matches || fused || errDecode != nil || errMarshal != nil ||
		fmt.Sprintf("%x", sha256.Sum256(raw)) != grant.ConfigDigest {
		return a.homeExecutorUnavailableError()
	}
	return nil
}

func (a *executorAdapter) validateHomeLocalExecutorRequest(ctx context.Context, req pluginapi.ExecutorRequest) error {
	grant, local := homeplugins.ExecutorGrant(ctx)
	if !local {
		return nil
	}
	modelChanged := &coreauth.Error{Code: "local_executor_model_changed", Message: "plugin payload changes the model authorized by Home", HTTPStatus: http.StatusBadRequest}
	if req.Model != grant.Model {
		return modelChanged
	}
	for _, body := range [][]byte{req.Payload, req.OriginalRequest} {
		doc := ojson.NewDoc(body)
		for _, path := range []string{"model", "request.model"} {
			if value := doc.Get(path).String(); value != "" && value != grant.Model {
				return modelChanged
			}
		}
	}
	return a.validateHomeLocalExecutorGrant(ctx)
}

func (a *executorAdapter) homeLocalExecutorError(ctx context.Context, err error) error {
	if _, local := homeplugins.ExecutorGrant(ctx); !local || err == nil {
		return err
	}
	var coded interface{ ErrorCode() string }
	if errors.As(err, &coded) {
		switch coded.ErrorCode() {
		case "authentication_required":
			return coreauth.WithCause(&coreauth.Error{
				Code: coded.ErrorCode(), Message: err.Error(), HTTPStatus: http.StatusServiceUnavailable,
			}, err)
		case "plugin_quiesced":
			return coreauth.WithCause(a.homeExecutorUnavailableError(), err)
		}
	}
	if errors.Is(err, errPluginClientClosed) {
		return coreauth.WithCause(a.homeExecutorUnavailableError(), err)
	}
	return err
}

func setLocalExecutorBodyModel(doc *ojson.Doc, model string) {
	for _, path := range []string{"model", "request.model"} {
		if doc.Get(path).Exists() {
			_ = helps.SetStringIfDifferentDoc(doc, path, model)
		}
	}
}

func (a *executorAdapter) newUsageReporter(ctx context.Context, auth *coreauth.Auth, model string) *helps.UsageReporter {
	if auth == nil {
		return nil
	}
	modelName := strings.TrimSpace(thinking.ParseSuffix(model).ModelName)
	if modelName == "" {
		modelName = model
	}
	return helps.NewExecutorUsageReporter(ctx, a, modelName, auth)
}
