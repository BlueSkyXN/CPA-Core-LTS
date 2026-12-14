package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/MoeForge/moego/ojson"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/auth/copilot"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/kvstore"
	runtimeexecutor "github.com/router-for-me/CLIProxyAPI/v8/internal/runtime/executor"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/runtime/executor/helps"
	x "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginabi"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginapi"
)

type sharedHomeKVBackend struct {
	mu          sync.Mutex
	store       kvstore.KVClient
	unavailable bool
	writes      []string
	casConflict atomic.Int32
}

func newSharedHomeKVBackend(t *testing.T) *sharedHomeKVBackend {
	t.Helper()
	bolt, err := kvstore.OpenBoltStore(filepath.Join(t.TempDir(), "shared-home-kv.db"))
	if err != nil {
		t.Fatalf("OpenBoltStore: %v", err)
	}
	t.Cleanup(func() { _ = bolt.Close() })
	return &sharedHomeKVBackend{store: bolt}
}

func (b *sharedHomeKVBackend) setUnavailable(v bool) {
	b.mu.Lock()
	b.unavailable = v
	b.mu.Unlock()
}

func (b *sharedHomeKVBackend) recordedWrites() []string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return append([]string(nil), b.writes...)
}

func (b *sharedHomeKVBackend) handleRPC(rawPayload any) (json.RawMessage, error) {
	req, ok := rawPayload.(pluginapi.CopilotKVRequest)
	if !ok {
		return nil, fmt.Errorf("unexpected CopilotKVRequest payload %T", rawPayload)
	}
	if req.HostCallbackID != "fixture-callback" {
		return nil, fmt.Errorf("missing callback ownership")
	}
	if !strings.HasPrefix(req.Key, "copilot:fusion:v1:") {
		return nil, fmt.Errorf("forbidden key prefix %q", req.Key)
	}
	b.mu.Lock()
	unavail := b.unavailable
	b.mu.Unlock()
	if unavail {
		return json.Marshal(pluginapi.CopilotKVResponse{Active: true, Unavailable: true})
	}
	ctx := context.Background()
	switch req.Op {
	case pluginapi.CopilotKVOpGet:
		val, found, err := b.store.KVGet(ctx, req.Key)
		if err != nil {
			return json.Marshal(pluginapi.CopilotKVResponse{Active: true, Unavailable: true})
		}
		return json.Marshal(pluginapi.CopilotKVResponse{Active: true, Value: val, Found: found})
	case pluginapi.CopilotKVOpSet:
		if req.PXMs <= 0 {
			return nil, fmt.Errorf("missing TTL on set")
		}
		b.mu.Lock()
		b.writes = append(b.writes, req.Key)
		b.mu.Unlock()
		ok, err := b.store.KVSet(ctx, req.Key, req.Value, kvstore.KVSetOptions{NX: req.NX, PX: time.Duration(req.PXMs) * time.Millisecond})
		if err != nil {
			return json.Marshal(pluginapi.CopilotKVResponse{Active: true, Unavailable: true})
		}
		return json.Marshal(pluginapi.CopilotKVResponse{Active: true, OK: ok})
	case pluginapi.CopilotKVOpCAS:
		if req.TTLMs <= 0 {
			return nil, fmt.Errorf("missing TTL on cas")
		}
		b.mu.Lock()
		b.writes = append(b.writes, req.Key)
		b.mu.Unlock()
		ok, err := b.store.KVCompareAndSwap(ctx, req.Key, req.Expected, req.ExpectedExists, req.Value, time.Duration(req.TTLMs)*time.Millisecond)
		if err != nil {
			return json.Marshal(pluginapi.CopilotKVResponse{Active: true, Unavailable: true})
		}
		if !ok {
			b.casConflict.Add(1)
		}
		return json.Marshal(pluginapi.CopilotKVResponse{Active: true, OK: ok})
	default:
		return nil, fmt.Errorf("unsupported op %q", req.Op)
	}
}

