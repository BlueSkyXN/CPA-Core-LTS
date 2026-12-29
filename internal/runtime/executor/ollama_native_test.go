package executor

import (
	"bytes"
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
	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/runtime/executor/helps"
	coreauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	core "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/usage"
	tr "github.com/router-for-me/CLIProxyAPI/v8/sdk/translator"
)

func ollamaTestAccount(base string) *coreauth.Auth {
	return &coreauth.Auth{ID: "ollama-fixture", Index: "test-index", Provider: "ollama-cloud", Attributes: map[string]string{
		"base_url": base + "/v1", coreauth.AttributePluginOwned: "true", "auth_kind": "oauth",
	}}
}

func TestOllamaPreflight(t *testing.T) {
	const hist = `[{"role":"user","content":"work"},{"type":"function_call","call_id":"a","name":"read","arguments":"{}"},{"type":"function_call_output","call_id":"a","output":"ok"}]`
	const patch = `{"input":[{"type":"custom_tool_call","name":"apply_patch","call_id":"abc","input":"edit"},{"type":"custom_tool_call_output","call_id":"abc","output":"ok"}],"tools":[{"type":"custom","name":"apply_patch"}],"tool_choice":{"type":"custom","name":"apply_patch"}}`
	for _, tc := range []struct {
		name      string
		from      tr.Format
		raw, path string
	}{
		{"chat", tr.FormatOpenAI, `{"messages":[]}`, "/chat/completions"},
		{"patch", tr.FormatOpenAIResponse, patch, "/responses"},
		{"history", tr.FormatOpenAIResponse, `{"client_metadata":{"workspace":"private"},"input":[{"type":"reasoning","encrypted_content":"opaque","summary":[]},{"type":"reasoning","encrypted_content":"opaque","content":[{"type":"reasoning_text","text":"plan"}]},{"role":"user","content":"go"}]}`, "/responses"},
		{"ordinary", tr.FormatOpenAIResponse, `{"input":"go","tools":[{"type":"function","name":"apply_patch"}]}`, "/responses"},
		{"namespace", tr.FormatOpenAIResponse, `{"input":"go","tools":[{"type":"namespace","name":"tasks","tools":[{"type":"function","name":"read"}]}]}`, "/responses"},
		{"custom", tr.FormatOpenAIResponse, `{"input":` + hist + `,"reasoning":{"effort":"high"},"tools":[{"type":"custom","name":"other"}]}`, "/chat/completions"},
		{"tool-search", tr.FormatOpenAIResponse, `{"input":` + hist + `,"reasoning":{"effort":"high"},"tools":[{"type":"tool_search","execution":"client"}]}`, "/chat/completions"},
		{"deferred", tr.FormatOpenAIResponse, `{"input":[{"type":"additional_tools","tools":[{"type":"function","name":"read"}]},{"role":"user","content":"go"}]}`, "/chat/completions"},
		{"messages", tr.FormatClaude, `{"messages":[{"role":"user","content":"hi"}],"max_tokens":50,"thinking":{"type":"adaptive","display":"omitted"},"output_config":{"effort":"high"}}`, "/messages"},
		{"previous", tr.FormatOpenAIResponse, `{"input":"go","previous_response_id":"resp_unknown"}`, ""},
		{"conversation", tr.FormatOpenAIResponse, `{"input":"go","conversation":"c1"}`, ""},
		{"invalid-patch", tr.FormatOpenAIResponse, `{"input":[{"type":"custom_tool_call","call_id":"aa","name":"apply_patch","input":{}}]}`, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := NewOpenAICompatExecutor("ollama-cloud", &config.Config{})
			auth := ollamaTestAccount("http://fixture.invalid")
			for _, stream := range []bool{false, true} {
				w, err := e.prepareCompatRequest(t.Context(), auth, core.Request{Model: "model", Payload: []byte(tc.raw)}, core.Options{SourceFormat: tc.from}, "model", "", nil, stream)
				if tc.path == "" {
					if se, ok := err.(statusErr); !ok || se.code != 400 || !se.IsRequestScoped() {
						t.Fatalf("want local 400, got %v", err)
					}
					continue
				}
				if err != nil || w.endpoint != tc.path || bytes.Contains(w.body, []byte("[reasoning unavailable]")) {
					t.Fatalf("route = %q, error = %v", w.endpoint, err)
				}
				v := ojson.ParseBytes(w.body)
				if w.native && (v.Get("stream").Bool() != stream || v.Get("stream_options").Exists()) {
					t.Fatal("incorrect native stream controls")
				}
				switch tc.name {
				case "history":
					if v.Get("client_metadata").Exists() || bytes.Contains(w.body, []byte("encrypted_content")) || v.Get("input.0.content.0.text").Str != "plan" || v.Get("input.1.content").Str != "go" {
						t.Fatal("expected portable, explicit history only")
					}
				case "patch":
					if !w.patch.Active() || v.Get("tools.0.type").Str != "function" || v.Get("tool_choice.type").Str != "function" || v.Get("input.0.type").Str != "function_call" || ojson.Get(v.Get("input.0.arguments").Str, "input").Str != "edit" || v.Get("input.1.type").Str != "function_call_output" || v.Get("input.1.call_id").Str != "abc" {
						t.Fatal("inconsistent patch request or history")
					}
				case "ordinary":
					if w.patch.Active() {
						t.Fatal("ordinary function acquired patch semantics")
					}
				case "messages":
					if v.Get("thinking.display").Str != "omitted" || v.Get("output_config.effort").Str != "high" {
						t.Fatal("lost native thinking controls")
					}
				case "custom", "tool-search", "deferred":
					if !v.Get("messages").IsArray() || !v.Get("tools.0.function.name").Exists() {
						t.Fatal("missing Chat tool translation")
					}
				}
			}
		})
	}
}

