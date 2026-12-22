package management

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/gin-gonic/gin"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/pluginhost"
	coreauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	coresession "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/session"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginapi"
)

func queryResourceDiagnostics(h *Handler, body string, revisions ...string) *httptest.ResponseRecorder {
	w := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(w)
	c.Request = httptest.NewRequest(http.MethodPost, "/resource-diagnostics", strings.NewReader(body))
	c.Request.Header.Set("Content-Type", "application/json")
	for _, revision := range revisions {
		c.Request.Header.Add("If-Match", revision)
	}
	h.QueryResourceDiagnostics(c)
	return w
}

func TestResourceDiagnosticsStrictScopeAndBounds(t *testing.T) {
	cfg := &config.Config{}
	cfg.APIKeys = []string{"fixture-caller"}
	manager := coreauth.NewManager(nil, nil, nil)
	defer manager.CloseFlowControl()
	manager.SetConfig(cfg)
	h := NewHandler(cfg, "", manager)
	for i, body := range []string{
		"", "null", "[]", "{} {}", `{"key_ref":null}`, `{"key_ref":1}`, `{"KEY_REF":""}`,
		`{"key_ref":"fixture-caller","key_ref":""}`, `{"model":"a","model":"b"}`, `{"api_key":"fixture-caller"}`,
		`{"key_ref":"fixture-caller"}`, fmt.Sprintf(`{"key_ref":%q}`, coresession.CallerScope("stale")),
		`{"protocol":"unknown"}`, `{"model":"fixture-caller"}`, `{"model":"\u0000"}`, `{"model":" "}`,
		`{"model":"/private/example.json"}`, `{"model":"example@example.invalid"}`, `{"model":"C:\\private\\file.json"}`,
		`{"model":"sk-opaque-input"}`, `{"model":"../path"}`, `{"protocol":""}`,
		`{"view":"bogus"}`, `{"view":"accounts","model":"sample"}`,
		`{"offset":-1}`, `{"offset":10001}`, `{"limit":0}`, `{"limit":201}`, `{"limit":1.5}`,
		`{"limit":null}`, `{"model":"` + strings.Repeat("a", 257) + `"}`, "{}" + strings.Repeat(" ", 4096),
	} {
		w := queryResourceDiagnostics(h, body)
		if w.Code != http.StatusBadRequest || (w.Body.String() != `{"error":"invalid_resource_query"}` && w.Body.String() != `{"error":"invalid_key_ref"}`) {
			t.Errorf("case %d: expected a fixed 400 response, got %d", i, w.Code)
		}
	}

	ref := coresession.CallerScope(cfg.APIKeys[0])
	cfg.APIKeys = []string{"new-fixture-caller"}
	h.SetConfig(cfg)
	if w := queryResourceDiagnostics(h, fmt.Sprintf(`{"key_ref":%q}`, ref)); w.Code != http.StatusBadRequest {
		t.Fatalf("old caller scope after rotation returned %d", w.Code)
	}
}

func TestResourceDiagnosticsReferenceCatalog(t *testing.T) {
	cfg := &config.Config{CodexKey: []config.CodexKey{{CredentialID: "Team", APIKey: "fixture-upstream"}}}
	cfg.APIKeys = []string{"fixture-caller", "", "fixture-caller", "fixture-other"}
	manager := coreauth.NewManager(nil, nil, nil)
	defer manager.CloseFlowControl()
	manager.SetConfig(cfg)
	h := NewHandler(cfg, "", manager)
	check := func(body string) resourceDiagnosticsResponse {
		t.Helper()
		w := queryResourceDiagnostics(h, body)
		if w.Code != http.StatusOK || w.Header().Get("Cache-Control") != "no-store" || strings.Contains(w.Body.String(), "fixture-") {
			t.Fatalf("expected a non-cacheable response without key material, status %d", w.Code)
		}
		var result resourceDiagnosticsResponse
		if err := json.Unmarshal(w.Body.Bytes(), &result); err != nil {
			t.Fatal(err)
		}
		if result.SchemaVersion != 1 || result.Keys == nil || result.CredentialIDs == nil || result.Models == nil || result.Accounts == nil || result.Warnings == nil {
			t.Fatal("missing resource diagnostics schema or arrays")
		}
		return result
	}
	result := check("{}")
	if result.KeyRef != "" || result.Protocol != "any" || result.Offset != 0 || result.Limit != 100 || result.SampledAt.IsZero() {
		t.Fatal("invalid defaults for global inventory")
	}
	if len(result.Keys) != 2 || result.Keys[0].Ref != coresession.CallerScope(cfg.APIKeys[0]) || result.Keys[0].Label != "API Key 1" ||
		result.Keys[1].Ref != coresession.CallerScope(cfg.APIKeys[3]) || result.Keys[1].Label != "API Key 4" || !slices.Equal(result.CredentialIDs, []string{"team"}) {
		t.Fatal("credential names or caller labels do not match configuration")
	}

	cfg.APIKeys = make([]string, maxDiagnosticReferences+1)
	for i := range cfg.APIKeys {
		cfg.APIKeys[i] = fmt.Sprintf("fixture-%d", i)
	}
	h.SetConfig(cfg)
	manager.SetConfig(cfg)
	limited := check(`{"offset":10000,"limit":200}`)
	if !limited.Partial || !slices.Contains(limited.Warnings, "partial") || len(limited.Keys) != maxDiagnosticReferences {
		t.Fatal("truncated reference catalog must report partial results")
	}
	last := coresession.CallerScope(cfg.APIKeys[maxDiagnosticReferences])
	selected := check(fmt.Sprintf(`{"key_ref":%q}`, last))
	if !selected.Partial || len(selected.Keys) != maxDiagnosticReferences || selected.Keys[maxDiagnosticReferences-1].Ref != last {
		t.Fatal("the selected configured caller must remain available outside the default directory window")
	}
}

