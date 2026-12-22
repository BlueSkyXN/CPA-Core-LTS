package auth

import (
	"context"
	"encoding/hex"
	"errors"
	"maps"
	"slices"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	claudemodels "github.com/router-for-me/CLIProxyAPI/v8/internal/client/claude/models"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/registry"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/util"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/flowcontrol"
)

const (
	maxRouteAccounts      = 8192
	maxRouteModels        = 8192
	maxRouteRegistrations = 131072
	maxRouteTargets       = 64
	maxRouteFlowTargets   = 1024
)

type resourceRouteInspection struct {
	manager            *Manager
	cfg                *config.Config
	access             resourceAccess
	weighted           bool
	report             ResourceRouteReport
	flowTargets        int
	acceptsModel       func(string) bool
	resolveProviders   func(string, string) []string
	providers          map[string][]string
	displayDenied      bool
	credentialNames    map[string]struct{}
	isConfiguredSecret func(string) bool
}

func (r *ResourceRouteReport) warn(code string) {
	if !slices.Contains(r.Warnings, code) {
		r.Warnings = append(r.Warnings, code)
	}
	if code == "partial" {
		r.Partial = true
	}
}

func routeHex(s string, size int) bool {
	if len(s) != size {
		return false
	}
	_, err := hex.DecodeString(s)
	return err == nil
}

// Registry names and rule IDs can come from external catalogs. Never reflect
// arbitrary query text, filenames, URLs, or credential labels in their place.
func safeRouteName(name string) bool {
	if name == "" || len(name) > 256 || !utf8.ValidString(name) || strings.TrimSpace(name) != name ||
		strings.ContainsRune(name, utf8.RuneError) || (len(name) >= 3 && name[1:3] == ":/") ||
		strings.ContainsAny(name, "\\?#") || strings.Contains(name, "://") || strings.HasPrefix(name, "/") ||
		strings.Contains(name, "../") || strings.HasPrefix(name, "~/") || strings.IndexFunc(name, unicode.IsControl) >= 0 {
		return false
	}
	if _, suffix, ok := strings.Cut(name, "@"); ok && strings.Contains(suffix, ".") {
		return false
	}
	lower := strings.ToLower(name)
	return !strings.HasPrefix(lower, "bearer ") && !strings.HasPrefix(lower, "sk-") && !strings.HasSuffix(lower, ".json")
}

func (i *resourceRouteInspection) publicName(name string) bool {
	if !safeRouteName(name) || i.isConfiguredSecret(name) {
		return false
	}
	_, secret := i.credentialNames[strings.ToLower(name)]
	return !secret
}

// Valid checks the query after defaults are applied. The management caller
// separately verifies that KeyRef belongs to a currently configured client.
func (q ResourceRouteQuery) Valid() bool {
	switch q.Protocol {
	case "any", "responses", "chat", "messages", "gemini":
	default:
		return false
	}
	return (q.View == "" || q.View == "accounts" && q.Model == "") &&
		q.Offset >= 0 && q.Offset <= 10000 && q.Limit >= 1 && q.Limit <= 200 &&
		(q.KeyRef == "" || routeHex(q.KeyRef, 64) && strings.ToLower(q.KeyRef) == q.KeyRef) &&
		(q.Model == "" || safeRouteName(q.Model))
}