func TestOllamaPayloadProtocolAndProviderIsolation(t *testing.T) {
	cfg := &config.Config{}
	for _, protocol := range []string{"openai", "openai-response", "claude"} {
		cfg.Payload.Override = append(cfg.Payload.Override, config.PayloadRule{
			Models: []config.PayloadModelRule{{Name: "model", AuthKind: "oauth", Protocol: protocol}},
			Params: map[string]any{"metadata.target": protocol},
		})
	}
	for _, tc := range []struct {
		provider string
		owned    bool
		from, to tr.Format
	}{
		{"ollama-cloud", true, tr.FormatOpenAIResponse, tr.FormatOpenAIResponse},
		{"ollama-cloud", true, tr.FormatClaude, tr.FormatClaude},
		{"ollama-cloud", false, tr.FormatOpenAIResponse, tr.FormatOpenAI},
		{"ollama-cloud", false, tr.FormatClaude, tr.FormatOpenAI},
		{"other", true, tr.FormatOpenAIResponse, tr.FormatOpenAI},
	} {
		auth := ollamaTestAccount("http://fixture.invalid")
		auth.Provider = tc.provider
		if !tc.owned {
			delete(auth.Attributes, coreauth.AttributePluginOwned)
		}
		e := NewOpenAICompatExecutor(tc.provider, cfg)
		req := core.Request{Model: "model", Payload: []byte(`{"input":"go"}`)}
		if tc.from == tr.FormatClaude {
			req.Payload = []byte(`{"messages":[{"role":"user","content":"go"}],"max_tokens":64}`)
		}
		w, err := e.prepareCompatRequest(t.Context(), auth, req, core.Options{SourceFormat: tc.from}, "model", "", nil, false)
		if err != nil || w.format != tc.to || ojson.GetBytes(w.body, "metadata.target").Str != tc.to.String() {
			t.Errorf("provider=%s owned=%v from=%s target=%s want=%s err=%v", tc.provider, tc.owned, tc.from, w.format, tc.to, err)
		}
	}
}

