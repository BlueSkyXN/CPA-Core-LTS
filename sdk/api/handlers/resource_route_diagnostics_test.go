package handlers

import (
	"slices"
	"testing"

	claudemodels "github.com/router-for-me/CLIProxyAPI/v8/internal/client/claude/models"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/registry"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/session"
)

func TestResourceRoutesEntryResolution(t *testing.T) {
	m := auth.NewManager(nil, nil, nil)
	t.Cleanup(m.CloseFlowControl)
	reg := registry.GetGlobalRegistry()
	publish := func(provider, model string) {
		t.Helper()
		id := t.Name() + "-" + provider
		m.RegisterExecutor(&explicitAutoStubExecutor{provider: provider})
		if _, err := m.Register(t.Context(), &auth.Auth{ID: id, Provider: provider, Status: auth.StatusActive}); err != nil {
			t.Fatal(err)
		}
		reg.RegisterClient(id, provider, []*registry.ModelInfo{{ID: model, SourceModelID: model}})
		t.Cleanup(func() { reg.UnregisterClient(id) })
	}
	const base = "route-entry-test"
	publish("gemini", base)
	publish("copilot", base+"(high)")
	publish("claude", base+"(low)")
	publish("codex", "auto(medium)")
	inspect := func(name, protocol string) auth.ResourceRouteReport {
		t.Helper()
		report, err := m.InspectResourceRoutes(t.Context(), auth.ResourceRouteQuery{Model: name, Protocol: protocol, KeyRef: session.CallerScope("guest"), ResolveProviders: RegisteredModelProviders, AcceptsModel: PassesTextRouteModelChecks})
		if err != nil {
			t.Fatal(err)
		}
		return report
	}
	for _, tc := range []struct{ model, provider string }{{base + "(high)", "copilot"}, {base + "(low)", "gemini"}, {"auto(medium)", "codex"}} {
		r := inspect(tc.model, "chat")
		var eligible []string
		for _, a := range r.Accounts {
			if a.Eligible {
				eligible = append(eligible, a.Provider)
			}
		}
		if !slices.Equal(eligible, []string{tc.provider}) || r.Models[0].Eligible != 1 || slices.Contains(r.Warnings, "auto_unresolved") {
			t.Errorf("%s: eligible=%v warnings=%v, want %s", tc.model, eligible, r.Warnings, tc.provider)
		}
		if !slices.Contains(inspect("", "chat").Models, r.Models[0]) {
			t.Errorf("%s: inventory differs from detail summary %+v", tc.model, r.Models[0])
		}
	}
	display := claudemodels.EnsureClaudeModelIDPrefix(base)
	for _, denied := range []string{"", display, base} {
		cfg := &config.Config{}
		if denied != "" {
			cfg.ResourceAllowlists = &config.ResourceAllowlists{Models: map[string][]string{denied: {}}}
		}
		m.SetConfig(cfg)
		r := inspect(display+"(medium)", "messages")
		if r.Model != base || len(r.Accounts) != 1 || r.Accounts[0].Authorized != (denied == "") || r.Accounts[0].Eligible != (denied == "") {
			t.Errorf("Claude display and resolved permissions (denied=%q): %+v", denied, r)
		}
	}
	if r := inspect(display, "chat"); r.Total != 0 {
		t.Error("Claude-specific display name decoded for chat")
	}
}
