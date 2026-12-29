package pluginhost

import (
	"bytes"
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/clienterror"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/registry"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/api/handlers"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/api/handlers/openai"
	coreauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	sdkconfig "github.com/router-for-me/CLIProxyAPI/v8/sdk/config"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginapi"
	sdktranslator "github.com/router-for-me/CLIProxyAPI/v8/sdk/translator"
)

type responsesDeliveryWriter struct {
	*httptest.ResponseRecorder
	writeErr error
	cancel   context.CancelFunc
}

func (w *responsesDeliveryWriter) Write(chunk []byte) (int, error) {
	if bytes.Contains(chunk, []byte(`"id":"reply"`)) {
		if w.writeErr != nil {
			return 0, w.writeErr
		}
		if w.cancel != nil {
			w.cancel()
		}
	}
	return w.ResponseRecorder.Write(chunk)
}

func TestSelectedResponsesMultilineDeliveryUsage(t *testing.T) {
	gin.SetMode(gin.TestMode)
	const tool = `data: {"type":"response.output_item.done","output_index":0,"item":{"type":"function_call","id":"item","call_id":"call","name":"lookup","arguments":"{}","status":"completed"}}` + "\n\n"
	const body = `"response":{"id":"reply","status":"completed","output":[],"usage":{"input_tokens":15,"output_tokens":6,"total_tokens":21}}}`
	for _, tc := range []struct {
		name, fields   string
		failed, cancel bool
		writeErr       error
	}{
		{"single", `data: {"type":"response.done",`, false, false, nil},
		{"split_type", "data: {\"type\":\ndata: \"response.done\",", false, false, nil},
		{"late_type", "data: {\ndata: \"type\":\"response.done\",", false, false, nil},
		{"completed", "data: {\"type\":\ndata: \"response.completed\",", false, false, nil},
		{"event_only", "event: ignored\nevent: response.done\ndata: {\ndata: ", false, false, nil},
		{"failed_header", "event: response.failed\ndata: {\"type\":\ndata: \"response.done\",", true, false, nil},
		{"failed_body", "data: {\"type\":\ndata: \"response.failed\",", true, false, nil},
		{"cancel_partial", "data: {\"type\":\ndata: \"response.in_progress\",", true, true, nil},
		{"cancel_not_done", "event: response.completed\ndata: {\"type\":\"response.in_progress\",", true, true, nil},
		{"write_error", "data: {\"type\":\ndata: \"response.done\",", true, false, io.ErrClosedPipe},
		{"write_canceled", "data: {\"type\":\ndata: \"response.done\",", true, false, context.Canceled},
		{"write_canceled_single", "data: {\"type\":\"response.done\",", true, false, context.Canceled},
	} {
		t.Run(tc.name, func(t *testing.T) {
			provider := "test-selected-" + tc.name
			const model = "fixture-response"
			capture := newTestUsageCapturePlugin(provider)
			registerTestUsagePlugin(t, t.Name(), capture)
			// 终帧到达后保持生产端打开，区分 HTTP 成功确认后的内部取消和真实交付失败。
			in := make(chan pluginapi.ExecutorStreamChunk, 3)
			defer close(in)
			in <- pluginapi.ExecutorStreamChunk{Payload: []byte(tool)}
			in <- pluginapi.ExecutorStreamChunk{Payload: []byte(tc.fields + body + "\r")}
			in <- pluginapi.ExecutorStreamChunk{Payload: []byte("\n\r\n")}
			exec := &fakeExecutor{identifier: provider, executeStream: func(context.Context, pluginapi.ExecutorRequest) (pluginapi.ExecutorStreamResponse, error) {
				return pluginapi.ExecutorStreamResponse{Chunks: in}, nil
			}}
			formats := []sdktranslator.Format{sdktranslator.FormatOpenAIResponse}
			adapter := newCurrentExecutorAdapterForTest(New(), provider, exec, formats, formats)
			adapter.provider = provider
			manager := coreauth.NewManager(nil, nil, nil)
			manager.RegisterExecutor(adapter)
			auth := &coreauth.Auth{ID: provider + "-auth", Provider: provider, Status: coreauth.StatusActive}
			if _, err := manager.Register(t.Context(), auth); err != nil {
				t.Fatal(err)
			}
			reg := registry.GetGlobalRegistry()
			reg.RegisterClient(auth.ID, provider, []*registry.ModelInfo{{ID: model}})
			defer reg.UnregisterClient(auth.ID)
			router := gin.New()
			router.POST("/v1/responses", openai.NewOpenAIResponsesAPIHandler(handlers.NewBaseAPIHandlers(&sdkconfig.SDKConfig{}, manager)).Responses)
			ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
			defer cancel()
			w := &responsesDeliveryWriter{ResponseRecorder: httptest.NewRecorder(), writeErr: tc.writeErr}
			if tc.cancel {
				w.cancel = cancel
			}
			req := httptest.NewRequestWithContext(ctx, http.MethodPost, "/v1/responses", strings.NewReader(`{"model":"`+model+`","input":"hi","stream":true}`))
			req.Header.Set("Content-Type", "application/json")
			router.ServeHTTP(w, req)
			rec := capture.waitRecord(t, 2*time.Second)
			drainTestUsageQueue(t)
			if w.Code != http.StatusOK || ctx.Err() == context.DeadlineExceeded || len(capture.records) != 0 || rec.AuthID != auth.ID ||
				rec.Failed != tc.failed || rec.Detail.InputTokens != 15 || rec.Detail.OutputTokens != 6 || rec.Detail.TotalTokens != 21 {
				t.Fatalf("HTTP=%d ctx=%v failed=%t status=%d usage=%d/%d/%d duplicate=%d", w.Code, ctx.Err(), rec.Failed, rec.Fail.StatusCode, rec.Detail.InputTokens, rec.Detail.OutputTokens, rec.Detail.TotalTokens, len(capture.records))
			}
			if got, want := rec.Fail.StatusCode == clienterror.StatusClientClosedRequest, tc.cancel || tc.writeErr == context.Canceled; got != want {
				t.Fatalf("usage failure status=%d, want cancellation=%t", rec.Fail.StatusCode, want)
			}
			if !tc.failed && (strings.Count(w.Body.String(), `"call_id":"call"`) != 2 || strings.Count(w.Body.String(), `"id":"reply"`) != 1) {
				t.Fatalf("completion or tool output was lost or duplicated: %q", w.Body.String())
			}
			if tc.failed && !tc.cancel && tc.writeErr == nil && (!strings.Contains(w.Body.String(), "event: error\n") && !strings.Contains(w.Body.String(), "event: response.failed\n")) {
				t.Fatalf("missing terminal error: %q", w.Body.String())
			}
		})
	}
}