func TestOllamaNativeExecutor(t *testing.T) {
	const rReq = `{"model":"alias","input":"edit","tools":[{"type":"custom","name":"apply_patch"}],"reasoning":{"effort":"high"}}`
	const plainReq = `{"model":"alias","input":"edit","reasoning":{"effort":"high"}}`
	const mReq = `{"model":"alias","max_tokens":256,"messages":[{"role":"user","content":"read"}],"output_config":{"effort":"high"}}`
	const call = `{"type":"function_call","name":"apply_patch","id":"fc1","call_id":"call1","arguments":"{\"input\":\"edit\"}"}`
	const response = `{"id":"r1","model":"served","status":"completed","output":[` + call + `],"usage":{"input_tokens":9,"input_tokens_details":{"cached_tokens":4},"output_tokens":3,"total_tokens":12}}`
	const tool = `{"id":"a","type":"tool_use","name":"read","input":{}}`
	const message = `{"id":"m1","type":"message","model":"served","content":[` + tool + `],"usage":{"input_tokens":5,"cache_read_input_tokens":4,"output_tokens":3}}`
	const responsesSSE = "event: response.output_item.done\r\ndata: " + `{"type":"response.output_item.done","output_index":0,"item":` + call + "}\r\n\r\nevent: response.completed\r\ndata: " + `{"type":"response.completed",` + "\r\ndata: " + `"response":` + response + "}\r\n\r\n"
	mixed := strings.Replace(responsesSSE, `"type":"response.completed"`, `"type":"response.done"`, 1)
	mixedEmpty := strings.Replace(mixed, `"output":[`+call+`]`, `"output":[]`, 1)
	const messagesSSE = "event: message_start\ndata: " + `{"type":"message_start","message":{"model":"served","usage":{"input_tokens":5,"cache_read_input_tokens":4}}}` + "\n\n" +
		"data: " + `{"type":"content_block_start","index":0,"content_block":` + tool + "}\n\n" +
		"data: " + `{"type":"message_delta","usage":{"output_tokens":3}}` + "\n\n" +
		"event: message_stop\ndata: " + `{"type":"message_stop"}` + "\n\n"
	for _, tc := range []struct {
		name                           string
		from                           tr.Format
		input, endpoint, reply, expect string
		stream, fail                   bool
		tokens                         int64
	}{
		{"patch", tr.FormatOpenAIResponse, rReq, "/v1/responses", response, "custom_tool_call", false, false, 12},
		{"patch-stream", tr.FormatOpenAIResponse, rReq, "/v1/responses", responsesSSE, "response.custom_tool_call_input.done", true, false, 12},
		{"message", tr.FormatClaude, mReq, "/v1/messages", message, "tool_use", false, false, 12},
		{"message-stream", tr.FormatClaude, mReq, "/v1/messages", messagesSSE, "message_stop", true, false, 12},
		{"premature", tr.FormatClaude, mReq, "/v1/messages", strings.Split(messagesSSE, "event: message_stop")[0], "", true, true, 12},
		{"failed", tr.FormatOpenAIResponse, rReq, "/v1/responses", "event: response.failed\ndata: " + `{"type":"response.failed","response":{"status":"failed","usage":{"input_tokens":4,"output_tokens":2,"total_tokens":6}}}` + "\n\n", "", true, true, 6},
		{"cancelled", tr.FormatOpenAIResponse, rReq, "/v1/responses", strings.Replace(response, "completed", "cancelled", 1), "", false, true, 12},
		{"invalid-done", tr.FormatOpenAIResponse, rReq, "/v1/responses", "data: " + `{"type":"response.done","response":{"status":"incomplete"}}` + "\n\n", "", true, true, 0},
		{"error-message", tr.FormatClaude, mReq, "/v1/messages", "event: error\ndata: " + `{"type":"error","error":{"message":"private-arguments","status":429}}` + "\n\n", "", true, true, 0},
		{"done", tr.FormatOpenAIResponse, rReq, "/v1/responses", strings.ReplaceAll(responsesSSE, "response.completed", "response.done"), "response.done", true, false, 12},
		{"mixed", tr.FormatOpenAIResponse, plainReq, "/v1/responses", mixed, strings.ReplaceAll(mixed, "\r\n", "\n"), true, false, 12},
		{"mixed-empty", tr.FormatOpenAIResponse, plainReq, "/v1/responses", mixedEmpty, strings.ReplaceAll(mixedEmpty, "\r\n", "\n"), true, false, 12},
		{"mixed-error-header", tr.FormatOpenAIResponse, plainReq, "/v1/responses", strings.Replace(mixed, "event: response.completed", "event: response.failed", 1), "", true, true, 12},
		{"mixed-failed", tr.FormatOpenAIResponse, plainReq, "/v1/responses", strings.Replace(mixed, `"status":"completed"`, `"status":"failed"`, 1), "", true, true, 12},
		{"mixed-no-status", tr.FormatOpenAIResponse, plainReq, "/v1/responses", strings.Replace(mixed, `"status":"completed",`, "", 1), "", true, true, 12},
		{"conflicting-header", tr.FormatOpenAIResponse, plainReq, "/v1/responses", strings.Replace(mixed, "event: response.completed", "event: response.incomplete", 1), "", true, true, 12},
		{"conflicting-body", tr.FormatOpenAIResponse, plainReq, "/v1/responses", strings.Replace(mixed, `"type":"response.done"`, `"type":"response.in_progress"`, 1), "", true, true, 12},
		{"malformed", tr.FormatOpenAIResponse, rReq, "/v1/responses", "data: {\n\n", "", true, true, 0},
		{"unclosed", tr.FormatOpenAIResponse, rReq, "/v1/responses", "data: " + `{"type":"response.created"}` + "\n\n", "", true, true, 0},
		{"invalid-patch", tr.FormatOpenAIResponse, rReq, "/v1/responses", strings.Replace(response, `{\"input\":\"edit\"}`, "{}", 1), "", false, true, 12},
		{"invalid-patch-stream", tr.FormatOpenAIResponse, rReq, "/v1/responses", strings.Replace(responsesSSE, `{\"input\":\"edit\"}`, "{}", 1), "", true, true, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var hits atomic.Int32
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				hits.Add(1)
				if r.URL.Path != tc.endpoint {
					t.Errorf("path=%q", r.URL.Path)
				}
				body, _ := io.ReadAll(r.Body)
				if ojson.GetBytes(body, "model").Str != "model" || ojson.GetBytes(body, "stream").Bool() != tc.stream {
					t.Error("model or stream mismatch")
				}
				if tc.from == tr.FormatClaude && r.Header.Get("Anthropic-Version") != "2023-06-01" {
					t.Error("missing messages version")
				}
				if tc.stream {
					w.Header().Set("Content-Type", "text/event-stream")
				} else {
					w.Header().Set("Content-Type", "application/json")
				}
				fmt.Fprint(w, tc.reply)
			}))
			defer srv.Close()
			ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
			defer cancel()
			capture := &multiProviderUsageCapture{alias: t.Name(), records: make(chan usage.Record, 4)}
			usage.RegisterNamedPlugin(t.Name(), capture)
			t.Cleanup(func() { usage.RegisterNamedPlugin(t.Name(), multiProviderNoopUsagePlugin{}) })
			ctx = usage.WithRequestedModelAlias(ctx, t.Name())
			auth := ollamaTestAccount(srv.URL)
			e := NewOpenAICompatExecutor(auth.Provider, &config.Config{})
			req := core.Request{Model: "model", Payload: []byte(tc.input)}
			opts := core.Options{SourceFormat: tc.from, Stream: tc.stream}
			var out []byte
			var err error
			if tc.stream {
				result, x := e.ExecuteStream(ctx, auth, req, opts)
				if x != nil {
					t.Fatal(x)
				}
				for chunk := range result.Chunks {
					if chunk.Err != nil {
						err = chunk.Err
					}
					out = append(out, chunk.Payload...)
				}
			} else {
				result, x := e.Execute(ctx, auth, req, opts)
				err = x
				out = result.Payload
			}
			if hits.Load() != 1 || (err != nil) != tc.fail || !bytes.Contains(out, []byte(tc.expect)) {
				t.Fatalf("hits=%d err=%v, output len=%d", hits.Load(), err, len(out))
			}
			if tc.name == "error-message" {
				if se, ok := err.(statusErr); !ok || se.code != 429 || strings.Contains(se.Error(), "private-arguments") {
					t.Fatal("expected upstream status without payload")
				}
			}
			record := capture.await(t)
			if record.Failed != tc.fail || record.Detail.TotalTokens != tc.tokens || record.AuthIndex != auth.Index {
				t.Errorf("failed=%v tokens=%d index match=%v", record.Failed, record.Detail.TotalTokens, record.AuthIndex == auth.Index)
			}
			if !tc.fail {
				tools := record.Detail.ToolUsageDetails
				if tools == nil || tools.ToolCallsRequested == nil || *tools.ToolCallsRequested != 1 || record.Detail.CacheReadTokens != 4 || record.ReasoningEffort != "high" || record.ResponseModel != "served" {
					t.Errorf("usage tools=%+v cache=%d effort=%q served=%q", tools, record.Detail.CacheReadTokens, record.ReasoningEffort, record.ResponseModel)
				}
			}
		})
	}
}

