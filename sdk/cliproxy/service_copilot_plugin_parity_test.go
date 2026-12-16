//go:build cgo && !race && (darwin || linux)

package cliproxy

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/MoeForge/moego/ojson"
	"github.com/gin-gonic/gin"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/auth/copilot"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/pluginhost"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/api/handlers/claude"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/api/handlers/openai"
	coreauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	x "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/translator"
)

type parityCall struct {
	account, path string
	body          ojson.Result
}
type copilotParityUpstream struct {
	mu         sync.Mutex
	calls      []parityCall
	failEditor bool
}

func (p *copilotParityUpstream) snapshot() []parityCall {
	p.mu.Lock()
	defer p.mu.Unlock()
	return append([]parityCall(nil), p.calls...)
}
func (p *copilotParityUpstream) serve(w http.ResponseWriter, r *http.Request, account string) bool {
	switch r.URL.Path {
	case "/meta", "/copilot_internal/user":
		return serveCopilotPluginFeature(w, r)
	case "/model/fusion", "/chat/completions":
	default:
		return false
	}
	raw, _ := io.ReadAll(r.Body)
	body := ojson.ParseBytes(raw)
	p.mu.Lock()
	p.calls = append(p.calls, parityCall{account, r.URL.Path, body})
	fail := p.failEditor
	p.mu.Unlock()
	if r.URL.Path == "/model/fusion" {
		mode := body.Get("fusion_mode").String()
		if mode == copilot.HydraFusion {
			fusionTestPlan(w, mode, "cascade", "writer", "reviewer", "editor")
		} else {
			fusionTestPlan(w, mode, "solo", "writer")
		}
		return true
	}
	result := "answer"
	model := body.Get("model").String()
	if model == "reviewer" {
		result = `{"score":1,"rationale":"Missing example"}`
	}
	if model == "editor" && fail {
		http.Error(w, "failed", http.StatusBadGateway)
		return true
	}
	callID := ""
	if model == "writer" && strings.Contains(body.Get("messages").Raw, "choose a tool") && !body.Get(`messages.#(role=="tool")`).Exists() {
		callID = "call_parity"
	}
	fusionChatReply(w, copilotAutoCall{r.Context(), r.URL.Path, r.Header, body}, result, callID)
	return true
}

func exerciseCopilotParity(t *testing.T, api *openai.OpenAIResponsesAPIHandler, up *copilotParityUpstream, sink copilotRouteUsage) {
	api.AuthManager.SetSelector(&coreauth.RoundRobinSelector{})
	api.AuthManager.SetRetryConfig(0, 0, 1)
	post := func(path, session string, body map[string]any) *httptest.ResponseRecorder {
		data, _ := json.Marshal(body)
		out := httptest.NewRecorder()
		c, _ := gin.CreateTestContext(out)
		c.Request = httptest.NewRequest(http.MethodPost, path, bytes.NewReader(data))
		c.Request.Header.Set("Session-Id", session)
		c.Request.Header.Set("X-Parity", "yes")
		switch path {
		case "/v1/responses":
			api.Responses(c)
		case "/v1/chat/completions":
			openai.NewOpenAIAPIHandler(api.BaseAPIHandler).ChatCompletions(c)
		case "/v1/messages/count_tokens":
			claude.NewClaudeCodeAPIHandler(api.BaseAPIHandler).ClaudeCountTokens(c)
		default:
			claude.NewClaudeCodeAPIHandler(api.BaseAPIHandler).ClaudeMessages(c)
		}
		return out
	}
	t.Run("round robin previous response and alias", func(t *testing.T) {
		for _, model := range []string{"copilot/fusion-max", "fusion-alias"} {
			off := len(up.snapshot())
			res := post("/v1/responses", model, map[string]any{"model": model, "input": "start"})
			previous := ojson.GetBytes(res.Body.Bytes(), "id").String()
			if res.Code != 200 || previous == "" {
				t.Fatalf("opening %s: %d %s", model, res.Code, res.Body)
			}
			res = post("/v1/responses", model, map[string]any{"model": model, "previous_response_id": previous, "input": "follow"})
			sent := up.snapshot()[off:]
			if res.Code != 200 || len(sent) != 4 || sent[0].account != sent[2].account {
				t.Fatalf("resume %s HTTP %d, %d calls: %s", model, res.Code, len(sent), res.Body)
			}
			res = post("/v1/responses", model+"-other", map[string]any{"model": model, "previous_response_id": previous, "input": "follow"})
			if res.Code == 200 || len(up.snapshot()) != off+4 {
				t.Fatal("foreign session accepted a continuation")
			}
		}
	})
	t.Run("tool calls and item references stay with their owner", func(t *testing.T) {
		off := len(up.snapshot())
		model := "fusion-alias"
		tool := map[string]any{"type": "function", "function": map[string]any{"name": "lookup", "parameters": map[string]string{"type": "object"}}}
		user := map[string]any{"role": "user", "content": "choose a tool"}
		req := map[string]any{"model": model, "tools": []any{tool}, "messages": []any{user}}
		first := post("/v1/chat/completions", "parity-tools", req)
		msg := ojson.GetBytes(first.Body.Bytes(), "choices.0.message")
		if first.Code != 200 || msg.Get("tool_calls.0.id").String() != "call_parity" {
			t.Fatalf("tool opening %d %s", first.Code, first.Body)
		}
		req["messages"] = []any{user, json.RawMessage(msg.Raw), map[string]string{"role": "tool", "tool_call_id": "call_parity", "content": "result"}}
		res := post("/v1/chat/completions", "parity-tools", req)
		sent := up.snapshot()[off:]
		if res.Code != 200 || len(sent) != 3 || sent[1].account != sent[2].account {
			t.Fatalf("tool return %d: %s, calls=%d", res.Code, res.Body, len(sent))
		}
		off = len(up.snapshot())
		first = post("/v1/responses", "parity-items", map[string]any{"model": model, "input": "question"})
		id := ojson.GetBytes(first.Body.Bytes(), `output.#(type=="message").id`).String()
		if id == "" {
			t.Fatalf("missing delivered item %s", first.Body)
		}
		res = post("/v1/responses", "parity-items", map[string]any{"model": model, "input": []map[string]string{{"role": "user", "content": "question"}, {"type": "item_reference", "id": id}, {"role": "user", "content": "again"}}})
		sent = up.snapshot()[off:]
		if res.Code != 200 || len(sent) != 4 || sent[1].account != sent[3].account {
			t.Fatalf("item continuation HTTP %d, %d calls: %s", res.Code, len(sent), res.Body)
		}
	})
	t.Run("rules and stop", func(t *testing.T) {
		api.AuthManager.SetRetryConfig(0, 0, 2)
		for _, fail := range []bool{false, true} {
			sink.drain(t)
			up.mu.Lock()
			up.failEditor = fail
			up.mu.Unlock()
			start := len(up.snapshot())
			res := post("/v1/messages", fmt.Sprint("rules", fail), map[string]any{"model": "copilot/fusion-high", "max_tokens": 80, "messages": []map[string]string{{"role": "user", "content": "initial prompt"}}})
			calls := up.snapshot()[start:]
			want := 200
			if fail {
				want = 502
			}
			if res.Code != want || len(calls) != 4 {
				t.Fatalf("failure=%v HTTP %d, %d calls, %s", fail, res.Code, len(calls), res.Body)
			}
			if calls[0].body.Get("prompt").String() != "overridden planner prompt" || calls[3].body.Get("messages.2.content").String() != "overridden repair" {
				t.Fatal("planner or repair policy lost")
			}
			select {
			case rec := <-sink:
				if rec.Failed != fail || rec.Detail.TotalTokens < 10 || rec.AuthIndex != calls[0].account+"-index" {
					t.Fatalf("invalid settlement %+v", rec.Detail)
				}
			case <-time.After(3 * time.Second):
				t.Fatal("missing usage")
			}
		}
	})
	t.Run("local counting on physical and cold Fusion", func(t *testing.T) {
		before := len(up.snapshot())
		for _, model := range []string{"writer", "copilot/fusion-max"} {
			out := post("/v1/messages/count_tokens", "count", map[string]any{"model": model, "messages": []map[string]string{{"role": "user", "content": "count some input"}}})
			if out.Code != 200 || ojson.GetBytes(out.Body.Bytes(), "input_tokens").Int() <= 0 || out.Header().Get("X-Cpa-Token-Count") != "estimated" {
				t.Fatalf("count %s HTTP %d header=%s %s", model, out.Code, out.Header().Get("X-Cpa-Token-Count"), out.Body)
			}
		}
		if len(up.snapshot()) != before {
			t.Fatal("count started planning or inference")
		}
	})
}

