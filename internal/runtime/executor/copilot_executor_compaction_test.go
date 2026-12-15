package executor

import (
	"encoding/json"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/MoeForge/moego/ojson"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/auth/copilot"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/runtime/executor/helps"
	x "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/usage"
	tr "github.com/router-for-me/CLIProxyAPI/v8/sdk/translator"
)

const (
	messagesSummaryReply  = `{"id":"msg_x","type":"message","model":"claude-fable-5.2","role":"assistant","content":[{"type":"text","text":"checkpoint"}],"stop_reason":"end_turn","usage":{"input_tokens":11,"output_tokens":3}}`
	responsesSummaryReply = `{"id":"resp_x","object":"response","status":"completed","output":[{"type":"message","role":"assistant","content":[{"type":"output_text","text":"checkpoint"}]}],"usage":{"input_tokens":11,"output_tokens":3,"total_tokens":14}}`
)

func TestCopilotCompactionSingleSummary(t *testing.T) {
	for _, tc := range []struct{ model, physical, path, reply string }{
		{"gemini-4-argon", "gemini-4-argon", copilot.Chat, chatSummaryReply},
		{"claude-fable-5.2", "claude-fable-5.2", copilot.Messages, messagesSummaryReply},
		{"gpt-5.3-codex", "gpt-5.3-codex", copilot.Responses, responsesSummaryReply},
		{"grok-4.7", "grok-4.7", copilot.Responses, responsesSummaryReply},
		{copilot.FusionStandardModel, "gpt-5.3-codex", copilot.Responses, responsesSummaryReply},
		{copilot.FusionHighModel, "claude-fable-5.2", copilot.Messages, messagesSummaryReply},
		{copilot.FusionMaxModel, "fixture-chat", copilot.Chat, chatSummaryReply},
	} {
		t.Run(tc.model, func(t *testing.T) {
			a := copilotTestAuth(t, t.Name(), tc.physical, tc.path)
			a.Index = "summary-account"
			if tc.path == copilot.Messages {
				m := copilot.Model{ID: tc.physical, Endpoints: []string{tc.path}}
				m.Capabilities.Limits.NonStreamingOutput = 16000
				a.CopilotCatalog = copilot.NewCatalog([]copilot.Model{m}, time.Now())
			}
			var meta copilot.AutoMetadata
			if err := json.Unmarshal([]byte(`{"tiers":[{"id":"balance","enabled":true},{"id":"hydrafusion","enabled":true},{"id":"hydrafusion-max","enabled":true}]}`), &meta); err != nil {
				t.Fatal(err)
			}
			a.CopilotCatalog = a.CopilotCatalog.WithAuto(meta)
			ex := NewCopilotExecutor(&config.Config{})
			var sent string
			calls := 0
			ctx := compactionTransport(t, func(path string, b []byte) string {
				calls++
				sent = string(b)
				if path != tc.path {
					t.Errorf("unexpected request %s", path)
				}
				return tc.reply
			})
			var records []usage.Record
			ctx = helps.WithExecutionUsageSink(ctx, func(rec usage.Record) { records = append(records, rec) })
			var sealed string
			for i, mode := range []string{"trigger", "compact", "sse"} {
				req, o := compactTestRequest(tc.model, mode)
				if tc.path == copilot.Messages {
					d := ojson.NewDoc(req.Payload)
					_ = d.Set("max_output_tokens", 48000)
					req.Payload = d.Bytes()
				}
				o, err := ex.PlanRequestRoute(ctx, a, req, o, false)
				if err != nil || calls != i {
					t.Fatalf("planner called upstream or rejected summary: %v; calls=%d", err, calls)
				}
				res := compactTestRun(t, ctx, ex, a, req, o, 200)
				sealed = checkCompactionCapsule(t, res, o.Stream)
				if calls != i+1 || !strings.Contains(sent, "CONTEXT CHECKPOINT COMPACTION") || !strings.Contains(sent, "fixture result") || strings.Contains(sent, "compaction_trigger") || strings.Contains(sent, "web_search") || strings.Contains(sent, "not_allowed") {
					t.Fatalf("unexpected summary request %d: %s", calls, sent)
				}
				root := ojson.Parse(sent)
				if root.Get("model").Str != tc.physical || root.Get("stream").Bool() {
					t.Fatalf("expected non-streaming %s, got %s", tc.physical, sent)
				}
				if tc.path == copilot.Messages {
					if root.Get("tool_choice.type").Str != "none" || root.Get("tools.0.name").Str != "lookup" || root.Get("max_tokens").Int() > 16000 {
						t.Fatalf("Claude tool or output limit: %s", sent)
					}
				} else if root.Get("tool_choice").Str != "none" {
					t.Fatalf("tools not disabled: %s", sent)
				}
				if len(records) != i+1 || records[i].Failed || records[i].AuthIndex != a.Index || records[i].Detail.TotalTokens != 14 || res.Get("usage.total_tokens").Int() != 14 {
					t.Fatalf("usage mismatch: %d records, client %s", len(records), res.Get("usage").Raw)
				}
				if mode == "compact" {
					o.Stream = true
					compactTestRun(t, ctx, ex, a, req, o, 400)
				}
			}
			req := compactionReplay(tc.model, sealed)
			o := x.Options{SourceFormat: tr.FormatOpenAIResponse}
			if copilot.ModelTier(tc.model) == "" {
				if tc.path == copilot.Responses {
					o.Alt = "responses/compact"
					checkCompactionCapsule(t, compactTestRun(t, ctx, ex, a, req, o, 200), false)
					if !strings.Contains(sent, "foreign-fixture") || !strings.Contains(sent, "checkpoint") {
						t.Fatalf("lost native state on compact: %s", sent)
					}
					o.Alt = ""
				}
				if _, err := ex.Execute(ctx, a, req, o); err != nil {
					t.Fatal(err)
				}
				if !strings.Contains(sent, "checkpoint") || strings.Contains(sent, "cpa-ag-compact-v1:") || strings.Contains(sent, "foreign-fixture") != (tc.path == copilot.Responses) {
					t.Fatalf("replay: %s", sent)
				}
			} else {
				o.Alt = "responses/compact"
				checkCompactionCapsule(t, compactTestRun(t, ctx, ex, a, req, o, 200), false)
				if calls != 4 || !strings.Contains(sent, "checkpoint") || strings.Contains(sent, "foreign-fixture") {
					t.Fatalf("fusion replay: %s", sent)
				}
			}
			if _, err := ex.CountTokens(ctx, a, compactionReplay(tc.model, "cpa-ag-compact-v1:bad"), o); err == nil {
				t.Fatal("count accepted invalid capsule")
			} else {
				compactTestStatus(t, err, 400)
			}
		})
	}
}