// InspectResourceRoutes examines the local registry without picking an account,
// advancing an alias pool, invoking schedulers or reserving Flow capacity.
func (m *Manager) InspectResourceRoutes(ctx context.Context, q ResourceRouteQuery) (ResourceRouteReport, error) {
	cfg := m.runtimeConfigSnapshot()
	if m == nil || cfg != nil && cfg.Home.Enabled {
		return ResourceRouteReport{}, errors.New("local routing unavailable")
	}
	if q.SourceHash != "" && (cfg == nil || cfg.SourceHash != q.SourceHash) {
		return ResourceRouteReport{}, errors.New("routing configuration has not been applied")
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return ResourceRouteReport{}, err
	}
	if q.Limit == 0 {
		q.Limit = 100
	}
	if q.Protocol == "" {
		q.Protocol = "any"
	}
	if !q.Valid() {
		return ResourceRouteReport{}, errors.New("invalid resource route query")
	}
	inspection := resourceRouteInspection{
		manager: m, cfg: cfg, acceptsModel: q.AcceptsModel,
		resolveProviders: q.ResolveProviders, providers: make(map[string][]string),
		credentialNames:    make(map[string]struct{}),
		isConfiguredSecret: cfg.ResourceNameIsSecret(),
		report: ResourceRouteReport{
			SampledAt: time.Now().UTC(), KeyRef: q.KeyRef, Protocol: q.Protocol, Offset: q.Offset, Limit: q.Limit,
			Warnings: []string{}, Models: []ResourceModelSummary{}, Accounts: []ResourceRouteAccount{},
		},
	}
	report := &inspection.report
	if q.Protocol != "any" {
		// A protocol name alone does not establish how translators or the
		// request-specific executor will handle the actual payload.
		report.warn("protocol_unknown")
	}
	if cfg != nil && q.KeyRef != "" && cfg.ResourceAllowlists != nil {
		inspection.access = resourceAccess{rules: *cfg.ResourceAllowlists, scope: q.KeyRef}
	}

	m.mu.RLock()
	ids := make([]string, 0, len(m.auths))
	for id, a := range m.auths {
		if a == nil {
			continue
		}
		ids = append(ids, id)
		if key := strings.TrimSpace(a.Attributes[AttributeAPIKey]); key != "" {
			inspection.credentialNames[strings.ToLower(key)] = struct{}{}
		}
	}
	inspection.weighted = UnwrapWeightedRoundRobinSelector(m.selector) != nil
	if m.pluginScheduler != nil && (q.SchedulerActive == nil || *q.SchedulerActive) {
		// Even HasScheduler can be a plugin callback.
		report.warn("dynamic_scheduler")
	}
	m.mu.RUnlock()
	slices.Sort(ids)
	if len(ids) > maxRouteAccounts {
		ids = ids[:maxRouteAccounts]
		report.warn("partial")
	}

	var err error
	if q.View == "accounts" {
		report.Total = len(ids)
		page := ids[min(q.Offset, len(ids)):min(q.Offset+q.Limit, len(ids))]
		err = inspection.accountPage(ctx, page)
	} else {
		err = inspection.models(ctx, ids, q)
	}
	if err != nil {
		return ResourceRouteReport{}, err
	}
	if m.runtimeConfigSnapshot() != cfg {
		// Rules may have changed while walking individual registry snapshots.
		return ResourceRouteReport{}, errors.New("routing configuration changed during inspection")
	}
	return *report, nil
}

func (i *resourceRouteInspection) models(ctx context.Context, ids []string, q ResourceRouteQuery) error {
	if q.Model == "" {
		return i.modelPage(ctx, ids, q)
	}
	// Messages authorizes the displayed name before decoding it. The
	// resulting routing name and its execution targets have their own rules.
	if q.Protocol == "messages" {
		i.displayDenied = !i.access.allowsModel(q.Model)
		q.Model = claudemodels.ResolveClaudeModelIDPrefix(q.Model)
	}
	reg := registry.GetGlobalRegistry()
	report := &i.report
	summary := ResourceModelSummary{}
	for _, id := range ids {
		if err := ctx.Err(); err != nil {
			return err
		}
		info := reg.LookupClientModelRoute(id, q.Model, canonicalModelKey(q.Model))
		if info.ID == "" {
			continue
		}
		if !i.publicName(info.ID) {
			report.warn("partial")
			continue
		}
		a, ok := i.manager.GetByID(id)
		if !ok {
			report.warn("partial")
			continue
		}
		if report.Model == "" || info.ID == q.Model {
			report.Model = info.ID
		}
		// Page only the account detail. Its summary includes every account.
		detail := summary.Registered >= q.Offset && summary.Registered < q.Offset+q.Limit
		row := i.account(a, info.ID, q.Model, detail)
		summary.observe(row)
		if detail {
			report.Accounts = append(report.Accounts, row)
		}
	}
	summary.Model = report.Model
	report.Models = append(report.Models, summary)
	report.Total = summary.Registered
	if report.Total > 0 {
		report.RequestFlow = i.flow(flowcontrol.Identity{Stage: flowcontrol.Request, Key: q.KeyRef, Model: flowModel(q.Model)})
	} else if unresolvedResourceAuto(q.Model) {
		report.warn("auto_unresolved")
	} else if !report.Partial {
		report.warn("no_route")
	}
	return nil
}

