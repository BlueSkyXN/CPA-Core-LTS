package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/MoeForge/moego/ojson"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginabi"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginapi"
)

type copilotLiveChunkHost struct {
	hostCaller
	visible chan struct{}
	once    sync.Once
}

func (h *copilotLiveChunkHost) Call(method string, value any) (json.RawMessage, error) {
	result, err := h.hostCaller.Call(method, value)
	if method == pluginabi.MethodHostStreamEmit && bytes.Contains(value.(pluginStreamEmitRequest).Payload, []byte("before-finish")) {
		h.once.Do(func() { close(h.visible) })
	}
	return result, err
}

func TestFusionDeliversLiveUsageAndRefreshesOnlyRejectedPhase(t *testing.T) {
	for _, broken := range []bool{false, true} {
		t.Run(fmt.Sprintf("truncated=%t", broken), func(t *testing.T) {
			var exchanges, plans, inference atomic.Int32
			release := make(chan struct{})
			var unblock sync.Once
			finish := func() { unblock.Do(func() { close(release) }) }
			r, host := copilotFixture(t, func(w http.ResponseWriter, req *http.Request) {
				switch req.URL.Path {
				case "/copilot_internal/v2/token":
					fmt.Fprintf(w, `{"token":"fixture-%d","refresh_in":1800}`, exchanges.Add(1))
				case "/models":
					fmt.Fprint(w, `{"data":[{"id":"gpt-4.1","supported_endpoints":["/chat/completions"]}]}`)
				case "/meta":
					fmt.Fprint(w, `{"auto":{"tiers":[{"id":"balance","enabled":true}]}}`)
				case "/copilot_internal/user":
					fmt.Fprint(w, `{"copilot_plan":"individual"}`)
				case "/auto":
					plans.Add(1)
					fmt.Fprintf(w, `{"selected_model":{"id":"gpt-4.1","supported_endpoints":["/chat/completions"],"capabilities":{"type":"chat"}},"session_token":"fixture-plan","expires_at":%d}`, time.Now().Add(time.Hour).Unix())
				case "/chat/completions":
					inference.Add(1)
					if req.Header.Get("Authorization") != "Bearer fixture-2" {
						w.WriteHeader(http.StatusUnauthorized)
						return
					}
					w.Header().Set("Content-Type", "text/event-stream")
					fmt.Fprint(w, "data: "+`{"choices":[],"usage":{"prompt_tokens":3,"completion_tokens":1,"total_tokens":4}}`+"\n\ndata: "+`{"choices":[{"index":0,"delta":{"content":"before-finish"},"finish_reason":null}]}`+"\n\n")
					w.(http.Flusher).Flush()
					<-release
					if !broken {
						fmt.Fprint(w, "data: "+`{"choices":[{"index":0,"delta":{},"finish_reason":"stop"}]}`+"\n\ndata: "+`{"choices":[],"usage":{"prompt_tokens":3,"completion_tokens":2,"total_tokens":5}}`+"\n\ndata: [DONE]\n\n")
					}
				default:
					http.NotFound(w, req)
				}
			})
			defer finish()
			observe := &copilotLiveChunkHost{hostCaller: host, visible: make(chan struct{})}
			r.caller = observe
			req := copilotReq("fusion-live", true)
			req.Model = "copilot/fusion-standard"
			req.Payload = []byte(`{"stream":true,"messages":[{"role":"user","content":"hello"}]}`)
			denied := req
			denied.Model = "copilot/fusion-max"
			if _, err := r.streamEngine(denied, denied.Model); err == nil || plans.Load() != 0 || inference.Load() != 0 {
				t.Fatalf("unavailable tier reached inference: %v", err)
			}
			if _, err := r.streamEngine(req, req.Model); err != nil {
				t.Fatal(err)
			}
			select {
			case <-observe.visible:
			case <-time.After(3 * time.Second):
				t.Fatal("live output blocked by an intermediate usage frame")
			}
			finish()
			end := waitCopilotClose(t, host)
			if exchanges.Load() != 2 || plans.Load() != 1 || inference.Load() != 2 {
				t.Fatalf("exchanges=%d plans=%d inference=%d", exchanges.Load(), plans.Load(), inference.Load())
			}
			if broken {
				if end.ErrorDetail == nil || end.ErrorDetail.PartialUsage == nil || end.ErrorDetail.PartialUsage.TotalTokens == nil || *end.ErrorDetail.PartialUsage.TotalTokens != 4 {
					t.Fatalf("missing partial usage on truncated stream: %+v", end)
				}
				return
			}
			if end.Error != "" {
				t.Fatal(end.Error)
			}
			host.mu.Lock()
			defer host.mu.Unlock()
			var total int64
			for _, frame := range host.emitted {
				data := strings.TrimSpace(strings.TrimPrefix(string(frame), "data:"))
				if v := ojson.Get(data, "usage.total_tokens"); v.Exists() {
					total = v.Int()
				}
			}
			if total != 5 {
				t.Fatalf("last published usage=%d, want 5", total)
			}
		})
	}
}