func TestResourceDiagnosticsDirectoryUsesReviewedFile(t *testing.T) {
	const body = `{"view":"directory"}`
	old := []byte("access:\n  api-keys: [first, second]\n")
	latest := []byte("access:\n  api-keys: [second, first]\n")
	path := filepath.Join(t.TempDir(), "config.yaml")
	if err := os.WriteFile(path, latest, 0600); err != nil {
		t.Fatal(err)
	}
	previous, err := config.ParsePreparedConfigBytes(old)
	if err != nil {
		t.Fatal(err)
	}
	manager := coreauth.NewManager(nil, nil, nil)
	defer manager.CloseFlowControl()
	manager.SetConfig(previous)
	h := NewHandler(previous, path, manager)
	rev := configRevision(latest)
	for _, tc := range []struct {
		headers []string
		status  int
	}{{nil, 428}, {[]string{configRevision(old)}, 412}, {[]string{rev, rev}, 412}, {[]string{"*"}, 412}} {
		if w := queryResourceDiagnostics(h, body, tc.headers...); w.Code != tc.status {
			t.Fatalf("expected status %d, got %d", tc.status, w.Code)
		}
	}
	w := queryResourceDiagnostics(h, body, rev)
	var result resourceDiagnosticsResponse
	if w.Code != http.StatusOK || w.Header().Get("ETag") != rev || json.Unmarshal(w.Body.Bytes(), &result) != nil ||
		len(result.Keys) != 2 || result.Keys[0].Ref != coresession.CallerScope("second") || result.Keys[0].Label != "API Key 1" ||
		strings.Contains(w.Body.String(), "first") || strings.Contains(w.Body.String(), "second") || strings.Contains(w.Body.String(), "accounts") {
		t.Fatalf("directory must use the v8 file revision even before watcher reload, got status %d", w.Code)
	}
	if w := queryResourceDiagnostics(h, `{"view":"directory","offset":0}`, rev); w.Code != http.StatusBadRequest {
		t.Fatalf("directory accepted a routing parameter: %d", w.Code)
	}
	accepted, err := config.ParsePreparedConfigBytes(latest)
	if err != nil {
		t.Fatal(err)
	}
	h.SetConfig(accepted)
	if w := queryResourceDiagnostics(h, "{}"); w.Code != http.StatusServiceUnavailable {
		t.Fatalf("accepted config was mixed with older routing policy: %d", w.Code)
	}
	manager.SetConfig(accepted)
	if w := queryResourceDiagnostics(h, "{}"); w.Code != http.StatusOK {
		t.Fatalf("route query failed after reload: %d", w.Code)
	}
}

func TestResourceDiagnosticsLocalOnly(t *testing.T) {
	cfg := &config.Config{}
	if w := queryResourceDiagnostics(NewHandler(cfg, "", nil), "{}"); w.Code != http.StatusServiceUnavailable {
		t.Fatalf("missing manager returned %d", w.Code)
	}
	manager := coreauth.NewManager(nil, nil, nil)
	defer manager.CloseFlowControl()
	home := cfg.CloneForRuntime()
	home.Home.Enabled = true
	h := NewHandler(home, "", manager)
	if w := queryResourceDiagnostics(h, "{}"); w.Code != http.StatusNotFound {
		t.Fatalf("Home management config returned %d", w.Code)
	}
	h.SetConfig(cfg)
	manager.SetConfig(home)
	if w := queryResourceDiagnostics(h, "{}"); w.Code != http.StatusNotFound {
		t.Fatalf("Home runtime returned %d", w.Code)
	}
}

type diagnosticScheduler struct{ called bool }

func (s *diagnosticScheduler) Pick(context.Context, pluginapi.SchedulerPickRequest) (pluginapi.SchedulerPickResponse, error) {
	s.called = true
	return pluginapi.SchedulerPickResponse{}, nil
}

func TestResourceDiagnosticsSchedulerWarning(t *testing.T) {
	manager := coreauth.NewManager(nil, nil, nil)
	defer manager.CloseFlowControl()
	host := pluginhost.New()
	manager.SetPluginScheduler(host)
	h := NewHandler(&config.Config{}, "", manager)
	h.SetPluginHost(host)
	check := func(active bool) {
		t.Helper()
		w := queryResourceDiagnostics(h, "{}")
		var result resourceDiagnosticsResponse
		if w.Code != http.StatusOK || json.Unmarshal(w.Body.Bytes(), &result) != nil || slices.Contains(result.Warnings, "dynamic_scheduler") != active {
			t.Fatalf("incorrect scheduler warning with active=%v, status=%d", active, w.Code)
		}
	}
	check(false)
	scheduler := &diagnosticScheduler{}
	host.RegisterPluginForTest("fixture", pluginapi.Plugin{Capabilities: pluginapi.Capabilities{Scheduler: scheduler}})
	check(true)
	if scheduler.called {
		t.Fatal("diagnostics invoked scheduler plugin")
	}
}
