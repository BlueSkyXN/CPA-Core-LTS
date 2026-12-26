package openai

import (
	"bytes"
	"context"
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

const responsesDoneToolItem = `{"type":"function_call","id":"fc_1","call_id":"call_1","name":"lookup","arguments":"{}","status":"completed"}`
const responsesDoneToolFrame = "event: response.output_item.done\n" +
	`data: {"type":"response.output_item.done","output_index":0,"item":` + responsesDoneToolItem + "}\n\n"

func TestResponsesSSECompletedDoneDelivery(t *testing.T) {
	gin.SetMode(gin.TestMode)
	const restored = "[" + responsesDoneToolItem + "]"
	const authoritative = `[{"type":"message","id":"msg_1","content":[]}]`
	for _, tc := range []struct {
		name, header, kind, output, wantOutput string
		sameChunk                              bool
	}{
		{"standard", "response.completed", "response.completed", "[]", restored, false},
		{"mixed", "response.completed", "response.done", "[]", restored, false},
		{"done in first chunk", "response.done", "response.done", "[]", restored, true},
		{"data only", "", "response.done", "[]", restored, false},
		{"authoritative output", "response.completed", "response.done", authoritative, authoritative, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			terminal := func(output string) string {
				header := ""
				if tc.header != "" {
					header = "event: " + tc.header + "\nid: 42\n"
				}
				return header + fmt.Sprintf(`data: {"type":%q,"sequence_number":2,"response":{"id":"resp_1","status":"completed","output":%s}}`, tc.kind, output) + "\n\n"
			}
			// 上游刻意保持打开。只有成功交付终帧，处理器才能在请求超时前主动结束。
			chunks := make(chan coreexecutor.StreamChunk, 2)
			defer close(chunks)
			if tc.sameChunk {
				chunks <- coreexecutor.StreamChunk{Payload: []byte(responsesDoneToolFrame + terminal(tc.output) + terminal(tc.output))}
			} else {
				chunks <- coreexecutor.StreamChunk{Payload: []byte(responsesDoneToolFrame)}
				chunks <- coreexecutor.StreamChunk{Payload: []byte(terminal(tc.output))}
			}
			var producer context.Context
			base := handlers.NewBaseAPIHandlers(&sdkconfig.SDKConfig{}, nil)
			base.SetModelRouterHost(&pluginDeliveryRouterExecutorHost{
				pluginID: "test-responses-done",
				streamFunc: func(ctx context.Context, _ string, _ coreexecutor.Request, _ coreexecutor.Options) (*coreexecutor.StreamResult, error) {
					producer = ctx
					return &coreexecutor.StreamResult{Chunks: chunks}, nil
				},
			})
			router := gin.New()
			router.POST("/v1/responses", NewOpenAIResponsesAPIHandler(base).Responses)
			ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
			defer cancel()
			req := httptest.NewRequestWithContext(ctx, http.MethodPost, "/v1/responses", strings.NewReader(`{"model":"fixture","stream":true,"input":"hi"}`))
			req.Header.Set("Content-Type", "application/json")
			rec := httptest.NewRecorder()
			router.ServeHTTP(rec, req)

			if ctx.Err() != nil || producer == nil || producer.Err() == nil {
				t.Errorf("stream did not cancel the producer before the request deadline")
			} else if err, tracked := usage.WaitStreamDelivery(producer); !tracked || err != nil {
				t.Errorf("delivery acknowledgment: tracked=%v err=%v", tracked, err)
			}
			if want := responsesDoneToolFrame + terminal(tc.wantOutput); rec.Code != http.StatusOK || rec.Body.String() != want {
				t.Fatalf("HTTP %d, SSE = %q, want %q", rec.Code, rec.Body.String(), want)
			}
		})
	}
}

func TestResponsesSSEDoneRequiresCompletedStatus(t *testing.T) {
	for _, tc := range []struct {
		name, header, payload, wantTerminal string
	}{
		{"missing status", "response.completed", `{"type":"response.done","response":{"output":[]}}`, "response.done"},
		{"interrupted", "response.completed", `{"type":"response.done","response":{"status":"incomplete","incomplete_details":{"reason":"interrupted"},"output":[]}}`, "response.done"},
		{"failed", "response.done", `{"type":"response.done","response":{"status":"failed","output":[]}}`, "response.done"},
		{"cancelled", "response.done", `{"type":"response.done","response":{"status":"cancelled","output":[]}}`, "response.done"},
		{"error header", "response.failed", `{"type":"response.done","response":{"status":"completed","output":[]}}`, "error"},
		{"error payload", "response.completed", `{"type":"response.done","response":{"status":"completed","error":{"message":"failed"},"output":[]}}`, "error"},
		{"non-terminal payload", "response.done", `{"type":"response.in_progress","response":{"status":"completed","output":[]}}`, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var out bytes.Buffer
			f := &responsesSSEFramer{}
			f.WriteChunk(&out, []byte(responsesDoneToolFrame))
			out.Reset()
			f.WriteChunk(&out, []byte("event: "+tc.header+"\ndata: "+tc.payload+"\n\n"))
			wantError := tc.wantTerminal == "error"
			if f.terminalEvent != tc.wantTerminal || (f.terminalError != nil) != wantError {
				t.Fatalf("unexpected terminal event %q, error %v", f.terminalEvent, f.terminalError)
			}
			data, ok := responsesSSEDataPayload(out.Bytes())
			if !ok || (!wantError && string(data) != tc.payload) {
				t.Fatalf("unexpected payload: %s", data)
			}
		})
	}
}