func TestCopilotCompactionRejectsIncompleteSummary(t *testing.T) {
	for _, tc := range []struct{ model, path, reply string }{
		{"gemini-4-argon", copilot.Chat, strings.Replace(chatSummaryReply, `"stop"`, `"length"`, 1)},
		{"claude-fable-5.2", copilot.Messages, strings.Replace(messagesSummaryReply, "end_turn", "max_tokens", 1)},
		{"gpt-5.3-codex", copilot.Responses, strings.Replace(responsesSummaryReply, "completed", "incomplete", 1)},
		{"gpt-5.3-codex", copilot.Responses, strings.Replace(responsesSummaryReply, "checkpoint", "  ", 1)},
		{"gpt-5.3-codex", copilot.Responses, strings.Replace(responsesSummaryReply, `"content":[`, `"content":[{"type":"refusal"},`, 1)},
		{"gpt-5.3-codex", copilot.Responses, strings.Replace(responsesSummaryReply, `"output":[`, `"output":[{"type":"function_call"},`, 1)},
	} {
		t.Run(tc.model, func(t *testing.T) {
			a := copilotTestAuth(t, t.Name(), tc.model, tc.path)
			ex := NewCopilotExecutor(nil)
			ctx := compactionTransport(t, func(string, []byte) string { return tc.reply })
			for _, mode := range []string{"trigger", "compact", "sse"} {
				req, o := compactTestRequest(tc.model, mode)
				compactTestRun(t, ctx, ex, a, req, o, 502)
			}
		})
	}
}

func TestCopilotCompactionClaudeWithoutTools(t *testing.T) {
	const model = "claude-fable-5.2"
	a := copilotTestAuth(t, t.Name(), model, copilot.Messages)
	ctx := compactionTransport(t, func(_ string, b []byte) string {
		root := ojson.ParseBytes(b)
		if root.Get("tool_choice").Exists() || root.Get("tools.0").Exists() || strings.Contains(string(b), `"type":"tool_use"`) || strings.Contains(string(b), `"type":"tool_result"`) || !strings.Contains(string(b), "fixture result") {
			t.Fatalf("orphan tool history: %s", b)
		}
		return messagesSummaryReply
	})
	req, o := compactTestRequest(model, "compact")
	d := ojson.NewDoc(req.Payload)
	_ = d.Delete("tool_choice")
	_ = d.Delete("tools")
	req.Payload = d.Bytes()
	checkCompactionCapsule(t, compactTestRun(t, ctx, NewCopilotExecutor(nil), a, req, o, 200), false)
}

func TestCopilotCompactionReplayIntoAuto(t *testing.T) {
	const model = "gpt-5.3-codex"
	a := copilotTestAuth(t, t.Name(), model, copilot.Responses)
	var meta copilot.AutoMetadata
	if err := json.Unmarshal([]byte(`{"tiers":[{"id":"balance","enabled":true}]}`), &meta); err != nil {
		t.Fatal(err)
	}
	a.CopilotCatalog = a.CopilotCatalog.WithAuto(meta)
	sealed, err := helps.SealAntigravityCompaction("foreign checkpoint", "claude")
	if err != nil {
		t.Fatal(err)
	}
	ex := NewCopilotExecutor(nil)
	var plans, calls int
	ctx := compactionTransport(t, func(path string, body []byte) string {
		switch path {
		case "/auto":
			plans++
			return fmt.Sprintf(`{"selected_model":{"id":%q,"supported_endpoints":["/responses"]},"session_token":"fixture","expires_at":%d}`, model, time.Now().Add(time.Hour).Unix())
		case copilot.Responses:
			calls++
			if !strings.Contains(string(body), "foreign checkpoint") || strings.Contains(string(body), "foreign-fixture") || strings.Contains(string(body), "cpa-ag-compact-v1:") {
				t.Fatalf("auto history: %s", body)
			}
			return responsesSummaryReply
		default:
			t.Fatalf("unexpected path %s", path)
			return ""
		}
	})
	req := compactionReplay(copilot.FusionStandardModel, sealed)
	o, err := ex.PlanRequestRoute(ctx, a, req, x.Options{SourceFormat: tr.FormatOpenAIResponse}, false)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := ex.Execute(ctx, a, req, o); err != nil {
		t.Fatal(err)
	}
	if plans != 1 || calls != 1 {
		t.Fatalf("regular continuation plans=%d calls=%d", plans, calls)
	}
}
