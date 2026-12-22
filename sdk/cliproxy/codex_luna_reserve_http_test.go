package cliproxy

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/MoeForge/moego/ojson"
	"github.com/gorilla/websocket"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/api"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/redisqueue"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/registry"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/runtime/executor"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/usage"
	coreauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/session"
)

type reserveHTTPTransport struct {
	probes, inferences atomic.Int32
	eligible           bool
}

func (rt *reserveHTTPTransport) RoundTripperFor(*coreauth.Auth) http.RoundTripper { return rt }

func (rt *reserveHTTPTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	var status int
	var body string
	switch req.URL.Path {
	case "/backend-api/wham/usage":
		rt.probes.Add(1)
		status, body = http.StatusServiceUnavailable, "private-probe-response"
		if rt.eligible {
			status, body = http.StatusOK, `{"account_id":"private-account","user_id":"fixture","plan_type":"plus","rate_limit":{"allowed":false},"rate_limit_upsell":{"banner_type":"luna_reserve"},"additional_rate_limits":[{"limit_name":"gpt-reserve","metered_feature":"base_model_inference","rate_limit":{"allowed":true,"limit_reached":false}}]}`
		}
	case "/backend-api/codex/responses":
		if rt.inferences.Add(1) > 1 && rt.eligible && rt.probes.Load() == 1 {
			body = `data: {"type":"response.completed","response":{"id":"resp_test","object":"response","status":"completed","model":"gpt-reserve","output":[{"type":"message","role":"assistant","content":[{"type":"output_text","text":"reserve-ready"}]}]}}` + "\n\n"
			return &http.Response{Request: req, StatusCode: 200, Header: http.Header{"Content-Type": {"text/event-stream"}}, Body: io.NopCloser(strings.NewReader(body))}, nil
		}
		status = http.StatusTooManyRequests
		body = `{"error":{"type":"usage_limit_reached","message":"ordinary limit","resets_in_seconds":60}}`
	default:
		return nil, fmt.Errorf("unexpected upstream operation %s", req.Method)
	}
	return &http.Response{
		Request: req, StatusCode: status, Header: http.Header{"Content-Type": {"application/json"}},
		Body: io.NopCloser(strings.NewReader(body)),
	}, nil
}

func reserveRequestTrace(t *testing.T, handler http.Handler, managementKey, authID string) ojson.Result {
	t.Helper()
	get := func(path string) ojson.Result {
		t.Helper()
		req := httptest.NewRequest(http.MethodGet, "/v0/management/cache-diagnostics/"+path, nil)
		req.Header.Set("X-Management-Key", managementKey)
		res := httptest.NewRecorder()
		handler.ServeHTTP(res, req)
		if res.Code != http.StatusOK || strings.Contains(res.Body.String(), "private-") || strings.Contains(res.Body.String(), authID) {
			t.Fatalf("diagnostics response unavailable or unsanitized (HTTP %d)", res.Code)
		}
		return ojson.ParseBytes(res.Body.Bytes())
	}
	rows := get("traces").Get("items").Array()
	if len(rows) != 1 {
		t.Fatalf("got %d request traces, want 1", len(rows))
	}
	return get("requests/" + rows[0].Get("diagnostics_id").String())
}

func TestLunaReserveProbeFailureHTTPDiagnostics(t *testing.T) {
	managementKey := t.Name()
	t.Setenv("MANAGEMENT_PASSWORD", managementKey)
	defer redisqueue.SetEnabled(redisqueue.Enabled())
	defer redisqueue.SetUsageStatisticsEnabled(redisqueue.UsageStatisticsEnabled())
	defer usage.SetStatisticsEnabled(usage.StatisticsEnabled())
	for _, tc := range []struct {
		mode, model, message string
		inferences           int
	}{
		{"manual", "gpt-reserve", "Luna Reserve is not available for this Codex account", 0},
		{"auto", "gpt-test-source", "ordinary limit", 1},
		{"denied", "gpt-test-source", "ordinary limit", 1},
	} {
		for _, stream := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/stream=%t", tc.mode, stream), func(t *testing.T) {
				cfg := &config.Config{UsageStatisticsEnabled: true, CommercialMode: true}
				cfg.RemoteManagement.DisableControlPanel = true
				cfg.Codex.LunaReserve = config.CodexLunaReserveConfig{Enabled: true, AutoFallback: tc.mode != "manual"}
				if tc.mode == "denied" {
					cfg.ResourceAllowlists = &config.ResourceAllowlists{Models: map[string][]string{"gpt-reserve": {session.CallerScope("other")}}}
				}
				server, rt, a := reserveTestServer(t, cfg)
				payload := fmt.Sprintf(`{"model":%q,"input":"hello","stream":%t}`, tc.model, stream)
				req := httptest.NewRequest(http.MethodPost, "/v1/responses", strings.NewReader(payload))
				req.Header.Set("Content-Type", "application/json")
				res := httptest.NewRecorder()
				server.Handler().ServeHTTP(res, req)
				if res.Code != http.StatusTooManyRequests || ojson.GetBytes(res.Body.Bytes(), "error.message").String() != tc.message ||
					strings.Contains(res.Body.String(), "private-") {
					t.Fatalf("probe failure changed client error (HTTP %d)", res.Code)
				}
				wantProbes := int32(1)
				if tc.mode == "denied" {
					wantProbes = 0
				}
				if rt.probes.Load() != wantProbes || int(rt.inferences.Load()) != tc.inferences {
					t.Fatalf("probes=%d inferences=%d", rt.probes.Load(), rt.inferences.Load())
				}

				// 被跳过的候选仍应能从原请求的诊断记录中查到，且不增加推理次数。
				trace := reserveRequestTrace(t, server.Handler(), managementKey, a.ID)
				if got := len(trace.Get("attempts").Array()); got != tc.inferences {
					t.Fatalf("trace has %d inference attempts, want %d", got, tc.inferences)
				}
				events := trace.Get(`events.#(method=="luna_reserve")#`).Array()
				if len(events) != 1 {
					t.Fatalf("got %d Reserve decisions, want 1", len(events))
				}
				event := events[0]
				if tc.mode == "denied" {
					if event.Get("reason").String() != "resource_access_denied" || event.Get("result").String() != "blocked" || event.Get("auth_index").Exists() {
						t.Fatal("missing or unsafe local permission decision")
					}
					return
				}
				if event.Get("source_model").String() != tc.model || event.Get("target_model").String() != "gpt-reserve" ||
					event.Get("mode").String() != tc.mode || event.Get("result").String() != "probe_error" ||
					event.Get("reason").String() != "http_status" || event.Get("http_status").Int() != http.StatusServiceUnavailable ||
					event.Get("check_source").String() != "probe" || event.Get("auth_index").String() != a.EnsureIndex() ||
					event.Get("decision_id").String() == "" || !event.Get("duration_ms").Exists() {
					t.Fatal("missing or incorrect Reserve decision metadata")
				}
			})
		}
	}
}

