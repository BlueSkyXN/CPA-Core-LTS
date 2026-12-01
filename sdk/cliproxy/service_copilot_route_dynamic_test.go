//go:build cgo && !race && (darwin || linux)

package cliproxy

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/MoeForge/moego/ojson"
	"github.com/gin-gonic/gin"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/pluginhost"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/registry"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/api/handlers"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/api/handlers/openai"
	coreauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/usage"
)

// Exercise the same account registration, alias selection and HTTP handler as the server.
// The child process owns the dynamic Go runtime and its usage listeners.
func TestCopilotPluginAccountRoutes(t *testing.T) {
	if library := os.Getenv("CPA_TEST_COPILOT_ROUTE_LIBRARY"); library != "" {
		testCopilotPluginAccountRoutes(t, library)
		return
	}
	library := filepath.Join(t.TempDir(), "copilot"+pluginhost.PluginExtension(runtime.GOOS))
	build := exec.CommandContext(t.Context(), "go", "build", "-buildmode=c-shared", "-o", library, ".")
	build.Dir = "../../examples/plugin/copilot/go"
	if output, err := build.CombinedOutput(); err != nil {
		t.Fatalf("build Copilot: %v\n%s", err, output)
	}
	child := exec.CommandContext(t.Context(), os.Args[0], "-test.run=^"+t.Name()+"$", "-test.v")
	child.Env = append(os.Environ(), "CPA_TEST_COPILOT_ROUTE_LIBRARY="+library)
	child.Stdout = t.Output()
	child.Stderr = child.Stdout
	if err := child.Run(); err != nil {
		t.Fatalf("Copilot account routing: %v", err)
	}
}

type copilotRouteUsage chan usage.Record

func (s copilotRouteUsage) HandleUsage(_ context.Context, record usage.Record) { s <- record }

type copilotWireCall struct {
	path, account, previous string
	limit                   int64
	hasToolOutput           bool
}

