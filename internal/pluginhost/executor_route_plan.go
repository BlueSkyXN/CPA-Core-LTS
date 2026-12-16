package pluginhost

import (
	"maps"
	"strings"
	"time"

	"github.com/router-for-me/CLIProxyAPI/v8/internal/auth/copilot"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/registry"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/runtime/executor/helps"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/thinking"
	coreauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	coreexecutor "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
	sdktranslator "github.com/router-for-me/CLIProxyAPI/v8/sdk/translator"
)

// copilotRouteMetadataKey carries the per-attempt plan inside Options.Metadata.
// It shares the built-in executor's key so diagnostics describe one plan shape.
const copilotRouteMetadataKey = "copilot_attempt_route"

// copilotPluginRouteMetadataKey hands the plan to the plugin as plain JSON.
const copilotPluginRouteMetadataKey = "copilot_route"

// copilotPluginRoute is the per-attempt plan for a plugin-owned Copilot provider.
// The catalog pointer is only comparable inside the process; the plugin receives
// the JSON descriptor built by copilotPluginRouteMetadata.
type copilotPluginRoute struct {
	catalog   *copilot.Catalog
	route     copilot.Route
	expiresAt time.Time
}

// copilotPluginRoutePlan reports the planned Copilot route carried by opts.
func copilotPluginRoutePlan(opts coreexecutor.Options) (copilotPluginRoute, bool) {
	if opts.Metadata == nil {
		return copilotPluginRoute{}, false
	}
	plan, ok := opts.Metadata[copilotRouteMetadataKey].(copilotPluginRoute)
	return plan, ok && plan.route.Format != ""
}

// Copilot releases use both the short and distribution file IDs. Legacy
// Chat plugins can require media compatibility without the V1 engine.
func (a *executorAdapter) isCopilotPlugin() bool {
	return a != nil && a.provider == copilot.Provider &&
		(a.pluginID == copilot.Provider || a.pluginID == "cpa-provider-copilot")
}

func (a *executorAdapter) routeProtocolsEnabled() bool {
	return a != nil && a.provider == copilot.Provider && len(a.routeProtocols) != 0
}

func (a *executorAdapter) acceptsRouteProtocol(format sdktranslator.Format) bool {
	return executorFormatContains(a.routeProtocols, format)
}

// PlanRequestRoute selects the Copilot protocol for one attempt. The conductor
// calls it after auth selection and before after-auth interceptors, so the
// planned protocol is what the interceptors and the executor observe.
//
// Only a plugin that declared ExecutorRouteProtocols takes part; an older
// plugin keeps receiving its declared input format (Chat Completions).
func (a *executorAdapter) PlanRequestRoute(auth *coreauth.Auth, req coreexecutor.Request, opts coreexecutor.Options) coreexecutor.Options {
	if !a.routeProtocolsEnabled() {
		return opts
	}
	plan := a.resolveCopilotRoute(auth, req, opts, time.Now())
	if plan.route.Format == "" || !a.acceptsRouteProtocol(plan.route.Format) {
		if _, hadPlan := opts.Metadata[copilotRouteMetadataKey]; hadPlan {
			opts.Metadata = maps.Clone(opts.Metadata)
			delete(opts.Metadata, copilotRouteMetadataKey)
		}
		return opts
	}
	opts.Metadata = maps.Clone(opts.Metadata)
	if opts.Metadata == nil {
		opts.Metadata = make(map[string]any, 1)
	}
	opts.Metadata[copilotRouteMetadataKey] = plan
	return opts
}

