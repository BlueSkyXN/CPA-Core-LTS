package executor

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/MoeForge/moego/ojson"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/runtime/executor/helps"
	auth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	x "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/usage"
	tr "github.com/router-for-me/CLIProxyAPI/v8/sdk/translator"
)

const (
	geminiSummaryReply       = `{"candidates":[{"content":{"role":"model","parts":[{"text":"checkpoint"}]},"finishReason":"STOP"}],"usageMetadata":{"promptTokenCount":11,"candidatesTokenCount":3,"totalTokenCount":14,"cachedContentTokenCount":4}}`
	interactionsSummaryReply = `{"id":"inter_x","object":"interaction","status":"completed","steps":[{"type":"model_output","content":[{"type":"text","text":"checkpoint"}]}],"usage":{"total_input_tokens":11,"total_output_tokens":3,"total_tokens":14}}`
)

func TestGeminiVertexCompactionRoutes(t *testing.T) {
	for _, tc := range []struct{ name, endpoint, reply string }{
		{"gemini", ":generateContent", geminiSummaryReply}, {"gemini-interactions", "/interactions", interactionsSummaryReply},
		{"vertex", ":generateContent", geminiSummaryReply}, {"vertex-sa", ":generateContent", geminiSummaryReply},
		{"vertex-interactions", "/interactions", interactionsSummaryReply},
		{"vertex-interactions-outputs", "/interactions", `{"id":"interaction_1","status":"completed","outputs":[{"type":"text","text":"checkpoint"}],"usage":{"total_input_tokens":11,"total_output_tokens":3}}`}, {"vertex-openapi", "/chat/completions", chatSummaryReply},
	} {
		t.Run(tc.name, func(t *testing.T) {
			model := "gemini-2.5-pro"
			cfg := &config.Config{}
			var ex compactTestExecutor = NewGeminiExecutor(cfg)
			if strings.HasPrefix(tc.name, "vertex") {
				ex = NewGeminiVertexExecutor(cfg)
			}
			if tc.name == "gemini-interactions" {
				ex = NewGeminiInteractionsExecutor(cfg)
			}
			if tc.name == "vertex-openapi" {
				model = "deepseek-ai/deepseek-v4.1-flash-maas"
			}
			a := &auth.Auth{ID: t.Name(), Provider: ex.Identifier(), Attributes: map[string]string{"api_key": "fixture"}}
			if tc.endpoint == "/interactions" {
				a.Attributes["interactions"] = "true"
			}
			if tc.name == "vertex-openapi" {
				a.Attributes["base_url"] = "https://relay.invalid/v1/projects/fixture/locations/global"
			}
			if tc.name == "vertex-sa" {
				token := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
					w.Header().Set("Content-Type", "application/json")
					_, _ = w.Write([]byte(`{"access_token":"fixture","token_type":"Bearer","expires_in":3600}`))
				}))
				defer token.Close()
				var sa map[string]any
				if err := json.Unmarshal(testVertexServiceAccountJSON(t, token.URL+"/token"), &sa); err != nil {
					t.Fatal(err)
				}
				a.Attributes = nil
				a.Metadata = map[string]any{"project_id": "fixture", "location": "global", "service_account": sa}
			}
			var sent string
			calls := 0
			ctx := compactionTransport(t, func(path string, body []byte) string {
				if path == "/token" {
					return `{"access_token":"fixture","token_type":"Bearer","expires_in":3600}`
				}
				calls++
				sent = string(body)
				if !strings.HasSuffix(path, tc.endpoint) {
					t.Errorf("unexpected path %s", path)
				}
				return tc.reply
			})
			var capsule string
			for i, mode := range []string{"trigger", "sse", "compact"} {
				req, o := compactTestRequest(model, mode)
				res := compactTestRun(t, ctx, ex, a, req, o, 200)
				capsule = checkCompactionCapsule(t, res, o.Stream)
				if calls != i+1 || !strings.Contains(sent, "CONTEXT CHECKPOINT COMPACTION") || !strings.Contains(sent, "fixture result") || strings.Contains(sent, "compaction_trigger") || strings.Contains(sent, "googleSearch") || strings.Contains(sent, "not_allowed") {
					t.Fatalf("unexpected summary request (%d calls): %s", calls, sent)
				}
				root := ojson.Parse(sent)
				switch tc.endpoint {
				case ":generateContent":
					if root.Get("toolConfig.functionCallingConfig.mode").Str != "NONE" || root.Get("tool_config").Exists() || root.Get("tools.0.functionDeclarations.0.name").Str != "lookup" {
						t.Fatalf("generateContent tools: %s", sent)
					}
				case "/interactions":
					if root.Get("generation_config.tool_choice").Str != "none" || root.Get("tools.0.type").Str != "function" {
						t.Fatalf("Interactions tools: %s", sent)
					}
				default:
					if root.Get("tool_choice").Str != "none" {
						t.Fatalf("OpenAPI tools: %s", sent)
					}
				}
				if mode == "compact" {
					o.Stream = true
					compactTestRun(t, ctx, ex, a, req, o, 400)
				}
			}
			req := compactionReplay(model, capsule)
			opts := x.Options{SourceFormat: tr.FormatOpenAIResponse, Alt: "responses/compact"}
			checkCompactionCapsule(t, compactTestRun(t, ctx, ex, a, req, opts, 200), false)
			if !strings.Contains(sent, "checkpoint") || strings.Contains(sent, "foreign-fixture") || strings.Contains(sent, "cpa-ag-compact-v1:") {
				t.Fatalf("second summary did not expand context: %s", sent)
			}
			bad := compactionReplay(model, "cpa-ag-compact-v1:invalid")
			opts.Alt = ""
			compactTestRun(t, ctx, ex, a, bad, opts, 400)
			if _, err := ex.CountTokens(ctx, a, bad, opts); err == nil {
				t.Fatal("count accepted corrupt capsule")
			} else {
				compactTestStatus(t, err, 400)
			}
			if calls != 4 {
				t.Fatalf("calls=%d", calls)
			}
		})
	}
}