func testCopilotPluginAccountRoutes(t *testing.T, library string) {
	const shared = "gpt-6.2-sol"
	const dynamic = "new-account-model"
	const claude = "claude-opus-5.5"
	catalogs := map[string]map[string][]string{
		"partial-responses": {shared: {"/responses"}},
		"partial-messages":  {shared: {"/v1/messages"}},
		"chat":              {shared: {"/chat/completions"}},
		"messages":          {shared: {"/v1/messages"}, claude: {"/v1/messages"}},
		"responses":         {shared: {"/responses"}, dynamic: {"/responses"}},
		"both":              {shared: {"/responses", "/chat/completions"}},
		"other":             {shared: {"/responses"}},
		"a-first":           {shared: {"/v1/messages"}},
		"b-next":            {shared: {"/responses"}},
	}
	var mu sync.Mutex
	var calls []copilotWireCall
	wire := func() []copilotWireCall { mu.Lock(); defer mu.Unlock(); return slices.Clone(calls) }
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		account := strings.TrimPrefix(strings.TrimPrefix(r.Header.Get("Authorization"), "token "), "Bearer ")
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/copilot_internal/v2/token":
			_ = json.NewEncoder(w).Encode(map[string]any{"token": account, "refresh_in": 1800, "expires_at": 4102444800})
		case "/models":
			var data []map[string]any
			for id, eps := range catalogs[account] {
				data = append(data, map[string]any{"id": id, "supported_endpoints": eps, "capabilities": map[string]any{"type": "chat"}})
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"data": data})
		case "/responses", "/v1/messages", "/chat/completions":
			body, _ := io.ReadAll(r.Body)
			root := ojson.ParseBytes(body)
			mu.Lock()
			calls = append(calls, copilotWireCall{path: r.URL.Path, account: account, previous: root.Get("previous_response_id").String(), limit: root.Get("max_tokens").Int(), hasToolOutput: root.Get(`input.#(type=="function_call_output").call_id`).String() == "call_fixture"})
			id := fmt.Sprintf("resp_fixture_%d", len(calls))
			mu.Unlock()
			if account == "partial-responses" || account == "partial-messages" {
				w.Header().Set("Content-Type", "text/event-stream")
				if account == "partial-responses" {
					fmt.Fprint(w, `event: response.failed
data: {"type":"response.failed","response":{"id":"resp_partial","status":"failed","error":{"message":"fixture-private-detail"},"usage":{"input_tokens":6,"output_tokens":2,"total_tokens":8}}}

`)
				} else {
					fmt.Fprint(w, `event: message_start
data: {"type":"message_start","message":{"type":"message","id":"partial","role":"assistant","content":[],"usage":{"input_tokens":3,"cache_read_input_tokens":2,"cache_creation_input_tokens":1,"output_tokens":0}}}

event: message_delta
data: {"type":"message_delta","delta":{},"usage":{"output_tokens":2}}

event: error
data: {"type":"error","error":{"message":"fixture-private-detail"}}

`)
				}
				return
			}

			if account == "a-first" {
				http.Error(w, "fixture unavailable", http.StatusServiceUnavailable)
				return
			}
			switch r.URL.Path {
			case "/responses":
				output := `[{"type":"message","id":"m1","role":"assistant","content":[{"type":"output_text","text":"route-ok"}]}]`
				if root.Get("tools.0.name").String() == "lookup" {
					output = `[{"type":"function_call","id":"fc1","call_id":"call_fixture","name":"lookup","arguments":"{}"}]`
				}
				fmt.Fprintf(w, `{"object":"response","id":%q,"model":%q,"status":"completed","output":%s,"usage":{"input_tokens":3,"output_tokens":2,"total_tokens":5}}`, id, root.Get("model").String(), output)
			case "/v1/messages":
				fmt.Fprint(w, `{"id":"m1","type":"message","role":"assistant","model":"claude","content":[{"type":"text","text":"route-ok"}],"stop_reason":"end_turn","usage":{"input_tokens":3,"output_tokens":2}}`)
			case "/chat/completions":
				w.Header().Set("Content-Type", "text/event-stream")
				fmt.Fprint(w, "data: {\"id\":\"c1\",\"choices\":[{\"index\":0,\"delta\":{\"role\":\"assistant\",\"content\":\"route-ok\"},\"finish_reason\":\"stop\"}],\"usage\":{\"prompt_tokens\":3,\"completion_tokens\":2,\"total_tokens\":5}}\n\ndata: [DONE]\n\n")
			}
		default:
			http.NotFound(w, r)
		}
	}))
	defer upstream.Close()
	cfg, err := config.ParseConfigBytes([]byte(fmt.Sprintf("plugins:\n  enabled: true\n  dir: %q\n  configs:\n    copilot:\n      enabled: true\n      permissions:\n        auth-read: true\n      github_endpoint: %s\n      github_api_endpoint: %s\n      copilot_api_endpoint: %s\n", filepath.Dir(library), upstream.URL, upstream.URL, upstream.URL)))
	if err != nil {
		t.Fatal(err)
	}
	cfg.OAuthModelAlias = map[string][]config.OAuthModelAlias{"copilot": {{Name: shared, Alias: "route-alias", Fork: true}}}
	host := pluginhost.New()
	host.ApplyConfig(t.Context(), cfg)
	defer host.ShutdownAll()
	if !host.PluginRegistered("copilot") {
		t.Fatal("Copilot did not register")
	}
	gin.SetMode(gin.TestMode)
	sink := make(copilotRouteUsage, 64)
	usage.RegisterNamedPlugin("copilot-route-test", sink)
	registryRef := registry.GetGlobalRegistry()
	client := func(t *testing.T, accounts ...string) *openai.OpenAIResponsesAPIHandler {
		t.Helper()
		m := coreauth.NewManager(nil, &coreauth.FillFirstSelector{}, nil)
		m.SetConfig(cfg)
		m.SetOAuthModelAlias(cfg.OAuthModelAlias)
		m.SetRetryConfig(0, 0, 2)
		host.SetAuthManager(m)
		host.RegisterModels(t.Context(), registryRef)
		host.RegisterExecutors(m, registryRef)
		service := &Service{cfg: cfg, coreManager: m, pluginHost: host}
		for _, account := range accounts {
			auth, err := m.Register(t.Context(), &coreauth.Auth{ID: account, Index: account + "-index", Provider: "copilot", Status: coreauth.StatusActive, Metadata: map[string]any{"type": "copilot", "auth_mode": "github_token", "github_token": account}})
			if err != nil || !service.refreshModelRegistrationForAuth(auth) {
				t.Fatalf("register %s: %v", account, err)
			}
			for id := range catalogs[account] {
				if !registryRef.ClientSupportsModel(account, id) {
					t.Fatalf("%s failed to publish %s", account, id)
				}
			}
			m.RefreshSchedulerEntry(auth.ID)
			t.Cleanup(func() { registryRef.UnregisterClient(account) })
		}
		return openai.NewOpenAIResponsesAPIHandler(handlers.NewBaseAPIHandlers(&cfg.SDKConfig, m))
	}
	post := func(api *openai.OpenAIResponsesAPIHandler, body map[string]any) *httptest.ResponseRecorder {
		data, err := json.Marshal(body)
		if err != nil {
			t.Fatal(err)
		}
		out := httptest.NewRecorder()
		ctx, _ := gin.CreateTestContext(out)
		ctx.Request = httptest.NewRequest(http.MethodPost, "/v1/responses", bytes.NewReader(data))
		ctx.Request.Header.Set("Session-Id", "route-session")
		api.Responses(ctx)
		return out
	}
	for _, tc := range []struct {
		account, model, path string
		stream               bool
	}{
		{"chat", shared, "/chat/completions", false}, {"both", shared, "/chat/completions", true},
		{"messages", shared, "/v1/messages", false}, {"messages", claude, "/v1/messages", true},
		{"messages", claude, "/v1/messages", false}, {"responses", "route-alias", "/responses", true},
		{"responses", dynamic, "/responses", false},
	} {
		t.Run(fmt.Sprintf("%s/%s/stream=%t", tc.account, tc.model, tc.stream), func(t *testing.T) {
			api := client(t, tc.account)
			before := len(wire())
			out := post(api, map[string]any{"model": tc.model, "input": "hello", "stream": tc.stream})
			after := wire()[before:]
			if out.Code != 200 || !strings.Contains(out.Body.String(), "route-ok") || len(after) != 1 || after[0].path != tc.path || after[0].account != tc.account {
				t.Fatalf("HTTP %d wire=%v body=%s", out.Code, after, out.Body)
			}
			if tc.model == claude && !tc.stream && (after[0].limit <= 0 || after[0].limit > 16000) {
				t.Fatalf("default output limit %d", after[0].limit)
			}
			select {
			case rec := <-sink:
				wantModel := tc.model
				if wantModel == "route-alias" {
					wantModel = shared
				}
				if rec.Model != wantModel || rec.Failed || rec.AuthIndex != tc.account+"-index" || rec.Detail.TotalTokens != 5 {
					t.Fatalf("usage model=%s index=%s failed=%t tokens=%d", rec.Model, rec.AuthIndex, rec.Failed, rec.Detail.TotalTokens)
				}
			case <-time.After(3 * time.Second):
				t.Fatal("missing usage")
			}
		})
	}
	t.Run("continuation", func(t *testing.T) {
		api := client(t, "responses")
		first := post(api, map[string]any{"model": shared, "input": "lookup", "tools": []map[string]any{{"type": "function", "name": "lookup", "parameters": map[string]any{"type": "object"}}}})
		id := ojson.GetBytesNoCopy(first.Body.Bytes(), "id").String()
		if first.Code != 200 || id == "" || !strings.Contains(first.Body.String(), "call_fixture") {
			t.Fatalf("tool turn: %s", first.Body)
		}
		next := map[string]any{"model": shared, "previous_response_id": id, "input": []map[string]any{{"type": "function_call_output", "call_id": "call_fixture", "output": "answer"}}}
		before := len(wire())
		second := post(api, next)
		sent := wire()[before:]
		if second.Code != 200 || len(sent) != 1 || sent[0].previous != id || !sent[0].hasToolOutput {
			t.Fatalf("continuation HTTP %d wire=%v body=%s", second.Code, sent, second.Body)
		}
		for _, account := range []string{"other", "messages", "chat"} {
			before = len(wire())
			out := post(client(t, account), next)
			if out.Code != 400 || len(wire()) != before || !strings.Contains(out.Body.String(), "resend the full conversation") {
				t.Fatalf("%s continuation HTTP %d wire=%v body=%s", account, out.Code, wire()[before:], out.Body)
			}
		}
	})
	for _, account := range []string{"partial-responses", "partial-messages"} {
		for _, stream := range []bool{false, true} {
			t.Run(fmt.Sprintf("partial usage/%s/stream=%t", account, stream), func(t *testing.T) {
				api := client(t, account)
				out := post(api, map[string]any{"model": shared, "input": "hi", "stream": stream})
				body := out.Body.String()
				if strings.Contains(body, "fixture-private-detail") || strings.Contains(body, "partial_usage") {
					t.Fatalf("internal failure details returned to client: %s", body)
				}
				if out.Code != http.StatusBadGateway {
					// Messages may already have opened the client stream before its error.
					if !stream || account != "partial-messages" || out.Code != http.StatusOK ||
						!(strings.Contains(body, "event: error\n") || strings.Contains(body, "event: response.failed\n")) {
						t.Fatalf("unexpected failure response: HTTP %d %s", out.Code, body)
					}
				}
				deadline := time.After(3 * time.Second)
				for {
					select {
					case record := <-sink:
						if record.AuthIndex != account+"-index" {
							continue
						}
						d := record.Detail
						if !record.Failed || d.InputTokens != 6 || d.OutputTokens != 2 || d.TotalTokens != 8 {
							t.Fatalf("%s failed=%t input=%d output=%d total=%d", account, record.Failed, d.InputTokens, d.OutputTokens, d.TotalTokens)
						}
						if account == "partial-messages" && (d.CacheReadTokens != 2 || d.CacheCreationTokens != 1) {
							t.Fatalf("Messages cache tokens: read=%d write=%d", d.CacheReadTokens, d.CacheCreationTokens)
						}
						return
					case <-deadline:
						t.Fatal("missing failed usage record")
					}
				}
			})
		}
	}

	t.Run("retry before output", func(t *testing.T) {
		for len(sink) > 0 {
			<-sink
		}
		api := client(t, "a-first", "b-next")
		before := len(wire())
		out := post(api, map[string]any{"model": shared, "input": "hello", "stream": true})
		sent := wire()[before:]
		if out.Code != 200 || !strings.Contains(out.Body.String(), "route-ok") || len(sent) != 2 || sent[0].account != "a-first" || sent[0].path != "/v1/messages" || sent[1].account != "b-next" || sent[1].path != "/responses" {
			t.Fatalf("retry HTTP %d wire=%v body=%s", out.Code, sent, out.Body)
		}
		deadline := time.After(3 * time.Second)
		var failedFirst, succeededNext bool
		for !failedFirst || !succeededNext {
			select {
			case rec := <-sink:
				switch rec.AuthIndex {
				case "a-first-index":
					failedFirst = rec.Failed && rec.Model == shared
				case "b-next-index":
					succeededNext = !rec.Failed && rec.Model == shared && rec.Detail.TotalTokens == 5
				}
			case <-deadline:
				t.Fatalf("retry usage: first failed=%t, next succeeded=%t", failedFirst, succeededNext)
			}
		}
	})
}
