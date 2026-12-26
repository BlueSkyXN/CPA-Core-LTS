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

// 让生产端保持打开。每次通过 HTTP 入口重放同一份字节，只改变分片位置。
func checkResponsesChunkBoundaries(t *testing.T, prefix, frame string, check func(responsesDeliveryResult)) {
	t.Helper()
	gin.SetMode(gin.TestMode)
	const plugin = "test-responses-sse-boundary"
	capture := &captureResponsesPluginDeliveryUsage{provider: plugin, records: make(chan usage.Record, 2)}
	usage.RegisterNamedPlugin(t.Name(), capture)
	defer usage.RegisterNamedPlugin(t.Name(), noopResponsesPluginDeliveryUsage{})
	run := func(label string, parts ...string) responsesDeliveryResult {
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
			checkResponsesChunkBoundaries(t, "event: response.metadata\ndata:", frame, func(r responsesDeliveryResult) {
				if r.failed || r.wire != frame || r.total != 22 {
					t.Fatalf("empty metadata consumed the next response: %+v", r)
				}
			})
		})
	}
}

func TestResponsesSSESplitAfterSeparateEvent(t *testing.T) {
	const data = `data: {"type":"response.completed","response":{"status":"completed","output":[]}}` + "\n\n"
	checkResponsesChunkBoundaries(t, "event: response.completed", data, func(r responsesDeliveryResult) {
		if r.failed || r.wire != "event: response.completed\n"+data {
			t.Fatalf("separately supplied event and data were not joined: %+v", r)
		}
	})
}