type homeCopilotHost struct {
	*copilotFixtureHost
	kv                 *sharedHomeKVBackend
	upstreamURL        string
	onTerminalEmitHook func(payload []byte)
}

func (h *homeCopilotHost) Call(method string, payload any) (json.RawMessage, error) {
	switch method {
	case pluginabi.MethodHostCopilotKV:
		return h.kv.handleRPC(payload)
	case pluginabi.MethodHostHTTPDo, pluginabi.MethodHostHTTPDoStream:
		req := payload.(hostHTTPRequest)
		// Rewrite trusted Home Copilot origin to local httptest.Server while keeping exact path & headers.
		req.URL = strings.Replace(req.URL, sharedCopilotOrigin, h.upstreamURL, 1)
		return h.copilotFixtureHost.Call(method, req)
	case pluginabi.MethodHostStreamEmit:
		if h.onTerminalEmitHook != nil {
			h.onTerminalEmitHook(payload.(pluginStreamEmitRequest).Payload)
		}
		return h.copilotFixtureHost.Call(method, payload)
	default:
		return h.copilotFixtureHost.Call(method, payload)
	}
}

func newHomePluginInstance(t *testing.T, serverURL string, kv *sharedHomeKVBackend) (*pluginRuntime, *homeCopilotHost) {
	t.Helper()
	baseHost := &copilotFixtureHost{
		client:      &http.Client{Timeout: 5 * time.Second},
		streams:     make(map[string]io.ReadCloser),
		closeCounts: make(map[string]int),
		closed:      make(chan pluginStreamCloseRequest, 10),
	}
	host := &homeCopilotHost{copilotFixtureHost: baseHost, kv: kv, upstreamURL: serverURL}
	r := newPluginRuntime(host)
	r.config.GitHubEndpoint = serverURL
	r.config.GitHubAPIEndpoint = serverURL
	r.config.CopilotAPIEndpoint = serverURL
	t.Cleanup(func() { r.shutdown() })
	return r, host
}

func homeCatalogSnapshot(t *testing.T, authID, model string, now time.Time) json.RawMessage {
	t.Helper()
	var meta copilot.AutoMetadata
	if err := json.Unmarshal([]byte(`{"enabled":true,"tiers":[{"id":"balance","enabled":true},{"id":"hydrafusion","enabled":true}]}`), &meta); err != nil {
		t.Fatalf("unmarshal auto metadata: %v", err)
	}
	cat := copilot.NewCatalog([]copilot.Model{
		{ID: "gpt-4.1", Endpoints: []string{copilot.Chat}},
		{ID: "grok-4.7", Endpoints: []string{copilot.Responses}},
	}, now).WithAuto(meta)
	snap := cat.SnapshotForDispatch(authID, sharedCopilotOrigin, model, now)
	if snap == nil {
		t.Fatalf("SnapshotForDispatch returned nil for %s", model)
	}
	raw, err := json.Marshal(snap)
	if err != nil {
		t.Fatalf("marshal snapshot: %v", err)
	}
	return raw
}

func homeFusionReq(id, authID, caller, workspace, session, model, format string, stream bool, credVersion uint64, snap json.RawMessage, payload []byte) rpcExecutorRequest {
	return rpcExecutorRequest{
		HostCallbackID: "fixture-callback",
		StreamID:       "downstream-" + id,
		ExecutorRequest: pluginapi.ExecutorRequest{
			RequestID:          id,
			ExecutionSessionID: session,
			CallerScope:        caller,
			WorkspaceIdentity:  workspace,
			AuthID:             authID,
			AuthIndex:          authID + "-idx",
			Model:              model,
			Format:             format,
			SourceFormat:       format,
			Stream:             stream,
			Payload:            payload,
			OriginalRequest:    payload,
			AuthMetadata:       map[string]any{"access_token": "home-access-" + authID},
			Copilot: &pluginapi.CopilotExecutionContext{
				Home:              true,
				BaseURL:           sharedCopilotOrigin,
				Catalog:           snap,
				SessionID:         session,
				RegistrationEpoch: 1,
				CredentialVersion: credVersion,
			},
		},
	}
}

