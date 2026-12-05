//go:build cgo && !race && (darwin || linux)

package cliproxy

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/MoeForge/moego/ojson"
	"github.com/gin-gonic/gin"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/api/handlers/openai"
)

func serveCopilotPluginFeature(w http.ResponseWriter, r *http.Request) bool {
	switch r.URL.Path {
	case "/meta":
		fmt.Fprint(w, "{\"auto\":{\"tiers\":[{\"id\":\"balance\",\"enabled\":true},{\"id\":\"hydrafusion\",\"enabled\":true},{\"id\":\"hydrafusion-max\",\"enabled\":true}]}}")
	case "/copilot_internal/user":
		fmt.Fprint(w, "{\"copilot_plan\":\"individual\"}")
	case "/auto":
		fmt.Fprint(w, copilotAutoSelection("gpt-4.1", "/chat/completions", "plan-token", time.Now().Add(time.Hour), ""))
	case "/model/fusion":
		raw, _ := io.ReadAll(r.Body)
		mode := ojson.GetBytes(raw, "fusion_mode").String()
		if mode == "hydrafusion" {
			fusionTestPlan(w, mode, "critique", "writer", "reviewer", "editor")
		} else {
			fusionTestPlan(w, mode, "solo", "writer")
		}
	case "/chat/completions":
		raw, _ := io.ReadAll(r.Body)
		root := ojson.ParseBytes(raw)
		result := "plugin-fusion-result"
		if root.Get("model").String() == "reviewer" {
			result = fusionRevise
		}
		fusionChatReply(w, copilotAutoCall{r.Context(), r.URL.Path, r.Header, root}, result, "")
	case "/v1/decisions":
		raw, _ := io.ReadAll(r.Body)
		if ojson.GetBytes(raw, "model").String() != "ticket-judge" || !ojson.GetBytes(raw, "questions.0").IsObject() {
			http.Error(w, "incorrect decision request", 400)
			break
		}
		fmt.Fprint(w, "{\"answers\":[{\"name\":\"urgent\",\"type\":\"predicate\",\"probability\":0.9}],\"usage\":{\"input_tokens\":3,\"output_tokens\":2,\"total_tokens\":5}}")
	case "/responses":
		raw, _ := io.ReadAll(r.Body)
		model := ojson.GetBytes(raw, "model").String()
		if (model != "grok-4.6" && model != "grok-4.7") || ojson.GetBytes(raw, "tools.0.type").String() != "function" {
			http.Error(w, "missing Grok function projection", 400)
			break
		}
		item := map[string]any{"type": "function_call", "id": "fc_grok", "call_id": "call_grok", "status": "completed", "name": ojson.GetBytes(raw, "tools.0.name").String(), "arguments": `{"input":"plugin-grok-result"}`}
		reply := map[string]any{"id": "resp_grok", "object": "response", "status": "completed", "model": model, "output": []any{item}, "usage": map[string]int{"input_tokens": 3, "output_tokens": 2, "total_tokens": 5}}
		if ojson.GetBytes(raw, "stream").Bool() {
			itemEvent, _ := json.Marshal(map[string]any{"type": "response.output_item.done", "output_index": 0, "item": item})
			finalEvent, _ := json.Marshal(map[string]any{"type": "response.completed", "response": reply})
			sendCopilotRouteEvents(w, string(itemEvent), string(finalEvent))
		} else {
			_ = json.NewEncoder(w).Encode(reply)
		}
	default:
		return false
	}
	return true
}

func exerciseCopilotPluginFeatures(t *testing.T, api *openai.OpenAIResponsesAPIHandler, sink copilotRouteUsage) {
	t.Helper()
	h := openai.NewOpenAIAPIHandler(api.BaseAPIHandler)
	for _, tc := range []struct {
		model, path, output string
		stream              bool
		tokens              int64
	}{
		{"copilot/fusion-standard", "/v1/chat/completions", "plugin-fusion-result", false, 5},
		{"copilot/fusion-high", "/v1/chat/completions", "plugin-fusion-result", false, 15},
		{"copilot/fusion-high", "/v1/chat/completions", "plugin-fusion-result", true, 15},
		{"copilot/fusion-max", "/v1/responses", "plugin-fusion-result", false, 5},
		{"copilot/fusion-max", "/v1/responses", "plugin-fusion-result", true, 5},
		{"ticket-judge", "/v1/decisions", "urgent", false, 5},
		{"grok-4.6", "/v1/responses", "plugin-grok-result", true, 5},
		{"grok-4.7", "/v1/responses", "plugin-grok-result", false, 5},
	} {
		t.Run(fmt.Sprintf("%s/%t", tc.model, tc.stream), func(t *testing.T) {
			body := map[string]any{"model": tc.model, "stream": tc.stream}
			switch tc.path {
			case "/v1/chat/completions":
				body["messages"] = []any{map[string]any{"role": "user", "content": "write an answer"}}
			case "/v1/responses":
				body["input"] = "write an answer"
				if strings.HasPrefix(tc.model, "grok-") {
					body["tools"] = []any{map[string]any{"type": "custom", "name": "edit_file", "description": "edit a file"}}
				}
			case "/v1/decisions":
				body["input"] = "ticket"
				body["questions"] = []any{map[string]any{"type": "predicate", "name": "urgent"}}
			}
			data, err := json.Marshal(body)
			if err != nil {
				t.Fatal(err)
			}
			out := httptest.NewRecorder()
			c, _ := gin.CreateTestContext(out)
			c.Request = httptest.NewRequest(http.MethodPost, tc.path, bytes.NewReader(data))
			c.Request.Header.Set("Session-Id", t.Name())
			switch tc.path {
			case "/v1/chat/completions":
				h.ChatCompletions(c)
			case "/v1/responses":
				api.Responses(c)
			case "/v1/decisions":
				h.Decisions(c)
			}
			if out.Code != 200 || !strings.Contains(out.Body.String(), tc.output) {
				t.Fatalf("HTTP %d: %.550s", out.Code, out.Body.String())
			}
			if strings.HasPrefix(tc.model, "grok-") && !strings.Contains(out.Body.String(), `"custom_tool_call"`) {
				t.Fatal("Grok response did not restore the custom tool call")
			}
			select {
			case rec := <-sink:
				if rec.AuthIndex != "plugin-features-index" || rec.Failed || rec.Detail.TotalTokens != tc.tokens {
					t.Fatalf("record model=%s index=%s tokens=%d failed=%t, want %d", rec.Model, rec.AuthIndex, rec.Detail.TotalTokens, rec.Failed, tc.tokens)
				}
			case <-time.After(3 * time.Second):
				t.Fatal("missing host usage record")
			}
		})
	}
}