// Read the account's published plugin route, including aliases. Legacy catalog
// providers can still supply a native snapshot or use the embedded defaults.
func (a *executorAdapter) resolveCopilotRoute(auth *coreauth.Auth, req coreexecutor.Request, opts coreexecutor.Options, now time.Time) copilotPluginRoute {
	if auth == nil {
		return copilotPluginRoute{}
	}
	model := strings.TrimPrefix(thinking.ParseSuffix(req.Model).ModelName, copilot.ModelPrefix)
	if a.acceptsRouteProtocol(sdktranslator.FormatOpenAIDecisions) && copilot.ModelTier(copilot.ModelPrefix+model) != "" && (opts.SourceFormat == sdktranslator.FormatOpenAIResponse || opts.SourceFormat == sdktranslator.FormatCodex) {
		return copilotPluginRoute{route: copilot.Route{Format: sdktranslator.FormatOpenAIResponse, Endpoint: copilot.Responses, Info: &registry.ModelInfo{ID: model}}}
	}
	if a.host != nil {
		if cfg := a.host.currentRuntimeConfig(); cfg != nil && cfg.Home.Enabled {
			info, _ := coreauth.ResolvedModelInfo(req)
			if route, ok := copilot.PluginRoute(model, info); ok {
				return copilotPluginRoute{route: route}
			}
			catalog := auth.ActiveCopilotCatalog(now)
			route, _ := catalog.HomeRoute(model, info)
			return copilotPluginRoute{route: route}
		}
	}
	requested := helps.PayloadRequestedModel(opts, req.Model)
	candidates := append(executionModelCandidates(requested), executionModelCandidates(req.Model)...)
	info := registry.GetGlobalRegistry().LookupClientModelInfo(auth.ID, candidates...)
	if info != nil && info.PluginCatalog && executionModelMatchesUpstream(info, auth, req.Model) {
		if source := strings.TrimPrefix(info.SourceModelID, copilot.ModelPrefix); source != "" {
			model = source
		}
		if route, ok := copilot.PluginRoute(model, info); ok {
			return copilotPluginRoute{route: route}
		}
	}
	catalog := auth.ActiveCopilotCatalog(now)
	route, ok := catalog.Route(model)
	if ok {
		return copilotPluginRoute{catalog: catalog, route: route, expiresAt: catalog.ExpiresAt()}
	}
	if catalog != nil {
		// A known account directory never reopens routes it does not advertise.
		return copilotPluginRoute{catalog: catalog, expiresAt: catalog.ExpiresAt()}
	}
	route, _ = copilot.PresetCatalog.Route(model)
	return copilotPluginRoute{route: route}
}

// copilotPluginRouteMetadata removes the in-process plan from the metadata sent
// to a plugin and replaces it with a JSON-safe descriptor. Without a plan the
// metadata is returned unchanged.
func copilotPluginRouteMetadata(metadata map[string]any) map[string]any {
	plan, ok := metadata[copilotRouteMetadataKey].(copilotPluginRoute)
	if !ok {
		return metadata
	}
	out := make(map[string]any, len(metadata))
	for key, value := range metadata {
		if key == copilotRouteMetadataKey {
			continue
		}
		out[key] = value
	}
	if plan.route.Format != "" && plan.route.Info != nil {
		descriptor := map[string]any{
			"endpoint":             plan.route.Endpoint,
			"format":               plan.route.Format.String(),
			"model":                plan.route.Info.ID,
			"non_streaming_output": plan.route.NonStreamingOutput,
			"default_effort":       plan.route.DefaultEffort,
			"default_verbosity":    plan.route.DefaultVerbosity,
			"default_tool_choice":  plan.route.DefaultToolChoice,
			"default_max_tokens":   plan.route.DefaultMaxTokens,
			"default_budget":       plan.route.DefaultBudget,
			"disable_snippy":       plan.route.DisableSnippy,
			"anthropic_betas":      plan.route.AnthropicBetas,
		}
		if !plan.expiresAt.IsZero() {
			descriptor["expires_at"] = plan.expiresAt.UTC().Format(time.RFC3339)
		}
		out[copilotPluginRouteMetadataKey] = descriptor
	}
	return out
}

// Select the extra Chat/Messages-to-Responses conversions only for a planned Copilot attempt.
func executorTranslationRegistry(opts coreexecutor.Options, client, wire sdktranslator.Format) *sdktranslator.Registry {
	if plan, ok := copilotPluginRoutePlan(opts); ok && plan.route.Format == wire {
		return helps.CopilotTranslationRegistry(client, wire)
	}
	return sdktranslator.Default()
}
