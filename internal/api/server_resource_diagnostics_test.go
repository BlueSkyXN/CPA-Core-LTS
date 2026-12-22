package api

import (
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"testing"

	"github.com/router-for-me/CLIProxyAPI/v8/internal/registry"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	coresession "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/session"
)

func TestResourceDiagnosticsManagementRoute(t *testing.T) {
	const path = "/v0/management/resource-diagnostics"
	const managementKey = "fixture-management"
	t.Setenv("MANAGEMENT_PASSWORD", managementKey)
	server, cfg, executor := newResourceAccessServer(t)
	defer server.handlers.AuthManager.CloseFlowControl()
	for _, key := range []string{"", resourceOwner} {
		w := serveResourceRequest(server, http.MethodPost, path, "Authorization", "Bearer "+key, "{}")
		if w.Code != http.StatusUnauthorized {
			t.Fatalf("expected protected route, got %d", w.Code)
		}
	}
	query := func(body string) auth.ResourceRouteReport {
		t.Helper()
		w := serveResourceRequest(server, http.MethodPost, path, "Authorization", "Bearer "+managementKey, body)
		if w.Code != http.StatusOK {
			t.Fatalf("diagnostics status=%d", w.Code)
		}
		for _, secret := range []string{managementKey, resourceOwner, resourceGuest, "resource-virtual", "/fixture/", "resource-team.json", "resource-public.json"} {
			if strings.Contains(w.Body.String(), secret) {
				t.Fatal("diagnostics exposed raw caller or account identity")
			}
		}
		var report auth.ResourceRouteReport
		if err := json.Unmarshal(w.Body.Bytes(), &report); err != nil {
			t.Fatal(err)
		}
		return report
	}
	if page := query(`{"limit":1}`); len(page.Models) != 1 || page.Total < 2 || len(page.Accounts) != 0 {
		t.Fatal("inventory must paginate models without expanding accounts")
	}
	if page := query(`{"view":"accounts","limit":1}`); len(page.Models) != 0 || page.Total != 2 || len(page.Accounts) != 1 || page.Accounts[0].RegisteredModels == 0 {
		t.Fatal("account view must paginate credentials separately from model inventory")
	}
	for _, tc := range []struct {
		key  string
		want int
	}{{"", 2}, {resourceOwner, 2}, {resourceGuest, 1}} {
		ref := coresession.CallerScope(tc.key)
		result := query(fmt.Sprintf(`{"key_ref":%q,"model":"resource-shared","protocol":"chat"}`, ref))
		if result.Protocol != "chat" || result.KeyRef != ref || len(result.Models) != 1 || result.Models[0].Registered != 2 ||
			result.Models[0].Authorized != tc.want || len(result.Accounts) != 2 || result.Total != 2 {
			t.Fatalf("incorrect detail for scope expecting %d authorized accounts: %+v", tc.want, result.Models)
		}
	}
	registry.GetGlobalRegistry().RegisterClient("resource-public.json", "codex", []*registry.ModelInfo{
		{ID: "gpt-image-2"}, {ID: "fixture/grok-tts"},
	})
	for _, model := range []string{"gpt-image-2", "fixture/grok-tts"} {
		page := query(fmt.Sprintf(`{"protocol":"responses","model":%q}`, model))
		if len(page.Accounts) != 1 || page.Accounts[0].Eligible || page.Accounts[0].Reason != "unsupported_protocol" {
			t.Fatal("dedicated image or speech model passed conversational entry checks")
		}
	}
	if executor.publicCalls.Load() != 0 || executor.reservedCalls.Load() != 0 || executor.calls.Load() != 0 {
		t.Fatal("diagnostics dispatched a model request")
	}
	home := cfg.CloneForRuntime()
	home.Home.Enabled = true
	server.cfgMu.Lock()
	server.cfg = home
	server.cfgMu.Unlock()
	if w := serveResourceRequest(server, http.MethodPost, path, "Authorization", "Bearer "+managementKey, "{}"); w.Code != http.StatusNotFound {
		t.Fatalf("Home exposed diagnostics with status %d", w.Code)
	}
}
