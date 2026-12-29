package openai

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"testing/iotest"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/registry"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/runtime/executor"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/api/handlers"
	coreauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	sdkconfig "github.com/router-for-me/CLIProxyAPI/v8/sdk/config"
)

type codexSSETransport struct{ body io.Reader }

func (rt codexSSETransport) RoundTripperFor(*coreauth.Auth) http.RoundTripper { return rt }
func (rt codexSSETransport) RoundTrip(r *http.Request) (*http.Response, error) {
	return &http.Response{Request: r, StatusCode: http.StatusOK, Header: http.Header{"Content-Type": {"text/event-stream"}}, Body: io.NopCloser(rt.body)}, nil
}

type codexSSERecorder struct {
	*httptest.ResponseRecorder
	flushed chan struct{}
}

func (w *codexSSERecorder) Flush() {
	w.ResponseRecorder.Flush()
	select {
	case w.flushed <- struct{}{}:
	default:
	}
}

func TestResponsesCodexNonterminalEventFields(t *testing.T) {
	gin.SetMode(gin.TestMode)
	const delta = `data: {"type":"response.output_text.delta","delta":"visible"}`
	const event = "event: response.output_text.delta"
	const hidden = `data: {"marker":"private-fixture"}`
	const done = "event: response.completed\n" + `data: {"type":"response.completed","response":{"id":"actual","status":"completed","output":[]}}` + "\n\n"
	for _, tc := range []struct {
		name, fields, sep string
		filter, bootstrap bool
	}{
		{"event_first", event + "\n" + delta, "\n", false, false},
		{"event_last", delta + "\n" + event, "\n", false, false},
		{"last_wins", "event: response.metadata\n" + delta + "\nid: 7\n: ping\n" + event, "\r\n", false, true},
		{"private_last", hidden + "\nevent: response.metadata", "\n", true, false},
		{"private_overrides", event + "\n" + hidden + "\nevent: response.metadata", "\r", true, true},
		{"private_multiline", "data: {\"marker\":\ndata: \"private-fixture\"}\nevent: response.metadata", "\r\n", true, true},
		{"clear_private", "event: response.metadata\n" + delta + "\nevent", "\n", false, true},
		{"empty_data", delta + "\ndata:\n" + event, "\r\n", false, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			const model = "test-native-responses-sse"
			auth := &coreauth.Auth{ID: t.Name(), Provider: "codex", Status: coreauth.StatusActive}
			m := coreauth.NewManager(nil, nil, nil)
			cfg := &config.Config{}
			cfg.Codex.StreamBootstrapBuffering = tc.bootstrap
			m.RegisterExecutor(executor.NewCodexExecutor(cfg))
			ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
			defer cancel()
			w := &codexSSERecorder{ResponseRecorder: httptest.NewRecorder(), flushed: make(chan struct{}, 1)}
			// 逐字节读取。公开事件的空行到达后，必须先交付该事件，生产端才发送终帧。
			tail, producer := io.Pipe()
			defer tail.Close()
			go func() {
				defer producer.Close()
				if !tc.filter {
					select {
					case <-w.flushed:
					case <-ctx.Done():
						return
					}
				}
				_, _ = io.WriteString(producer, done)
			}()
			first := strings.ReplaceAll(tc.fields+"\n\n", "\n", tc.sep)
			body := io.MultiReader(strings.NewReader(first), tail)
			m.SetRoundTripperProvider(codexSSETransport{body: iotest.OneByteReader(body)})
			if _, err := m.Register(t.Context(), auth); err != nil {
				t.Fatal(err)
			}
			reg := registry.GetGlobalRegistry()
			reg.RegisterClient(auth.ID, auth.Provider, []*registry.ModelInfo{{ID: model}})
			defer reg.UnregisterClient(auth.ID)
			router := gin.New()
			router.POST("/v1/responses", NewOpenAIResponsesAPIHandler(handlers.NewBaseAPIHandlers(&sdkconfig.SDKConfig{}, m)).Responses)
			req := httptest.NewRequestWithContext(ctx, http.MethodPost, "/v1/responses", strings.NewReader(`{"model":"`+model+`","input":"hi","stream":true}`))
			req.Header.Set("Content-Type", "application/json")
			router.ServeHTTP(w, req)
			want := done
			if !tc.filter {
				want = tc.fields + "\n\n" + done
			}
			wire := w.Body.String()
			if ctx.Err() != nil || w.Code != http.StatusOK || (wire != want && wire != want+"\n") {
				t.Fatalf("status=%d err=%v wire=%q, want %q", w.Code, ctx.Err(), w.Body.String(), want)
			}
		})
	}
}