// modelPage first indexes bounded, deduplicated registrations. Only the
// requested page needs credential snapshots, alias resolution or policy checks.
func (i *resourceRouteInspection) modelPage(ctx context.Context, ids []string, q ResourceRouteQuery) error {
	reg := registry.GetGlobalRegistry()
	namesSeen := make(map[string]bool)
	byModel := make(map[string][]int)
	remaining := maxRouteRegistrations
scan:
	for index, id := range ids {
		if err := ctx.Err(); err != nil {
			return err
		}
		names := reg.GetModelIDsForClient(id)
		slices.Sort(names)
		for _, name := range slices.Compact(names) {
			if remaining == 0 {
				i.report.warn("partial")
				break scan
			}
			remaining--
			if !i.publicName(name) || (len(namesSeen) >= maxRouteModels && !namesSeen[name]) {
				i.report.warn("partial")
				continue
			}
			namesSeen[name] = true
			key := strings.ToLower(name)
			byModel[key] = append(byModel[key], index)
		}
	}
	i.report.Total = len(namesSeen)
	if q.Offset >= len(namesSeen) {
		return nil
	}
	names := slices.Sorted(maps.Keys(namesSeen))
	page := names[q.Offset:min(q.Offset+q.Limit, len(names))]
	byAuth := make([][]int, len(ids))
	remaining = maxRouteRegistrations
	for pos, name := range page {
		i.report.Models = append(i.report.Models, ResourceModelSummary{Model: name})
		// Detail considers exact and base routes. An account publishing both
		// contributes only once, even with case variants.
		for _, key := range slices.Compact([]string{strings.ToLower(name), canonicalModelLookupKey(name)}) {
			for _, index := range byModel[key] {
				positions := byAuth[index]
				if len(positions) > 0 && positions[len(positions)-1] == pos {
					continue
				}
				if remaining == 0 {
					i.report.warn("partial")
					break
				}
				remaining--
				byAuth[index] = append(positions, pos)
			}
		}
	}
	for index, positions := range byAuth {
		if len(positions) == 0 {
			continue
		}
		a, ok := i.manager.GetByID(ids[index])
		if !ok {
			i.report.warn("partial")
			continue
		}
		for _, pos := range positions {
			if err := ctx.Err(); err != nil {
				return err
			}
			name := page[pos]
			info := reg.LookupClientModelRoute(a.ID, name, canonicalModelKey(name))
			if !i.publicName(info.ID) {
				i.report.warn("partial")
				continue
			}
			i.report.Models[pos].observe(i.account(a, info.ID, name, false))
		}
	}
	return nil
}

func unresolvedResourceAuto(model string) bool {
	// The entry handler preserves an explicitly registered suffixed auto.
	return canonicalModelKey(model) == "auto" && (model == "auto" || len(util.GetProviderName(model)) == 0)
}

func (i *resourceRouteInspection) providerAllowed(model, provider string) bool {
	if i.resolveProviders == nil {
		return true
	}
	providers, ok := i.providers[model]
	if !ok {
		providers = i.resolveProviders(model, flowModel(model))
		i.providers[model] = providers
	}
	key := canonicalSchedulingProvider(provider)
	return slices.ContainsFunc(providers, func(p string) bool { return canonicalSchedulingProvider(p) == key })
}

func (s *ResourceModelSummary) observe(a ResourceRouteAccount) {
	s.Registered++
	if a.Authorized {
		s.Authorized++
	}
	if a.Eligible {
		s.Eligible++
	}
	if a.ReauthRequired {
		s.ReauthRequired++
	}
	switch a.Reason {
	case "disabled":
		s.Disabled++
	case "unknown":
		s.Unknown++
	case "cooldown":
		s.Cooling++
		if s.NextRetryAt.IsZero() || a.NextRetryAt.Before(s.NextRetryAt) {
			s.NextRetryAt = a.NextRetryAt
		}
	}
}

