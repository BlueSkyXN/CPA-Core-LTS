// 在 PAT 镜像的隔离网络内启动实际 Core 和回环上游。测试程序不参与发行。
package patproviders

import (
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/MoeForge/moego/ojson"
)

var routes = map[string]string{
	"gpt-4.1": "/chat/completions", "claude-opus-5.5": "/v1/messages", "gpt-5.3-codex": "/responses",
	"writer": "/chat/completions", "reviewer": "/chat/completions", "editor": "/chat/completions",
}

type call struct{ path, model, body string }
type upstream struct {
	mu    sync.Mutex
	calls []call
}

func (u *upstream) take() []call {
	u.mu.Lock()
	defer u.mu.Unlock()
	calls := u.calls
	u.calls = nil
	return calls
}

func (u *upstream) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	switch r.URL.Path {
	case "/copilot_internal/v2/token":
		fmt.Fprint(w, `{"token":"local-ticket","refresh_in":1800,"expires_at":4102444800}`)
		return
	case "/copilot_internal/user":
		fmt.Fprint(w, `{"copilot_plan":"individual"}`)
		return
	case "/meta":
		fmt.Fprint(w, `{"auto":{"tiers":[{"id":"balance","enabled":true},{"id":"hydrafusion","enabled":true},{"id":"hydrafusion-max","enabled":true}]}}`)
		return
	case "/models":
		var data []map[string]any
		for model, path := range routes {
			data = append(data, map[string]any{"id": model, "supported_endpoints": []string{path}, "policy": map[string]string{"state": "enabled"}, "capabilities": map[string]string{"type": "chat"}})
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"data": data})
		return
	}
	raw, _ := io.ReadAll(r.Body)
	body := ojson.ParseBytes(raw)
	model := body.Get("model").String()
	u.mu.Lock()
	u.calls = append(u.calls, call{r.URL.Path, model, string(raw)})
	u.mu.Unlock()
	answer := "fixture-answer"
	if strings.Contains(string(raw), "fixture result") {
		answer = "fixture-summary"
	}
	switch r.URL.Path {
	case "/auto":
		fmt.Fprint(w, `{"selected_model":{"id":"gpt-4.1","supported_endpoints":["/chat/completions"],"capabilities":{"type":"chat","supports":{"tool_calls":true}}},"session_token":"local-auto","expires_at":4102444800}`)
	case "/model/fusion":
		w.Header().Set("Copilot-Session-Token", "local-plan")
		fmt.Fprintf(w, `{"plan_version":"2","session":{"token":"local-plan","expires_at":4102444800},"fusion_mode":%q,"fusion_pattern":"critique","steps":[
			{"role":"draft","model_id":"writer","reasoning_effort":"medium"},
			{"role":"critic","model_id":"reviewer","reasoning_effort":"high"},
			{"role":"revision","model_id":"editor","reasoning_effort":"high"}]}`, body.Get("fusion_mode").String())
	case "/v1/messages":
		fmt.Fprintf(w, `{"id":"msg_test","type":"message","role":"assistant","model":%q,"content":[{"type":"text","text":%q}],"stop_reason":"end_turn","usage":{"input_tokens":3,"output_tokens":2}}`, model, answer)
	case "/responses":
		fmt.Fprintf(w, `{"id":"resp_test","object":"response","status":"completed","model":%q,"output":[{"type":"message","id":"msg_test","role":"assistant","content":[{"type":"output_text","text":%q}]}],"usage":{"input_tokens":3,"output_tokens":2,"total_tokens":5}}`, model, answer)
	case "/chat/completions":
		if model == "reviewer" {
			answer = `{"assessment":"revise","feedback":"Give the example","defect":{"target":"example","evidence":"Only a number was supplied"}}`
		}
		fmt.Fprintf(w, `{"id":"chat","object":"chat.completion","model":%q,"choices":[{"index":0,"message":{"role":"assistant","content":%q},"finish_reason":"stop"}],"usage":{"prompt_tokens":3,"completion_tokens":2,"total_tokens":5}}`, model, answer)
	default:
		http.NotFound(w, r)
	}
}

