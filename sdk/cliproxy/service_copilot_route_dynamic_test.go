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
	"github.com/router-for-me/CLIProxyAPI/v8/internal/translator/common"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/api/handlers"
	claudehandler "github.com/router-for-me/CLIProxyAPI/v8/sdk/api/handlers/claude"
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
	ext := pluginhost.PluginExtension(runtime.GOOS)
	library := filepath.Join(t.TempDir(), "cpa-provider-copilot"+ext)
	build := exec.CommandContext(t.Context(), "go", "build", "-buildmode=c-shared", "-o", library, ".")
	build.Dir = "../../examples/plugin/copilot/go"
	if output, err := build.CombinedOutput(); err != nil {
		t.Fatalf("build Copilot: %v\n%s", err, output)
	}
	short := filepath.Join(t.TempDir(), "copilot"+ext)
	if err := os.Link(library, short); err != nil {
		t.Fatal(err)
	}
	testName := t.Name()
	for _, path := range []string{library, short} {
		t.Run(filepath.Base(path), func(t *testing.T) {
			child := exec.CommandContext(t.Context(), os.Args[0], "-test.run=^"+testName+"$", "-test.v")
			child.Env = append(os.Environ(), "CPA_TEST_COPILOT_ROUTE_LIBRARY="+path, "CPA_TEST_COPILOT_COMPACTION=1")
			child.Stdout = t.Output()
			child.Stderr = child.Stdout
			if err := child.Run(); err != nil {
				t.Fatalf("Copilot account routing: %v", err)
			}
		})
	}
}

type copilotRouteUsage chan usage.Record

func (s copilotRouteUsage) HandleUsage(_ context.Context, record usage.Record) { s <- record }

// The usage manager dispatches asynchronously in FIFO order. A channel
// length check can miss the last settlement from the preceding scenario.
func (s copilotRouteUsage) drain(t *testing.T) {
	t.Helper()
	usage.PublishRecord(t.Context(), usage.Record{RequestID: "copilot-usage-barrier"})
	deadline := time.After(3 * time.Second)
	for {
		select {
		case rec := <-s:
			if rec.RequestID == "copilot-usage-barrier" {
				return
			}
		case <-deadline:
			t.Fatal("usage dispatcher did not drain")
		}
	}
}

type copilotWireCall struct {
	path, account, previous     string
	limit                       int64
	hasToolOutput, codexSummary bool
}