// The service unregisters models on disablement. Start the account view
// from the Manager so those credentials and pre-registration failures survive.
func (i *resourceRouteInspection) accountPage(ctx context.Context, ids []string) error {
	reg := registry.GetGlobalRegistry()
	remaining := maxRouteRegistrations
	for _, id := range ids {
		if err := ctx.Err(); err != nil {
			return err
		}
		a, ok := i.manager.GetByID(id)
		if !ok {
			i.report.warn("partial")
			continue
		}
		row := i.identity(a)
		names := reg.GetModelIDsForClient(id)
		slices.Sort(names)
		names = slices.Compact(names)
		if len(names) == 0 {
			row.Reason = "unregistered"
			if a.Disabled || a.Status == StatusDisabled {
				row.Reason = "disabled"
			}
		}
		for _, name := range names {
			if err := ctx.Err(); err != nil {
				return err
			}
			if remaining == 0 {
				i.report.warn("partial")
				row.observeTarget(false, "unknown", time.Time{})
				break
			}
			remaining--
			if !i.publicName(name) {
				i.report.warn("partial")
				row.observeTarget(false, "unknown", time.Time{})
				continue
			}
			result := i.account(a, name, name, false)
			row.RegisteredModels++
			if result.Authorized {
				row.AuthorizedModels++
			}
			if result.Eligible {
				row.EligibleModels++
			}
			row.observeTarget(result.Authorized, result.Reason, result.NextRetryAt)
		}
		i.report.Accounts = append(i.report.Accounts, row)
	}
	return nil
}

func (i *resourceRouteInspection) identity(a *Auth) ResourceRouteAccount {
	row := ResourceRouteAccount{Ref: FlowAccountReference(a), AuthKind: a.AuthKind(), ReauthRequired: a.RefreshFailures > 0,
		Targets: []ResourceRouteTarget{}, Reason: "access_denied"}
	if routeHex(a.Index, 16) && i.publicName(a.Index) {
		row.AuthIndex = a.Index
	}
	if provider := FlowAccountProvider(a); i.publicName(provider) {
		row.Provider = provider
	} else {
		i.report.warn("partial")
	}
	return row
}

func (i *resourceRouteInspection) account(a *Auth, registered, requested string, detail bool) ResourceRouteAccount {
	row := ResourceRouteAccount{ReauthRequired: a.RefreshFailures > 0, Reason: "access_denied"}
	if detail {
		row = i.identity(a)
	}
	provider := FlowAccountProvider(a)
	route := resourceModelWithCanonicalPrefix(a, requested)
	allowed := !i.displayDenied && i.access.allowsAuth(a) && i.access.allowsRoutedModel(a, route)
	targets, pooled, _, _ := i.manager.resolveExecutionModelCandidates(a, route, false)
	if len(targets) == 0 {
		if allowed {
			row.Reason = "unknown"
		}
		return row
	}
	if len(targets) > maxRouteTargets {
		targets = targets[:maxRouteTargets]
		i.report.warn("partial")
		if allowed {
			// An omitted target may still be permitted and available.
			row.Reason = "unknown"
		}
	}
	exec, bound := i.manager.Executor(provider)
	_, plugin := exec.(interface{ PluginManagedCredentials() })
	if plugin || IsPluginVirtualAuth(a) {
		i.report.warn("dynamic_scheduler")
	}
	selection := i.manager.selectionModelForAuth(a, route)
	baseReason, baseNext := i.availability(a, selection)
	catalog := registry.GetGlobalRegistry()
	if unresolvedResourceAuto(requested) {
		i.report.warn("auto_unresolved")
		if baseReason == "eligible" {
			baseReason = "unknown"
		}
	} else if !i.providerAllowed(requested, provider) {
		// A published credential may be outside the provider set selected for
		// the full request name. Its registration and access still count.
		baseReason = "unavailable"
	} else if baseReason == "eligible" {
		switch {
		case !bound || (i.weighted && authWeight(a) <= 0) || !catalog.ClientCanServeModel(a.ID, registered, false):
			baseReason = "unavailable"
		case i.report.Protocol != "any" && (!a.allowsModelProtocol(route, false) || i.acceptsModel != nil && !i.acceptsModel(route)):
			baseReason = "unsupported_protocol"
		}
	}
	// Distinguish a fixed upstream suffix from one copied from the query.
	// Resolve the registered route without rotating the pool a second time.
	var registeredTargets []string
	if detail && !strings.EqualFold(requested, registered) {
		registeredTargets, _, _, _ = i.manager.resolveExecutionModelCandidates(a, registered, false)
	}
	seen := make(map[string]bool, len(targets))
	for _, target := range targets {
		if seen[target] {
			continue
		}
		seen[target] = true
		reason, next := baseReason, baseNext
		authorized := allowed && i.access.allowsModel(target)
		switch {
		case !authorized:
			reason = "access_denied"
		case !EvaluateModelPolicy(i.cfg, a, a.Provider, flowModel(target)).Allowed:
			reason, authorized = "model_policy", false
		case target == "":
			reason = "unknown"
		default:
			state := i.manager.stateModelForExecution(a, route, target, pooled)
			checks := []string{state}
			// admitFlowExecution also validates the real upstream model after
			// admission, even when a single alias tracks state on the public name.
			if target != state && i.manager.flowControl != nil && i.manager.flowControl.Enabled() {
				checks = append(checks, target)
			}
			for _, model := range checks {
				if model == selection || reason != "eligible" && reason != "cooldown" {
					continue
				}
				if s, t := i.availability(a, model); s != "eligible" && (reason == "eligible" || s != "cooldown" || t.After(next)) {
					reason, next = s, t
				}
			}
		}
		row.observeTarget(authorized, reason, next)
		if !detail {
			continue
		}
		display := target
		if !strings.EqualFold(requested, registered) && !slices.Contains(registeredTargets, target) {
			display = flowModel(target)
		}
		if !i.publicName(display) {
			i.report.warn("partial")
			continue
		}
		entry := ResourceRouteTarget{Model: display, Authorized: authorized, Eligible: reason == "eligible", Reason: reason}
		if i.flowTargets >= maxRouteFlowTargets {
			i.report.warn("partial")
			continue
		}
		d := i.manager.flowIdentity(a, executor.Request{Model: target}, executor.Options{})
		// Empty means unspecified, not an authenticated anonymous request.
		d.Key = i.report.KeyRef
		entry.Flow = i.flow(d)
		i.flowTargets++
		row.Targets = append(row.Targets, entry)
	}
	return row
}

