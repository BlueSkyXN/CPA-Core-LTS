package openai

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/api/handlers"
	coreexecutor "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/usage"
	sdkconfig "github.com/router-for-me/CLIProxyAPI/v8/sdk/config"
)

type responsesDeliveryResult struct {
	wire                 string
	failed               bool
	input, output, total int64
}

// 让生产端保持打开，验证处理器在收到终帧后不等 EOF 就结束交付。
func responsesBoundaryRunner(t *testing.T, prefix string) func(string, ...string) responsesDeliveryResult {
	t.Helper()
	gin.SetMode(gin.TestMode)
	const plugin = "test-responses-sse-boundary"
	capture := &captureResponsesPluginDeliveryUsage{provider: plugin, records: make(chan usage.Record, 2)}
	usage.RegisterNamedPlugin(t.Name(), capture)
	t.Cleanup(func() { usage.RegisterNamedPlugin(t.Name(), noopResponsesPluginDeliveryUsage{}) })
	return func(label string, parts ...string) responsesDeliveryResult {
		t.Helper()
		chunks := make(chan coreexecutor.StreamChunk, len(parts)+1)
		defer close(chunks)
		if prefix != "" {
			chunks <- coreexecutor.StreamChunk{Payload: []byte(prefix)}
		}
		for _, part := range parts {
			chunks <- coreexecutor.StreamChunk{Payload: []byte(part)}
		}
		var producer context.Context
		base := handlers.NewBaseAPIHandlers(&sdkconfig.SDKConfig{}, nil)
		base.SetModelRouterHost(&pluginDeliveryRouterExecutorHost{
			pluginID: plugin,
			streamFunc: func(ctx context.Context, _ string, _ coreexecutor.Request, _ coreexecutor.Options) (*coreexecutor.StreamResult, error) {
				producer = ctx
				return &coreexecutor.StreamResult{Chunks: chunks}, nil
			},
		})
		router := gin.New()
		router.POST("/v1/responses", NewOpenAIResponsesAPIHandler(base).Responses)
		ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
		defer cancel()
		req := httptest.NewRequestWithContext(ctx, http.MethodPost, "/v1/responses", strings.NewReader(`{"model":"fixture","input":"hi","stream":true}`))
		req.Header.Set("Content-Type", "application/json")
		rec := httptest.NewRecorder()
		router.ServeHTTP(rec, req)
		if rec.Code != http.StatusOK || producer == nil || producer.Err() == nil || ctx.Err() != nil {
			t.Fatalf("%s: HTTP %d, request err=%v, producer stopped=%t", label, rec.Code, ctx.Err(), producer != nil && producer.Err() != nil)
		}
		ack, tracked := usage.WaitStreamDelivery(producer)
		r := capture.waitRecord(t)
		if !tracked || (ack != nil) != r.Failed || errors.Is(ack, context.Canceled) || errors.Is(ack, context.DeadlineExceeded) {
			t.Fatalf("%s: tracked=%t, ack=%v, failed=%t, wire=%q", label, tracked, ack, r.Failed, rec.Body.String())
		}
		return responsesDeliveryResult{rec.Body.String(), r.Failed, r.Detail.InputTokens, r.Detail.OutputTokens, r.Detail.TotalTokens}
	}
}

func checkResponsesChunkBoundaries(t *testing.T, prefix, frame string, check func(responsesDeliveryResult)) {
	t.Helper()
	run := responsesBoundaryRunner(t, prefix)
	want := run("whole", frame)
	check(want)
	for cut := 1; cut < len(frame); cut++ {
		if got := run(fmt.Sprintf("split at byte %d", cut), frame[:cut], frame[cut:]); got != want {
			t.Fatalf("split at byte %d: got %+v, want %+v", cut, got, want)
		}
	}
	parts := make([]string, len(frame))
	for i := range parts {
		parts[i] = frame[i : i+1]
	}
	if got := run("bytewise", parts...); got != want {
		t.Fatalf("bytewise: got %+v, want %+v", got, want)
	}
}

