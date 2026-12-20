package executor

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"github.com/MoeForge/moego/ojson"
	"github.com/gorilla/websocket"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/registry"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/runtime/executor/helps"
	auth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/diagnostics"
	core "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/usage"
	translator "github.com/router-for-me/CLIProxyAPI/v8/sdk/translator"
)

func TestCodexDuplexLaterCredentialFailure(t *testing.T) {
	for _, kind := range []string{"error", "response.failed"} {
		for _, status := range []int{401, 403, 429} {
			for _, scenario := range []string{"idle", "queued", "multiple", "inference", "compaction"} {
				t.Run(fmt.Sprintf("%s/%d/%s", kind, status, scenario), func(t *testing.T) {
					queued := scenario == "queued"
					followup := scenario == "inference" || scenario == "compaction"
					pendingCount := 1
					switch scenario {
					case "idle":
						pendingCount = 0
					case "multiple":
						pendingCount = 2
					}
					var attempts atomic.Int32
					done := make(chan struct{})
					upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
						defer close(done)
						attempts.Add(1)
						c, err := (&websocket.Upgrader{}).Upgrade(w, r, nil)
						if err != nil {
							t.Error(err)
							return
						}
						defer func() { _ = c.Close() }()
						_ = c.SetReadDeadline(time.Now().Add(8 * time.Second))
						if _, _, err = c.ReadMessage(); err != nil {
							t.Error(err)
							return
						}
						write := func(p string) {
							if e := c.WriteMessage(websocket.TextMessage, []byte(p)); e != nil {
								t.Error(e)
							}
						}
						write(`{"type":"response.created","response":{"id":"started","output":[]}}`)
						if !queued {
							write(`{"type":"response.completed","response":{"id":"started","output":[]}}`)
						}
						for range pendingCount {
							if _, _, err = c.ReadMessage(); err != nil {
								t.Error(err)
								return
							}
						}
						errorType := "authentication_error"
						if status == 403 {
							errorType = "permission_error"
						}
						if status == 429 {
							errorType = "usage_limit_reached"
						}
						errorBody := fmt.Sprintf(`{"type":%q,"status":%d,"message":"credential rejected","resets_in_seconds":3600}`, errorType, status)
						if kind == "error" {
							write(fmt.Sprintf(`{"type":"error","status":%d,"headers":{"X-Request-Id":"later-rejection"},"error":%s}`, status, errorBody))
						} else if followup {
							write(fmt.Sprintf(`{"type":"response.failed","response":{"id":"rejected","error":%s,"usage":{"input_tokens":3,"output_tokens":1,"total_tokens":4}}}`, errorBody))
						} else {
							write(fmt.Sprintf(`{"type":"response.failed","response":{"id":"started","error":%s}}`, errorBody))
						}
						// The proxy must terminate this still-open socket on its own.
						_, _, _ = c.ReadMessage()
					}))
					defer upstream.Close()
					ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
					defer cancel()
					input := make(chan core.WebsocketInput, 2)
					ctx = core.WithWebsocketInput(core.WithDownstreamWebsocket(ctx), input)
					ctx = helps.WithInboundExecution(ctx, true, true, "", nil, nil)
					records := make(chan usage.Record, 8)
					ctx = helps.WithExecutionUsageSink(ctx, func(record usage.Record) { records <- record })
					diagnosticStore := diagnostics.NewStore()
					ctx = diagnosticStore.Begin(ctx, "request", "caller", "session", "later-credential-model", "codex", []byte(`{}`))
					cfg := &config.Config{}
					cfg.Codex.ResponseSteering = true
					cfg.CodexResponseSteering = true
					executor := NewCodexWebsocketsExecutor(cfg)
					executor.store = &codexWebsocketSessionStore{sessions: make(map[string]*codexWebsocketSession)}
					manager := auth.NewManager(nil, &auth.FillFirstSelector{}, nil)
					manager.SetConfig(cfg)
					manager.SetRetryConfig(3, 30*time.Second, 0)
					manager.RegisterExecutor(executor)
					model := "later-credential-model"
					bad := &auth.Auth{ID: t.Name() + "-bad", Provider: "codex", Status: auth.StatusActive, Attributes: map[string]string{"api_key": "test", "base_url": upstream.URL, "websockets": "true", "priority": "4"}}
					good := &auth.Auth{ID: t.Name() + "-good", Provider: "codex", Status: auth.StatusActive, Attributes: map[string]string{"api_key": "unused", "base_url": upstream.URL, "websockets": "true", "priority": "3"}}
					for _, candidate := range []*auth.Auth{bad, good} {
						registry.GetGlobalRegistry().RegisterClient(candidate.ID, "codex", []*registry.ModelInfo{{ID: model}})
						t.Cleanup(func() { registry.GetGlobalRegistry().UnregisterClient(candidate.ID) })
						if _, err := manager.Register(ctx, candidate); err != nil {
							t.Fatal(err)
						}
					}
					req := core.Request{Model: model, Payload: []byte(`{"model":"later-credential-model","input":[]}`)}
					opts := core.Options{SourceFormat: translator.FromString("codex"), Metadata: map[string]any{core.ExecutionSessionMetadataKey: t.Name()}}
					before := time.Now()
					result, err := manager.ExecuteStream(ctx, []string{"codex"}, req, opts)
					if err != nil {
						t.Fatal(err)
					}
					payloadSeen, terminalSeen := false, false
					for chunk := range result.Chunks {
						if chunk.Err != nil {
							terminalSeen = true
							var coded interface{ StatusCode() int }
							if !errors.As(chunk.Err, &coded) || coded.StatusCode() != status {
								t.Errorf("terminal classification lost: %v", chunk.Err)
							}
							var scoped interface{ IsRequestScoped() bool }
							if errors.As(chunk.Err, &scoped) && scoped.IsRequestScoped() {
								t.Error("credential failure became request-scoped")
							}
							if !payloadSeen {
								t.Error("original failure not forwarded before terminal error")
							}
							continue
						}
						event := ojson.GetBytes(chunk.Payload, "type").String()
						if (queued && event == "response.created") || (!queued && event == "response.completed") {
							next := `{"type":"response.create","input":[]}`
							if scenario == "compaction" {
								next = `{"type":"response.create","input":[{"role":"user","content":"history"},{"type":"compaction_trigger"}]}`
							}
							for range pendingCount {
								input <- core.WebsocketInput{Payload: []byte(next)}
							}
						}
						if event == kind {
							payloadSeen = true
						}
					}
					if !payloadSeen || !terminalSeen {
						t.Errorf("failure payload=%t terminal=%t", payloadSeen, terminalSeen)
					}
					trace, _ := diagnosticStore.Get(diagnostics.FromContext(ctx).ID())
					wantAttempts := 1 + pendingCount
					wantOutcome := "completed"
					if queued {
						wantOutcome = "started"
						if kind == "response.failed" {
							wantOutcome = "upstream_error"
						}
					}
					if followup {
						if len(records) != 2 {
							t.Fatalf("published %d usage records for two dispatched requests", len(records))
						}
						first, rejected := <-records, <-records
						if first.Failed || first.RequestID == rejected.RequestID || !rejected.Failed ||
							rejected.Fail.StatusCode != status || rejected.AuthID != bad.ID || rejected.Size.UpstreamResponseBytes == 0 {
							t.Errorf("incorrect follow-up attribution: first failed=%t, rejection failed=%t status=%d bytes=%d", first.Failed, rejected.Failed, rejected.Fail.StatusCode, rejected.Size.UpstreamResponseBytes)
						}
						execution := rejected.Execution
						if execution == nil || execution.RequestKind != scenario || execution.InferenceRequests == nil ||
							*execution.InferenceRequests != 1 || (scenario == "compaction" && execution.CompactionMode != "native") {
							t.Error("missing or incorrect follow-up execution")
						}
						wantTokens := int64(0)
						if kind == "response.failed" {
							wantTokens = 4
						}
						if rejected.Detail.TotalTokens != wantTokens {
							t.Errorf("rejected request reported %d tokens, want %d", rejected.Detail.TotalTokens, wantTokens)
						}
					} else if len(records) != 1 {
						t.Errorf("unexpected usage count for %s: %d", scenario, len(records))
					}
					if len(trace.Attempts) != wantAttempts || trace.Attempts[0].Outcome != wantOutcome || trace.Attempts[0].ResponseID != "started" {
						t.Fatalf("credential failure changed the wrong attempt: %+v", trace.Attempts)
					}
					if queued || scenario == "multiple" {
						for _, attempt := range trace.Attempts[1:] {
							if attempt.Outcome != "started" {
								t.Error("credential failure was assigned to a queued create without evidence")
							}
						}
					}
					if followup && trace.Attempts[1].Outcome != "upstream_error" {
						t.Error("follow-up diagnostic did not receive rejection")
					}
					if !followup && wantOutcome != "upstream_error" {
						connectionError := false
						for _, event := range trace.Events {
							if event.Method == "websocket_connection" && event.Reason == "credential_rejected" && event.ExecutionID == "" {
								connectionError = true
							}
						}
						if !connectionError {
							t.Error("unassigned credential failure lost its connection evidence")
						}
					}
					current, _ := manager.GetByID(bad.ID)
					state := current.ModelStates[model]
					if state == nil || state.LastError == nil || state.LastError.HTTPStatus != status || !state.Unavailable {
						t.Errorf("account failure not recorded: %+v", state)
					}
					if status == 429 && (current.Quota.Reason != "credential_quota" || current.Quota.NextRecoverAt.Before(before.Add(time.Hour))) {
						t.Errorf("quota scope or retry delay lost: %+v", current.Quota)
					}
					healthy, _ := manager.GetByID(good.ID)
					if healthy.Unavailable || healthy.LastError != nil {
						t.Error("unrelated healthy account changed")
					}
					select {
					case <-done:
					case <-time.After(3 * time.Second):
						t.Fatal("socket cleanup stalled")
					}
					if attempts.Load() != 1 {
						t.Fatalf("started response replayed across %d attempts", attempts.Load())
					}
				})
			}
		}
	}
}