type client struct {
	url  string
	http *http.Client
}

func (c client) request(t *testing.T, path, body string) string {
	t.Helper()
	method := http.MethodGet
	if body != "" {
		method = http.MethodPost
	}
	req, err := http.NewRequestWithContext(t.Context(), method, c.url+path, strings.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Authorization", "Bearer local-fixture")
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Session-Id", t.Name())
	resp, err := c.http.Do(req)
	if err != nil {
		if path == "/v1/models" {
			return ""
		}
		t.Fatal(err)
	}
	defer resp.Body.Close()
	b, err := io.ReadAll(resp.Body)
	if err != nil || resp.StatusCode != 200 {
		t.Fatalf("%s HTTP %d: %v", path, resp.StatusCode, err)
	}
	return string(b)
}

func startCore(t *testing.T, core, library, settings, upstreamURL string) client {
	t.Helper()
	root := t.TempDir()
	auth := filepath.Join(root, "auth")
	if err := os.Mkdir(auth, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(auth, "fixture.json"), []byte(`{"type":"copilot","auth_mode":"github_token","github_token":"synthetic-only"}`), 0600); err != nil {
		t.Fatal(err)
	}
	listener, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := listener.Addr().(*net.TCPAddr)
	listener.Close()
	id, _, _ := strings.Cut(strings.TrimSuffix(filepath.Base(library), filepath.Ext(library)), "-v")
	config := fmt.Sprintf(`config-version: 8
server: {host: "127.0.0.1", port: %d}
management: {allow-remote: false, secret-key: local-fixture, disable-control-panel: true, disable-auto-update-panel: true}
oauth: {auth-dir: %q}
access: {api-keys: ["local-fixture"]}
observability:
  usage: {usage-statistics-enabled: true, usage-detail-max-records: 0}
%s
plugins:
  enabled: true
  dir: %q
  configs:
    %s:
      enabled: true
      permissions: {auth-read: true}
      github_endpoint: %[6]s
      github_api_endpoint: %[6]s
      copilot_api_endpoint: %[6]s
`, addr.Port, auth, settings, filepath.Dir(library), id, upstreamURL)
	cfg := filepath.Join(root, "config.yaml")
	if err := os.WriteFile(cfg, []byte(config), 0600); err != nil {
		t.Fatal(err)
	}
	cmd := exec.CommandContext(t.Context(), core, "--config", cfg, "--local-model", "--no-browser")
	cmd.Dir = root
	cmd.Env = []string{"HOME=" + root, "WRITABLE_PATH=" + root, "NO_PROXY=127.0.0.1", "HTTPS_PROXY=http://127.0.0.1:1", "HTTP_PROXY=http://127.0.0.1:1"}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = cmd.Wait() })
	c := client{"http://" + addr.String(), &http.Client{Timeout: 10 * time.Second, Transport: &http.Transport{}}}
	t.Cleanup(c.http.CloseIdleConnections)
	for range 150 {
		if strings.Contains(c.request(t, "/v1/models", ""), "copilot/fusion-max") {
			return c
		}
		time.Sleep(100 * time.Millisecond)
	}
	t.Fatal("Copilot catalog unavailable")
	return client{}
}

const history = `{"role":"user","content":"prior request"},
{"type":"function_call","name":"lookup","arguments":"{}","call_id":"call_fixture"},
{"type":"function_call_output","call_id":"call_fixture","output":"fixture result"}`

func completed(t *testing.T, raw string) ojson.Result {
	t.Helper()
	var events []string
	var result ojson.Result
	for _, line := range strings.Split(raw, "\n") {
		if data, ok := strings.CutPrefix(line, "data: "); ok && data != "[DONE]" {
			event := ojson.Parse(data)
			events = append(events, event.Get("type").String())
			result = event.Get("response")
		}
	}
	if !slices.Equal(events, []string{"response.created", "response.in_progress", "response.output_item.added", "response.output_item.done", "response.completed"}) {
		t.Fatalf("SSE events: %v", events)
	}
	return result
}

