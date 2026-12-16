package executor

import (
	"fmt"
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

func TestXAICompactionOriginalRequestAndReplay(t *testing.T) {
	const model = "grok-4.3"
	sealed, err := helps.SealAntigravityCompaction("checkpoint", "claude")
	if err != nil {
		t.Fatal(err)
	}
	native := testValidGrokEncryptedContent()
	a := &auth.Auth{ID: t.Name(), Provider: "xai", Index: "fixture-index", Attributes: map[string]string{"api_key": "fixture", "base_url": "https://gateway.invalid"}}
	reply := fmt.Sprintf(`{"id":"resp_x","model":%q,"output":[{"type":"compaction","encrypted_content":%q}],"usage":{"input_tokens":11,"output_tokens":3,"total_tokens":14}}`, model, native)
	for _, mode := range []string{"trigger", "original", "sse", "ws", "compact"} {
		t.Run(mode, func(t *testing.T) {
			var ex compactTestExecutor = NewXAIExecutor(&config.Config{})
			if mode == "ws" {
				ex = NewXAIWebsocketsExecutor(&config.Config{})
			}
			req := compactionReplay(model, sealed)
			req.Payload = []byte(strings.Replace(string(req.Payload), "foreign-fixture", native, 1))
			d := ojson.NewDoc(req.Payload)
			_ = d.Set("input.0.type", "context_compaction")
			_ = d.Set("input.1.type", "compaction_summary")
			_ = d.SetRaw("input.-1", `{"type":"context_compaction","id":"foreign-state"}`)
			req.Payload = d.Bytes()
			_ = d.SetRaw("input.-1", `{"type":"compaction_trigger"}`)
			o := x.Options{SourceFormat: tr.FormatOpenAIResponse, Stream: mode == "sse" || mode == "ws"}
			if mode == "ws" {
				o.Metadata = map[string]any{x.ExecutionSessionMetadataKey: t.Name()}
			}
			switch mode {
			case "trigger":
				req.Payload = d.Bytes()
			case "compact":
				o.Alt = "responses/compact"
			default:
				o.OriginalRequest = d.Bytes()
				req.Payload = []byte(`{"input":[]}`)
			}
			calls := 0
			ctx := compactionTransport(t, func(path string, b []byte) string {
				calls++
				s := string(b)
				if !strings.HasSuffix(path, "/responses/compact") || strings.Contains(s, "foreign-state") || strings.Contains(s, "compaction_trigger") || !strings.Contains(s, "checkpoint") || !strings.Contains(s, native) || strings.Contains(s, "cpa-ag-compact-v1:") || ojson.GetBytes(b, "input.0.role").Str != "developer" {
					t.Fatalf("wrong compact path or transcript: %s %s", path, s)
				}
				return reply
			})
			ctx = helps.WithInboundExecution(ctx, true, o.Stream, o.Alt, req.Payload, o.OriginalRequest)
			var records []usage.Record
			ctx = helps.WithExecutionUsageSink(ctx, func(r usage.Record) { records = append(records, r) })
			res := compactTestRun(t, ctx, ex, a, req, o, 200)
			if len(records) != 1 || records[0].Execution == nil || records[0].Execution.CompactionMode != "native" || records[0].Execution.SummaryModel != "" {
				t.Fatal("native attribution missing")
			}
			if calls != 1 || len(records) != 1 || records[0].Detail.TotalTokens != 14 || records[0].AuthIndex != a.Index || records[0].Failed || len(res.Get("output").Array()) != 1 || res.Get("output.0.encrypted_content").Str != native || res.Get("usage.total_tokens").Int() != 14 {
				t.Fatalf("calls=%d, records=%d, result=%s", calls, len(records), res.Raw)
			}
		})
	}
	ex := NewXAIExecutor(nil)
	o := x.Options{SourceFormat: tr.FormatOpenAIResponse}
	expanded := compactionReplay(model, sealed)
	clear := expanded
	if err := helps.ExpandRecognizedResponsesCompactionCapsules(&clear, &o); err != nil {
		t.Fatal(err)
	}
	got, err := ex.CountTokens(t.Context(), a, expanded, o)
	if err != nil {
		t.Fatal(err)
	}
	want, err := ex.CountTokens(t.Context(), a, clear, o)
	if err != nil || string(want.Payload) != string(got.Payload) {
		t.Fatalf("wrong token count %s vs %s: %v", got.Payload, want.Payload, err)
	}
	_, err = ex.CountTokens(t.Context(), a, compactionReplay(model, "cpa-ag-compact-v1:invalid"), o)
	compactTestStatus(t, err, 400)
}

func TestXAICompactionRejectsInvalidOutput(t *testing.T) {
	a := &auth.Auth{ID: t.Name(), Provider: "xai", Attributes: map[string]string{"api_key": "fixture", "base_url": "https://gateway.invalid"}}
	for _, reply := range []string{
		`{"id":"x","output":[{"type":"compaction","encrypted_content":" " }]}`,
		`{"id":"x","output":[{"type":"compaction","encrypted_content":"a"},{"type":"compaction","encrypted_content":"b"}]}`,
		`{"id":"x","output":[{"type":"compaction","status":"incomplete","encrypted_content":"a"}]}`,
		`{"id":"x","status":"incomplete","output":[{"type":"compaction","encrypted_content":"a"}]}`,
	} {
		ctx := compactionTransport(t, func(string, []byte) string { return reply })
		for _, mode := range []string{"trigger", "sse"} {
			req, o := compactTestRequest("grok-4.3", mode)
			compactTestRun(t, ctx, NewXAIExecutor(nil), a, req, o, 502)
		}
	}
}