func TestOllamaPatchSSEDelivery(t *testing.T) {
	req := []byte(`{"tools":[{"type":"custom","name":"apply_patch"}]}`)
	const call = `{"type":"function_call","name":"apply_patch","id":"fc1","call_id":"call1","arguments":"{\"input\":\"a\\nb\"}"}`
	const done = `{"type":"response.done","response":{"status":"completed","output":[` + call + `],"usage":{"input_tokens":9,"output_tokens":3,"total_tokens":12}}}`
	for _, tc := range []struct{ name, header, split string }{
		{"single", "response.done", ""},
		{"before-response", "response.done", `"response":`},
		{"inside-usage", "response.done", `"usage":{`},
		{"before-end", "response.done", `"total_tokens":12}`},
		{"mixed", "response.completed", `"response":`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			body := done
			if tc.split != "" {
				body = strings.Replace(body, tc.split, tc.split+"\ndata: ", 1)
			}
			frame := []byte("event: " + tc.header + "\nid: 42\ndata: " + body + "\n\n")
			w := compatRequest{format: tr.FormatOpenAIResponse, patch: helps.NewApplyPatchResponsesState(tr.FormatOpenAIResponse, req, req)}
			var observed helps.StreamUsageBuffer
			var terminals, ids int
			terminal, err := w.ollamaFrame(frame, nil, &observed, nil, func(data []byte) error {
				payload, ok := helps.ResponsesSSEData(data)
				if !ok || !ojson.ValidBytes(payload) || !bytes.HasSuffix(data, []byte("\n\n")) {
					t.Fatalf("unparseable SSE frame: %q", data)
				}
				ids += bytes.Count(data, []byte("id: 42\n"))
				item := ojson.ParseBytes(payload)
				kind := item.Get("type").Str
				if kind == "response.done" {
					terminals++
					kind = tc.header
					if !bytes.Contains(data, []byte("id: 42\n")) || item.Get("response.output.0.type").Str != "custom_tool_call" ||
						item.Get("response.output.0.input").Str != "a\nb" || item.Get("response.usage.total_tokens").Int() != 12 {
						t.Errorf("invalid converted terminal: %q", data)
					}
				}
				if !bytes.Contains(data, []byte("event: "+kind+"\n")) {
					t.Errorf("incorrect event for %q", data)
				}
				return nil
			})
			detail, _ := observed.Detail()
			if err != nil || !terminal || terminals != 1 || ids != 1 || detail.TotalTokens != 12 {
				t.Fatalf("terminal=%v count=%d ids=%d tokens=%d err=%v", terminal, terminals, ids, detail.TotalTokens, err)
			}
		})
	}
}