func TestResponsesSSESplitFailureHeader(t *testing.T) {
	for _, kind := range []string{"response.done", "response.completed"} {
		data := `data: {"type":"` + kind + `","response":{"status":"completed","output":[]}}` + "\n"
		for name, frame := range map[string]string{
			"event_first": "event: response.failed\n" + data + "\n",
			"data_first":  data + "event: response.failed\n\n",
		} {
			t.Run(kind+"/"+name, func(t *testing.T) {
				checkResponsesChunkBoundaries(t, responsesDoneToolFrame, frame, func(r responsesDeliveryResult) {
					if !r.failed || !strings.HasPrefix(r.wire, responsesDoneToolFrame+"event: error\n") || strings.Count(r.wire, "call_1") != 1 {
						t.Fatalf("failure was delivered as a completion: %+v", r)
					}
				})
			})
		}
	}
}

func TestResponsesSSESplitDataOnlyTerminator(t *testing.T) {
	for _, kind := range []string{"response.done", "response.completed"} {
		t.Run(kind, func(t *testing.T) {
			frame := `data: {"type":"` + kind + `","response":{"status":"completed","output":[]}}` + "\n\n"
			checkResponsesChunkBoundaries(t, responsesDoneToolFrame, frame, func(r responsesDeliveryResult) {
				if r.failed || r.wire != responsesDoneToolFrame+strings.Replace(frame, "[]", "["+responsesDoneToolItem+"]", 1) {
					t.Fatalf("missing or duplicated tool output: %+v", r)
				}
			})
		})
	}
}

func TestResponsesSSESplitPluginUsage(t *testing.T) {
	const single = "event: response.completed\n" +
		`data: {"type":"response.completed","response":{"status":"completed","output":[],"usage":{"input_tokens":17,"output_tokens":5,"total_tokens":22}}}` + "\n\n"
	t.Run("failed", func(t *testing.T) {
		frame := strings.Replace(single, "event: response.completed", "event: response.failed", 1)
		checkResponsesChunkBoundaries(t, responsesDoneToolFrame, frame, func(r responsesDeliveryResult) {
			if !r.failed || !strings.HasPrefix(r.wire, responsesDoneToolFrame+"event: error\n") || r.input != 17 || r.output != 5 || r.total != 22 {
				t.Fatalf("failure lost its reported usage: %+v", r)
			}
		})
	})
	for name, frame := range map[string]string{
		"single":             single,
		"multiline":          strings.Replace(single, `,"response":`, ",\ndata: \"response\":", 1),
		"multiline_tail":     strings.Replace(single, `22}}}`, "22}\ndata: }}", 1),
		"multiline_controls": strings.Replace(single, `,"response":`, ",\n: keep\nid: 5\ndata: \"response\":", 1),
		"field_like_text":    strings.Replace(single, `"output":[]`, `"output":[{"text":"原样 data: 完成 event: 示例"}]`, 1),
	} {
		t.Run(name, func(t *testing.T) {
			checkResponsesChunkBoundaries(t, "", frame, func(r responsesDeliveryResult) {
				if r.failed || r.wire != frame || r.input != 17 || r.output != 5 || r.total != 22 {
					t.Fatalf("completion and recorded usage disagree: %+v", r)
				}
			})
		})
	}
}

func TestResponsesSSESplitNestedUsage(t *testing.T) {
	const body = "data: " + `{"type":"response.done","response":` + "\n" +
		`data: {"status":"completed","output":[],"usage":{"input_tokens":17,"output_tokens":5,"total_tokens":22}}` + "\n" +
		"data: }\n\n"
	t.Run("field_in_continuation_string", func(t *testing.T) {
		frame := "event: response.done\n" + strings.Replace(body, `"output":[],`, `"output":[]`+"\n"+`data: ,"note":"keep data: hello",`, 1)
		checkResponsesChunkBoundaries(t, "", frame, func(r responsesDeliveryResult) {
			if r.failed || r.wire != frame || r.total != 22 {
				t.Fatalf("data field inside a string changed usage: %+v", r)
			}
		})
	})
	for _, tc := range []struct {
		name, event, sep string
		failed           bool
	}{
		{"success", "response.done", "\n", false},
		{"crlf", "response.done", "\r\n", false},
		{"failure", "response.failed", "\n", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			wire := "event: " + tc.event + "\n" + body
			frame := strings.ReplaceAll(wire, "\n", tc.sep)
			checkResponsesChunkBoundaries(t, "", frame, func(r responsesDeliveryResult) {
				if r.failed != tc.failed || r.input != 17 || r.output != 5 || r.total != 22 ||
					(!tc.failed && r.wire != wire) || (tc.failed && !strings.HasPrefix(r.wire, "event: error\n")) {
					t.Fatalf("nested response usage or delivery changed: %+v", r)
				}
			})
		})
	}
}

