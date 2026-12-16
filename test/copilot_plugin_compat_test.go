//go:build cgo && !race && (darwin || linux)

package test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	coreapi "github.com/router-for-me/CLIProxyAPI/v8/internal/api"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/pluginhost"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/registry"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/runtime/executor/helps"
	sdkauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/auth"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy"
	coreauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	coreusage "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/usage"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginapi"
)

// 已发布 Copilot 插件兼容检查的固定坐标：动态库必须从该历史树构建，
// 版本号由插件自身在注册时上报，不得随宿主演进而改变。
const (
	copilotCompatReleasedCommit = "8da1237ffd568dafe84ed87c440f19d492a2633d"
	copilotCompatReleasedTag    = "v1-lts-0.2.15"
	copilotCompatLibraryVersion = "0.3.3"
)

const (
	copilotCompatLibraryEnv = "CPA_COPILOT_COMPAT_LIBRARY"
	copilotCompatHelperEnv  = "CPA_COPILOT_COMPAT_HELPER"
	copilotCompatResultEnv  = "CPA_COPILOT_COMPAT_RESULT"
)

// 动态用例检查点；helper 必须全部达成并在结果文件中上报，
// 外层据此判定“动态用例是否真的执行过”，专用 job 缺任何一项都要失败。
var copilotCompatCheckpoints = []string{
	"old-library-registered-" + copilotCompatLibraryVersion,
	"login-octocat-account",
	"old-account-read-from-file",
	"restart-catalog",
	"chat-tool-continuation",
	"usage-success-model-auth-index",
	"usage-failure-attributed-once",
	"usage-count-exact",
	"invalid-library-rejected",
}

// TestCopilotPluginCompat 加载已发布树（v1-lts-0.2.15）构建的 Copilot 0.3.3 动态库，
// 用候选宿主验证插件 ABI 兼容：登录、旧账号文件读取、宿主重启后列模型、
// Chat 工具续接和 usage 的模型、auth_index、成败与次数，并附无效库对照。
// 日常根目录测试在未设置 CPA_COPILOT_COMPAT_LIBRARY 时直接跳过，无需取历史源码；
// 专用 CI job 必须构建并注入旧库，缺库或动态用例未执行都会失败。
func TestCopilotPluginCompat(t *testing.T) {
	library := os.Getenv(copilotCompatLibraryEnv)
	if library == "" {
		t.Skipf("set %s to a cpa-provider-copilot %s dynamic library built from %s (%s)",
			copilotCompatLibraryEnv, copilotCompatLibraryVersion, copilotCompatReleasedCommit, copilotCompatReleasedTag)
	}
	if info, err := os.Stat(library); err != nil {
		t.Fatalf("compat library %s unavailable: %v", library, err)
	} else if info.IsDir() || info.Size() == 0 {
		t.Fatalf("compat library %s is not a usable dynamic library", library)
	}
	result := filepath.Join(t.TempDir(), "copilot-compat-result.json")
	helper := exec.Command(os.Args[0], "-test.run=^TestCopilotPluginCompatHelper$")
	helper.Env = append(os.Environ(),
		copilotCompatLibraryEnv+"="+library,
		copilotCompatHelperEnv+"=1",
		copilotCompatResultEnv+"="+result,
	)
	if output, err := helper.CombinedOutput(); err != nil {
		t.Fatalf("compat helper failed: %v\n%s", err, output)
	}
	raw, errRead := os.ReadFile(result)
	if errRead != nil {
		t.Fatalf("compat helper did not report checkpoints: %v", errRead)
	}
	var report struct {
		Checkpoints []string `json:"checkpoints"`
	}
	if errUnmarshal := json.Unmarshal(raw, &report); errUnmarshal != nil {
		t.Fatalf("compat checkpoint report invalid: %v\n%s", errUnmarshal, raw)
	}
	for _, wanted := range copilotCompatCheckpoints {
		if !slices.Contains(report.Checkpoints, wanted) {
			t.Fatalf("dynamic case %q was not executed; checkpoints=%v", wanted, report.Checkpoints)
		}
	}
}