func TestGeminiCompactionRejectsIncompleteSummary(t *testing.T) {
	for _, reply := range []string{
		strings.Replace(geminiSummaryReply, "STOP", "MAX_TOKENS", 1), strings.Replace(geminiSummaryReply, "STOP", "SAFETY", 1),
		strings.Replace(geminiSummaryReply, "STOP", "RECITATION", 1), strings.Replace(geminiSummaryReply, "STOP", "OTHER", 1),
		strings.Replace(geminiSummaryReply, `,"finishReason":"STOP"`, "", 1),
		strings.Replace(geminiSummaryReply, "checkpoint", "   ", 1), strings.Replace(geminiSummaryReply, "checkpoint", "", 1),
		strings.Replace(geminiSummaryReply, `"parts":[`, `"parts":[{"functionCall":{"name":"lookup"}},`, 1),
		strings.Replace(interactionsSummaryReply, "completed", "in_progress", 1),
		strings.Replace(interactionsSummaryReply, `"steps":`, `"finish_reason":"MAX_TOKENS","steps":`, 1),
		strings.Replace(interactionsSummaryReply, `"steps":[`, `"steps":[{"type":"function_call"},`, 1),
		strings.Replace(interactionsSummaryReply, "checkpoint", "  ", 1),
		strings.Replace(interactionsSummaryReply, `"content":[`, `"content":[{"type":"function_call"},`, 1),
		strings.Replace(interactionsSummaryReply, `"steps":`, `"error":{"code":"aborted"},"steps":`, 1),
		strings.Replace(interactionsSummaryReply, `"type":"model_output"`, `"type":"model_output","finish_reason":"MAX_TOKENS"`, 1),
	} {
		for _, mode := range []string{"sse", "trigger", "compact"} {
			t.Run(mode, func(t *testing.T) {
				a := &auth.Auth{ID: t.Name(), Provider: "gemini", Attributes: map[string]string{"api_key": "fixture"}}
				interactions := strings.Contains(reply, "steps")
				if interactions {
					a.Provider = "gemini-interactions"
				}
				ctx := compactionTransport(t, func(path string, _ []byte) string {
					if strings.HasSuffix(path, "/interactions") != interactions {
						t.Fatalf("unexpected path %s", path)
					}
					return reply
				})
				req, o := compactTestRequest("gemini-2.5-pro", mode)
				compactTestRun(t, ctx, NewGeminiExecutor(&config.Config{}), a, req, o, 502)
			})
		}
	}
}

