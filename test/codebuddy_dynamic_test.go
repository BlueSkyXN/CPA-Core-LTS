//go:build cgo && !race && (darwin || linux)

package test

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"sync/atomic"
	"testing"
	"time"

	coreapi "github.com/router-for-me/CLIProxyAPI/v8/internal/api"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/pluginhost"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/registry"
	runtimeexecutor "github.com/router-for-me/CLIProxyAPI/v8/internal/runtime/executor"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/watcher/synthesizer"
	sdkaccess "github.com/router-for-me/CLIProxyAPI/v8/sdk/access"
	coreauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	coreexecutor "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
	coreusage "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/usage"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginapi"
	sdktranslator "github.com/router-for-me/CLIProxyAPI/v8/sdk/translator"
)

// 真正加载 c-shared 插件，验证 JSON RPC、Core 统计和原生 SSE；仅请求 loopback 假上游。
func TestCodeBuddyDynamicPlugin(t *testing.T) {
	dir := t.TempDir()
	library := filepath.Join(dir, "cpa-provider-codebuddy"+pluginhost.PluginExtension(runtime.GOOS))
	ctx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
	defer cancel()
	build := exec.CommandContext(ctx, "go", "build", "-buildmode=c-shared", "-o", library, ".")
	build.Dir = "../examples/plugin/codebuddy/go"
	if output, err := build.CombinedOutput(); err != nil {
		t.Fatalf("build: %v\n%s", err, output)
	}
	helper := exec.CommandContext(ctx, os.Args[0], "-test.run=^TestCodeBuddyDynamicHelper$")
	helper.Env = append(os.Environ(), "CPA_CODEBUDDY_TEST_LIBRARY="+library)
	if output, err := helper.CombinedOutput(); err != nil {
		t.Fatalf("dynamic host: %v\n%s", err, output)
	}
}