func TestCopilotFusionHomeKVCrossInstanceToolAndResponsesContinuation(t *testing.T) {
	kv := newSharedHomeKVBackend(t)
	now := time.Now()
	var clockMu sync.Mutex
	clock := func() time.Time {
		clockMu.Lock()
		defer clockMu.Unlock()
		return now
	}
	advanceClock := func(d time.Duration) {
		clockMu.Lock()
		now = now.Add(d)
		clockMu.Unlock()
	}

	var autoSelects, chatCalls, responsesCalls atomic.Int32
	var seenSessionTokens []string
	var tokMu sync.Mutex

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		switch req.URL.Path {
		case "/auto":
			n := autoSelects.Add(1)
			w.Header().Set("Content-Type", "application/json")
			if req.Header.Get("X-Test-Responses") == "1" || strings.Contains(req.Header.Get("User-Agent"), "responses") {
				// handled by body check below
			}
			var body map[string]any
			_ = json.NewDecoder(req.Body).Decode(&body)
			prompt, _ := body["prompt"].(string)
			selected := `{"id":"gpt-4.1","supported_endpoints":["/chat/completions"],"capabilities":{"type":"chat"}}`
			if strings.Contains(prompt, "responses-turn") {
				selected = `{"id":"grok-4.7","supported_endpoints":["/responses"],"capabilities":{"type":"chat"}}`
			}
			fmt.Fprintf(w, `{"selected_model":%s,"session_token":"home-session-tok-%d","expires_at":%d}`,
				selected, n, clock().Add(2*time.Minute).Unix())
		case "/chat/completions":
			callNum := chatCalls.Add(1)
			tokMu.Lock()
			seenSessionTokens = append(seenSessionTokens, req.Header.Get("Copilot-Session-Token"))
			tokMu.Unlock()
			var body map[string]any
			_ = json.NewDecoder(req.Body).Decode(&body)
			stream, _ := body["stream"].(bool)
			if stream {
				w.Header().Set("Content-Type", "text/event-stream")
				if callNum == 1 {
					fmt.Fprint(w,
						"data: "+`{"id":"chatcmpl-1","object":"chat.completion.chunk","choices":[{"index":0,"delta":{"role":"assistant","tool_calls":[{"index":0,"id":"call_home_1","type":"function","function":{"name":"lookup","arguments":"{\"q\":\"ok\"}"}}]},"finish_reason":null}]}`+"\n\n"+
							"data: "+`{"id":"chatcmpl-1","object":"chat.completion.chunk","choices":[{"index":0,"delta":{},"finish_reason":"tool_calls"}],"usage":{"prompt_tokens":10,"completion_tokens":5,"total_tokens":15}}`+"\n\n"+
							"data: [DONE]\n\n")
					return
				}
				fmt.Fprint(w,
					"data: "+`{"id":"chatcmpl-2","object":"chat.completion.chunk","choices":[{"index":0,"delta":{"role":"assistant","content":"continued on instance B"},"finish_reason":null}]}`+"\n\n"+
						"data: "+`{"id":"chatcmpl-2","object":"chat.completion.chunk","choices":[{"index":0,"delta":{},"finish_reason":"stop"}],"usage":{"prompt_tokens":12,"completion_tokens":6,"total_tokens":18}}`+"\n\n"+
						"data: [DONE]\n\n")
				return
			}
			w.Header().Set("Content-Type", "application/json")
			fmt.Fprint(w, `{"id":"chatcmpl-nonstream","object":"chat.completion","choices":[{"index":0,"message":{"role":"assistant","content":"continued nonstream"},"finish_reason":"stop"}],"usage":{"prompt_tokens":12,"completion_tokens":6,"total_tokens":18}}`)
		case "/responses":
			n := responsesCalls.Add(1)
			w.Header().Set("Content-Type", "application/json")
			if n == 1 {
				fmt.Fprint(w, `{"id":"resp_home_1","object":"response","status":"completed","model":"grok-4.7","output":[{"id":"msg_home_1","type":"message","role":"assistant","content":[{"type":"output_text","text":"first responses reply"}]}],"usage":{"input_tokens":5,"output_tokens":4,"total_tokens":9}}`)
				return
			}
			fmt.Fprint(w, `{"id":"resp_home_2","object":"response","status":"completed","model":"grok-4.7","output":[{"id":"msg_home_2","type":"message","role":"assistant","content":[{"type":"output_text","text":"second responses reply on B"}]}],"usage":{"input_tokens":8,"output_tokens":5,"total_tokens":13}}`)
		default:
			http.NotFound(w, req)
		}
	}))
	t.Cleanup(server.Close)

	// Two completely independent plugin instances sharing ONLY Home KV (zero shared memory).
	instanceA, hostA := newHomePluginInstance(t, server.URL, kv)
	instanceA.engine = runtimeexecutor.NewCopilotPluginExecutor().WithClock(clock)

	instanceB, _ := newHomePluginInstance(t, server.URL, kv)
	// Intentionally leave instanceB.engine == nil initially to verify cold Instance B startup!

	snapA := homeCatalogSnapshot(t, "home-account-a", copilot.FusionStandardModel, clock())

	// 1. Instance A runs streaming Fusion turn returning a tool call.
	// Verify binding-before-terminal-frame: plan + link MUST already be in Home KV before terminal finish_reason frame is emitted.
	var terminalSawCommittedPlan, terminalSawCommittedLink atomic.Bool
	hostA.onTerminalEmitHook = func(payload []byte) {
		if bytes.Contains(payload, []byte(`"finish_reason":"tool_calls"`)) || bytes.Contains(payload, []byte(`[DONE]`)) {
			writes := kv.recordedWrites()
			var hasPlan, hasLink bool
			for _, k := range writes {
				if strings.HasPrefix(k, "copilot:fusion:v1:plan:") {
					hasPlan = true
				}
				if strings.HasPrefix(k, "copilot:fusion:v1:link:") {
					hasLink = true
				}
			}
			terminalSawCommittedPlan.Store(hasPlan)
			terminalSawCommittedLink.Store(hasLink)
		}
	}

	turn1Payload := []byte(`{"stream":true,"messages":[{"role":"user","content":"run lookup tool"}]}`)
	turn1Req := homeFusionReq("req-a-1", "home-account-a", "caller-1", "ws-1", "sess-1", copilot.FusionStandardModel, "openai", true, 1, snapA, turn1Payload)
	if _, err := instanceA.streamEngine(turn1Req, copilot.FusionStandardModel); err != nil {
		t.Fatalf("instanceA turn1 streamEngine failed: %v", err)
	}
	closeA := waitCopilotClose(t, hostA.copilotFixtureHost)
	if closeA.Error != "" {
		t.Fatalf("instanceA turn1 stream closed with error: %+v", closeA)
	}
	if !terminalSawCommittedPlan.Load() || !terminalSawCommittedLink.Load() {
		t.Fatalf("Home KV bindings were not committed before terminal frame (plan=%v link=%v writes=%v)",
			terminalSawCommittedPlan.Load(), terminalSawCommittedLink.Load(), kv.recordedWrites())
	}

	// 2. Cold Instance B (instanceB.engine == nil) resolves continuation owner from Home KV!
	turn2Payload := []byte(`{"stream":false,"messages":[{"role":"user","content":"run lookup tool"},{"role":"assistant","tool_calls":[{"id":"call_home_1","type":"function","function":{"name":"lookup","arguments":"{\"q\":\"ok\"}"}}]},{"role":"tool","tool_call_id":"call_home_1","content":"tool result"}]}`)
	contReq := pluginapi.CopilotContinuationRequest{
		Model:             copilot.FusionStandardModel,
		CallerScope:       "caller-1",
		WorkspaceIdentity: "ws-1",
		SessionID:         "sess-1",
		History:           turnHistoryUUID(turn2Payload, "openai"),
		ToolIDs:           []string{"call_home_1"},
		Home:              true,
		HostCallbackID:    "fixture-callback",
	}
	ownerResp, err := instanceB.continuationOwner(contReq)
	if err != nil || ownerResp.AuthID != "home-account-a" {
		t.Fatalf("cold instanceB continuationOwner = (%+v, %v), want AuthID=home-account-a", ownerResp, err)
	}
	// Inject deterministic clock on instanceB's now-initialized engine for later expiry test.
	instanceB.engine = instanceB.engine.WithClock(clock)

	// 3. Isolation checks: wrong caller / wrong workspace / wrong session must NOT resolve owner.
	for _, tc := range []struct {
		name                         string
		caller, workspace, sessionID string
	}{
		{"wrong caller", "caller-other", "ws-1", "sess-1"},
		{"wrong workspace", "caller-1", "ws-other", "sess-1"},
		{"wrong session", "caller-1", "ws-1", "sess-other"},
	} {
		iso := contReq
		iso.CallerScope, iso.WorkspaceIdentity, iso.SessionID = tc.caller, tc.workspace, tc.sessionID
		got, errIso := instanceB.continuationOwner(iso)
		if errIso != nil || got.AuthID != "" {
			t.Fatalf("isolation %s leaked owner: (%+v, %v)", tc.name, got, errIso)
		}
	}

	// 4. Instance B dispatched wrong account -> must reject with HTTP 409 before touching upstream!
	snapB := homeCatalogSnapshot(t, "home-account-b", copilot.FusionStandardModel, clock())
	wrongAcctReq := homeFusionReq("req-b-wrong", "home-account-b", "caller-1", "ws-1", "sess-1", copilot.FusionStandardModel, "openai", false, 1, snapB, turn2Payload)
	if _, errWrong := instanceB.executeEngine(wrongAcctReq, copilot.FusionStandardModel); errWrong == nil {
		t.Fatal("wrong account continuation unexpectedly succeeded")
	} else if callErr, ok := errWrong.(*pluginCallError); !ok || callErr.statusCode != http.StatusConflict {
		t.Fatalf("wrong account error = %+v, want HTTP 409", errWrong)
	}
	if chatCalls.Load() != 1 {
		t.Fatalf("wrong account reached upstream: chatCalls=%d", chatCalls.Load())
	}

	// 5. Instance B with rotated credential version -> must NOT reuse old plan (HTTP 400).
	rotatedReq := homeFusionReq("req-b-rotated", "home-account-a", "caller-1", "ws-1", "sess-1", copilot.FusionStandardModel, "openai", false, 2, snapA, turn2Payload)
	if _, errRot := instanceB.executeEngine(rotatedReq, copilot.FusionStandardModel); errRot == nil {
		t.Fatal("rotated credential version unexpectedly reused old Home plan")
	} else if callErr, ok := errRot.(*pluginCallError); !ok || callErr.statusCode != http.StatusBadRequest {
		t.Fatalf("rotated credential error = %+v, want HTTP 400", errRot)
	}

	// 6. Instance B executes tool continuation with pinned home-account-a -> succeeds WITHOUT calling /auto again!
	turn2Req := homeFusionReq("req-b-2", "home-account-a", "caller-1", "ws-1", "sess-1", copilot.FusionStandardModel, "openai", false, 1, snapA, turn2Payload)
	turn2Resp, err := instanceB.executeEngine(turn2Req, copilot.FusionStandardModel)
	if err != nil {
		t.Fatalf("instanceB tool continuation failed: %v", err)
	}
	if !bytes.Contains(turn2Resp.Payload, []byte("continued on instance B")) && !bytes.Contains(turn2Resp.Payload, []byte("continued nonstream")) {
		t.Fatalf("unexpected continuation response: %s", turn2Resp.Payload)
	}
	if autoSelects.Load() != 1 {
		t.Fatalf("tool continuation unexpectedly re-ran /auto: autoSelects=%d, want 1", autoSelects.Load())
	}
	tokMu.Lock()
	if len(seenSessionTokens) != 2 || seenSessionTokens[0] != "home-session-tok-1" || seenSessionTokens[1] != "home-session-tok-1" {
		tokMu.Unlock()
		t.Fatalf("session token not preserved across instances: %v", seenSessionTokens)
	}
	tokMu.Unlock()

	// 7. Cross-instance Responses previous_response_id continuation (Instance A -> Instance B).
	respTurn1Payload := []byte(`{"input":"responses-turn hello"}`)
	respTurn1Req := homeFusionReq("req-a-resp-1", "home-account-a", "caller-1", "ws-1", "sess-resp", copilot.FusionStandardModel, "openai-response", false, 1, snapA, respTurn1Payload)
	resp1, err := instanceA.executeEngine(respTurn1Req, copilot.FusionStandardModel)
	if err != nil {
		t.Fatalf("instanceA responses turn1 failed: %v", err)
	}
	respID := ojson.GetBytes(resp1.Payload, "id").String()
	if respID != "resp_home_1" {
		t.Fatalf("responses turn1 id = %q, want resp_home_1", respID)
	}
	respTurn2Payload := []byte(fmt.Sprintf(`{"previous_response_id":%q,"input":"follow up"}`, respID))
	respCont := pluginapi.CopilotContinuationRequest{
		Model:             copilot.FusionStandardModel,
		CallerScope:       "caller-1",
		WorkspaceIdentity: "ws-1",
		SessionID:         "sess-resp",
		History:           turnHistoryUUID(respTurn2Payload, "openai-response"),
		PreviousResponse:  respID,
		Home:              true,
		HostCallbackID:    "fixture-callback",
	}
	respOwner, err := instanceB.continuationOwner(respCont)
	if err != nil || respOwner.AuthID != "home-account-a" {
		t.Fatalf("instanceB responses continuationOwner = (%+v, %v), want home-account-a", respOwner, err)
	}
	respTurn2Req := homeFusionReq("req-b-resp-2", "home-account-a", "caller-1", "ws-1", "sess-resp", copilot.FusionStandardModel, "openai-response", false, 1, snapA, respTurn2Payload)
	resp2, err := instanceB.executeEngine(respTurn2Req, copilot.FusionStandardModel)
	if err != nil {
		t.Fatalf("instanceB responses turn2 failed: %v", err)
	}
	if !bytes.Contains(resp2.Payload, []byte("second responses reply on B")) {
		t.Fatalf("unexpected responses turn2 payload: %s", resp2.Payload)
	}

	// 8. Home KV unavailable -> fail closed with HTTP 503 ("continuation state is temporarily unavailable").
	kv.setUnavailable(true)
	_, errDown := instanceB.continuationOwner(contReq)
	if callErr, ok := errDown.(*pluginCallError); !ok || callErr.statusCode != http.StatusServiceUnavailable || !strings.Contains(callErr.message, "continuation state is temporarily unavailable") || callErr.code != pluginabi.ErrorCodeRequestStop {
		t.Fatalf("KV unavailable error = %#v, want 503 request_stop continuation state is temporarily unavailable", errDown)
	}
	kv.setUnavailable(false)

	// 9. TTL expiry -> instanceB returns HTTP 400 ("tool turn token expired").
	advanceClock(3 * time.Minute)
	_, errExpired := instanceB.continuationOwner(contReq)
	if callErr, ok := errExpired.(*pluginCallError); !ok || callErr.statusCode != http.StatusBadRequest || !strings.Contains(callErr.message, "tool turn token expired") {
		t.Fatalf("expired continuation error = %#v, want 400 tool turn token expired", errExpired)
	}
}

