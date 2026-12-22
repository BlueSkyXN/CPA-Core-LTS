package api

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	coreexecutor "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
)

const liveRequestsURL = "/v0/management/live-requests"

func TestLiveRequestsManagementProtection(t *testing.T) {
	t.Setenv("MANAGEMENT_PASSWORD", "fixture-management")
	server := newTestServer(t)
	defer server.handlers.AuthManager.CloseFlowControl()
	get := func(key string) int {
		return serveResourceRequest(server, http.MethodGet, liveRequestsURL, "Authorization", "Bearer "+key, "").Code
	}
	for _, key := range []string{"", "test-key"} {
		if got := get(key); got != http.StatusUnauthorized {
			t.Fatalf("missing or client credential: status=%d", got)
		}
	}
	if got := get("fixture-management"); got != http.StatusOK {
		t.Fatalf("management status=%d", got)
	}
	home := server.getConfig().CloneForRuntime()
	home.Home.Enabled = true
	server.cfgMu.Lock()
	server.cfg = home
	server.cfgMu.Unlock()
	if got := get("fixture-management"); got != http.StatusNotFound {
		t.Fatalf("Home mode returned %d", got)
	}
}

type liveRequestBlockingExecutor struct {
	serverResponsesWebsocketCaptureExecutor
	entered chan struct{}
	release chan struct{}
}

func (e *liveRequestBlockingExecutor) Execute(ctx context.Context, _ *auth.Auth, _ coreexecutor.Request, _ coreexecutor.Options) (coreexecutor.Response, error) {
	e.entered <- struct{}{}
	select {
	case <-ctx.Done():
		return coreexecutor.Response{}, ctx.Err()
	case <-e.release:
		return coreexecutor.Response{Payload: []byte(`{"id":"fixture-response","choices":[]}`)}, nil
	}
}