func TestGeminiCompactionRejectsToolOverride(t *testing.T) {
	for _, tc := range []struct {
		interactions bool
		key          string
		value        any
	}{
		{false, "toolConfig.functionCallingConfig.mode", "AUTO"}, {false, "tools.0.googleSearch", map[string]any{}},
		{true, "generation_config.tool_choice", "auto"}, {true, "tools.0.type", "google_search"}, {true, "tools.0.googleSearch", map[string]any{}},
	} {
		t.Run(tc.key, func(t *testing.T) {
			cfg := &config.Config{Payload: config.PayloadConfig{Override: []config.PayloadRule{{Models: []config.PayloadModelRule{{Name: "*"}}, Params: map[string]any{tc.key: tc.value}}}}}
			a := &auth.Auth{ID: t.Name(), Provider: "gemini", Attributes: map[string]string{"api_key": "fixture"}}
			if tc.interactions {
				a.Provider = "gemini-interactions"
				a.Attributes["interactions"] = "true"
			}
			ctx := compactionTransport(t, func(string, []byte) string { t.Error("unsafe override reached upstream"); return geminiSummaryReply })
			req, o := compactTestRequest("gemini-2.5-pro", "sse")
			compactTestRun(t, ctx, NewGeminiExecutor(cfg), a, req, o, 400)
		})
	}
}

func TestGeminiCompactionUsageAndCount(t *testing.T) {
	const model = "gemini-2.5-pro"
	cfg := &config.Config{}
	cfg.Client.Codex.Compaction.SummaryPrefix = "prefix-override"
	cfg.Client.Codex.Compaction.SummaryPrompt = "prompt-override"
	ex := NewGeminiExecutor(cfg)
	a := &auth.Auth{ID: t.Name(), Index: "fixture-index", Provider: "gemini", Attributes: map[string]string{"api_key": "fixture"}}
	reply := geminiSummaryReply
	var sent string
	ctx := compactionTransport(t, func(path string, body []byte) string {
		sent = string(body)
		if strings.HasSuffix(path, ":countTokens") {
			return `{"totalTokens":123}`
		}
		return reply
	})
	var records []usage.Record
	ctx = helps.WithExecutionUsageSink(ctx, func(r usage.Record) { records = append(records, r) })
	req, o := compactTestRequest(model, "trigger")
	result := compactTestRun(t, ctx, ex, a, req, o, 200)
	sealed := checkCompactionCapsule(t, result, false)
	if !strings.Contains(sent, "prompt-override") || result.Get("usage.total_tokens").Int() != 14 || result.Get("usage.input_tokens_details.cached_tokens").Int() != 4 {
		t.Fatalf("wrong client usage or prompt: %s", result.Get("usage").Raw)
	}
	replay := compactionReplay(model, sealed)
	if _, err := ex.CountTokens(ctx, a, replay, o); err != nil || !strings.Contains(sent, "prefix-override") || !strings.Contains(sent, "checkpoint") || strings.Contains(sent, "foreign-fixture") {
		t.Fatalf("count history: %s, err=%v", sent, err)
	}
	if _, err := ex.Execute(ctx, a, replay, o); err != nil || !strings.Contains(sent, "prefix-override") || !strings.Contains(sent, "checkpoint") || strings.Contains(sent, "foreign-fixture") {
		t.Fatalf("ordinary replay: %s, err=%v", sent, err)
	}
	reply = strings.Replace(reply, "STOP", "MAX_TOKENS", 1)
	compactTestRun(t, ctx, ex, a, req, o, 502)
	if len(records) != 3 {
		t.Fatalf("want one record per execution, got %d", len(records))
	}
	for i, r := range records {
		if i != 1 && (r.Execution == nil || r.Execution.CompactionMode != "cpa" || r.Execution.SummaryModel != model || r.Execution.InferenceRequests == nil || *r.Execution.InferenceRequests != 1) {
			t.Fatalf("wrong summary execution: %+v", r.Execution)
		}
		if r.AuthIndex != a.Index || r.AuthID != a.ID || r.Model != model || r.Detail.InputTokens != 11 || r.Detail.CachedTokens != 4 || r.Detail.OutputTokens != 3 || r.Detail.TotalTokens != 14 || r.Failed != (i == 2) {
			t.Fatalf("record %d model=%s index=%s tokens=%+v failed=%t", i, r.Model, r.AuthIndex, r.Detail, r.Failed)
		}
	}
}