func TestCodeBuddyDynamicHelper(t *testing.T) {
	library := os.Getenv("CPA_CODEBUDDY_TEST_LIBRARY")
	if library == "" {
		return
	}
	var responseMode, catalogCalls, chatCalls atomic.Int32
	var lastModel atomic.Value
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		if req.Header.Get("X-API-Key") != "fixture-key" {
			t.Error("selected credential lost")
		}
		switch req.URL.Path {
		case "/v2/billing/meter/get-enterprise-user-usage":
			fmt.Fprint(w, `{"code":0,"data":{"limitNum":100,"credit":26.875,"cycleResetTime":"2027-01-01T00:00:00+08:00"}}`)
		case "/v2/billing/meter/get-user-resource":
			fmt.Fprint(w, `{"code":0,"data":{"Response":{"Data":{"TotalCount":0,"Accounts":[]}}}}`)
		case "/v2/billing/meter/get-payment-type":
			fmt.Fprint(w, `{"code":0,"data":{"paymentType":"fixture-plan"}}`)
		case "/v3/config":
			catalogCalls.Add(1)
			if !bytes.Contains([]byte(req.Header.Get("User-Agent")), []byte("CLI/")) {
				t.Error("catalog client profile lost")
			}
			w.Header().Set("Content-Type", "application/json")
			fmt.Fprint(w, `{"code":0,"data":{"models":[{"id":"hy3","name":"Hy3","credits":"x0.00"},{"id":"hy4flash-free"},{"id":"deepseek-v4.1-flash"},{"id":"auto"}],"agents":[{"name":"cli","models":["hy3","hy4flash-free","deepseek-v4.1-flash","auto"]}]}}`)
		case "/v2/chat/completions":
			chatCalls.Add(1)
			var body struct{ Model string }
			if err := json.NewDecoder(req.Body).Decode(&body); err != nil {
				t.Error(err)
			}
			lastModel.Store(body.Model)
			mode := responseMode.Load()
			if mode == 3 {
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(http.StatusBadRequest)
				fmt.Fprint(w, `{"code":6004,"msg":"fixture daily token limit"}`)
				return
			}
			w.Header().Set("Content-Type", "text/event-stream")
			finish := "stop"
			if mode == 2 || mode >= 4 {
				finish = ""
			}
			delta := `{"content":"native-ok","reasoning_content":"fixture-reasoning"}`
			if mode == 4 || mode == 6 {
				delta = `{"tool_calls":[{"index":0,"id":"call-fixture","type":"function","function":{"name":"lookup","arguments":"{\"query\":"}}]}`
			}
			fmt.Fprintf(w, "data: {\"id\":\"fixture\",\"model\":\"hy3\",\"choices\":[{\"index\":0,\"delta\":%s,\"finish_reason\":%q}]}\n\n", delta, finish)
			if mode == 2 || mode == 4 {
				fmt.Fprint(w, "data: {\"choices\":[{\"index\":0,\"delta\":{},\"finish_reason\":\"error\"}]}\n\n")
			}
			if mode == 5 || mode == 6 {
				fmt.Fprint(w, "data: {\"choices\":[{\"index\":0,\"delta\":{},\"finish_reason\":\"error\"}],\"usage\":{\"prompt_tokens\":10,\"completion_tokens\":2,\"total_tokens\":12}}\n\n")
			} else {
				fmt.Fprint(w, "data: {\"choices\":[],\"usage\":{\"prompt_tokens\":10,\"prompt_tokens_details\":{\"cached_tokens\":7},\"completion_tokens\":2,\"total_tokens\":12}}\n\n")
			}
			if mode != 1 {
				fmt.Fprint(w, "data: [DONE]\n\n")
			}
		default:
			http.NotFound(w, req)
		}
	}))
	defer upstream.Close()
	rawConfig := []byte(fmt.Sprintf(`plugins:
  enabled: true
  dir: %[1]q
  configs:
    cpa-provider-codebuddy:
      enabled: true
      endpoint: %[2]s/v2/chat/completions
      catalog_endpoint: %[2]s/v3/config
      account_endpoint: %[2]s/v2/accounts
      billing_endpoint: %[2]s/v2/billing/meter/get-user-resource
      enterprise_usage_endpoint: %[2]s/v2/billing/meter/get-enterprise-user-usage
      payment_type_endpoint: %[2]s/v2/billing/meter/get-payment-type
`, filepath.Dir(library), upstream.URL))
	cfg, err := config.ParseConfigBytes(rawConfig)
	if err != nil {
		t.Fatal(err)
	}
	// 连续错误用例共用同一测试凭据，避免前一用例的冷却阻止下一次请求。
	cfg.DisableCooling = true
	host := pluginhost.New()
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	host.ApplyConfig(ctx, cfg)
	defer host.ShutdownAll()
	if !host.PluginRegistered("cpa-provider-codebuddy") {
		t.Fatal("plugin not registered")
	}
	manager := coreauth.NewManager(nil, nil, nil)
	modelRegistry := registry.GetGlobalRegistry()
	host.RegisterExecutors(manager, modelRegistry)
	manager.SetPluginScheduler(host)
	executor, ok := manager.Executor("codebuddy")
	if !ok {
		t.Fatal("executor not registered")
	}
	auth := &coreauth.Auth{ID: "fixture-auth", Index: "fixture-index", Provider: "codebuddy", Status: coreauth.StatusActive, Metadata: map[string]any{"type": "codebuddy", "auth_mode": "pat", "pat": "fixture-key"}}
	cfg.AuthDir = t.TempDir()
	path := filepath.Join(cfg.AuthDir, "fixture.json")
	rawAuth, err := json.Marshal(auth.Metadata)
	if err != nil || os.WriteFile(path, rawAuth, 0600) != nil {
		t.Fatal("could not prepare fixture credential")
	}
	auth.Attributes = map[string]string{"path": path}
	host.SetAuthManager(manager)
	auth, err = manager.Register(ctx, auth)
	if err != nil {
		t.Fatal(err)
	}
	models := host.ModelsForAuth(ctx, auth)
	if models.Err != nil || len(models.Models) != 4 {
		t.Fatalf("catalog: %v", models.Err)
	}
	for _, model := range models.Models {
		if model.ID == "hy3" {
			modelRegistry.RegisterClient(auth.ID, auth.Provider, []*registry.ModelInfo{model})
			break
		}
	}
	defer modelRegistry.UnregisterClient(auth.ID)
	sink := &codeBuddyFixtureUsage{records: make(chan coreusage.Record, 8)}
	coreusage.RegisterNamedPlugin("codebuddy-dynamic-fixture", sink)
	for _, tc := range []struct {
		name       string
		stream     bool
		mode       int32
		failed     bool
		tokens     int64
		provenance string
	}{
		{"json", false, 0, false, 12, "provider_reported_unverified"},
		{"sse", true, 0, false, 12, "provider_reported_unverified"},
		{"truncated-sse", true, 1, true, 12, "provider_reported_unverified"},
		{"error-sse", true, 2, true, 12, "provider_reported_unverified"},
		{"error-json", false, 2, true, 0, "unavailable"},
		{"http-error-json", false, 3, true, 0, "unavailable"},
		{"http-error-sse", true, 3, true, 0, "unavailable"},
	} {
		responseMode.Store(tc.mode)
		options := coreexecutor.Options{Stream: tc.stream, SourceFormat: sdktranslator.FormatOpenAI, Metadata: map[string]any{coreexecutor.RequestIDMetadataKey: "fixture-" + tc.name}}
		request := coreexecutor.Request{Model: "hy3", Payload: []byte(`{"model":"hy3","messages":[{"role":"user","content":"fixture"}]}`)}
		var output []byte
		var failed bool
		if !tc.stream {
			result, err := executor.Execute(ctx, auth, request, options)
			failed = err != nil
			if failed != tc.failed {
				t.Fatal(err)
			}
			output = result.Payload
		} else {
			result, err := executor.ExecuteStream(ctx, auth, request, options)
			if err != nil {
				failed = true
				status, ok := err.(interface{ StatusCode() int })
				if tc.mode != 3 || !ok || status.StatusCode() != http.StatusTooManyRequests {
					t.Fatalf("%s unexpected stream error: %v", tc.name, err)
				}
			} else {
				for chunk := range result.Chunks {
					output = append(output, chunk.Payload...)
					failed = failed || chunk.Err != nil
				}
			}
		}
		if failed != tc.failed {
			t.Fatalf("%s failed=%v want=%v", tc.name, failed, tc.failed)
		}
		if tc.tokens > 0 && (!bytes.Contains(output, []byte("native-ok")) || !bytes.Contains(output, []byte(`"total_tokens":12`))) {
			t.Fatalf("%s response lost content or usage", tc.name)
		}
		select {
		case record := <-sink.records:
			if record.Failed != failed || record.AuthIndex != "fixture-index" || record.Detail.TotalTokens != tc.tokens || record.UsageProvenance != tc.provenance {
				t.Fatalf("%s usage attribution failed: failed=%v tokens=%d provenance=%s", tc.name, record.Failed, record.Detail.TotalTokens, record.UsageProvenance)
			}
		case <-time.After(2 * time.Second):
			t.Fatal("usage not published")
		}
	}
	select {
	case <-sink.records:
		t.Fatal("usage double counted")
	default:
	}

	// 最后一层使用真正的 CPA HTTP handler，覆盖客户端 API key、模型路由、
	// plugin executor、普通 JSON / SSE 输出和正式 usage 归属。
	responseMode.Store(0)
	cfg.APIKeys = []string{"fixture-client-key"}
	cfg.LoggingToFile = false
	cfg.RequestLog = false
	cfg.UsageStatisticsEnabled = true
	manager.SetConfig(cfg)
	t.Setenv("MANAGEMENT_PASSWORD", "quota-fixture")
	server := coreapi.NewServer(cfg, manager, sdkaccess.NewManager(), filepath.Join(t.TempDir(), "config.yaml"), coreapi.WithPluginHost(host))
	t.Run("v8 discovers and queries the registered quota plugin", func(t *testing.T) {
		request := func(method, route, body string, dst any) {
			t.Helper()
			req := httptest.NewRequest(method, "/v8/management/"+route, bytes.NewBufferString(body))
			req.RemoteAddr = "127.0.0.1:9000"
			req.Header.Set("X-Management-Key", "quota-fixture")
			req.Header.Set("Content-Type", "application/json")
			w := httptest.NewRecorder()
			server.Handler().ServeHTTP(w, req)
			if w.Code != 200 || json.Unmarshal(w.Body.Bytes(), dst) != nil || bytes.Contains(w.Body.Bytes(), []byte("fixture-key")) {
				t.Fatalf("%s failed or exposed credential material (HTTP %d)", route, w.Code)
			}
		}
		var list struct {
			Files []struct {
				Supports bool   `json:"supports_quota"`
				ID       string `json:"quota_plugin_id"`
				Index    string `json:"auth_index"`
			} `json:"files"`
		}
		request("GET", "credentials", "", &list)
		if len(list.Files) != 1 || !list.Files[0].Supports || list.Files[0].ID != "cpa-provider-codebuddy" || list.Files[0].Index == "" {
			t.Fatal("CodeBuddy quota capability or plugin ID missing from v8 credential")
		}
		var q pluginapi.QuotaFetchResponse
		request("POST", "plugins/"+list.Files[0].ID+"/quota", fmt.Sprintf(`{"auth_index":%q}`, list.Files[0].Index), &q)
		if q.Subscription == nil || q.Subscription.Plan != "fixture-plan" || len(q.Summary) != 3 || q.Summary[2].Value != 73.125 ||
			len(q.Groups) != 1 || len(q.Groups[0].Buckets) != 1 || q.Groups[0].Buckets[0].ResetTime != "2027-01-01T00:00:00+08:00" {
			t.Fatal("standard CodeBuddy quota projection failed")
		}
	})
	for _, tc := range []struct {
		path, payload, end string
	}{
		{"/v1/chat/completions", `"messages":[{"role":"user","content":"HTTP API fixture"}]`, "[DONE]"},
		{"/v1/responses", `"input":"HTTP API fixture"`, "response.completed"},
		{"/v1/messages", `"messages":[{"role":"user","content":"HTTP API fixture"}],"max_tokens":64`, "message_stop"},
	} {
		for _, stream := range []bool{false, true} {
			body := fmt.Sprintf(`{"model":"hy3",%s,"stream":%t}`, tc.payload, stream)
			req := httptest.NewRequest(http.MethodPost, tc.path, bytes.NewBufferString(body))
			req.Header.Set("Authorization", "Bearer fixture-client-key")
			req.Header.Set("Content-Type", "application/json")
			response := httptest.NewRecorder()
			server.Handler().ServeHTTP(response, req)
			if response.Code != http.StatusOK || !bytes.Contains(response.Body.Bytes(), []byte("native-ok")) || !stream && !json.Valid(response.Body.Bytes()) {
				t.Fatalf("HTTP path=%s stream=%t status=%d body=%s", tc.path, stream, response.Code, response.Body.String())
			}
			if stream && (!bytes.Contains(response.Body.Bytes(), []byte("data:")) || !bytes.Contains(response.Body.Bytes(), []byte(tc.end))) {
				t.Fatalf("HTTP streaming response lost SSE framing: %s", response.Body.String())
			}
			select {
			case record := <-sink.records:
				if record.Failed || record.AuthIndex != auth.Index || record.Detail.TotalTokens != 12 {
					t.Fatalf("HTTP stream=%t usage attribution failed: %+v", stream, record)
				}
				trace, found := manager.CacheDiagnostics(record.DiagnosticsID)
				if !found || len(trace.Attempts) != 1 || trace.Attempts[0].PluginID != "cpa-provider-codebuddy" ||
					trace.Attempts[0].Protocol != "chat_completions" || trace.Attempts[0].ExecutionID != record.RequestID ||
					trace.Attempts[0].CacheObservation == nil || trace.Attempts[0].CacheObservation.Read.Value == nil ||
					*trace.Attempts[0].CacheObservation.Read.Value != 7 || record.Detail.CacheReadTokens != 7 {
					t.Fatalf("%s stream=%t lost CodeBuddy cache reads", tc.path, stream)
				}
			case <-time.After(2 * time.Second):
				t.Fatalf("HTTP stream=%t did not publish usage", stream)
			}
		}
	}
	for _, tc := range []struct {
		name, content string
		mode          int32
	}{
		{"text-error-tail", "native-ok", 2},
		{"tool-error-tail", "input_json_delta", 4},
		{"text-error-with-usage", "native-ok", 5},
		{"tool-error-with-usage", "input_json_delta", 6},
		{"truncated-after-finish", "native-ok", 1},
	} {
		responseMode.Store(tc.mode)
		body := `{"model":"hy3","messages":[{"role":"user","content":"failure fixture"}],"max_tokens":64,"stream":true,"tools":[{"name":"lookup","input_schema":{"type":"object","properties":{"query":{"type":"string"}}}}]}`
		req := httptest.NewRequest(http.MethodPost, "/v1/messages", bytes.NewBufferString(body))
		req.Header.Set("Authorization", "Bearer fixture-client-key")
		req.Header.Set("Content-Type", "application/json")
		response := httptest.NewRecorder()
		server.Handler().ServeHTTP(response, req)
		got := response.Body.Bytes()
		if response.Code != http.StatusOK || !bytes.Contains(got, []byte(tc.content)) || bytes.Count(got, []byte("event: error\n")) != 1 {
			t.Fatalf("%s lost partial output or terminal error: status=%d body=%s", tc.name, response.Code, got)
		}
		if bytes.Contains(got, []byte("event: message_delta\n")) || bytes.Contains(got, []byte("event: message_stop\n")) {
			t.Fatalf("%s failed stream emitted successful completion: %s", tc.name, got)
		}
		select {
		case record := <-sink.records:
			if !record.Failed || record.AuthIndex != auth.Index || record.Detail.TotalTokens != 12 || record.UsageProvenance != "provider_reported_unverified" {
				t.Fatalf("%s lost failed usage attribution: %+v", tc.name, record)
			}
		case <-time.After(2 * time.Second):
			t.Fatalf("%s did not publish failed usage", tc.name)
		}
		select {
		case duplicate := <-sink.records:
			t.Fatalf("%s published duplicate usage: %+v", tc.name, duplicate)
		default:
		}
	}
	t.Run("auto alias stays on Free", func(t *testing.T) {
		var freeCalls atomic.Int32
		var failFree atomic.Bool
		free := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			freeCalls.Add(1)
			var body struct{ Model string }
			if err := json.NewDecoder(r.Body).Decode(&body); err != nil || body.Model != "deepseek-v4.1-flash" {
				t.Errorf("Free received model %q, decode error %v", body.Model, err)
			}
			if failFree.Load() {
				w.WriteHeader(http.StatusServiceUnavailable)
				return
			}
			w.Header().Set("Content-Type", "application/json")
			fmt.Fprint(w, `{"id":"free","model":"deepseek-v4.1-flash","choices":[{"index":0,"message":{"role":"assistant","content":"free-ok"},"finish_reason":"stop"}]}`)
		}))
		defer free.Close()
		next := cfg.CloneForRuntime()
		next.Routing.AutoModel = config.AutoModelConfig{Enabled: true, Candidates: []string{"hy4-flash"}}
		next.OpenAICompatibility = []config.OpenAICompatibility{{Name: "fixture-free", BaseURL: free.URL,
			APIKeyEntries: []config.OpenAICompatibilityAPIKey{{APIKey: "fixture-only"}},
			Models:        []config.OpenAICompatibilityModel{{Name: "deepseek-v4.1-flash", Alias: "auto"}}}}
		next.OAuthModelAlias = map[string][]config.OAuthModelAlias{"codebuddy": {{Name: "hy4flash-free", Alias: "hy4-flash"}}}
		manager.SetConfig(next)
		manager.SetOAuthModelAlias(next.OAuthModelAlias)
		accounts, err := synthesizer.NewConfigSynthesizer().Synthesize(&synthesizer.SynthesisContext{Config: next, Now: time.Now(), IDGenerator: synthesizer.NewStableIDGenerator()})
		if err != nil || len(accounts) != 1 {
			t.Fatalf("Free config synthesis: %d, %v", len(accounts), err)
		}
		freeAuth, err := manager.Register(ctx, accounts[0])
		if err != nil {
			t.Fatal(err)
		}
		manager.RegisterExecutor(runtimeexecutor.NewOpenAICompatExecutor(freeAuth.Provider, next))
		modelRegistry.RegisterClient(freeAuth.ID, freeAuth.Provider, []*registry.ModelInfo{{ID: "auto", ConfiguredAlias: true, MetadataModelID: "deepseek-v4.1-flash"}})
		defer modelRegistry.UnregisterClient(freeAuth.ID)
		manager.RefreshSchedulerEntry(freeAuth.ID)
		buddy := auth.Clone()
		coreauth.SetModelPolicyAttribute(buddy, &coreauth.AccountModelPolicy{Allowlist: &coreauth.OAuthModelPolicy{Enabled: true, Models: []string{"deepseek-v4.1-flash", "hy4flash-free"}}})
		if _, err := manager.Update(ctx, buddy); err != nil {
			t.Fatal(err)
		}
		modelRegistry.RegisterClient(buddy.ID, buddy.Provider, []*registry.ModelInfo{{ID: "deepseek-v4.1-flash"}, {ID: "hy4-flash", MetadataModelID: "hy4flash-free"}})
		manager.RefreshSchedulerEntry(buddy.ID)
		invoke := func(model string) *httptest.ResponseRecorder {
			req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", bytes.NewBufferString(fmt.Sprintf(`{"model":%q,"messages":[{"role":"user","content":"fixture"}]}`, model)))
			req.Header.Set("Authorization", "Bearer fixture-client-key")
			req.Header.Set("Content-Type", "application/json")
			rec := httptest.NewRecorder()
			server.Handler().ServeHTTP(rec, req)
			return rec
		}
		initialCatalog, initialChat := catalogCalls.Load(), chatCalls.Load()
		if rec := invoke("auto"); rec.Code != 200 || !bytes.Contains(rec.Body.Bytes(), []byte("free-ok")) || freeCalls.Load() != 1 {
			t.Fatalf("auto on Free: %d %s (calls %d)", rec.Code, rec.Body, freeCalls.Load())
		}
		failFree.Store(true)
		if rec := invoke("auto"); rec.Code < 400 || freeCalls.Load() < 2 {
			t.Fatalf("unavailable Free: %d %s (calls %d)", rec.Code, rec.Body, freeCalls.Load())
		}
		if catalogCalls.Load() != initialCatalog || chatCalls.Load() != initialChat {
			t.Fatal("Free auto request reached CodeBuddy")
		}
		responseMode.Store(0)
		if rec := invoke("hy4-flash"); rec.Code != 200 || lastModel.Load() != "hy4flash-free" {
			t.Fatalf("direct CodeBuddy alias: %d %s, vendor model %v", rec.Code, rec.Body, lastModel.Load())
		}
	})
}

type codeBuddyFixtureUsage struct{ records chan coreusage.Record }

func (s *codeBuddyFixtureUsage) HandleUsage(_ context.Context, record coreusage.Record) {
	if record.Provider == "codebuddy" {
		s.records <- record
	}
}
