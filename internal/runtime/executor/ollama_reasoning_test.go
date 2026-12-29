package executor

import (
	"context"
	"testing"

	"github.com/MoeForge/moego/ojson"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/runtime/executor/helps"
	coreauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	tr "github.com/router-for-me/CLIProxyAPI/v8/sdk/translator"
)

func TestOllamaChatFallbackReasoning(t *testing.T) {
	raw := []byte(`{"reasoning":{"effort":"high"},"input":[
        {"type":"reasoning","summary":[]},{"role":"user","content":"start"},
        {"type":"function_call","call_id":"a","name":"lookup","arguments":"{}"},
        {"type":"function_call_output","call_id":"a","output":"first"},
        {"type":"reasoning","summary":[{"type":"summary_text","text":"plan"}]},
        {"type":"function_call","call_id":"b","name":"lookup","arguments":"{}"},
        {"type":"function_call_output","call_id":"b","output":"second"},
        {"type":"custom_tool_call","name":"write","input":"test","call_id":"c"},
        {"type":"custom_tool_call_output","call_id":"c","output":"third"}
    ]}`)
	for _, tc := range []struct {
		provider, owned string
		explicit        bool
	}{
		{"ollama-cloud", "true", true}, {"ollama-cloud", "", false}, {"other", "true", false},
	} {
		t.Run(tc.provider+"/"+tc.owned, func(t *testing.T) {
			e := NewOpenAICompatExecutor(tc.provider, nil)
			auth := &coreauth.Auth{Provider: tc.provider, Attributes: map[string]string{coreauth.AttributePluginOwned: tc.owned}}
			ctx := e.translationContext(context.Background(), auth)
			for _, stream := range []bool{false, true} {
				out, _, err := helps.TranslateRequestWithAPIKeyModelCompatibilityAndUpdateIntent(ctx, nil, nil, tr.FormatOpenAIResponse, tr.FormatOpenAI, "alias", raw, stream, false)
				if err != nil {
					t.Fatal(err)
				}
				msgs := ojson.GetBytes(out, "messages").Array()
				if !tc.explicit {
					if len(msgs) != 8 || msgs[0].Get("reasoning_content").String() != "[reasoning unavailable]" || msgs[6].Get("reasoning_content").String() != "plan" {
						t.Fatal("default replay changed")
					}
					continue
				}
				if len(msgs) != 7 || msgs[0].Get("role").String() != "user" || msgs[1].Get("reasoning_content").Exists() || msgs[3].Get("reasoning_content").String() != "plan" || msgs[5].Get("reasoning_content").Exists() || msgs[6].Get("tool_call_id").String() != "c" {
					t.Fatal("expected only explicit reasoning and all tool turns")
				}
			}
		})
	}
}