type copilotHomeTestTransport func(*http.Request) (*http.Response, error)

func (f copilotHomeTestTransport) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func exerciseCopilotHome(t *testing.T, host *pluginhost.Host, pluginID string, sink copilotRouteUsage) {
	t.Helper()
	adapter, err := host.ResolveHomePluginExecutor(pluginID, "copilot")
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now()
	origin := "https://api.business.githubcopilot.com"
	catalog := copilot.NewCatalog([]copilot.Model{{ID: "gpt-4.1", Endpoints: []string{copilot.Chat}}}, now)
	auth := &coreauth.Auth{ID: "home-selected", Index: "home-index", Provider: "copilot", Status: coreauth.StatusActive, CopilotCatalog: catalog, Metadata: map[string]any{"base_url": origin, "access_token": "synthetic-home-token"}}
	var calls int
	ctx := context.WithValue(t.Context(), "cliproxy.roundtripper", http.RoundTripper(copilotHomeTestTransport(func(req *http.Request) (*http.Response, error) {
		calls++
		if req.URL.String() != origin+copilot.Chat || req.Header.Get("Authorization") != "Bearer synthetic-home-token" {
			return nil, fmt.Errorf("unexpected Home request origin or credential")
		}
		w := httptest.NewRecorder()
		fusionChatReply(w, copilotAutoCall{body: ojson.Parse(`{"model":"gpt-4.1"}`)}, "home-answer", "")
		return w.Result(), nil
	})))
	req := x.Request{Model: "gpt-4.1", Format: translator.FormatOpenAI, Payload: []byte(`{"model":"gpt-4.1","messages":[{"role":"user","content":"test"}]}`)}
	opts := x.Options{SourceFormat: translator.FormatOpenAI, Metadata: map[string]any{x.RequestIDMetadataKey: "home-fixture"}}
	sink.drain(t)
	resp, err := adapter.Execute(ctx, auth, req, opts)
	if err != nil || calls != 1 || !strings.Contains(string(resp.Payload), "home-answer") {
		t.Fatalf("Home calls=%d err=%v", calls, err)
	}
	select {
	case rec := <-sink:
		if rec.Failed || rec.AuthIndex != auth.Index || rec.Provider != "copilot" || rec.ExecutorType != "plugin:"+pluginID || rec.Detail.TotalTokens != 5 {
			t.Fatalf("unexpected Home usage: provider=%s executor=%s index=%s tokens=%d", rec.Provider, rec.ExecutorType, rec.AuthIndex, rec.Detail.TotalTokens)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("missing Home usage")
	}
	auth.CopilotCatalog = copilot.UnavailableCatalog
	if _, err = adapter.Execute(ctx, auth, req, opts); err == nil || calls != 1 {
		t.Fatal("invalid Home directory reopened the grant")
	}
}