func TestResponsesSSESplitAfterEmptyMetadata(t *testing.T) {
	const data = `data: {"type":"response.completed","response":{"status":"completed","output":[],"usage":{"input_tokens":17,"output_tokens":5,"total_tokens":22}}}` + "\n\n"
	for name, frame := range map[string]string{"event": "event: response.completed\n" + data, "data_only": data} {
		t.Run(name, func(t *testing.T) {
			checkResponsesChunkBoundaries(t, "event: response.metadata\ndata:\n\n", frame, func(r responsesDeliveryResult) {
				if r.failed || r.wire != frame || r.total != 22 {
					t.Fatalf("empty metadata consumed the next response: %+v", r)
				}
			})
		})
	}
}

func TestResponsesSSESplitAfterSeparateEvent(t *testing.T) {
	const data = `data: {"type":"response.completed","response":{"status":"completed","output":[]}}` + "\n\n"
	checkResponsesChunkBoundaries(t, "event: response.completed\n", data, func(r responsesDeliveryResult) {
		if r.failed || r.wire != "event: response.completed\n"+data {
			t.Fatalf("separately supplied event and data were not joined: %+v", r)
		}
	})
}

func TestResponsesSSEControlFieldFragments(t *testing.T) {
	const example = `data: {"type":"response.completed","response":{"id":"example","status":"completed","output":[{"type":"message","content":[{"type":"output_text","text":"EXAMPLE"}]}],"usage":{"input_tokens":17,"output_tokens":5,"total_tokens":22}}}` + "\n\n"
	for _, tc := range []struct {
		name, usage   string
		input, output int64
	}{
		{"absent", "", 0, 0},
		{"zero", `,"usage":{"input_tokens":0,"output_tokens":0,"total_tokens":0}`, 0, 0},
		{"reported", `,"usage":{"input_tokens":13,"output_tokens":6,"total_tokens":19}`, 13, 6},
	} {
		t.Run(tc.name, func(t *testing.T) {
			run := responsesBoundaryRunner(t, "")
			final := "event: response.completed\n" + `data: {"type":"response.completed","response":{"id":"actual","status":"completed","output":[{"type":"message","content":[{"type":"output_text","text":"ANSWER"}]}]` + tc.usage + "}}\n\n"
			for _, field := range []string{"id: message ", "event: response.completed", ": keep ", "retry: 50", "x-meta: value ", "event: response.completed\nid: item ", " "} {
				stream := field + example + final
				// 只认真实行首的 data。核对整份事件（含响应 ID、正文和用量），不能仅数终帧。
				want := responsesDeliveryResult{wire: stream, input: tc.input, output: tc.output, total: tc.input + tc.output}
				for _, cut := range []int{0, 1, 2, 3, 4, strings.Index(example, "put_tokens")} {
					parts := []string{field, example[:cut], example[cut:] + final}
					if cut == 0 {
						parts = []string{field, example + final}
					}
					if got := run(field, parts...); got != want {
						t.Errorf("control %q, cut %d: got %+v, want %+v", field, cut, got, want)
					}
				}
			}
		})
	}
}

func TestResponsesSSEWaitsForRealDelimiter(t *testing.T) {
	// data 本身已是有效 JSON，但同一事件仍可能在其后给出显式失败头。
	const data = `data: {"type":"response.done","response":{"status":"completed","output":[],"usage":{"input_tokens":17,"output_tokens":5,"total_tokens":22}}}`
	run := responsesBoundaryRunner(t, responsesDoneToolFrame)
	for _, sep := range []string{"\n", "\r\n", "\r"} {
		got := run("trailing error", "event: response.completed"+sep+data, sep+"event", ": response.failed"+sep, sep)
		if !got.failed || got.total != 22 || strings.Count(got.wire, "call_1") != 1 || !strings.Contains(got.wire, "event: error\n") {
			t.Fatalf("late failure header was not respected: %+v", got)
		}
	}
}

