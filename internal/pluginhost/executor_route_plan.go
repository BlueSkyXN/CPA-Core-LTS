package pluginhost

import (
	"maps"
	"strings"
	"time"

	"github.com/router-for-me/CLIProxyAPI/v8/internal/auth/copilot"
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

func (a *executorAdapter) routeProtocolsEnabled() bool {
	return a != nil && len(a.routeProtocols) != 0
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
	plan := a.resolveCopilotRoute(auth, req, time.Now())
	if plan.route.Format == "" || !a.acceptsRouteProtocol(plan.route.Format) {
		return opts
	}
	opts.Metadata = maps.Clone(opts.Metadata)
	if opts.Metadata == nil {
		opts.Metadata = make(map[string]any, 1)
	}
	opts.Metadata[copilotRouteMetadataKey] = plan
	return opts
}

// resolveCopilotRoute mirrors the built-in executor: the account's advertised
// endpoints decide for known models, Home decides for Home-selected models.
// LTS plugin credentials carry no upstream API token, so an auth without an
// account snapshot falls back to the embedded official-catalog routes instead
// of leaving the model unroutable.
func (a *executorAdapter) resolveCopilotRoute(auth *coreauth.Auth, req coreexecutor.Request, now time.Time) copilotPluginRoute {
	if auth == nil {
		return copilotPluginRoute{}
	}
	model := strings.TrimPrefix(thinking.ParseSuffix(req.Model).ModelName, copilot.ModelPrefix)
	if a.host != nil {
		if cfg := a.host.currentRuntimeConfig(); cfg != nil && cfg.Home.Enabled {
			info, _ := coreauth.ResolvedModelInfo(req)
			route, _ := copilot.HomeRoute(model, info)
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