func TestGeminiCompactionReplayAliases(t *testing.T) {
	capsule, err := helps.SealAntigravityCompaction("only-once-marker", "other-model")
	if err != nil {
		t.Fatal(err)
	}
	for _, kind := range []string{"compaction", "compaction_summary", "context_compaction"} {
		t.Run(kind, func(t *testing.T) {
			ex := NewGeminiExecutor(&config.Config{})
			a := &auth.Auth{ID: t.Name(), Provider: "gemini", Attributes: map[string]string{"api_key": "fixture"}}
			var sent string
			ctx := compactionTransport(t, func(_ string, b []byte) string { sent = string(b); return geminiSummaryReply })
			req := compactionReplay("gemini-2.5-pro", capsule)
			req.Payload = []byte(strings.Replace(string(req.Payload), `"type":"compaction"`, `"type":"`+kind+`"`, 1))
			o := x.Options{SourceFormat: tr.FormatOpenAIResponse, OriginalRequest: req.Payload}
			compactTestRun(t, ctx, ex, a, req, o, 200)
			if strings.Count(sent, "only-once-marker") != 1 || strings.Contains(sent, "foreign-fixture") {
				t.Errorf("successful replay: summary count %d", strings.Count(sent, "only-once-marker"))
			}
			for _, invalid := range []string{`"encrypted_content":"cpa-ag-compact-v1:invalid"`, `"id":"cmp_ag_compact_missing"`} {
				req.Payload = []byte(`{"input":[{"type":"` + kind + `",` + invalid + `},{"role":"user","content":"continue"}]}`)
				compactTestRun(t, ctx, ex, a, req, o, 400)
				if _, err := ex.CountTokens(ctx, a, req, o); err == nil {
					t.Fatal("corrupt capsule counted")
				} else {
					compactTestStatus(t, err, 400)
				}
			}
		})
	}
}

func TestGeminiCompactionCodexControlHistory(t *testing.T) {
	cfg := &config.Config{}
	cfg.Client.Codex.OptimizeMultiAgentV2 = true
	ex := NewGeminiExecutor(cfg)
	a := &auth.Auth{ID: t.Name(), Provider: "gemini", Attributes: map[string]string{"api_key": "fixture"}}
	var sent string
	ctx := compactionTransport(t, func(_ string, b []byte) string { sent = string(b); return geminiSummaryReply })
	ctx = context.WithValue(ctx, "gin", codexSpawnAgentTestContext().Value("gin"))
	payload := `{"model":"gemini-2.5-pro","include":["reasoning.encrypted_content"],"input":[
 {"type":"additional_tools","role":"developer","tools":[{"type":"custom","name":"apply_patch"},{"type":"function","name":"lookup","parameters":{"type":"object"}}]},
 {"type":"configuration_update","reasoning":{"effort":"high"}},
 {"type":"agent_message","author":"/root","recipient":"/root/fixture","content":[{"type":"input_text","text":"delegate-marker"}]},
 {"type":"reasoning","encrypted_content":"private-reasoning-marker"},
 {"type":"custom_tool_call","name":"apply_patch","call_id":"call_patch","input":"*** Begin Patch\n*** Add File: fixture.txt\n+patch-marker\n*** End Patch"},
 {"type":"custom_tool_call_output","call_id":"call_patch","output":"patch-result"},
 ` + compactionHistory + `,{"type":"compaction_trigger"}]}`
	for _, opaque := range []bool{false, true} {
		req, opts := compactTestRequest("gemini-2.5-pro", "sse")
		req.Payload = []byte(payload)
		sent = ""
		if opaque {
			req.Payload = []byte(strings.Replace(payload, `"type":"input_text","text":"delegate-marker"`, `"type":"encrypted_content","encrypted_content":"opaque-task"`, 1))
			compactTestRun(t, ctx, ex, a, req, opts, 400)
			if sent != "" {
				t.Fatal("opaque task sent upstream")
			}
			continue
		}
		checkCompactionCapsule(t, compactTestRun(t, ctx, ex, a, req, opts, 200), true)
		for _, marker := range []string{"delegate-marker", "patch-marker", "patch-result", "fixture result", "lookup", "apply_patch"} {
			if !strings.Contains(sent, marker) {
				t.Errorf("missing history marker %s", marker)
			}
		}
		for _, marker := range []string{"configuration_update", "compaction_trigger", "private-reasoning-marker", "/root/fixture"} {
			if strings.Contains(sent, marker) {
				t.Error("control or private data leaked")
			}
		}
		if ojson.Get(sent, "toolConfig.functionCallingConfig.mode").Str != "NONE" {
			t.Fatal("tools enabled during summary")
		}
	}
}
