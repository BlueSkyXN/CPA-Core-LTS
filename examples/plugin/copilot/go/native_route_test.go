package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/MoeForge/moego/ojson"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/auth/copilot"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/translator/common"
	cliproxyexecutor "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginapi"
)

// 两个账号对同一模型声明不同端点：宿主按账号重新规划协议，插件只放行账号声明的协议。
type routedUpstream struct {
	t     *testing.T
	mu    sync.Mutex
	calls []hostHTTPRequest
	serve func(w http.ResponseWriter, path string, body []byte)
}

func (u *routedUpstream) handler(w http.ResponseWriter, req *http.Request) {
	switch req.URL.Path {
	case "/copilot_internal/v2/token":
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprintf(w, `{"token":"cc-%s","refresh_in":1800,"expires_at":4102444800}`, strings.TrimPrefix(req.Header.Get("Authorization"), "token ghp-"))
	case "/meta":
		w.WriteHeader(http.StatusNotFound)
	case "/models":
		w.Header().Set("Content-Type", "application/json")
		switch strings.TrimPrefix(req.Header.Get("Authorization"), "Bearer ") {
		case "cc-responses":
			fmt.Fprint(w, `{"data":[{"id":"gpt-5-codex","supported_endpoints":["/responses"]},{"id":"text-embedding-3-small","capabilities":{"type":"embeddings"}}]}`)
		case "cc-chat", "cc-chat-replaced":
			fmt.Fprint(w, `{"data":[{"id":"gpt-5-codex","supported_endpoints":["/chat/completions","/v1/messages"]}]}`)
		case "cc-both":
			fmt.Fprint(w, `{"data":[{"id":"gpt-5-codex","supported_endpoints":["/chat/completions","/responses"]}]}`)
		default:
			http.NotFound(w, req)
		}
	case "/responses", "/v1/messages", "/chat/completions":
		body, _ := io.ReadAll(req.Body)
		u.mu.Lock()
		u.calls = append(u.calls, hostHTTPRequest{Method: req.Method, URL: req.URL.String(), Headers: req.Header.Clone(), Body: body})
		u.mu.Unlock()
		u.serve(w, req.URL.Path, body)
	default:
		u.t.Errorf("unexpected path %s", req.URL.Path)
		http.NotFound(w, req)
	}
}

func (u *routedUpstream) inferenceCalls() []hostHTTPRequest {
	u.mu.Lock()
	defer u.mu.Unlock()
	return append([]hostHTTPRequest(nil), u.calls...)
}

func routedFixture(t *testing.T, serve func(w http.ResponseWriter, path string, body []byte)) (*pluginRuntime, *copilotFixtureHost, *routedUpstream) {
	t.Helper()
	upstream := &routedUpstream{t: t, serve: serve}
	runtime, host := copilotFixture(t, upstream.handler)
	return runtime, host, upstream
}

const (
	routedResponsesAuth = `{"type":"copilot","auth_mode":"github_token","github_token":"ghp-responses"}`
	routedChatAuth      = `{"type":"copilot","auth_mode":"github_token","github_token":"ghp-chat"}`
	routedBothAuth      = `{"type":"copilot","auth_mode":"github_token","github_token":"ghp-both"}`
)

func routedReq(id, auth string, req pluginapi.ExecutorRequest) rpcExecutorRequest {
	req.RequestID, req.AuthID = id, "auth-"+strings.TrimPrefix(strings.Split(auth, `"github_token":"`)[1], `"`)
	req.AuthIndex, req.ExecutionSessionID, req.CallerScope = "index", "session", "caller"
	req.StorageJSON = json.RawMessage(auth)
	if req.Metadata == nil {
		req.Metadata = map[string]any{}
	}
	req.Metadata[cliproxyexecutor.CanonicalSessionIDMetadataKey] = "session-" + req.AuthID
	return rpcExecutorRequest{HostCallbackID: "fixture-callback", StreamID: "downstream-" + id, ExecutorRequest: req}
}

func mustEncode(t *testing.T, req rpcExecutorRequest) []byte {
	t.Helper()
	raw, err := json.Marshal(req)
	if err != nil {
		t.Fatal(err)
	}
	return raw
}