type profileSpec struct{ name, settings, prompt, prefix string }

func TestCopilotDelivery(t *testing.T) {
	core, library := os.Getenv("CPA_PAT_CORE"), os.Getenv("CPA_PAT_COPILOT_LIBRARY")
	if core == "" && library == "" {
		t.Skip("requires a built PAT image or local Core and Copilot library")
	}
	if _, err := os.Stat(library); err != nil {
		t.Fatal(err)
	}
	for _, profile := range []profileSpec{
		{"default", "", "CONTEXT CHECKPOINT COMPACTION", "Another language model started"},
		{"legacy", "client: {codex: {compaction: {prompt-profile: legacy}}}", "Please provide a concise and comprehensive summary", "Context summary from previous turns:"},
		{"custom", "client: {codex: {compaction: {summary-prompt: fixture-prompt, summary-prefix: fixture-prefix}}}", "fixture-prompt", "fixture-prefix"},
	} {
		t.Run(profile.name, func(t *testing.T) {
			up := new(upstream)
			server := httptest.NewServer(up)
			t.Cleanup(server.Close)
			c := startCore(t, core, library, profile.settings, server.URL)
			want := map[string][]int64{}
			for _, model := range []string{"gpt-4.1", "claude-opus-5.5", "gpt-5.3-codex", "copilot/fusion-standard", "copilot/fusion-high", "copilot/fusion-max"} {
				t.Run(model, func(t *testing.T) {
					capsule := checkSummaries(t, c, up, model, profile)
					replayTokens := checkReplay(t, c, up, model, capsule, profile)
					want[model] = []int64{5, 5, 5, replayTokens}
				})
			}
			if !t.Failed() && len(want) > 0 {
				checkUsage(t, c, want)
			}
		})
	}
}

func checkSummaries(t *testing.T, c client, up *upstream, model string, profile profileSpec) string {
	t.Helper()
	var capsule string
	for _, mode := range []string{"trigger", "sse", "compact"} {
		path, input := "/v1/responses", history
		if mode == "compact" {
			path += "/compact"
		} else {
			input += `,{"type":"compaction_trigger"}`
		}
		body := fmt.Sprintf(`{"model":%q,"input":[%s],"tools":[{"type":"function","name":"lookup","parameters":{"type":"object"}}],"stream":%t}`, model, input, mode == "sse")
		raw := c.request(t, path, body)
		result := ojson.Parse(raw)
		if mode == "sse" {
			result = completed(t, raw)
		}
		calls := up.take()
		if len(calls) != 1 {
			t.Fatalf("%s: got %d upstream calls, want one", mode, len(calls))
		}
		sent := calls[0]
		wire := ojson.Parse(sent.body)
		if routes[sent.model] != sent.path || (routes[model] != "" && model != sent.model) ||
			wire.Get("stream").Bool() || strings.Contains(sent.body, "compaction_trigger") ||
			!strings.Contains(sent.body, profile.prompt) || !strings.Contains(sent.body, "fixture result") ||
			strings.Count(sent.body, "call_fixture") != 2 || !strings.Contains(sent.body, "lookup") ||
			(wire.Get("tool_choice").String() != "none" && wire.Get("tool_choice.type").String() != "none") {
			t.Fatalf("%s: invalid summary request to %s (%s)", mode, sent.path, sent.model)
		}
		item := result.Get("output.0")
		if len(result.Get("output").Array()) != 1 || item.Get("type").String() != "compaction" ||
			!strings.HasPrefix(item.Get("encrypted_content").String(), "cpa-ag-compact-v1:") ||
			result.Get("usage.total_tokens").Int() != 5 || strings.Contains(raw, "fixture-summary") {
			t.Fatalf("%s: invalid capsule or usage", mode)
		}
		capsule = item.Raw
	}
	return capsule
}

