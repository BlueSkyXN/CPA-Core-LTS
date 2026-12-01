package cliproxy

import (
	"context"
	"fmt"
	"slices"
	"testing"
	"time"

	"github.com/MoeForge/moego/ojson"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/auth/copilot"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/pluginhost"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/registry"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/api/handlers"
	coreauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/config"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginapi"
)

// LTS: Copilot is the plugin-owned provider and keeps the plugin's bare route
// IDs. Upstream's built-in provider shares the name, so the conductor applies
// its published-route rules to these credentials; the routes must therefore be
// published in the shape those rules resolve.
type ltsCopilotPlugin struct {
	copilotPluginCatalog
	models []string
}

func (p *ltsCopilotPlugin) Identifier() string { return copilot.Provider }

func (p *ltsCopilotPlugin) Execute(_ context.Context, req pluginapi.ExecutorRequest) (pluginapi.ExecutorResponse, error) {
	p.models = append(p.models, req.Model)
	return pluginapi.ExecutorResponse{Payload: fmt.Appendf(nil, `{"id":"chatcmpl-lts","object":"chat.completion","model":%q,"choices":[{"index":0,"message":{"role":"assistant","content":"ok"},"finish_reason":"stop"}],"usage":{"prompt_tokens":1,"completion_tokens":1,"total_tokens":2}}`, req.Model)}, nil
}

func (*ltsCopilotPlugin) ExecuteStream(context.Context, pluginapi.ExecutorRequest) (pluginapi.ExecutorStreamResponse, error) {
	return pluginapi.ExecutorStreamResponse{}, nil
}

func (*ltsCopilotPlugin) CountTokens(context.Context, pluginapi.ExecutorRequest) (pluginapi.ExecutorResponse, error) {
	return pluginapi.ExecutorResponse{}, nil
}

func (*ltsCopilotPlugin) HttpRequest(context.Context, pluginapi.ExecutorHTTPRequest) (pluginapi.ExecutorHTTPResponse, error) {
	return pluginapi.ExecutorHTTPResponse{}, nil
}