func TestOllamaDoesNotResendRejectedRequests(t *testing.T) {
	var hits atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		if r.URL.Path != "/v1/responses" {
			t.Errorf("unexpected retry endpoint %s", r.URL.Path)
		}
		w.WriteHeader(http.StatusTooManyRequests)
	}))
	defer server.Close()
	auth := ollamaTestAccount(server.URL)
	e := NewOpenAICompatExecutor(auth.Provider, &config.Config{})
	compact := core.Options{SourceFormat: tr.FormatOpenAIResponse, Alt: "responses/compact"}
	partial := core.Request{Model: "model", Payload: []byte(`{"conversation":"c","input":[{"role":"user","content":"go"}]}`)}
	if _, err := e.Execute(t.Context(), auth, partial, compact); err == nil || hits.Load() != 0 {
		t.Fatalf("partial compaction must fail locally, err=%v", err)
	}
	if _, err := e.ExecuteStream(t.Context(), auth, partial, compact); err == nil || hits.Load() != 0 {
		t.Fatalf("streaming compact must fail locally, err=%v", err)
	}
	for _, stream := range []bool{false, true} {
		for _, tc := range []struct {
			raw              string
			status, requests int
		}{
			{`{"input":"go","previous_response_id":"r" }`, 400, 0},
			{`{"input":"go","tools":[{"type":"function","name":"f","async":true}]}`, 400, 0},
			{`{"input":[{"type":"configuration_update","reasoning":{"effort":"low"}}]}`, 400, 0},
			{`{"input":"go"}`, 429, 1},
		} {
			req := core.Request{Model: "model", Payload: []byte(tc.raw)}
			opts := core.Options{SourceFormat: tr.FormatOpenAIResponse, Stream: stream}
			var err error
			before := hits.Load()
			if stream {
				_, err = e.ExecuteStream(t.Context(), auth, req, opts)
			} else {
				_, err = e.Execute(t.Context(), auth, req, opts)
			}
			if se, ok := err.(statusErr); !ok || se.StatusCode() != tc.status || int(hits.Load()-before) != tc.requests {
				t.Fatalf("stream=%v err=%v requests=%d", stream, err, hits.Load()-before)
			}
		}
	}
}