func checkReplay(t *testing.T, c client, up *upstream, model, capsule string, profile profileSpec) int64 {
	t.Helper()
	body := fmt.Sprintf(`{"model":%q,"input":[%s,{"role":"user","content":"continue"}]}`, model, capsule)
	reply := c.request(t, "/v1/responses", body)
	calls := up.take()
	expected := []string{routes[model] + ":" + model}
	switch model {
	case "copilot/fusion-standard":
		expected = []string{"/auto:", "/chat/completions:gpt-4.1"}
	case "copilot/fusion-high", "copilot/fusion-max":
		expected = []string{"/model/fusion:", "/chat/completions:writer", "/chat/completions:reviewer", "/chat/completions:editor"}
	}
	var sequence []string
	for _, call := range calls {
		sequence = append(sequence, call.path+":"+call.model)
	}
	if !slices.Equal(sequence, expected) {
		t.Fatalf("replay sequence %v, want %v", sequence, expected)
	}
	if ojson.Get(reply, `output.#(type=="message").content.0.text`).String() != "fixture-answer" {
		t.Fatal("missing final replay answer")
	}
	first := calls[0]
	if len(calls) > 1 {
		first = calls[1]
	}
	if strings.Count(first.body, "fixture-summary") != 1 || !strings.Contains(first.body, profile.prefix) ||
		strings.Contains(first.body, "cpa-ag-compact-v1:") || strings.Contains(first.body, "fixture result") {
		t.Fatal("invalid replay history or prefix")
	}
	tokens := int64(5)
	if len(calls) == 4 {
		tokens = 15
	}
	if ojson.Get(reply, "usage.total_tokens").Int() != tokens {
		t.Fatalf("unexpected replay usage, want %d tokens", tokens)
	}
	return tokens
}

func checkUsage(t *testing.T, c client, want map[string][]int64) {
	t.Helper()
	var requests, total int64
	for _, rows := range want {
		requests += int64(len(rows))
		for _, n := range rows {
			total += n
		}
	}
	var stats ojson.Result
	for range 60 {
		stats = ojson.Get(c.request(t, "/v0/management/usage", ""), "usage")
		if stats.Get("total_requests").Int() >= requests {
			break
		}
		time.Sleep(50 * time.Millisecond)
	}
	if stats.Get("total_requests").Int() != requests || stats.Get("failure_count").Int() != 0 || stats.Get("total_tokens").Int() != total {
		t.Fatalf("unexpected usage: requests=%d failures=%d tokens=%d", stats.Get("total_requests").Int(), stats.Get("failure_count").Int(), stats.Get("total_tokens").Int())
	}
	models := stats.Get("apis.local-fixture.models").Map()
	for model, tokens := range want {
		var got []int64
		for i, d := range models[model].Get("details").Array() {
			e := d.Get("execution")
			kind, transport, plans, calls := "compaction", "http", int64(0), int64(1)
			if i == 1 {
				transport = "sse"
			}
			if i == 3 {
				kind = "inference"
				if strings.HasPrefix(model, "copilot/fusion-") {
					plans = 1
				}
				if tokens[i] == 15 {
					calls = 3
				}
				if e.Get("compaction_mode").Exists() || e.Get("summary_model").Exists() {
					t.Fatal("ordinary replay classified as summary")
				}
			} else if e.Get("compaction_mode").Str != "cpa" || routes[e.Get("summary_model").Str] == "" {
				t.Fatal("missing summary observation")
			}
			if e.Get("request_kind").Str != kind || e.Get("client_transport").Str != transport || d.Get("upstream_transport").Str != "http" || !e.Get("planning_requests").Exists() || e.Get("planning_requests").Int() != plans || e.Get("inference_requests").Int() != calls {
				t.Fatalf("%s row %d: unexpected execution %s", model, i, e.Raw)
			}

			if d.Get("auth_index").String() == "" || d.Get("failed").Bool() {
				t.Fatalf("%s: missing account or failed request", model)
			}
			got = append(got, d.Get("tokens.total_tokens").Int())
		}
		if !slices.Equal(got, tokens) {
			t.Errorf("%s: usage %v, want %v", model, got, tokens)
		}
	}
}