func TestCopilotPluginExecutorPublishesBareRoutes(t *testing.T) {
	cfg := &config.Config{
		OAuthExcludedModels: map[string][]string{copilot.Provider: {"hidden"}},
		OAuthModelAlias: map[string][]config.OAuthModelAlias{copilot.Provider: {
			{Name: "alpha", Alias: "plugin-copilot-chat", Fork: true},
		}},
	}
	manager := coreauth.NewManager(nil, &coreauth.RoundRobinSelector{}, nil)
	manager.SetConfig(cfg)
	manager.SetOAuthModelAlias(cfg.OAuthModelAlias)
	plugin := &ltsCopilotPlugin{copilotPluginCatalog: copilotPluginCatalog{models: []pluginapi.ModelInfo{
		{ID: "alpha", DisplayName: "Plugin Alpha"},
		{ID: "gemini-4-argon"},
		{ID: "hidden"},
	}}}
	host := pluginhost.New()
	host.RegisterPluginForTest(t.Name(), pluginapi.Plugin{Capabilities: pluginapi.Capabilities{
		ModelProvider:         plugin,
		Executor:              plugin,
		ExecutorModelScope:    pluginapi.ExecutorModelScopeOAuth,
		ExecutorInputFormats:  []string{"openai"},
		ExecutorOutputFormats: []string{"openai"},
	}})
	reg := registry.GetGlobalRegistry()
	host.RegisterModels(t.Context(), reg)
	host.RegisterExecutors(manager, reg)
	service := &Service{cfg: cfg, coreManager: manager, pluginHost: host}

	// LTS plugin credentials carry the GitHub grant only, never the upstream
	// API token the built-in provider's account catalog requires.
	auth, errRegister := manager.Register(t.Context(), &coreauth.Auth{
		ID: t.Name(), Provider: copilot.Provider, Status: coreauth.StatusActive,
		Metadata: map[string]any{"type": "copilot", "auth_mode": "oauth", "github_token": "gho_test_fixture"},
	})
	if errRegister != nil {
		t.Fatal(errRegister)
	}
	t.Cleanup(func() { reg.UnregisterClient(auth.ID) })
	if !service.refreshModelRegistrationForAuth(auth) {
		t.Fatal("failed to publish plugin catalog")
	}

	registered := reg.GetModelsForClient(auth.ID)
	for _, want := range []struct{ id, source, display string }{
		{"alpha", "alpha", "Plugin Alpha"},
		{"plugin-copilot-chat", "alpha", "Plugin Alpha"},
		{"gemini-4-argon", "gemini-4-argon", ""},
	} {
		if !slices.ContainsFunc(registered, func(info *registry.ModelInfo) bool {
			return info.ID == want.id && info.SourceModelID == want.source && info.DisplayName == want.display
		}) {
			t.Fatalf("missing published route %+v in %#v", want, registered)
		}
	}
	for _, unexpected := range []string{"hidden", "copilot/alpha", "copilot/gemini-4-argon"} {
		if slices.ContainsFunc(registered, func(info *registry.ModelInfo) bool { return info.ID == unexpected }) {
			t.Errorf("unexpected published model %q", unexpected)
		}
	}
	for route, want := range map[string]string{
		"alpha":                    "alpha",
		"alpha(high)":              "alpha(high)",
		"plugin-copilot-chat":      "alpha",
		"plugin-copilot-chat(low)": "alpha(low)",
		"gemini-4-argon":           "gemini-4-argon",
	} {
		if got := manager.ResolveExecutionModel(auth, route); got != want {
			t.Errorf("execution model for %q = %q, want %q", route, got, want)
		}
	}

	// Every route selects the credential through the published-route rules and
	// reaches the plugin with its source model; the thinking suffix is applied
	// by the host and a non-forced alias answers with the source model.
	base := handlers.NewBaseAPIHandlers(&cfg.SDKConfig, manager)
	for _, tc := range []struct{ route, response, upstream string }{
		{"alpha", "alpha", "alpha"},
		{"plugin-copilot-chat", "alpha", "alpha"},
		{"gemini-4-argon(high)", "gemini-4-argon", "gemini-4-argon"},
	} {
		payload := fmt.Appendf(nil, `{"model":%q,"messages":[{"role":"user","content":"hello"}]}`, tc.route)
		body, _, errMsg := base.ExecuteWithAuthManager(t.Context(), "openai", tc.route, payload, "")
		if errMsg != nil {
			t.Fatalf("request for %q failed: %v", tc.route, errMsg.Error)
		}
		if got := ojson.GetBytesNoCopy(body, "model").String(); got != tc.response {
			t.Errorf("route %q returned response model %q, want %q", tc.route, got, tc.response)
		}
	}
	if want := []string{"alpha", "alpha", "gemini-4-argon"}; !slices.Equal(plugin.models, want) {
		t.Errorf("models reaching the plugin = %q, want %q", plugin.models, want)
	}
}

func TestLTSUnavailableCopilotPluginLeavesCatalogUnpublished(t *testing.T) {
	manager := coreauth.NewManager(nil, nil, nil)
	s := &Service{cfg: &config.Config{}, coreManager: manager, pluginHost: pluginhost.New()}
	auth, err := manager.Register(t.Context(), &coreauth.Auth{ID: t.Name(), Provider: copilot.Provider,
		Metadata: map[string]any{"access_token": "fixture-only", "base_url": "https://api.individual.githubcopilot.com"}})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { GlobalModelRegistry().UnregisterClient(auth.ID) })
	s.refreshModelRegistrationForAuth(auth)
	r := &copilotCatalogRefresher{service: s, jobs: make(chan *copilotCatalogJob, 1), states: make(map[string]*copilotCatalogState)}
	r.reconcileID(t.Context(), auth.ID, time.Now())
	if len(r.jobs) != 0 || len(GlobalModelRegistry().GetModelsForClient(auth.ID)) != 0 {
		t.Fatal("a missing plugin activated native Copilot discovery")
	}
}