func testCopilotPluginAccountRoutes(t *testing.T, library string) {
	const shared = "gpt-6.2-sol"
	const dynamic = "new-account-model"
	const claude = "claude-opus-5.5"
	catalogs := map[string]map[string][]string{
		"compact-fusion":    {"gpt-5.3-codex": {"/responses"}},
		"plugin-features":   {"gpt-4.1": {"/chat/completions"}, "writer": {"/chat/completions"}, "reviewer": {"/chat/completions"}, "editor": {"/chat/completions"}, "grok-4.6": {"/responses"}, "grok-4.7": {"/responses"}, "ticket-judge": {"/v1/decisions", "/chat/completions"}},
		"sse-messages":      {shared: {"/v1/messages"}},
		"sse-responses":     {shared: {"/responses"}},
		"done-items":        {shared: {"/responses"}},
		"flat-error":        {shared: {"/responses"}},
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
	for _, name := range []string{"parity-a", "parity-b"} {
		catalogs[name] = catalogs["plugin-features"]
	}
	parity := &copilotParityUpstream{}
	var mu sync.Mutex
	var calls []copilotWireCall
	wire := func() []copilotWireCall { mu.Lock(); defer mu.Unlock(); return slices.Clone(calls) }
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		account := strings.TrimPrefix(strings.TrimPrefix(r.Header.Get("Authorization"), "token "), "Bearer ")
		w.Header().Set("Content-Type", "application/json")
		if strings.HasPrefix(account, "parity-") && parity.serve(w, r, account) {
			return
		}
		if account == "compact-fusion" {
			switch r.URL.Path {
			case "/meta", "/copilot_internal/user":
				serveCopilotPluginFeature(w, r)
				return
			case "/auto", "/model/fusion":
				t.Error("summary invoked the multi-stage planner")
				http.Error(w, "unexpected planner", http.StatusBadRequest)
				return
			}
		}
		if account == "plugin-features" && serveCopilotPluginFeature(w, r) {
			return
		}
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
			summary := bytes.Contains(body, []byte("CONTEXT CHECKPOINT COMPACTION"))
			calls = append(calls, copilotWireCall{
				path: r.URL.Path, account: account, codexSummary: summary,
				previous: root.Get("previous_response_id").String(), limit: root.Get("max_tokens").Int(),
				hasToolOutput: root.Get(`input.#(type=="function_call_output").call_id`).String() == "call_fixture",
			})
			id := fmt.Sprintf("resp_fixture_%d", len(calls))
			mu.Unlock()
			if summary {
				if root.Get("stream").Bool() || bytes.Contains(body, []byte("compaction_trigger")) {
					t.Error("invalid summary request")
				}
				if r.URL.Path == "/chat/completions" {
					fmt.Fprint(w, `{"id":"c1","object":"chat.completion","choices":[{"message":{"role":"assistant","content":"route-ok"},"finish_reason":"stop"}],"usage":{"prompt_tokens":3,"completion_tokens":2,"total_tokens":5}}`)
					return
				}
			}
			switch account {
			case "sse-messages":
				if r.URL.Path != "/v1/messages" || !strings.Contains(root.Get("messages").Raw, `"hi"`) {
					http.Error(w, "expected Messages endpoint and user prompt", http.StatusBadRequest)
					return
				}
				sendCopilotRouteEvents(w,
					`{"type":"message_start","message":{"type":"message","id":"m","role":"assistant","model":"gpt-6.2-sol","content":[],"stop_reason":null,"usage":{"input_tokens":3,"output_tokens":0}}}`,
					`{"type":"content_block_start","index":0,"content_block":{"type":"text","text":""}}`,
					`{"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":"wire-ok"}}`,
					`{"type":"content_block_stop","index":0}`,
					`{"type":"message_delta","delta":{"stop_reason":"end_turn"},"usage":{"output_tokens":2}}`,
					`{"type":"message_stop"}`)
				return
			case "sse-responses":
				if r.URL.Path != "/responses" || !strings.Contains(root.Get("input").Raw, `"hi"`) {
					http.Error(w, "expected Responses endpoint and user input", http.StatusBadRequest)
					return
				}
				sendCopilotRouteEvents(w,
					`{"type":"response.created","response":{"object":"response","id":"r","model":"gpt-6.2-sol","status":"in_progress","output":[]}}`,
					`{"type":"response.output_item.added","output_index":0,"item":{"id":"m","type":"message","role":"assistant","content":[]}}`,
					`{"type":"response.content_part.added","output_index":0,"content_index":0,"item_id":"m","part":{"type":"output_text","text":""}}`,
					`{"type":"response.output_text.delta","output_index":0,"content_index":0,"item_id":"m","delta":"wire-ok"}`,
					`{"type":"response.output_text.done","output_index":0,"content_index":0,"item_id":"m","text":"wire-ok"}`,
					`{"type":"response.output_item.done","output_index":0,"item":{"type":"message","role":"assistant","id":"m","content":[{"type":"output_text","text":"wire-ok"}]}}`,
					`{"type":"response.completed","response":{"id":"r","object":"response","model":"gpt-6.2-sol","status":"completed","output":[],"usage":{"input_tokens":3,"output_tokens":2,"total_tokens":5}}}`)
				return
			case "done-items":
				sendCopilotRouteEvents(w,
					`{"type":"response.output_item.done","output_index":1,"item":{"type":"function_call","id":"fc","call_id":"call_fixture","name":"lookup","arguments":"{}"}}`,
					`{"type":"response.output_item.done","output_index":0,"item":{"type":"message","id":"m","role":"assistant","content":[]}}`,
					`{"type":"response.completed","response":{"id":"r","object":"response","status":"completed","output":[],"usage":{"input_tokens":3,"output_tokens":2,"total_tokens":5}}}`)
				return
			case "flat-error":
				sendCopilotRouteEvents(w, `{"type":"error","code":"rate_limit_exceeded","message":"fixture-private-detail","param":null}`)
				return
			}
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
	files, err := pluginhost.DiscoverPluginFiles(filepath.Dir(library))
	if err != nil || len(files) != 1 || files[0].Path != filepath.Clean(library) {
		t.Fatalf("expected isolated Copilot library %s: %v, %v", library, files, err)
	}
	pluginID := files[0].ID
	cfg, err := config.ParseConfigBytes([]byte(fmt.Sprintf("plugins:\n  enabled: true\n  dir: %q\n  configs:\n    %s:\n      enabled: true\n      permissions:\n        auth-read: true\n      github_endpoint: %s\n      github_api_endpoint: %s\n      copilot_api_endpoint: %s\n", filepath.Dir(library), pluginID, upstream.URL, upstream.URL, upstream.URL)))
	if err != nil {
		t.Fatal(err)
	}
	cfg.OAuthModelAlias = map[string][]config.OAuthModelAlias{"copilot": {{Name: shared, Alias: "route-alias", Fork: true}, {Name: "copilot/fusion-max", Alias: "fusion-alias", Fork: true}}}
	cfg.PassthroughHeaders = true
	cfg.Payload.Override = []config.PayloadRule{
		{Models: []config.PayloadModelRule{{Name: "copilot/fusion-high", Protocol: "copilot", Headers: map[string]string{"X-Parity": "yes"}}}, Params: map[string]any{"prompt": "overridden planner prompt"}},
		{Models: []config.PayloadModelRule{{Name: "editor", Headers: map[string]string{"X-Parity": "yes"}}}, Params: map[string]any{"messages.2.content": "overridden repair"}},
	}
	host := pluginhost.New()
	host.ApplyConfig(t.Context(), cfg)
	defer host.ShutdownAll()
	if !host.PluginRegistered(pluginID) {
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
	// Only run the new compaction contract against a locally built candidate.
	// The same harness is reused to check published pre-compaction libraries.
	if os.Getenv("CPA_TEST_COPILOT_COMPACTION") == "1" {
		for _, tc := range []struct{ account, model, path string }{
			{"chat", shared, "/chat/completions"}, {"messages", claude, "/v1/messages"}, {"responses", shared, "/responses"},
			{"compact-fusion", "copilot/fusion-standard", "/responses"}, {"compact-fusion", "copilot/fusion-high", "/responses"}, {"compact-fusion", "copilot/fusion-max", "/responses"},
		} {
			t.Run("Compaction/"+tc.account+"/"+tc.model, func(t *testing.T) {
				api := client(t, tc.account)
				for _, mode := range []string{"trigger", "sse", "compact"} {
					before := len(wire())
					stream := mode == "sse"
					var out *httptest.ResponseRecorder
					if mode == "compact" {
						out = httptest.NewRecorder()
						c, _ := gin.CreateTestContext(out)
						c.Request = httptest.NewRequest(http.MethodPost, "/v1/responses/compact", strings.NewReader(fmt.Sprintf(`{"model":%q,"input":[{"role":"user","content":"remember this"}]}`, tc.model)))
						api.Compact(c)
					} else {
						out = post(api, map[string]any{"model": tc.model, "input": []any{map[string]string{"role": "user", "content": "remember this"}, map[string]string{"type": "compaction_trigger"}}, "stream": stream})
					}
					calls := wire()[before:]
					if out.Code != 200 || len(calls) != 1 || !calls[0].codexSummary || calls[0].path != tc.path || calls[0].account != tc.account || !strings.Contains(out.Body.String(), "cpa-ag-compact-v1:") || strings.Contains(out.Body.String(), "route-ok") {
						t.Fatalf("stream=%t: HTTP %d, calls=%v, body=%s", stream, out.Code, calls, out.Body)
					}
					select {
					case rec := <-sink:
						if rec.Failed || rec.Provider != "copilot" || rec.ExecutorType != "plugin:"+pluginID || rec.AuthIndex != tc.account+"-index" || rec.Model != tc.model || rec.Detail.TotalTokens != 5 {
							t.Fatalf("unexpected summary usage: provider=%s executor=%s model=%s index=%s failed=%t tokens=%d", rec.Provider, rec.ExecutorType, rec.Model, rec.AuthIndex, rec.Failed, rec.Detail.TotalTokens)
						}
					case <-time.After(3 * time.Second):
						t.Fatal("missing summary usage")
					}
				}
			})
		}
	}
	loaded := host.RegisteredPlugins()
	legacyRoutes := len(loaded) == 1 && (loaded[0].Metadata.Version == "0.1.4" || loaded[0].Metadata.Version == "0.2.1")
	if !legacyRoutes && !(len(loaded) == 1 && loaded[0].Metadata.Version == "0.3.0") {
		t.Run("Copilot phase and account contracts", func(t *testing.T) {
			api := client(t, "parity-a", "parity-b")
			exerciseCopilotParity(t, api, parity, sink)
			t.Run("Home dispatch executes only its bound grant", func(t *testing.T) { exerciseCopilotHome(t, host, pluginID, sink) })
		})
	}
	t.Run("Fusion Decisions and Grok over dynamic plugin", func(t *testing.T) {
		if legacyRoutes {
			t.Skip("Fusion was introduced in 0.3.0")
		}
		sink.drain(t)
		api := client(t, "plugin-features")
		exerciseCopilotPluginFeatures(t, api, sink)
	})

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
	for _, account := range []string{"sse-messages", "sse-responses"} {
		for _, apiPath := range []string{"/v1/chat/completions", "/v1/responses", "/v1/messages"} {
			for _, stream := range []bool{false, true} {
				t.Run(fmt.Sprintf("%s%s/stream=%t", account, apiPath, stream), func(t *testing.T) {
					api := client(t, account)
					body := `{"model":"gpt-6.2-sol","messages":[{"role":"user","content":"hi"}],"max_tokens":32,"stream":%t}`
					handle := claudehandler.NewClaudeCodeAPIHandler(api.BaseAPIHandler).ClaudeMessages
					terminal := "message_stop"
					switch apiPath {
					case "/v1/responses":
						body = `{"model":"gpt-6.2-sol","input":"hi","stream":%t}`
						handle, terminal = api.Responses, "response.completed"
					case "/v1/chat/completions":
						handle, terminal = openai.NewOpenAIAPIHandler(api.BaseAPIHandler).ChatCompletions, "[DONE]"
					}
					out := httptest.NewRecorder()
					ctx, _ := gin.CreateTestContext(out)
					ctx.Request = httptest.NewRequest(http.MethodPost, apiPath, strings.NewReader(fmt.Sprintf(body, stream)))
					handle(ctx)
					payload := out.Body.String()
					if out.Code != http.StatusOK || !strings.Contains(payload, "wire-ok") || (stream && !strings.Contains(payload, terminal)) || (!stream && !json.Valid(out.Body.Bytes())) {
						t.Fatalf("HTTP %d: %s", out.Code, payload)
					}
					if stream {
						for frame := range strings.SplitSeq(strings.ReplaceAll(payload, "\r\n", "\n"), "\n\n") {
							data := common.SSEDataPayload([]byte(frame))
							if len(data) > 0 && !bytes.Equal(data, []byte("[DONE]")) && !json.Valid(data) {
								t.Fatalf("invalid SSE event: %s", frame)
							}
						}
					}
					select {
					case rec := <-sink:
						if rec.AuthIndex != account+"-index" || rec.Failed || rec.Detail.InputTokens != 3 || rec.Detail.OutputTokens != 2 || rec.Detail.TotalTokens != 5 {
							t.Fatalf("usage: index=%s failed=%t detail=%+v", rec.AuthIndex, rec.Failed, rec.Detail)
						}
					case <-time.After(3 * time.Second):
						t.Fatal("missing stream usage")
					}
				})
			}
		}
	}
	t.Run("terminal tool output", func(t *testing.T) {
		out := post(client(t, "done-items"), map[string]any{"model": shared, "input": "hi"})
		output := ojson.GetBytesNoCopy(out.Body.Bytes(), "output")
		if out.Code != http.StatusOK || len(output.Array()) != 2 || output.Get("0.id").String() != "m" || output.Get("1.call_id").String() != "call_fixture" || output.Get("1.name").String() != "lookup" || output.Get("1.arguments").String() != "{}" {
			t.Fatalf("HTTP %d output=%s", out.Code, output.Raw)
		}
	})
	for _, stream := range []bool{false, true} {
		t.Run(fmt.Sprintf("flat rate limit/stream=%t", stream), func(t *testing.T) {
			out := post(client(t, "flat-error"), map[string]any{"model": shared, "input": "hi", "stream": stream})
			if out.Code != http.StatusTooManyRequests || strings.Contains(out.Body.String(), "fixture-private-detail") {
				t.Fatalf("HTTP %d: %s", out.Code, out.Body)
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
		sink.drain(t)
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

func sendCopilotRouteEvents(w http.ResponseWriter, events ...string) {
	w.Header().Set("Content-Type", "text/event-stream")
	for _, event := range events {
		fmt.Fprintf(w, "event: %s\ndata: %s\n\n", ojson.Get(event, "type").String(), event)
	}
}