func TestLiveRequestsDuringExecution(t *testing.T) {
	for _, tc := range []struct {
		name      string
		recording bool
	}{{"statistics off", false}, {"statistics on", true}} {
		t.Run(tc.name, func(t *testing.T) {
			const managementKey = "fixture-management"
			const model = "live-requests-fixture"
			const privateID = "upstream-private@example.invalid.json"
			const clientID = "b26fa712-cb5f-47d6-9925-29be75dc407a"
			t.Setenv("MANAGEMENT_PASSWORD", managementKey)
			server := newTestServer(t)
			manager := server.handlers.AuthManager
			defer manager.CloseFlowControl()
			cfg := server.getConfig().CloneForRuntime()
			cfg.UsageStatisticsEnabled = tc.recording
			manager.SetConfig(cfg)
			exec := &liveRequestBlockingExecutor{entered: make(chan struct{}, 2), release: make(chan struct{})}
			manager.RegisterExecutor(exec)
			a := registerCodexSearchCredential(t, server, privateID, model)

			var wg sync.WaitGroup
			defer wg.Wait()
			release := sync.OnceFunc(func() { close(exec.release) })
			defer release()
			done := make(chan int, 2)
			ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
			defer cancel()
			for range 2 {
				wg.Go(func() {
					body := `{"model":"live-requests-fixture(private-suffix)","messages":[{"role":"user","content":"private-prompt"}]}`
					req := httptest.NewRequestWithContext(ctx, http.MethodPost, "/v1/chat/completions", strings.NewReader(body))
					req.Header.Set("Authorization", "Bearer test-key")
					req.Header.Set("Content-Type", "application/json")
					req.Header.Set("X-Request-Id", clientID)
					req.Header.Set("X-Session-Id", "private-session")
					rec := httptest.NewRecorder()
					server.engine.ServeHTTP(rec, req)
					done <- rec.Code
				})
				select {
				case <-exec.entered:
				case status := <-done:
					t.Fatalf("request ended before reaching executor: status=%d", status)
				case <-ctx.Done():
					t.Fatal("request did not reach executor")
				}
			}
			get := func(path string) []byte {
				t.Helper()
				w := serveResourceRequest(server, http.MethodGet, path, "Authorization", "Bearer "+managementKey, "")
				if w.Code != http.StatusOK {
					t.Fatalf("management read returned %d", w.Code)
				}
				for _, private := range []string{managementKey, "test-key", privateID, "private-prompt", "private-session", "private-suffix", clientID} {
					if strings.Contains(w.Body.String(), private) {
						t.Fatal("private input or credential in management response")
					}
				}
				return w.Body.Bytes()
			}
			read := func(suffix string) auth.LiveRequestsSnapshot {
				t.Helper()
				var snapshot auth.LiveRequestsSnapshot
				raw := get(liveRequestsURL + suffix)
				if err := json.Unmarshal(raw, &snapshot); err != nil {
					t.Fatal(err)
				}
				var wire struct {
					Version   int                          `json:"schema_version"`
					SampledAt time.Time                    `json:"sampled_at"`
					Active    int                          `json:"active_accounts"`
					Requests  []map[string]json.RawMessage `json:"requests"`
					Accounts  []map[string]json.RawMessage `json:"accounts"`
				}
				if json.Unmarshal(raw, &wire) != nil || wire.Version != 1 || wire.SampledAt.IsZero() || wire.Active != snapshot.ActiveAccounts || wire.Requests == nil || wire.Accounts == nil {
					t.Fatal("invalid live requests wire contract")
				}
				for _, row := range wire.Requests {
					for name := range row {
						switch name {
						case "id", "model", "operation", "stage", "started_at", "elapsed_ms", "attempts", "bytes", "account_changed", "model_changed", "model_fallback", "provider", "account_ref", "auth_index", "upstream_model", "first_byte_ms", "last_activity_ms", "ttft_ms", "ttfa_ms", "diagnostics_id":
						default:
							t.Fatalf("unexpected live request field %q", name)
						}
					}
				}
				for _, account := range wire.Accounts {
					for name := range account {
						switch name {
						case "account_ref", "auth_index", "provider", "active":
						default:
							t.Fatalf("unexpected live account field %q", name)
						}
					}
				}
				return snapshot
			}
			all := read("")
			if all.Total != 2 || all.Partial || len(all.Requests) != 2 || all.ActiveAccounts != 1 || len(all.Accounts) != 1 || all.Accounts[0].Active != 2 || all.Accounts[0].AccountRef != auth.FlowAccountReference(a) {
				t.Fatal("two waiting operations should share one active account")
			}
			for _, row := range all.Requests {
				if uuid.Validate(row.ID) != nil || row.Model != model || row.UpstreamModel != model || row.Operation != "execute" || row.Stage != "waiting" || row.Attempts != 1 || row.Provider != "codex" || row.AccountRef != all.Accounts[0].AccountRef {
					t.Fatal("invalid waiting operation or account linkage")
				}
				if tc.recording {
					if _, ok := manager.CacheDiagnostics(row.DiagnosticsID); !ok {
						t.Fatal("live operation lacks a matching diagnostics record")
					}
				} else if row.DiagnosticsID != "" {
					t.Fatal("statistics disabled but diagnostics ID exposed")
				}
			}
			if all.Requests[0].ID == all.Requests[1].ID || all.Requests[0].StartedAt.After(all.Requests[1].StartedAt) {
				t.Fatal("expected distinct operations, oldest first")
			}
			page := read("?limit=1")
			if !page.Partial || page.Total != 2 || len(page.Requests) != 1 || page.Requests[0].ID != all.Requests[0].ID || len(page.Accounts) != 1 || page.Accounts[0].Active != 2 {
				t.Fatal("detail limit changed totals or account concurrency")
			}
			var legacy map[string]json.RawMessage
			if err := json.Unmarshal(get("/v8/management/observability/requests/in-flight"), &legacy); err != nil {
				t.Fatal(err)
			}
			if len(legacy) != 3 || string(legacy["in_flight"]) != "2" || legacy["oldest_started_at"] == nil || legacy["by_provider"] == nil {
				t.Fatal("v8 count-only response changed")
			}

			release()
			for range 2 {
				select {
				case code := <-done:
					if code != http.StatusOK {
						t.Fatalf("model request status=%d", code)
					}
				case <-ctx.Done():
					t.Fatal("request did not finish after release")
				}
			}
			if after := read(""); after.Total != 0 || len(after.Requests) != 0 || len(after.Accounts) != 0 {
				t.Fatal("completed operations retained in live snapshot")
			}
		})
	}
}