func routedPlan(endpoint, format string, nonStreamingOutput int) map[string]any {
	return map[string]any{"copilot_route": map[string]any{"endpoint": endpoint, "format": format, "model": "gpt-5-codex", "non_streaming_output": float64(nonStreamingOutput)}}
}

func sse(w http.ResponseWriter, events ...string) {
	w.Header().Set("Content-Type", "text/event-stream")
	for _, event := range events {
		fmt.Fprintf(w, "data: %s\n\n", event)
	}
}

const routedResponsesStream = `event: response.created
data: {"type":"response.created","response":{"id":"resp_1"}}

event: response.output_item.added
data: {"type":"response.output_item.added","output_index":0,"item":{"type":"message","id":"msg_1","role":"assistant","content":[]}}

event: response.output_text.delta
data: {"type":"response.output_text.delta","output_index":0,"item_id":"msg_1","delta":"hello"}

event: response.completed
data: {"type":"response.completed","response":{"id":"resp_1","status":"completed","output":[{"type":"message","id":"msg_1","role":"assistant","content":[{"type":"output_text","text":"hello"}]}],"usage":{"input_tokens":3,"output_tokens":2,"total_tokens":5}}}

`

func TestNativeRoutedResponsesStreamPassesEventsThrough(t *testing.T) {
	runtime, host, upstream := routedFixture(t, func(w http.ResponseWriter, path string, _ []byte) {
		if path != copilot.Responses {
			t.Errorf("unexpected inference path %s", path)
		}
		w.Header().Set("Content-Type", "text/event-stream")
		fmt.Fprint(w, routedResponsesStream)
	})
	req := routedReq("responses-stream", routedResponsesAuth, pluginapi.ExecutorRequest{
		Model: "copilot/gpt-5-codex", Format: "openai-response", Stream: true, SourceFormat: "openai-response",
		Payload:  []byte(`{"model":"copilot/gpt-5-codex","input":"hi","stream":false,"stream_options":{"include_usage":true}}`),
		Metadata: map[string]any{"keep": "me", "copilot_route": map[string]any{"endpoint": "/responses", "format": "openai-response", "model": "gpt-5-codex"}},
	})
	if _, err := runtime.executeStream(mustEncode(t, req)); err != nil {
		t.Fatal(err)
	}
	if result := waitCopilotClose(t, host); result.Error != "" {
		t.Fatalf("routed stream closed with %s (%s)", result.Error, result.ErrorCode)
	}
	calls := upstream.inferenceCalls()
	if len(calls) != 1 || calls[0].Method != http.MethodPost || calls[0].URL != "/responses" {
		t.Fatalf("inference calls = %#v", calls)
	}
	var body map[string]any
	if err := json.Unmarshal(calls[0].Body, &body); err != nil {
		t.Fatal(err)
	}
	if body["model"] != "gpt-5-codex" || body["stream"] != true || body["input"] != "hi" {
		t.Fatalf("upstream body = %s", calls[0].Body)
	}
	if _, present := body["stream_options"]; present {
		t.Fatalf("Chat stream_options leaked into the Responses wire: %s", calls[0].Body)
	}
	if headers := calls[0].Headers; headers.Get("Authorization") != "Bearer cc-responses" || headers.Get("Content-Type") != "application/json" || headers.Get("X-Request-Id") != "responses-stream" || headers.Get("X-Initiator") != "user" {
		t.Fatalf("upstream headers = %v", headers)
	}
	// 上游 SSE 事件原样交给宿主翻译；宿主侧计划不进入插件出站请求。
	host.mu.Lock()
	output := string(bytes.Join(host.emitted, nil))
	host.mu.Unlock()
	for _, want := range []string{"event: response.created", "event: response.output_text.delta", "event: response.completed", `"delta":"hello"`, `"total_tokens":5`} {
		if !strings.Contains(output, want) {
			t.Errorf("stream output lost %q: %s", want, output)
		}
	}
	if strings.Contains(output, "copilot_route") {
		t.Fatalf("host route plan leaked into the downstream stream: %s", output)
	}
}