func TestFusionSessionCloseAndReload(t *testing.T) {
	r := newPluginRuntime(nil)
	a := executionIdentity{authID: "a", key: "a/session", executionSessionID: "session", callerScope: "caller", workspaceIdentity: "w"}
	b := a
	b.authID = "b"
	b.key = "b/session"
	other := a
	other.authID = "c"
	other.key = "c/session"
	other.workspaceIdentity = "other"
	ownerA, ownerB, separate := r.engineOwnerLocked(a), r.engineOwnerLocked(b), r.engineOwnerLocked(other)
	if ownerA == ownerB || separate == ownerA {
		t.Fatal("credentials or workspaces share a replay identity")
	}
	r.closeNative(pluginapi.CloseExecutionSessionRequest{Scope: pluginapi.ExecutionSessionCloseScopeAuth, AuthID: "a"})
	if r.engineOwnerLocked(a) == ownerA || r.engineOwnerLocked(b) != ownerB || r.engineOwnerLocked(other) != separate {
		t.Fatal("auth close affected another credential or retained its old identity")
	}
	if err := r.configure(nil); err != nil {
		t.Fatal(err)
	}
	if r.engineOwnerLocked(other) == separate {
		t.Fatal("reload retained an old replay identity")
	}
}

func TestCopilotPluginResponsesContinuationOwnership(t *testing.T) {
	for _, model := range []string{"copilot/fusion-standard", "grok-4.7"} {
		t.Run(model, func(t *testing.T) {
			var inference atomic.Int32
			r, _ := copilotFixture(t, func(w http.ResponseWriter, req *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				switch req.URL.Path {
				case "/copilot_internal/v2/token":
					copilotTokenFixture(w)
				case "/models":
					fmt.Fprint(w, `{"data":[{"id":"grok-4.7","supported_endpoints":["/responses"],"capabilities":{"type":"chat"}}]}`)
				case "/meta":
					fmt.Fprint(w, `{"auto":{"tiers":[{"id":"balance","enabled":true}]}}`)
				case "/copilot_internal/user":
					fmt.Fprint(w, `{"copilot_plan":"individual"}`)
				case "/auto":
					fmt.Fprintf(w, `{"selected_model":{"id":"grok-4.7","supported_endpoints":["/responses"],"capabilities":{"type":"chat"}},"session_token":"test-plan","expires_at":%d}`, time.Now().Add(time.Hour).Unix())
				case "/responses":
					inference.Add(1)
					fmt.Fprint(w, `{"id":"resp_owned","object":"response","status":"completed","model":"grok-4.7","output":[{"id":"msg_owned","type":"message","role":"assistant","content":[{"type":"output_text","text":"ok"}]}],"usage":{"input_tokens":3,"output_tokens":2,"total_tokens":5}}`)
				default:
					http.NotFound(w, req)
				}
			})
			first := copilotReq("first", false)
			first.Model, first.Format, first.SourceFormat = model, "openai-response", "openai-response"
			first.Headers = http.Header{"Session-Id": []string{"same-session"}}
			first.Payload = []byte(`{"input":"first turn"}`)
			response, err := r.executeEngine(first, model)
			if err != nil {
				t.Fatal(err)
			}
			id := ojson.GetBytes(response.Payload, "id").String()
			if id == "" {
				t.Fatal("missing public response ID")
			}
			next := first
			next.RequestID = "next"
			next.Payload, _ = json.Marshal(map[string]any{"previous_response_id": id, "input": "next turn"})
			other := next
			other.AuthID = "second-account"
			other.AuthIndex = "second-index"
			if _, err := r.executeEngine(other, model); err == nil || inference.Load() != 1 {
				t.Fatalf("foreign response reached inference: %v", err)
			}
			if _, err := r.executeEngine(next, model); err != nil || inference.Load() != 2 {
				t.Fatalf("owner could not continue: %v", err)
			}
			r.closeNative(pluginapi.CloseExecutionSessionRequest{Scope: pluginapi.ExecutionSessionCloseScopeSession, ExecutionSessionID: first.ExecutionSessionID, CallerScope: first.CallerScope})
			if _, err := r.executeEngine(next, model); err == nil || inference.Load() != 2 {
				t.Fatalf("closed session continued: %v", err)
			}
		})
	}
}

func TestFusionPlanCredentialLogRedaction(t *testing.T) {
	endpoints := pluginRegistration().Metadata.SensitiveEndpoints
	for _, path := range []string{"/auto", "/model/fusion"} {
		if !slices.Contains(endpoints, pluginapi.SensitiveEndpoint{Method: http.MethodPost, PathSuffix: path}) {
			t.Fatalf("missing credential log redaction for %s", path)
		}
	}
}