func TestResponsesSSEExactErrorEvent(t *testing.T) {
	const completed = `data: {"type":"response.completed","response":{"id":"actual","status":"completed","output":[]}}` + "\n\n"
	const failure = `data: {"type":"response.failed","response":{"status":"failed","error":{"message":"fixture"}}}` + "\n\n"
	run := responsesBoundaryRunner(t, "")
	for _, tc := range []struct {
		header, data string
		fail         bool
	}{
		{"event:response.failed", completed, true},
		{"event: error", completed, true},
		{"event: response.error", completed, true},
		{"event:  response.failed", completed, false},
		{"event:\tresponse.failed", completed, false},
		{"event: response.failed ", completed, false},
		{"event: response.failed ", failure, true},
		{"event: response.completed", failure, true},
	} {
		got := run(tc.header, tc.header, "\n", tc.data)
		if got.failed != tc.fail || (!tc.fail && got.wire != tc.header+"\n"+completed) ||
			(tc.fail && !strings.Contains(got.wire, "event: error\n") && !strings.Contains(got.wire, "event: response.failed\n")) {
			t.Fatalf("event %q with %q: %+v", tc.header, tc.data, got)
		}
	}
}

func TestResponsesSSEClientDecodesOnlyStreamStartBOM(t *testing.T) {
	const bom = "\ufeff"
	const sample = `data: {"type":"response.completed","response":{"id":"sample","status":"completed","usage":{"input_tokens":17,"output_tokens":5,"total_tokens":22}}}`
	const answer = `data: {"type":"response.completed","response":{"id":"actual","status":"completed","output":[{"type":"message","content":[{"type":"output_text","text":"ANSWER"}]}],"usage":{"input_tokens":13,"output_tokens":6,"total_tokens":19}}}`
	for name, sep := range map[string]string{"lf": "\n", "crlf": "\r\n", "cr": "\r"} {
		t.Run(name, func(t *testing.T) {
			run := responsesBoundaryRunner(t, "")
			for _, tc := range []struct {
				name, prefix, field string
				fail                bool
			}{
				{"initial_bom", "", "", false},
				{"one_blank", sep, sample + sep + sep, false},
				{"several_blanks", sep + sep + sep, sample + sep + sep, false},
				{"bom_then_blank", bom + sep, sample + sep + sep, false},
				{"double_bom", bom, sample + sep + sep, false},
				{"comment", ":" + sep + sep, sample + sep + sep, false},
				{"id", "id: record" + sep + sep, sample + sep + sep, false},
				{"filtered", "event: response.metadata" + sep + "data: {}" + sep + sep, sample + sep + sep, false},
				{"unknown_event", sep, "event: response.failed" + sep, false},
				{"real_failure", sep, sample + sep + sep + "event: response.failed" + sep, true},
			} {
				tail := tc.field + answer + sep + sep
				for _, parts := range [][]string{{tc.prefix + bom + tail}, {tc.prefix, bom[:1], bom[1:2], bom[2:] + tail}} {
					got := run(tc.name, parts...)
					// 按 SSE 客户端的顺序，先对整个 HTTP 响应去掉一次 BOM，再按物理行认字段。
					wire := strings.TrimPrefix(got.wire, bom)
					wire = strings.ReplaceAll(strings.ReplaceAll(wire, "\r\n", "\n"), "\r", "\n")
					var fields []string
					for line := range strings.SplitSeq(wire, "\n") {
						if strings.HasPrefix(line, "data:") || strings.HasPrefix(line, "event:") {
							fields = append(fields, line)
						}
					}
					ok := len(fields) == 1 && fields[0] == answer
					if tc.fail {
						ok = len(fields) == 2 && fields[0] == "event: error" && strings.Contains(fields[1], `"type":"error"`)
					}
					if !ok || got.failed != tc.fail || got.input != 13 || got.output != 6 || got.total != 19 {
						t.Errorf("%s (%d chunks): fields=%q, failed=%t, usage=%d/%d/%d", tc.name, len(parts), fields, got.failed, got.input, got.output, got.total)
					}
				}
			}
		})
	}
}

func TestResponsesSSEIgnoresUnknownFieldWithJSONValue(t *testing.T) {
	// 没有 data 字段的行即使整行也是合法 JSON，仍不能当作 SSE 的用量。
	const note = `{"type":"response.completed","response":{"usage":{"input_tokens":17,"output_tokens":5,"total_tokens":22}}}`
	const final = "event: response.completed\ndata: " + `{"type":"response.completed","response":{"id":"actual","status":"completed","output":[]}}` + "\n\n"
	run := responsesBoundaryRunner(t, "")
	for _, parts := range [][]string{{note + "\n\n" + final}, {note, "\n\n" + final}, {note[:1], note[1:], "\n\n" + final}} {
		got := run("JSON field", parts...)
		if got.failed || got.total != 0 || got.wire != note+"\n\n"+final {
			t.Errorf("unknown field changed response or usage: %+v", got)
		}
	}
}