func TestCopilotFusionHomeKVCASConflictAndAmbiguity(t *testing.T) {
	kv := newSharedHomeKVBackend(t)
	now := time.Now()
	clock := func() time.Time { return now }

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		switch req.URL.Path {
		case "/auto":
			w.Header().Set("Content-Type", "application/json")
			fmt.Fprintf(w, `{"selected_model":{"id":"gpt-4.1","supported_endpoints":["/chat/completions"],"capabilities":{"type":"chat"}},"session_token":"tok","expires_at":%d}`, clock().Add(5*time.Minute).Unix())
		case "/chat/completions":
			w.Header().Set("Content-Type", "application/json")
			// Return the SAME recycled tool call_id on two different branches!
			fmt.Fprint(w, `{"id":"c1","object":"chat.completion","choices":[{"index":0,"message":{"role":"assistant","tool_calls":[{"id":"call_recycled","type":"function","function":{"name":"lookup","arguments":"{}"}}]},"finish_reason":"tool_calls"}],"usage":{"prompt_tokens":5,"completion_tokens":3,"total_tokens":8}}`)
		default:
			http.NotFound(w, req)
		}
	}))
	t.Cleanup(server.Close)

	instanceA, _ := newHomePluginInstance(t, server.URL, kv)
	instanceA.engine = runtimeexecutor.NewCopilotPluginExecutor().WithClock(clock)
	instanceB, _ := newHomePluginInstance(t, server.URL, kv)
	instanceB.engine = runtimeexecutor.NewCopilotPluginExecutor().WithClock(clock)

	snapA := homeCatalogSnapshot(t, "acct-a", copilot.FusionStandardModel, clock())
	snapB := homeCatalogSnapshot(t, "acct-b", copilot.FusionStandardModel, clock())

	// Two parallel branches on two accounts publish the same recycled call_id -> CAS merges Ambiguous=true!
	var wg sync.WaitGroup
	errs := make([]error, 2)
	wg.Add(2)
	go func() {
		defer wg.Done()
		req := homeFusionReq("cas-a", "acct-a", "caller-cas", "ws-cas", "sess-cas", copilot.FusionStandardModel, "openai", false, 1, snapA, []byte(`{"messages":[{"role":"user","content":"branch A"}]}`))
		_, errs[0] = instanceA.executeEngine(req, copilot.FusionStandardModel)
	}()
	go func() {
		defer wg.Done()
		req := homeFusionReq("cas-b", "acct-b", "caller-cas", "ws-cas", "sess-cas", copilot.FusionStandardModel, "openai", false, 1, snapB, []byte(`{"messages":[{"role":"user","content":"branch B"}]}`))
		_, errs[1] = instanceB.executeEngine(req, copilot.FusionStandardModel)
	}()
	wg.Wait()
	if errs[0] != nil || errs[1] != nil {
		t.Fatalf("parallel branch executions failed: %v, %v", errs[0], errs[1])
	}

	// Resending the recycled call_id with an unknown history must report ambiguity (400), never misroute.
	unknownBranch := []byte(`{"messages":[{"role":"user","content":"unknown branch"},{"role":"tool","tool_call_id":"call_recycled","content":"res"}]}`)
	ambigReq := pluginapi.CopilotContinuationRequest{
		Model:             copilot.FusionStandardModel,
		CallerScope:       "caller-cas",
		WorkspaceIdentity: "ws-cas",
		SessionID:         "sess-cas",
		History:           turnHistoryUUID(unknownBranch, "openai"),
		ToolIDs:           []string{"call_recycled"},
		Home:              true,
		HostCallbackID:    "fixture-callback",
	}
	_, errAmbig := instanceB.continuationOwner(ambigReq)
	if callErr, ok := errAmbig.(*pluginCallError); !ok || callErr.statusCode != http.StatusBadRequest || !strings.Contains(callErr.message, "found conflicting originating turns") {
		t.Fatalf("ambiguous continuation error = %#v, want 400 found conflicting originating turns", errAmbig)
	}
}

func turnHistoryUUID(payload []byte, format string) string {
	refs := helps.CopilotContinuationRefs(
		x.Request{Payload: payload},
		x.Options{SourceFormat: normalizePluginFormat(format)},
	)
	if refs == nil {
		return ""
	}
	return refs.History
}