func TestNativeRoutedResponsesNonStreamReturnsCompletedResponse(t *testing.T) {
	for _, tc := range []struct {
		name, stream string
		jsonBody     bool
		wantStatus   int
		wantCode     string
	}{
		{name: "completed", stream: routedResponsesStream},
		{name: "truncated", stream: `{"type":"response.created","response":{"id":"resp_1"}}`, wantStatus: http.StatusBadGateway, wantCode: "stream_truncated"},
		{name: "failed event", stream: `{"type":"error","error":{"message":"upstream exploded"}}`, wantStatus: http.StatusBadGateway, wantCode: "upstream_error"},
		{name: "failed response", stream: `{"type":"response.failed","response":{"id":"resp_1","status":"failed","error":{"message":"upstream exploded"}}}`, wantStatus: http.StatusBadGateway, wantCode: "upstream_error"},
		{name: "json body", jsonBody: true, stream: `{"id":"resp_1","status":"completed","output":[{"type":"message","id":"msg_1","role":"assistant","content":[{"type":"output_text","text":"hello"}]}]}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			runtime, _, _ := routedFixture(t, func(w http.ResponseWriter, path string, _ []byte) {
				if tc.jsonBody {
					w.Header().Set("Content-Type", "application/json")
					fmt.Fprint(w, tc.stream)
					return
				}
				if strings.HasPrefix(tc.stream, "event:") {
					w.Header().Set("Content-Type", "text/event-stream")
					fmt.Fprint(w, tc.stream)
				} else {
					sse(w, tc.stream)
				}
			})
			req := routedReq("responses-"+tc.name, routedResponsesAuth, pluginapi.ExecutorRequest{
				Model: "gpt-5-codex", Format: "openai-response", SourceFormat: "openai",
				Payload: []byte(`{"model":"gpt-5-codex","input":[{"role":"user","content":"hi"}]}`), Metadata: routedPlan("/responses", "openai-response", 0),
			})
			response, err := runtime.execute(mustEncode(t, req))
			if tc.wantCode != "" {
				if call, ok := err.(*pluginCallError); !ok || call.code != tc.wantCode || call.statusCode != tc.wantStatus {
					t.Fatalf("error = %v, want %s/%d", err, tc.wantCode, tc.wantStatus)
				}
				if strings.Contains(fmt.Sprint(err), "upstream exploded") {
					t.Fatalf("upstream error text leaked: %v", err)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			wire := ojson.ParseBytes(response.Payload)
			if wire.Get("id").String() != "resp_1" || wire.Get("status").String() != "completed" || wire.Get("output").Get("#").Int() != 1 {
				t.Fatalf("aggregated response = %s", response.Payload)
			}
		})
	}
}

func TestNativeRoutedMessagesNonStreamAssemblesMessage(t *testing.T) {
	runtime, _, upstream := routedFixture(t, func(w http.ResponseWriter, path string, _ []byte) {
		sse(w,
			`{"type":"message_start","message":{"id":"msg_1","type":"message","role":"assistant","model":"gpt-5-codex","content":[],"usage":{"input_tokens":3,"output_tokens":1}}}`,
			`{"type":"content_block_start","index":0,"content_block":{"type":"text","text":"he"}}`,
			`{"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":"l"}}`,
			`{"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":"lo"}}`,
			`{"type":"content_block_stop","index":0}`,
			`{"type":"content_block_start","index":1,"content_block":{"type":"thinking","thinking":""}}`,
			`{"type":"content_block_delta","index":1,"delta":{"type":"thinking_delta","thinking":"fixture"}}`,
			`{"type":"content_block_delta","index":1,"delta":{"type":"signature_delta","signature":"signed-"}}`,
			`{"type":"content_block_delta","index":1,"delta":{"type":"signature_delta","signature":"fixture"}}`,
			`{"type":"content_block_stop","index":1}`,
			`{"type":"message_delta","delta":{"stop_reason":"end_turn"},"usage":{"output_tokens":2}}`,
			`{"type":"message_stop"}`,
		)
	})
	req := routedReq("messages", routedChatAuth, pluginapi.ExecutorRequest{
		Model: "gpt-5-codex", Format: "claude", SourceFormat: "claude",
		Payload: []byte(`{"model":"gpt-5-codex","max_tokens":64,"messages":[{"role":"user","content":"hi"}]}`), Metadata: routedPlan("/v1/messages", "claude", 8192),
	})
	response, err := runtime.execute(mustEncode(t, req))
	if err != nil {
		t.Fatal(err)
	}
	var message struct {
		Content []struct {
			Type      string `json:"type"`
			Text      string `json:"text"`
			Signature string `json:"signature"`
		}
		StopReason string `json:"stop_reason"`
		Usage      struct {
			InputTokens  int `json:"input_tokens"`
			OutputTokens int `json:"output_tokens"`
		}
	}
	if err := json.Unmarshal(response.Payload, &message); err != nil {
		t.Fatalf("assembled message = %s: %v", response.Payload, err)
	}
	calls := upstream.inferenceCalls()
	if len(calls) != 1 || calls[0].URL != "/v1/messages" || calls[0].Headers.Get("Authorization") != "Bearer cc-chat" {
		t.Fatalf("inference calls = %#v", calls)
	}
	if len(message.Content) != 2 || message.Content[1].Signature != "signed-fixture" || message.Content[0].Type != "text" || message.Content[0].Text != "hello" || message.StopReason != "end_turn" || message.Usage.InputTokens != 3 || message.Usage.OutputTokens != 2 {
		t.Fatalf("assembled message = %s", response.Payload)
	}
	var body map[string]any
	_ = json.Unmarshal(calls[0].Body, &body)
	if body["stream"] != true || body["max_tokens"] != float64(64) {
		t.Fatalf("upstream body = %s", calls[0].Body)
	}
}

func TestNativeRoutedRejectsRequestsOutsidePlanOrAccount(t *testing.T) {
	noop := func(w http.ResponseWriter, _ string, _ []byte) { w.WriteHeader(http.StatusNoContent) }
	runtime, _, upstream := routedFixture(t, noop)
	messages := `{"model":"gpt-5-codex","max_tokens":64,"messages":[{"role":"user","content":"hi"}]}`
	for _, tc := range []struct {
		name, auth, format, payload string
		sourceFormat                string
		metadata                    map[string]any
		wantCode, wantMessage       string
	}{
		{name: "messages without host plan", auth: routedChatAuth, format: "claude", payload: messages, wantCode: "unsupported_format", wantMessage: "require a host route plan"},
		{name: "responses without host plan", auth: routedResponsesAuth, format: "openai-response", payload: `{"model":"gpt-5-codex","input":"hi"}`, wantCode: "unsupported_format", wantMessage: "require a host route plan"},
		{name: "endpoint does not match protocol", auth: routedResponsesAuth, format: "claude", payload: messages, metadata: routedPlan("/responses", "claude", 0), wantCode: "route_mismatch"},
		{name: "responses plan on a chat account", auth: routedChatAuth, format: "openai-response", payload: `{"model":"gpt-5-codex","input":"hi"}`, metadata: routedPlan("/responses", "openai-response", 0), wantCode: "unsupported_model"},
		{name: "messages plan on a responses account", auth: routedResponsesAuth, format: "claude", payload: messages, metadata: routedPlan("/v1/messages", "claude", 0), wantCode: "unsupported_model"},
		{name: "messages max_tokens above non-streaming limit", auth: routedChatAuth, format: "claude", payload: `{"model":"gpt-5-codex","max_tokens":4096,"messages":[]}`, metadata: routedPlan("/v1/messages", "claude", 1024), wantCode: "invalid_request", wantMessage: "non-streaming limit"},
		{name: "messages wire without messages", auth: routedChatAuth, format: "claude", payload: `{"model":"gpt-5-codex","max_tokens":64}`, metadata: routedPlan("/v1/messages", "claude", 1024), wantCode: "invalid_request", wantMessage: "requires messages"},
		{name: "responses wire without input", auth: routedResponsesAuth, format: "openai-response", payload: `{"model":"gpt-5-codex"}`, metadata: routedPlan("/responses", "openai-response", 0), wantCode: "invalid_request", wantMessage: "requires input"},
		{name: "responses client continuation on a messages route", auth: routedChatAuth, format: "claude", payload: messages, metadata: routedPlan("/v1/messages", "claude", 0), wantCode: "invalid_request", wantMessage: copilotCannotResolvePrevious,
			sourceFormat: "openai-response"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			req := routedReq("reject", tc.auth, pluginapi.ExecutorRequest{Model: "gpt-5-codex", Format: tc.format, SourceFormat: tc.sourceFormat, Payload: []byte(tc.payload), Metadata: tc.metadata})
			if tc.wantMessage == copilotCannotResolvePrevious {
				req.OriginalRequest = []byte(`{"model":"gpt-5-codex","previous_response_id":"resp_1","input":"next"}`)
			}
			_, err := runtime.execute(mustEncode(t, req))
			call, ok := err.(*pluginCallError)
			if !ok || call.code != tc.wantCode || call.statusCode != http.StatusBadRequest || !strings.Contains(call.message, tc.wantMessage) {
				t.Fatalf("error = %#v, want %s with %q", err, tc.wantCode, tc.wantMessage)
			}
		})
	}
	if calls := upstream.inferenceCalls(); len(calls) != 0 {
		t.Fatalf("rejected requests reached inference: %#v", calls)
	}
	// 账号目录外或未声明端点的模型同样在推理前拒绝；Chat 路径只放行声明了 Chat 的账号。
	_, err := runtime.execute(mustEncode(t, routedReq("chat", routedResponsesAuth, pluginapi.ExecutorRequest{
		Model: "gpt-5-codex", Format: "chat-completions", Payload: []byte(`{"model":"gpt-5-codex","messages":[{"role":"user","content":"hi"}]}`),
	})))
	if call, ok := err.(*pluginCallError); !ok || call.code != "unsupported_model" {
		t.Fatalf("chat on a responses-only account = %v, want unsupported_model", err)
	}
	if _, err := runtime.execute(mustEncode(t, routedReq("unknown", routedResponsesAuth, pluginapi.ExecutorRequest{
		Model: "not-in-catalog", Format: "openai-response", Payload: []byte(`{"model":"not-in-catalog","input":"hi"}`),
		Metadata: map[string]any{"copilot_route": map[string]any{"endpoint": "/responses", "format": "openai-response", "model": "not-in-catalog"}},
	}))); err == nil {
		t.Fatal("unknown model accepted a route plan")
	}
}

// 同一模型在两个账号间切换：每个账号只走自己声明的协议，并换用自己的短时 token。
func TestNativeRoutedAccountSwitchUsesEachAccountsProtocol(t *testing.T) {
	runtime, _, upstream := routedFixture(t, func(w http.ResponseWriter, path string, _ []byte) {
		switch path {
		case "/responses":
			sse(w, `{"type":"response.completed","response":{"id":"resp_1","status":"completed","output":[]}}`)
		case "/v1/messages":
			sse(w, `{"type":"message_start","message":{"id":"msg_1","type":"message","role":"assistant","content":[],"usage":{"input_tokens":1,"output_tokens":1}}}`,
				`{"type":"content_block_start","index":0,"content_block":{"type":"text","text":""}}`,
				`{"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":"ok"}}`,
				`{"type":"content_block_stop","index":0}`, `{"type":"message_delta","delta":{"stop_reason":"end_turn"},"usage":{"output_tokens":1}}`, `{"type":"message_stop"}`)
		default:
			t.Errorf("unexpected inference path %s", path)
		}
	})
	step := func(id, auth, format, endpoint string) {
		t.Helper()
		if _, err := runtime.execute(mustEncode(t, routedReq(id, auth, pluginapi.ExecutorRequest{
			Model: "gpt-5-codex", Format: format, Payload: []byte(`{"model":"gpt-5-codex","input":"hi","max_tokens":64,"messages":[{"role":"user","content":"hi"}]}`),
			Metadata: routedPlan(endpoint, format, 0),
		}))); err != nil {
			t.Fatalf("%s: %v", id, err)
		}
	}
	step("a1", routedResponsesAuth, "openai-response", "/responses")
	step("b1", routedChatAuth, "claude", "/v1/messages")
	step("a2", routedResponsesAuth, "openai-response", "/responses")
	var got []string
	for _, call := range upstream.inferenceCalls() {
		got = append(got, call.URL+" "+strings.TrimPrefix(call.Headers.Get("Authorization"), "Bearer "))
	}
	if want := []string{"/responses cc-responses", "/v1/messages cc-chat", "/responses cc-responses"}; strings.Join(got, ";") != strings.Join(want, ";") {
		t.Fatalf("account switches = %q, want %q", got, want)
	}
}

// Chat 客户端经 Responses 协议续调时，私有推理项只回放给原账号的原会话。
func TestNativeRoutedReplayRestoresOnlyForTheOriginalAccount(t *testing.T) {
	first := `{"type":"response.created","response":{"id":"resp_1"}}`
	items := `{"type":"response.output_item.done","output_index":0,"item":{"type":"reasoning","id":"rs_1","encrypted_content":"opaque-state","summary":[]}}` + "\n\ndata: " +
		`{"type":"response.output_item.done","output_index":1,"item":{"type":"message","id":"msg_1","role":"assistant","content":[{"type":"output_text","text":"hello"}]}}`
	completed := `{"type":"response.completed","response":{"id":"resp_1","status":"completed","output":[],"usage":{"input_tokens":3,"output_tokens":2,"total_tokens":5}}}`
	runtime, _, upstream := routedFixture(t, func(w http.ResponseWriter, _ string, _ []byte) {
		sse(w, first, items, completed)
	})
	const instructions = `"instructions":"be brief"`
	turn := func(id, auth, input string) {
		t.Helper()
		if _, err := runtime.execute(mustEncode(t, routedReq(id, auth, pluginapi.ExecutorRequest{
			Model: "gpt-5-codex", Format: "openai-response", SourceFormat: "openai",
			Payload: []byte(`{"model":"gpt-5-codex",` + instructions + `,"input":[` + input + `],"stream":false}`), Metadata: routedPlan("/responses", "openai-response", 0),
		}))); err != nil {
			t.Fatalf("%s: %v", id, err)
		}
	}
	user := `{"type":"message","role":"user","content":[{"type":"input_text","text":"hi"}]}`
	assistant := `{"type":"message","role":"assistant","content":[{"type":"output_text","text":"hello"}]}`
	followUp := `{"type":"message","role":"user","content":[{"type":"input_text","text":"next"}]}`
	turn("capture", routedResponsesAuth, user)
	turn("continue-same-account", routedResponsesAuth, user+","+assistant+","+followUp)
	turn("continue-other-account", routedBothAuth, user+","+assistant+","+followUp)
	calls := upstream.inferenceCalls()
	if len(calls) != 3 {
		t.Fatalf("inference calls = %d, want capture plus two continuations", len(calls))
	}
	if !strings.Contains(string(calls[1].Body), `"encrypted_content":"opaque-state"`) || strings.Count(string(calls[1].Body), `"type":"reasoning"`) != 1 {
		t.Fatalf("same-account continuation lost the private reasoning item: %s", calls[1].Body)
	}
	if strings.Contains(string(calls[2].Body), "opaque-state") || calls[2].Headers.Get("Authorization") != "Bearer cc-both" {
		t.Fatalf("another account received the original account's private replay: %s", calls[2].Body)
	}
	// 同一账号换会话：回放命名空间随会话变化，不跨会话拼接私有项。
	if _, err := runtime.execute(mustEncode(t, routedReq("capture-2", routedResponsesAuth, pluginapi.ExecutorRequest{
		Model: "gpt-5-codex", Format: "openai-response", SourceFormat: "openai",
		Payload: []byte(`{"model":"gpt-5-codex",` + instructions + `,"input":[` + user + `],"stream":false}`), Metadata: routedPlan("/responses", "openai-response", 0),
	}))); err != nil {
		t.Fatal(err)
	}
	req := routedReq("continue-other-session", routedResponsesAuth, pluginapi.ExecutorRequest{
		Model: "gpt-5-codex", Format: "openai-response", SourceFormat: "openai",
		Payload: []byte(`{"model":"gpt-5-codex",` + instructions + `,"input":[` + user + `,` + assistant + `,` + followUp + `],"stream":false}`), Metadata: routedPlan("/responses", "openai-response", 0),
	})
	req.Metadata[cliproxyexecutor.CanonicalSessionIDMetadataKey] = "session-other"
	if _, err := runtime.execute(mustEncode(t, req)); err != nil {
		t.Fatal(err)
	}
	calls = upstream.inferenceCalls()
	if len(calls) != 5 || strings.Contains(string(calls[4].Body), "opaque-state") {
		t.Fatalf("other session restored private replay: calls=%d body=%s", len(calls), calls[len(calls)-1].Body)
	}
}

func TestNativeRoutedJSONStreamPreservesItemsAndTerminal(t *testing.T) {
	for _, tc := range []struct {
		name, auth, format, path, payload, reply, terminal string
		deltas                                             []string
	}{
		{"responses", routedResponsesAuth, "openai-response", "/responses", `{"input":"hi"}`,
			`{"id":"resp-json","status":"incomplete","output":[{"type":"reasoning","id":"r","summary":[{"type":"summary_text","text":"summary"}]},{"type":"message","id":"m","role":"assistant","content":[{"type":"output_text","text":"hello"}]},{"id":"fc","type":"function_call","call_id":"c1","name":"lookup","arguments":"{}"}],"usage":{"input_tokens":2,"output_tokens":3,"total_tokens":5}}`,
			"response.incomplete", []string{"response.reasoning_summary_text.delta:summary", "response.output_text.delta:hello", "response.function_call_arguments.delta:{}"}},
		{"messages", routedChatAuth, "claude", "/v1/messages", `{"max_tokens":128,"messages":[{"role":"user","content":"hello"}]}`,
			`{"type":"message","id":"m","role":"assistant","content":[{"type":"thinking","thinking":"summary","signature":"fixture-signature"},{"type":"text","text":"hello"}],"stop_reason":"end_turn","usage":{"input_tokens":2,"output_tokens":3}}`,
			"message_stop", []string{"thinking_delta:summary", "signature_delta:fixture-signature", "text_delta:hello"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r, host, _ := routedFixture(t, func(w http.ResponseWriter, _ string, _ []byte) {
				w.Header().Set("Content-Type", "application/json")
				fmt.Fprint(w, tc.reply)
			})
			req := routedReq("json-stream", tc.auth, pluginapi.ExecutorRequest{Model: "gpt-5-codex", Format: tc.format, SourceFormat: tc.format, Stream: true, Payload: []byte(tc.payload), Metadata: routedPlan(tc.path, tc.format, 0)})
			if _, err := r.executeStream(mustEncode(t, req)); err != nil {
				t.Fatal(err)
			}
			if done := waitCopilotClose(t, host); done.Error != "" {
				t.Fatal(done.Error)
			}
			host.mu.Lock()
			defer host.mu.Unlock()
			var deltas []string
			var last string
			var total int64
			for i, frame := range host.emitted {
				event := ojson.ParseBytes(common.SSEDataPayload(frame))
				last = event.Get("type").String()
				if tc.name == "responses" {
					if event.Get("sequence_number").Int() != int64(i) {
						t.Fatalf("event sequence at %d: %s", i, frame)
					}
					if strings.HasSuffix(last, ".delta") {
						deltas = append(deltas, last+":"+event.Get("delta").String())
					}
					total = event.Get("response.usage.total_tokens").Int()
				} else if last == "content_block_delta" {
					delta := event.Get("delta")
					kind := delta.Get("type").String()
					deltas = append(deltas, kind+":"+delta.Get(strings.TrimSuffix(kind, "_delta")).String())
				}
			}
			if last != tc.terminal || !slices.Equal(deltas, tc.deltas) || tc.name == "responses" && total != 5 {
				t.Fatalf("terminal %s, deltas %v, tokens %d", last, deltas, total)
			}
		})
	}
}

func TestNativeRoutedMessagesToolReplayStaysWithOriginalCredentialAndSession(t *testing.T) {
	r, _, up := routedFixture(t, func(w http.ResponseWriter, _ string, _ []byte) {
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprint(w, `{"type":"message","id":"m","role":"assistant","content":[{"type":"thinking","thinking":"fixture-thought","signature":"fixture-signed"},{"type":"tool_use","id":"call_t","name":"lookup","input":{"city":"X"}}],"stop_reason":"tool_use","usage":{"input_tokens":4,"output_tokens":2}}`)
	})
	first := `{"role":"user","content":"look it up"}`
	chatAssistant := `{"role":"assistant","content":null,"tool_calls":[{"id":"call_t","type":"function","function":{"name":"lookup","arguments":"{\"city\":\"X\"}"}}]}`
	chatResult := `{"role":"tool","tool_call_id":"call_t","content":"result"}`
	messagesAssistant := `{"role":"assistant","content":[{"type":"tool_use","id":"call_t","name":"lookup","input":{"city":"X"}}]}`
	messagesResult := `{"role":"user","content":[{"type":"tool_result","tool_use_id":"call_t","content":"result"}]}`
	run := func(id, session, credential, chat, wire string) {
		req := routedReq(id, credential, pluginapi.ExecutorRequest{Model: "gpt-5-codex", Format: "claude", SourceFormat: "openai", OriginalRequest: []byte(`{"model":"gpt-5-codex","messages":[` + chat + `]}`), Payload: []byte(`{"model":"gpt-5-codex","max_tokens":2048,"thinking":{"type":"enabled","budget_tokens":1024},"messages":[` + wire + `]}`), Metadata: routedPlan("/v1/messages", "claude", 8192)})
		req.AuthID = "persisted-account"
		req.Metadata[cliproxyexecutor.CanonicalSessionIDMetadataKey] = session
		if _, err := r.execute(mustEncode(t, req)); err != nil {
			t.Fatal(err)
		}
	}
	run("first", "same", routedChatAuth, first, first)
	ch := strings.Join([]string{first, chatAssistant, chatResult}, ",")
	msg := strings.Join([]string{first, messagesAssistant, messagesResult}, ",")
	run("next", "same", routedChatAuth, ch, msg)
	run("fresh", "other", routedChatAuth, ch, msg)
	run("replaced", "same", strings.Replace(routedChatAuth, "ghp-chat", "ghp-chat-replaced", 1), ch, msg)
	calls := up.inferenceCalls()
	if len(calls) != 4 {
		t.Fatal(len(calls))
	}
	for i, want := range []string{"fixture-signed", "", ""} {
		if got := ojson.GetBytesNoCopy(calls[i+1].Body, "messages.1.content.0.signature").String(); got != want {
			t.Fatalf("attempt %d restored signature=%q, want %q", i+1, got, want)
		}
	}
}

func TestNativeRoutedFinishesAtProtocolTerminal(t *testing.T) {
	for _, stream := range []bool{false, true} {
		t.Run(fmt.Sprintf("stream=%t", stream), func(t *testing.T) {
			sent, release := make(chan struct{}), make(chan struct{})
			r, host, _ := routedFixture(t, func(w http.ResponseWriter, _ string, _ []byte) {
				sse(w, `{"type":"response.completed","response":{"id":"r","status":"completed","output":[]}}`)
				w.(http.Flusher).Flush()
				close(sent)
				<-release
			})
			defer close(release)
			req := routedReq("terminal", routedResponsesAuth, pluginapi.ExecutorRequest{Model: "gpt-5-codex", Format: "openai-response", SourceFormat: "openai-response", Stream: stream, Payload: []byte(`{"input":"hello"}`), Metadata: routedPlan("/responses", "openai-response", 0)})
			raw := mustEncode(t, req)
			done := make(chan error, 1)
			go func() {
				if stream {
					_, err := r.executeStream(raw)
					if err == nil {
						if last := <-host.closed; last.Error != "" {
							err = fmt.Errorf("stream close: %s", last.Error)
						}
					}
					done <- err
				} else {
					_, err := r.execute(raw)
					done <- err
				}
			}()
			select {
			case err := <-done:
				if err != nil {
					t.Fatal(err)
				}
				select {
				case <-sent:
				case <-time.After(3 * time.Second):
					t.Fatal("upstream terminal not written")
				}
			case <-time.After(3 * time.Second):
				t.Fatal("request still active after terminal")
			}
		})
	}
}