func reserveTestServer(t *testing.T, cfg *config.Config) (*api.Server, *reserveHTTPTransport, *coreauth.Auth) {
	t.Helper()
	m := coreauth.NewManager(nil, nil, nil)
	m.SetConfig(cfg)
	m.RegisterExecutor(executor.NewCodexAutoExecutor(cfg))
	rt := &reserveHTTPTransport{}
	m.SetRoundTripperProvider(rt)
	a, err := m.Register(t.Context(), &coreauth.Auth{
		ID: "reserve-http-fixture", Provider: "codex", Status: coreauth.StatusActive,
		Attributes: map[string]string{"plan_type": "plus"},
		Metadata:   map[string]any{"access_token": "fixture", "account_id": "private-account"},
	})
	if err != nil {
		t.Fatal(err)
	}
	reg := registry.GetGlobalRegistry()
	reg.RegisterClient(a.ID, "codex", []*registry.ModelInfo{{ID: "gpt-test-source"}, {ID: "gpt-reserve"}})
	t.Cleanup(func() { reg.UnregisterClient(a.ID) })
	server := api.NewServer(cfg, m, nil, "", api.WithRequestLoggerFactory(nil))
	t.Cleanup(func() { server.Stop(context.Background()) })

	return server, rt, a
}

func TestLunaReserveWebsocketFirstTurn(t *testing.T) {
	for _, tc := range []struct {
		name, input string
		allowed     bool
	}{
		{"complete", `[{"role":"user","content":"hello"}]`, true},
		{"reasoning", `[{"type":"reasoning","id":"rs_test"},{"role":"user","content":"hello"}]`, false},
		{"reference", `[{"type":"item_reference","id":"msg_test"}]`, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg := &config.Config{CommercialMode: true}
			cfg.RemoteManagement.DisableControlPanel = true
			cfg.Codex.LunaReserve = config.CodexLunaReserveConfig{Enabled: true, AutoFallback: true}
			server, rt, _ := reserveTestServer(t, cfg)
			rt.eligible = true
			app := httptest.NewServer(server.Handler())
			defer app.Close()
			dialer := websocket.Dialer{HandshakeTimeout: 3 * time.Second}
			conn, _, err := dialer.Dial("ws"+strings.TrimPrefix(app.URL, "http")+"/v1/responses", nil)
			if err != nil {
				t.Fatal(err)
			}
			defer conn.Close()
			conn.SetReadDeadline(time.Now().Add(5 * time.Second))
			payload := fmt.Sprintf(`{"type":"response.create","model":"gpt-test-source","input":%s}`, tc.input)
			if err := conn.WriteMessage(websocket.TextMessage, []byte(payload)); err != nil {
				t.Fatal(err)
			}
			_, frame, err := conn.ReadMessage()
			if err != nil {
				t.Fatal(err)
			}
			if tc.allowed {
				if rt.probes.Load() != 1 || rt.inferences.Load() != 2 || !strings.Contains(string(frame), "reserve-ready") {
					t.Fatalf("first turn: %s probes=%d inferences=%d", ojson.GetBytes(frame, "type").String(), rt.probes.Load(), rt.inferences.Load())
				}
			} else if rt.probes.Load() != 0 || rt.inferences.Load() > 1 || ojson.GetBytes(frame, "type").String() != "error" {
				t.Fatal("stateful turn was replayed")
			}
		})
	}
}
