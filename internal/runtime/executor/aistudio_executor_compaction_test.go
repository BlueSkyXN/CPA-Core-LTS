package executor

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/MoeForge/moego/ojson"
	"github.com/gorilla/websocket"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/runtime/executor/helps"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/wsrelay"
	auth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	x "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
	tr "github.com/router-for-me/CLIProxyAPI/v8/sdk/translator"
)

func TestAIStudioCompactionRelay(t *testing.T) {
	a := &auth.Auth{ID: "relay-test", Provider: "aistudio"}
	connected := make(chan struct{})
	relay := wsrelay.NewManager(wsrelay.Options{ProviderFactory: func(*http.Request) (string, error) { return a.ID, nil }, OnConnected: func(string) { close(connected) }})
	srv := httptest.NewServer(relay.Handler())
	defer srv.Close()
	defer relay.Stop(context.Background())
	conn, _, err := websocket.DefaultDialer.Dial("ws"+strings.TrimPrefix(srv.URL, "http")+relay.Path(), nil)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	select {
	case <-connected:
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	ex := NewAIStudioExecutor(&config.Config{}, "aistudio", relay)
	const model = "gemini-2.5-pro"
	sealed, err := helps.SealAntigravityCompaction("checkpoint", model)
	if err != nil {
		t.Fatal(err)
	}
	for _, mode := range []string{"trigger", "sse", "compact", "truncated", "count"} {
		t.Run(mode, func(t *testing.T) {
			reply := geminiSummaryReply
			switch mode {
			case "sse":
				reply = `{"response":` + reply + "}"
			case "truncated":
				reply = strings.Replace(reply, "STOP", "MAX_TOKENS", 1)
			case "count":
				reply = `{"totalTokens":51}`
			}
			done := make(chan error, 1)
			go func() {
				var msg wsrelay.Message
				if err := conn.ReadJSON(&msg); err != nil {
					done <- err
					return
				}
				body, _ := msg.Payload["body"].(string)
				if mode == "count" {
					if !strings.Contains(body, "checkpoint") || strings.Contains(body, "foreign-fixture") {
						t.Error("relay count did not expand capsule")
					}
				} else if !strings.Contains(body, "CONTEXT CHECKPOINT COMPACTION") || ojson.Get(body, "toolConfig.functionCallingConfig.mode").Str != "NONE" || !strings.Contains(body, "fixture result") {
					t.Errorf("unexpected relay body %s", body)
				}
				done <- conn.WriteJSON(wsrelay.Message{ID: msg.ID, Type: wsrelay.MessageTypeHTTPResp, Payload: map[string]any{"status": 200, "headers": map[string]any{"Content-Type": "application/json"}, "body": reply}})
			}()
			req, o := compactTestRequest(model, mode)
			switch mode {
			case "count":
				_, err := ex.CountTokens(ctx, a, compactionReplay(model, sealed), x.Options{SourceFormat: tr.FormatOpenAIResponse})
				if err != nil {
					t.Fatal(err)
				}
			case "truncated":
				o.Stream = true
				compactTestRun(t, ctx, ex, a, req, o, 502)
			default:
				checkCompactionCapsule(t, compactTestRun(t, ctx, ex, a, req, o, 200), o.Stream)
				if mode == "compact" {
					o.Stream = true
					compactTestRun(t, ctx, ex, a, req, o, 400)
				}
			}
			select {
			case err := <-done:
				if err != nil {
					t.Fatal(err)
				}
			case <-ctx.Done():
				t.Fatal(ctx.Err())
			}
		})
	}
}
