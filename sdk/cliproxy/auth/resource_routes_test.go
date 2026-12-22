package auth

import (
	"context"
	"encoding/json"
	"errors"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/registry"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/flowcontrol"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/session"
)

func registerRouteFixture(t *testing.T, m *Manager, a *Auth, models ...string) {
	t.Helper()
	registerCapabilityTestAuth(t, m, a)
	infos := make([]*registry.ModelInfo, 0, len(models))
	for _, model := range models {
		infos = append(infos, &registry.ModelInfo{ID: model})
	}
	reg := registry.GetGlobalRegistry()
	reg.RegisterClient(a.ID, a.Provider, infos)
	t.Cleanup(func() { reg.UnregisterClient(a.ID) })
}

func inspectRouteFixture(t *testing.T, m *Manager, q ResourceRouteQuery) ResourceRouteReport {
	t.Helper()
	report, err := m.InspectResourceRoutes(t.Context(), q)
	if err != nil {
		t.Fatal(err)
	}
	return report
}

type routePluginTrap struct{ fakePluginScheduler }

func (*routePluginTrap) HasScheduler() bool { panic("unexpected plugin call") }

func TestResourceRoutesAliasPoolAccessFlowAndReadOnly(t *testing.T) {
	const provider = "openai-compatible-report"
	const alias = "team/public"
	owner, guest := session.CallerScope("route-owner"), session.CallerScope("route-guest")
	selector := &trackingSelector{}
	m := NewManager(nil, selector, nil)
	t.Cleanup(m.CloseFlowControl)
	m.RegisterExecutor(&replaceAwareExecutor{id: provider})
	a := &Auth{ID: t.Name(), Provider: provider, Prefix: "team", Attributes: map[string]string{
		AttributeSource: "config:report[0]", AttributeAPIKey: "upstream-fixture", "compat_name": "report", "provider_key": provider,
	}, ModelStates: map[string]*ModelState{"second": {Unavailable: true, NextRetryAfter: time.Now().Add(time.Hour)}}}
	cfg := &config.Config{
		OpenAICompatibility: []config.OpenAICompatibility{{Name: "report", Prefix: "team",
			APIKeyEntries: []config.OpenAICompatibilityAPIKey{{APIKey: "upstream-fixture", CredentialID: "upstream-id"}},
			Models:        []config.OpenAICompatibilityModel{{Name: "first", Alias: "public"}, {Name: "second", Alias: "public"}, {Name: "third", Alias: "public"}}}},
		ResourceAllowlists: &config.ResourceAllowlists{
			Models:          map[string][]string{"first": {owner}},
			UpstreamAPIKeys: map[string][]string{"upstream-id": {owner, guest}},
		},
		FlowControl: flowcontrol.Config{Enabled: true, Version: 3, Rules: []flowcontrol.Rule{
			{ID: "incoming", Stage: "request", Scope: "key", Keys: []string{guest}, Models: []string{alias}, MaxConcurrent: 1, Label: "sensitive-label"},
			{ID: "outbound", Stage: "attempt", Scope: "account", Models: []string{provider + "::third"}, Accounts: []string{FlowAccountReference(a)}, MaxConcurrent: 1},
		}},
	}
	m.SetConfig(cfg)
	registerRouteFixture(t, m, a, alias, alias)
	trap := &routePluginTrap{}
	m.SetPluginScheduler(trap)
	request, err := m.flowControl.Acquire(t.Context(), flowcontrol.Identity{Stage: "request", Key: guest, Model: alias}, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer request.Release()
	before := m.FlowControlSnapshot()
	current, _ := m.GetByID(a.ID)
	r := inspectRouteFixture(t, m, ResourceRouteQuery{Model: alias + "(high)", KeyRef: guest})
	if r.Model != alias || len(r.Models) != 1 || r.Models[0].Registered != 1 || r.Models[0].Eligible != 1 || len(r.Accounts) != 1 || !slices.Contains(r.Warnings, "dynamic_scheduler") {
		t.Fatalf("unexpected pool result: %+v", r)
	}
	acc := r.Accounts[0]
	if !acc.Eligible || !acc.Authorized || len(acc.Targets) != 3 || acc.Targets[0].Reason != "access_denied" || acc.Targets[1].Reason != "cooldown" || !acc.Targets[2].Eligible {
		t.Fatalf("unexpected targets: %+v", acc)
	}
	if r.RequestFlow == nil || !r.RequestFlow.Complete || r.RequestFlow.CanStart || !slices.Equal(r.RequestFlow.Blocking, []string{"incoming"}) ||
		!slices.Equal(acc.Targets[2].Flow.Matches, []string{"outbound"}) || len(acc.Targets[1].Flow.Matches) != 0 {
		t.Fatalf("request=%+v attempt=%+v", r.RequestFlow, acc.Targets[2].Flow)
	}
	global := inspectRouteFixture(t, m, ResourceRouteQuery{Model: alias})
	if !global.Accounts[0].Targets[0].Eligible || global.RequestFlow.Complete {
		t.Fatalf("global view: %+v", global)
	}
	denied := inspectRouteFixture(t, m, ResourceRouteQuery{KeyRef: session.CallerScope("third-party"), Model: alias})
	if denied.Models[0].Authorized != 0 || denied.Accounts[0].Reason != "access_denied" {
		t.Fatalf("upstream credential rule ignored: %+v", denied)
	}
	after := m.FlowControlSnapshot()
	unchanged, _ := m.GetByID(a.ID)
	if !reflect.DeepEqual(before.Buckets, after.Buckets) || before.Admitted != after.Admitted || before.Requests != after.Requests || before.Attempts != after.Attempts || before.Waiting != after.Waiting ||
		!reflect.DeepEqual(current, unchanged) || len(m.modelPoolOffsets) != 0 || selector.calls != 0 || trap.calls != 0 {
		t.Fatal("inspection changed routing or Flow state")
	}
	encoded, _ := json.Marshal(r)
	for _, raw := range []string{"upstream-fixture", "sensitive-label", a.ID, owner, "(high)"} {
		if strings.Contains(string(encoded), raw) {
			t.Fatalf("report leaks %q", raw)
		}
	}
}

func TestResourceRoutesHealthAndModelPolicy(t *testing.T) {
	const model = "tenant/model"
	const real = "upstream"
	m := NewManager(nil, nil, nil)
	t.Cleanup(m.CloseFlowControl)
	m.RegisterExecutor(fakeAdmitExecutor{})
	owner := session.CallerScope("owner")
	m.SetConfig(&config.Config{ResourceAllowlists: &config.ResourceAllowlists{AuthFiles: map[string][]string{"restricted.json": {owner}}}})
	m.SetOAuthModelAlias(map[string][]config.OAuthModelAlias{"codex": {{Name: real, Alias: "model"}}})
	now := time.Now().UTC()
	for _, name := range []string{"active", "blocked", "cooling", "disabled", "expired", "restricted"} {
		a := &Auth{ID: t.Name() + "-" + name, Provider: "codex", FileName: name + ".json", Prefix: "tenant", Status: StatusActive, Metadata: map[string]any{"email": "case@example.invalid", "access_token": "fixture-access"}, StatusMessage: "private-status"}
		switch name {
		case "active":
			a.RefreshFailures = 1
		case "blocked":
			SetModelPolicyAttribute(a, &AccountModelPolicy{Denylist: &OAuthModelPolicy{Enabled: true, Models: []string{real}}})
		case "cooling":
			a.ModelStates = map[string]*ModelState{real: {Unavailable: true, NextRetryAfter: now.Add(time.Hour)}}
		case "disabled":
			a.Disabled = true
		case "expired":
			a.ModelStates = map[string]*ModelState{real: {Unavailable: true, NextRetryAfter: now.Add(-time.Hour)}}
		}
		registerRouteFixture(t, m, a, model)
	}
	r := inspectRouteFixture(t, m, ResourceRouteQuery{Model: model, KeyRef: session.CallerScope("guest")})
	want := ResourceModelSummary{Model: model, Registered: 6, Authorized: 4, Eligible: 2, ReauthRequired: 1, Disabled: 1, Cooling: 1, NextRetryAt: now.Add(time.Hour)}
	if len(r.Models) != 1 || r.Models[0] != want || len(r.Accounts) != 6 {
		t.Fatalf("summary=%+v, want %+v", r.Models, want)
	}
	for j, reason := range []string{"eligible", "model_policy", "cooldown", "disabled", "eligible", "access_denied"} {
		row := r.Accounts[j]
		if row.Reason != reason || row.Targets[0].Model != real || row.ReauthRequired != (j == 0) || row.Ref == "" || len(row.AuthIndex) != 16 {
			t.Fatalf("account[%d]=%+v", j, row)
		}
	}
	raw, _ := json.Marshal(r)
	for _, s := range []string{"case@example", "fixture-access", "private-status", ".json", t.Name(), "0001-01-01"} {
		if strings.Contains(string(raw), s) {
			t.Fatal("private or missing fields serialized")
		}
	}
	page := inspectRouteFixture(t, m, ResourceRouteQuery{KeyRef: owner, Model: model, Offset: 5, Limit: 1})
	if page.Total != 6 || len(page.Accounts) != 1 || !page.Accounts[0].Eligible || page.Models[0].Eligible != 3 {
		t.Fatalf("page=%+v", page)
	}
}

func TestResourceRoutesInventoryBoundsUnknownAndValidation(t *testing.T) {
	m := NewManager(nil, nil, nil)
	t.Cleanup(m.CloseFlowControl)
	m.RegisterExecutor(fakeAdmitExecutor{})
	registerRouteFixture(t, m, &Auth{ID: t.Name(), Provider: "codex", Index: "case@example.invalid"}, "z", "a", "a", "foo@20261221", "/private/file", "case@example.invalid")
	r := inspectRouteFixture(t, m, ResourceRouteQuery{Limit: 1, Offset: 1})
	if r.Total != 3 || len(r.Models) != 1 || r.Models[0].Model != "foo@20261221" || !r.Partial || len(r.Accounts) != 0 || r.RequestFlow != nil {
		t.Fatalf("inventory=%+v", r)
	}
	detail := inspectRouteFixture(t, m, ResourceRouteQuery{Model: "a", Protocol: "messages"})
	if detail.Accounts[0].AuthIndex != "" || !slices.Contains(detail.Warnings, "protocol_unknown") {
		t.Fatalf("detail=%+v", detail)
	}
	for _, name := range []string{"not-published", "auto"} {
		r := inspectRouteFixture(t, m, ResourceRouteQuery{Model: name})
		if r.Model != "" || len(r.Models) != 1 || r.Models[0].Registered != 0 || len(r.Warnings) == 0 || r.Total != 0 {
			t.Fatalf("absent model=%+v", r)
		}
	}
	for _, q := range []ResourceRouteQuery{{KeyRef: "plaintext"}, {Model: " "}, {Model: "C:/private"}, {Model: "\xff"}, {Limit: 201}, {Offset: -1}, {Protocol: "other"}} {
		if _, err := m.InspectResourceRoutes(t.Context(), q); err == nil {
			t.Fatalf("accepted invalid input: %+v", q)
		}
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if _, err := m.InspectResourceRoutes(ctx, ResourceRouteQuery{}); !errors.Is(err, context.Canceled) {
		t.Fatalf("cancel=%v", err)
	}
	cfg := &config.Config{}
	cfg.Home.Enabled = true
	m.SetConfig(cfg)
	if _, err := m.InspectResourceRoutes(t.Context(), ResourceRouteQuery{}); err == nil {
		t.Fatal("Home displayed a local result")
	}
}

func TestResourceRoutesProtocolAndAppliedFlow(t *testing.T) {
	policy := flowcontrol.Config{Enabled: true, Version: 3, Rules: []flowcontrol.Rule{
		{ID: "by-account", Stage: "attempt", Scope: "account", MaxConcurrent: 1},
	}}
	m, exec, a := flowFixture(t, policy)
	trap := &routePluginTrap{}
	m.SetPluginScheduler(trap)
	active := false
	q := ResourceRouteQuery{Model: "flow-model", Protocol: "chat", SchedulerActive: &active, AcceptsModel: func(name string) bool { return name != "flow-model" }}
	r := inspectRouteFixture(t, m, q)
	if r.Accounts[0].Reason != "unsupported_protocol" || r.Models[0].Eligible != 0 || r.Models[0].Authorized != 1 || slices.Contains(r.Warnings, "dynamic_scheduler") {
		t.Fatalf("protocol or empty host ignored: %+v", r)
	}
	current := m.flowIdentity(a, executor.Request{Model: "flow-model"}, executor.Options{})
	permit, err := m.flowControl.Acquire(t.Context(), current, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer permit.Release()
	// An invalid reload must not replace the policy used by the diagnostics.
	m.SetConfig(&config.Config{FlowControl: flowcontrol.Config{Enabled: true, Version: 3, Rules: []flowcontrol.Rule{{ID: "invalid"}}}})
	if !m.FlowControlConfigurationError() {
		t.Fatal("invalid policy unexpectedly applied")
	}
	q.Protocol = "any"
	r = inspectRouteFixture(t, m, q)
	f := r.Accounts[0].Targets[0].Flow
	if !r.Accounts[0].Eligible || !f.Complete || f.CanStart || !slices.Equal(f.Blocking, []string{"by-account"}) || exec.calls.Load() != 0 {
		t.Fatalf("expected blocked applied policy independent of eligibility, got %+v", f)
	}
}

func TestResourceRoutesDoNotReflectCredentials(t *testing.T) {
	m := NewManager(nil, nil, nil)
	t.Cleanup(m.CloseFlowControl)
	cfg := &config.Config{}
	cfg.APIKeys = []string{"client-fixture"}
	cfg.OpenAICompatibility = []config.OpenAICompatibility{{
		Name: "inactive", Disabled: true,
		APIKeyEntries: []config.OpenAICompatibilityAPIKey{{APIKey: "inactive-fixture"}},
	}}
	m.SetConfig(cfg)
	registerRouteFixture(t, m, &Auth{ID: t.Name(), Provider: "private-provider", Attributes: map[string]string{AttributeAPIKey: "provider-fixture"}}, "provider-fixture", "client-fixture", "inactive-fixture", "regular-model")
	r := inspectRouteFixture(t, m, ResourceRouteQuery{})
	if !r.Partial || r.Total != 1 || r.Models[0].Model != "regular-model" || r.Models[0].Eligible != 0 {
		t.Fatalf("unexpected inventory: %+v", r)
	}
}

func TestResourceRoutesFlowRechecksSingleAliasTarget(t *testing.T) {
	const provider = "openai-compatible-single"
	m := NewManager(nil, nil, nil)
	t.Cleanup(m.CloseFlowControl)
	exec := &replaceAwareExecutor{id: provider}
	m.RegisterExecutor(exec)
	cfg := &config.Config{
		OpenAICompatibility: []config.OpenAICompatibility{{Name: "single",
			APIKeyEntries: []config.OpenAICompatibilityAPIKey{{APIKey: "alias-fixture"}},
			Models:        []config.OpenAICompatibilityModel{{Name: "real", Alias: "public"}},
		}},
	}
	m.SetConfig(cfg)
	until := time.Now().UTC().Add(time.Hour)
	a := &Auth{ID: t.Name(), Provider: provider, Attributes: map[string]string{
		AttributeSource: "config:single[0]", AttributeAPIKey: "alias-fixture", "compat_name": "single", "provider_key": provider,
	}, ModelStates: map[string]*ModelState{"real": {Unavailable: true, NextRetryAfter: until}}}
	registerRouteFixture(t, m, a, "public")
	query := ResourceRouteQuery{Model: "public"}
	if r := inspectRouteFixture(t, m, query); !r.Accounts[0].Eligible {
		t.Fatal("single alias uses its public model state before Flow revalidation")
	}
	cfg.FlowControl = flowcontrol.Config{Enabled: true, Version: 3, Rules: []flowcontrol.Rule{
		{ID: "account", Stage: "attempt", Scope: "account", MaxConcurrent: 1},
	}}
	m.SetConfig(cfg)
	current, _ := m.GetByID(a.ID)
	_, err := m.admitFlowExecution(t.Context(), exec, current, executor.Request{Model: "real"}, executor.Options{})
	var rejected *flowcontrol.Error
	if !errors.As(err, &rejected) || rejected.Code != "flow_control_target_changed" {
		t.Fatalf("actual Flow revalidation did not reject the cooling upstream target: %v", err)
	}
	r := inspectRouteFixture(t, m, query)
	if r.Accounts[0].Reason != "cooldown" || r.Accounts[0].Eligible || r.Models[0].NextRetryAt != until {
		t.Fatalf("diagnostics missed the upstream cooldown: %+v", r.Models[0])
	}
}

func TestResourceRoutesAccountInventoryIncludesUnregistered(t *testing.T) {
	m := NewManager(nil, nil, nil)
	t.Cleanup(m.CloseFlowControl)
	m.RegisterExecutor(fakeAdmitExecutor{})
	m.SetConfig(&config.Config{ResourceAllowlists: &config.ResourceAllowlists{Models: map[string][]string{"private": {}}}})
	retry := time.Now().UTC().Add(time.Hour)
	registerRouteFixture(t, m, &Auth{ID: t.Name() + "-a", Provider: "codex", ModelStates: map[string]*ModelState{"cooling": {Unavailable: true, NextRetryAfter: retry}}}, "private", "public", "public", "cooling")
	registerCapabilityTestAuth(t, m, &Auth{ID: t.Name() + "-b", Provider: "codex", Disabled: true, RefreshFailures: 1})
	registerCapabilityTestAuth(t, m, &Auth{ID: t.Name() + "-c", Provider: "codex", Status: StatusActive})
	registerRouteFixture(t, m, &Auth{ID: t.Name() + "-d", Provider: "codex", ModelStates: map[string]*ModelState{"cooling": {Unavailable: true, NextRetryAfter: retry}}}, "private", "cooling")
	q := ResourceRouteQuery{View: "accounts", KeyRef: session.CallerScope("guest"), Limit: 2}
	page := inspectRouteFixture(t, m, q)
	if page.Total != 4 || len(page.Models) != 0 || len(page.Accounts) != 2 || page.RequestFlow != nil {
		t.Fatalf("inventory = %+v", page)
	}
	first, second := page.Accounts[0], page.Accounts[1]
	if first.RegisteredModels != 3 || first.AuthorizedModels != 2 || first.EligibleModels != 1 || !first.Eligible || !first.NextRetryAt.IsZero() || first.Targets == nil || len(first.Targets) != 0 {
		t.Fatalf("unexpected model counts: %+v", first)
	}
	if second.Authorized || second.RegisteredModels != 0 || !second.ReauthRequired || second.Reason != "disabled" {
		t.Fatalf("disabled = %+v", second)
	}
	q.Offset = 2
	page = inspectRouteFixture(t, m, q)
	if page.Accounts[0].Reason != "unregistered" || page.Accounts[0].Authorized || page.Accounts[1].Reason != "cooldown" || !page.Accounts[1].NextRetryAt.Equal(retry) {
		t.Fatalf("page = %+v", page)
	}
	q.Model = "private"
	if _, err := m.InspectResourceRoutes(t.Context(), q); err == nil {
		t.Fatal("accepted model filter in account view")
	}
}

func TestResourceRoutesEvaluatesOnlyInventoryPage(t *testing.T) {
	m := NewManager(nil, nil, nil)
	t.Cleanup(m.CloseFlowControl)
	m.RegisterExecutor(fakeAdmitExecutor{})
	for _, suffix := range []string{"a", "b"} {
		registerRouteFixture(t, m, &Auth{ID: t.Name() + suffix, Provider: "codex"}, "z", "a", "b", "b")
	}
	var visited []string
	q := ResourceRouteQuery{Protocol: "chat", Limit: 1, Offset: 1, AcceptsModel: func(name string) bool {
		visited = append(visited, name)
		return true
	}}
	r := inspectRouteFixture(t, m, q)
	if r.Total != 3 || len(r.Models) != 1 || r.Models[0].Model != "b" || r.Models[0].Eligible != 2 || !slices.Equal(visited, []string{"b", "b"}) {
		t.Fatalf("inventory evaluated %v, got %+v", visited, r)
	}
	visited = nil
	q.Offset = 3
	if r = inspectRouteFixture(t, m, q); r.Total != 3 || len(r.Models) != 0 || len(visited) != 0 {
		t.Fatalf("empty inventory page evaluated %v, got %+v", visited, r)
	}
	q.Model = "a"
	if r = inspectRouteFixture(t, m, q); r.Total != 2 || len(r.Accounts) != 0 || r.Models[0].Eligible != 2 || len(visited) != 2 {
		t.Fatalf("detail skipped full summary: %+v", r)
	}
}

func TestResourceRoutesFixedPoolSuffixes(t *testing.T) {
	const provider = "openai-compatible-fixed"
	m := NewManager(nil, nil, nil)
	t.Cleanup(m.CloseFlowControl)
	m.RegisterExecutor(&replaceAwareExecutor{id: provider})
	m.SetConfig(&config.Config{
		OpenAICompatibility: []config.OpenAICompatibility{{Name: "fixed",
			APIKeyEntries: []config.OpenAICompatibilityAPIKey{{APIKey: "pool-fixture"}},
			Models:        []config.OpenAICompatibilityModel{{Name: "real(low)", Alias: "public"}, {Name: "real(high)", Alias: "public"}, {Name: "inherited", Alias: "public"}},
		}},
		ResourceAllowlists: &config.ResourceAllowlists{Models: map[string][]string{"real(high)": {}}},
	})
	a := &Auth{ID: t.Name(), Provider: provider, Attributes: map[string]string{AttributeSource: "config:fixed[0]", AttributeAPIKey: "pool-fixture", "compat_name": "fixed", "provider_key": provider}}
	registerRouteFixture(t, m, a, "public")
	for _, name := range []string{"public(medium)", "public(high)"} {
		r := inspectRouteFixture(t, m, ResourceRouteQuery{Model: name, KeyRef: session.CallerScope("guest")})
		targets := r.Accounts[0].Targets
		if len(targets) != 3 || targets[0].Model != "real(low)" || targets[1].Model != "real(high)" || !targets[0].Authorized || targets[1].Authorized || targets[2].Model != "inherited" {
			t.Fatalf("incorrect fixed or inherited suffixes: %+v", targets)
		}
	}
}