func (row *ResourceRouteAccount) observeTarget(authorized bool, reason string, next time.Time) {
	row.Authorized = row.Authorized || authorized
	row.Eligible = row.Eligible || reason == "eligible"
	if resourceReasonRank(reason) > resourceReasonRank(row.Reason) {
		row.Reason = reason
	}
	if row.Reason != "cooldown" {
		row.NextRetryAt = time.Time{}
	} else if reason == "cooldown" && (row.NextRetryAt.IsZero() || next.Before(row.NextRetryAt)) {
		row.NextRetryAt = next
	}
}

// A pool is usable if any allowed target is usable. Prefer an actionable
// recovery deadline over a permanent failure on another authorized target.
func resourceReasonRank(reason string) int {
	switch reason {
	case "eligible":
		return 7
	case "cooldown":
		return 6
	case "unknown":
		return 5
	case "disabled":
		return 4
	case "unavailable":
		return 3
	case "unsupported_protocol":
		return 2
	case "model_policy":
		return 1
	}
	return 0
}

func (i *resourceRouteInspection) availability(a *Auth, model string) (string, time.Time) {
	blocked, reason, next := ModelAvailability(a, model, i.report.SampledAt)
	switch {
	case !blocked:
		return "eligible", time.Time{}
	case reason == "disabled":
		return "disabled", time.Time{}
	case next.After(i.report.SampledAt) && next.UTC().Year() <= 9999:
		return "cooldown", next.UTC()
	default:
		return "unavailable", time.Time{}
	}
}

func (i *resourceRouteInspection) flow(id flowcontrol.Identity) *ResourceRouteFlow {
	if i.manager.flowControl == nil {
		i.report.warn("flow_unavailable")
		return nil
	}
	x := i.manager.ExplainFlowControl(id)
	result := &ResourceRouteFlow{Enabled: x.Enabled, Complete: x.Complete, CanStart: x.CanStart, Matches: []string{}, Blocking: []string{}}
	if !x.Enabled {
		return result
	}
	for _, match := range x.Matches {
		if !match.Known {
			continue
		}
		if !i.publicName(match.Rule.ID) || len(result.Matches) >= 32 {
			i.report.warn("partial")
			continue
		}
		result.Matches = append(result.Matches, match.Rule.ID)
		if len(match.BlockedBy) > 0 {
			result.Blocking = append(result.Blocking, match.Rule.ID)
		}
	}
	return result
}