// TestCopilotPluginCompatHelper 在独立进程里执行真实宿主 + 旧动态库的完整场景。
func TestCopilotPluginCompatHelper(t *testing.T) {
	if os.Getenv(copilotCompatHelperEnv) != "1" {
		return
	}
	library := os.Getenv(copilotCompatLibraryEnv)
	if library == "" {
		t.Fatal("compat helper started without a library")
	}
	checkpoints := make(map[string]bool, len(copilotCompatCheckpoints))
	report := func(name string) {
		if checkpoints[name] {
			t.Fatalf("checkpoint %s reported twice", name)
		}
		checkpoints[name] = true
	}
	defer func() {
		if t.Failed() {
			return
		}
		names := make([]string, 0, len(checkpoints))
		for _, wanted := range copilotCompatCheckpoints {
			if checkpoints[wanted] {
				names = append(names, wanted)
			}
		}
		raw, _ := json.Marshal(map[string][]string{"checkpoints": names})
		if errWrite := os.WriteFile(os.Getenv(copilotCompatResultEnv), raw, 0o644); errWrite != nil {
			t.Errorf("write checkpoint report: %v", errWrite)
		}
	}()

	var catalogCalls, chatCalls atomic.Int32
	var failNextStream atomic.Bool
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		switch req.URL.Path {
		case "/fixture-xai-version":
			fmt.Fprint(w, `{"version":"1.0.0"}`)
		case "/login/device/code":
			w.Header().Set("Content-Type", "application/json")
			fmt.Fprintf(w, `{"device_code":"dc-fixture-secret","user_code":"ABCD-1234","verification_uri":%q,"expires_in":900,"interval":0.01}`, "https://github.com/login/device")
		case "/login/oauth/access_token":
			w.Header().Set("Content-Type", "application/json")
			fmt.Fprint(w, `{"access_token":"gho-fixture","token_type":"bearer","scope":"read:user"}`)
		case "/user":
			w.Header().Set("Content-Type", "application/json")
			fmt.Fprint(w, `{"login":"octocat","id":1}`)
		case "/copilot_internal/v2/token":
			w.Header().Set("Content-Type", "application/json")
			fmt.Fprint(w, `{"token":"cc-fixture","refresh_in":1800,"expires_at":4102444800}`)
		case "/models":
			catalogCalls.Add(1)
			w.Header().Set("Content-Type", "application/json")
			fmt.Fprint(w, `{"object":"list","data":[{"id":"gpt-5-codex","name":"GPT-5 Codex","capabilities":{"limits":{"max_context_window_tokens":272000,"max_output_tokens":128000},"supports":{"tool_calls":true,"streaming":true}},"policy":{"state":"enabled"},"supported_endpoints":["/chat/completions"]},{"id":"text-embedding-3-small","name":"Embeddings","capabilities":{"type":"embeddings"}},{"id":"gemini-4-carbon","supported_endpoints":["/chat/completions"],"capabilities":{"type":"chat","supports":{"tool_calls":true,"streaming":true}}},{"id":"gemini-4-argon","supported_endpoints":["/chat/completions"],"capabilities":{"type":"chat","supports":{"reasoning_effort":["low","medium","high"],"tool_calls":true,"streaming":true}}}]}`)
		case "/chat/completions":
			chatCalls.Add(1)
			var body struct {
				Tools    []any            `json:"tools"`
				Messages []map[string]any `json:"messages"`
			}
			if err := json.NewDecoder(req.Body).Decode(&body); err != nil {
				t.Errorf("decode chat request: %v", err)
			}
			w.Header().Set("Content-Type", "text/event-stream")
			switch {
			case len(body.Tools) > 0:
				fmt.Fprint(w, "data: {\"choices\":[{\"index\":0,\"delta\":{\"role\":\"assistant\",\"tool_calls\":[{\"index\":0,\"id\":\"call-fixture\",\"type\":\"function\",\"function\":{\"name\":\"lookup\",\"arguments\":\"{\\\"city\\\":\\\"Paris\\\"}\"}}]},\"finish_reason\":\"tool_calls\"}]}\n\n")
				fmt.Fprint(w, "data: {\"choices\":[],\"usage\":{\"prompt_tokens\":10,\"completion_tokens\":2,\"total_tokens\":12}}\n\n")
				fmt.Fprint(w, "data: [DONE]\n\n")
			case hasRole(body.Messages, "tool"):
				fmt.Fprint(w, "data: {\"choices\":[{\"index\":0,\"delta\":{\"content\":\"tool-result-ok\"},\"finish_reason\":\"stop\"}]}\n\n")
				fmt.Fprint(w, "data: {\"choices\":[],\"usage\":{\"prompt_tokens\":10,\"completion_tokens\":2,\"total_tokens\":12}}\n\n")
				fmt.Fprint(w, "data: [DONE]\n\n")
			default:
				fmt.Fprint(w, "data: {\"choices\":[{\"delta\":{\"content\":\"native-ok\"},\"finish_reason\":\"stop\"}]}\n\n")
				fmt.Fprint(w, "data: {\"choices\":[],\"usage\":{\"prompt_tokens\":10,\"completion_tokens\":2,\"total_tokens\":12}}\n\n")
				// 截断标志保持置位：stream_truncated 是可重试错误，插件会内部重试，
				// 复位过早会让重试拿到 [DONE] 而掩盖截断行为。
				if failNextStream.Load() {
					return
				}
				fmt.Fprint(w, "data: [DONE]\n\n")
			}
		default:
			http.NotFound(w, req)
		}
	}))
	defer upstream.Close()

	sink := &copilotCompatUsageSink{records: make(chan coreusage.Record, 8)}
	coreusage.RegisterNamedPlugin("copilot-compat-fixture", sink)
	modelRegistry := registry.GetGlobalRegistry()
	ctx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
	defer cancel()

	// 阶段 A：候选宿主加载旧库，插件自报版本必须仍是已发布的 0.3.3。
	pluginDir := filepath.Dir(library)
	authDir := t.TempDir()
	configPath := filepath.Join(t.TempDir(), "config.yaml")
	cfg := copilotCompatConfig(t, configPath, authDir, pluginDir, upstream.URL)
	host := pluginhost.New()
	host.ApplyConfig(ctx, cfg)
	if !host.PluginRegistered("copilot") {
		t.Fatalf("released copilot library did not register; loaded=%v", host.PluginLoaded("copilot"))
	}
	plugins := host.RegisteredPlugins()
	if len(plugins) != 1 || plugins[0].SchemaVersion != 13 || plugins[0].Metadata.Version != copilotCompatLibraryVersion || plugins[0].Metadata.Name != "cpa-provider-copilot" {
		t.Fatalf("released plugin metadata = %#v", plugins)
	}
	report("old-library-registered-" + copilotCompatLibraryVersion)

	// 阶段 B：device 登录全流程，产出与已发布版本一致的旧账号。
	start, handled, errStart := host.StartLogin(ctx, "copilot", "")
	if errStart != nil || !handled || start.State == "" || start.URL == "" {
		t.Fatalf("StartLogin handled=%t err=%v start=%#v", handled, errStart, start)
	}
	poll, pollHandled, errPoll := host.PollLogin(ctx, "copilot", start.State)
	if errPoll != nil || !pollHandled {
		t.Fatalf("first poll handled=%t err=%v", pollHandled, errPoll)
	}
	if poll.Status == pluginapi.AuthLoginStatusPending {
		time.Sleep(100 * time.Millisecond)
		poll, pollHandled, errPoll = host.PollLogin(ctx, "copilot", start.State)
		if errPoll != nil || !pollHandled || poll.Status != pluginapi.AuthLoginStatusSuccess {
			t.Fatalf("second poll status=%s handled=%t err=%v", poll.Status, pollHandled, errPoll)
		}
	} else if poll.Status != pluginapi.AuthLoginStatusSuccess {
		t.Fatalf("login status = %s", poll.Status)
	}
	if poll.Auth.Provider != "copilot" || poll.Auth.Label != "octocat" || poll.Auth.FileName != "copilot-octocat.json" {
		t.Fatalf("login auth = %#v", poll.Auth)
	}
	var stored map[string]any
	if errUnmarshal := json.Unmarshal(poll.Auth.StorageJSON, &stored); errUnmarshal != nil {
		t.Fatal(errUnmarshal)
	}
	if stored["type"] != "copilot" || stored["auth_mode"] != "oauth" || stored["github_token"] != "gho-fixture" {
		t.Fatalf("login storage = %#v", stored)
	}
	report("login-octocat-account")

	// 阶段 C：旧账号落盘后用真实 FileTokenStore 读取，验证旧凭据文件兼容。
	authPath := filepath.Join(authDir, poll.Auth.FileName)
	if errWrite := os.WriteFile(authPath, poll.Auth.StorageJSON, 0o600); errWrite != nil {
		t.Fatal(errWrite)
	}
	sdkauth.RegisterPluginAuthParser(host)
	store := sdkauth.NewFileTokenStore()
	store.SetBaseDir(authDir)
	listed, errList := store.List(ctx)
	if errList != nil {
		t.Fatalf("read old account file: %v", errList)
	}
	var oldAuth *coreauth.Auth
	for _, candidate := range listed {
		if candidate.Provider == "copilot" {
			oldAuth = candidate
			break
		}
	}
	if oldAuth == nil || oldAuth.Metadata["auth_mode"] != "oauth" {
		t.Fatalf("old account not readable from file: listed=%d auth=%#v", len(listed), oldAuth)
	}
	report("old-account-read-from-file")
	host.ShutdownAll()

	// 服务从落盘的旧账号恢复目录，后续请求通过公开 HTTP 路由选择账号。
	wantIndex := oldAuth.EnsureIndex()
	if wantIndex == "" {
		t.Fatal("old account has no stable auth index")
	}
	registry.SetLocalModelCatalogs(true)
	defer helps.OverrideXAINPMRegistryURLForTest(upstream.URL + "/fixture-xai-version")()
	sdkauth.RegisterTokenStore(store)
	var handler http.Handler
	ready := make(chan struct{})
	service, errBuild := cliproxy.NewBuilder().WithConfig(cfg).WithConfigPath(configPath).
		WithServerOptions(coreapi.WithEngineConfigurator(func(engine *gin.Engine) { handler = engine })).
		WithHooks(cliproxy.Hooks{OnAfterStart: func(*cliproxy.Service) { close(ready) }}).Build()
	if errBuild != nil {
		t.Fatal(errBuild)
	}
	runCtx, stop := context.WithCancel(ctx)
	done := make(chan struct{})
	var runErr error
	go func() {
		defer close(done)
		runErr = service.Run(runCtx)
	}()
	defer func() {
		stop()
		<-done
		if runErr != nil && !errors.Is(runErr, context.Canceled) {
			t.Errorf("service stopped: %v", runErr)
		}
	}()
	select {
	case <-ready:
	case <-done:
		t.Fatalf("service startup: %v", runErr)
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	deadline := time.Now().Add(8 * time.Second)
	for !modelRegistry.ClientSupportsModel(oldAuth.ID, "gpt-5-codex") {
		if time.Now().After(deadline) {
			var ids []string
			for _, model := range modelRegistry.GetModelsForClient(oldAuth.ID) {
				ids = append(ids, model.ID)
			}
			t.Fatalf("service did not publish the bare Copilot model for %s: %v", oldAuth.ID, ids)
		}
		time.Sleep(20 * time.Millisecond)
	}
	models := modelRegistry.GetModelsForClient(oldAuth.ID)
	if len(models) != 4 || !slices.ContainsFunc(models, func(m *registry.ModelInfo) bool {
		return m != nil && m.ID == "gpt-5-codex" && m.DisplayName == "GPT-5 Codex"
	}) || catalogCalls.Load() != 1 {
		t.Fatalf("restart catalog: %d registered models, %d account fetches", len(models), catalogCalls.Load())
	}
	list := copilotCompatHTTP(ctx, handler, http.MethodGet, "/v1/models", "")
	var published struct{ Data []struct{ ID string } }
	if list.Code != http.StatusOK || json.Unmarshal(list.Body.Bytes(), &published) != nil ||
		!slices.ContainsFunc(published.Data, func(m struct{ ID string }) bool { return m.ID == "gpt-5-codex" }) {
		t.Fatalf("public model list HTTP %d: %s", list.Code, list.Body)
	}
	report("restart-catalog")

	// 阶段 E：Chat 工具续接（tool_calls → tool result → 最终回答），usage 记录模型与 auth_index。
	first := copilotCompatExecute(t, ctx, handler, `{"model":"gpt-5-codex","messages":[{"role":"user","content":"lookup Paris"}],"tools":[{"type":"function","function":{"name":"lookup","parameters":{"type":"object","properties":{"city":{"type":"string"}}}}}]}`)
	if !bytes.Contains(first, []byte(`"tool_calls"`)) || !bytes.Contains(first, []byte("lookup")) {
		t.Fatalf("tool call response lost tool_calls: %s", first)
	}
	second := copilotCompatExecute(t, ctx, handler, `{"model":"gpt-5-codex","messages":[{"role":"user","content":"lookup Paris"},{"role":"assistant","tool_calls":[{"id":"call-fixture","type":"function","function":{"name":"lookup","arguments":"{\"city\":\"Paris\"}"}}]},{"role":"tool","tool_call_id":"call-fixture","content":"fixture result"}]}`)
	if chatCalls.Load() != 2 || !bytes.Contains(second, []byte("tool-result-ok")) {
		t.Fatalf("tool continuation lost final answer: %s", second)
	}
	report("chat-tool-continuation")
	for range 2 {
		select {
		case record := <-sink.records:
			if record.Failed || record.Model != "gpt-5-codex" || record.AuthIndex != wantIndex || record.Detail.TotalTokens != 12 {
				t.Fatalf("success usage attribution failed: model=%s index=%s tokens=%d failed=%v record=%#v",
					record.Model, record.AuthIndex, record.Detail.TotalTokens, record.Failed, record)
			}
		case <-time.After(2 * time.Second):
			t.Fatal("success usage not published")
		}
	}
	report("usage-success-model-auth-index")

	// 阶段 F：截断流必须暴露错误，且失败用量只记账一次。
	failNextStream.Store(true)
	failed := copilotCompatHTTP(ctx, handler, http.MethodPost, "/v1/chat/completions",
		`{"model":"gpt-5-codex","stream":true,"messages":[{"role":"user","content":"fixture failure"}]}`)
	if !bytes.Contains(failed.Body.Bytes(), []byte(`"error"`)) {
		t.Fatalf("truncated HTTP stream did not report an error: %d %s", failed.Code, failed.Body)
	}
	select {
	case record := <-sink.records:
		if !record.Failed || record.Model != "gpt-5-codex" || record.AuthIndex != wantIndex || record.Detail.TotalTokens != 12 {
			t.Fatalf("failed usage attribution: %#v", record)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("failure usage not published")
	}
	select {
	case duplicate := <-sink.records:
		t.Fatalf("usage double counted: %#v", duplicate)
	case <-time.After(150 * time.Millisecond):
	}
	failNextStream.Store(false)
	report("usage-failure-attributed-once")
	report("usage-count-exact")

	// 阶段 G：对照——无效动态库必须被拒绝且不得影响宿主进程。
	invalidDir := t.TempDir()
	if errWrite := os.WriteFile(filepath.Join(invalidDir, "copilot-invalid-v9.9.9"+filepath.Ext(library)), []byte("this is not a c-shared library\n"), 0o755); errWrite != nil {
		t.Fatal(errWrite)
	}
	invalidConfig := fmt.Sprintf(`plugins:
  enabled: true
  dir: %q
  configs:
    copilot-invalid:
      enabled: true
`, invalidDir)
	parsed, errParse := config.ParseConfigBytes([]byte(invalidConfig))
	if errParse != nil {
		t.Fatal(errParse)
	}
	control := pluginhost.New()
	control.ApplyConfig(ctx, parsed)
	if control.PluginRegistered("copilot-invalid") {
		t.Fatal("invalid dynamic library was accepted as a plugin")
	}
	control.ShutdownAll()
	report("invalid-library-rejected")
}

func copilotCompatConfig(t *testing.T, path, authDir, pluginDir, upstreamURL string) *config.Config {
	t.Helper()
	raw := fmt.Sprintf(`server:
  host: "127.0.0.1"
  port: 0
oauth:
  auth-dir: %q
access:
  api-keys: ["fixture-client-key"]
plugins:
  enabled: true
  dir: %q
  configs:
    copilot:
      enabled: true
      permissions: {auth-read: true}
      github_endpoint: %s
      github_api_endpoint: %s
      copilot_api_endpoint: %s
`, authDir, pluginDir, upstreamURL, upstreamURL, upstreamURL)
	if err := os.WriteFile(path, []byte(raw), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg, err := config.LoadConfig(path)
	if err != nil {
		t.Fatal(err)
	}
	return cfg
}

func copilotCompatHTTP(ctx context.Context, handler http.Handler, method, path, payload string) *httptest.ResponseRecorder {
	req := httptest.NewRequestWithContext(ctx, method, path, strings.NewReader(payload))
	req.Header.Set("Authorization", "Bearer fixture-client-key")
	req.Header.Set("Content-Type", "application/json")
	res := httptest.NewRecorder()
	handler.ServeHTTP(res, req)
	return res
}

func copilotCompatExecute(t *testing.T, ctx context.Context, handler http.Handler, payload string) []byte {
	t.Helper()
	res := copilotCompatHTTP(ctx, handler, http.MethodPost, "/v1/chat/completions", payload)
	if res.Code != http.StatusOK {
		t.Fatalf("chat HTTP %d: %s", res.Code, res.Body)
	}
	return res.Body.Bytes()
}

func hasRole(messages []map[string]any, role string) bool {
	for _, message := range messages {
		if strings.EqualFold(fmt.Sprint(message["role"]), role) {
			return true
		}
	}
	return false
}

type copilotCompatUsageSink struct{ records chan coreusage.Record }

func (s *copilotCompatUsageSink) HandleUsage(_ context.Context, record coreusage.Record) {
	if strings.EqualFold(record.Provider, "copilot") {
		s.records <- record
	}
}
