package helps

import (
	"io"
	"strings"
	"testing"

	"github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/usage"
)

func TestReasoningUsageObservation(t *testing.T) {
	for _, tc := range []struct {
		name, provider, response, state string
		count                           int64
	}{
		{"missing", "ollama-cloud", `{"choices":[{"message":{"reasoning_content":"text"}}],"usage":{"completion_tokens":250}}`, "absent", 0},
		{"no usage", "ollama-cloud", `{"object":"chat.completion","choices":[]}`, "absent", 0},
		{"zero", "ollama-cloud", `{"usage":{"completion_tokens_details":{"reasoning_tokens":0}}}`, "present", 0},
		{"positive", "ollama-cloud", `{"usage":{"completion_tokens_details":{"reasoning_tokens":37},"reasoning_tokens":9}}`, "present", 37},
		{"flat", "openai", `{"usage":{"reasoning_tokens":6}}`, "present", 6},
		{"responses", "codex", `{"type":"response.completed","response":{"usage":{"output_tokens_details":{"reasoning_tokens":4}}}}`, "present", 4},
		{"claude", "claude", `{"type":"message_delta","usage":{"output_tokens_details":{"thinking_tokens":0}}}`, "present", 0},
		{"gemini", "gemini", `{"usageMetadata":{"thoughtsTokenCount":5}}`, "present", 5},
		{"interactions", "interactions", `{"interaction":{"usage":{"total_thought_tokens":7}}}`, "present", 7},
		{"string", "ollama-cloud", `{"usage":{"reasoning_tokens":"0"}}`, "invalid", 0},
		{"negative", "ollama-cloud", `{"usage":{"reasoning_tokens":-1}}`, "invalid", 0},
		{"null", "ollama-cloud", `{"usage":{"reasoning_tokens":null}}`, "invalid", 0},
		{"overflow", "ollama-cloud", `{"usage":{"reasoning_tokens":9223372036854775808}}`, "invalid", 0},
		{"rejected by accounting", "claude", `{"usage":{"thinking_tokens":9,"output_tokens":3}}`, "invalid", 0},
		{"unobserved", "ollama-cloud", `{"model":"synthetic"}`, "", 0},
		{"early frame", "codex", `{"type":"response.created","response":{"usage":{"output_tokens_details":{"reasoning_tokens":0}}}}`, "", 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := NewUsageReporter(usage.WithReasoningEffort(t.Context(), "high"), tc.provider, "model", nil)
			r.SetTranslatedRequestMetadata([]byte(`{"messages":[]}`), "openai")
			r.trackAttemptCacheUsage(nil, false).Observe([]byte(tc.response))
			record := r.buildRecord(usage.Detail{OutputTokens: 250, ReasoningTokens: tc.count}, false)
			o := record.ReasoningObservation
			if o == nil || o.Version != 1 || o.Effort != "absent" || record.ReasoningEffort != "" || o.Tokens != tc.state || record.Detail.ReasoningTokens != tc.count {
				t.Fatalf("effort=%q, observation=%+v", record.ReasoningEffort, o)
			}
		})
	}
}

func TestReasoningUsageStreamAndRetryIsolation(t *testing.T) {
	r := NewUsageReporter(t.Context(), "ollama-cloud", "model", nil)
	r.SetTranslatedRequestMetadata([]byte(`{"messages":[],"reasoning_effort":"xhigh"}`), "openai")
	first := r.trackAttemptCacheUsage(nil, false)
	second := r.trackAttemptCacheUsage(nil, false)
	stream := "data: {\"usage\":{\"reasoning_tokens\":0}}\n\ndata: {\"usage\":{\"total_tokens\":10}}\n\ndata: [DONE]\n\n"
	body := second.WrapResponse(io.NopCloser(strings.NewReader(stream)), "text/event-stream", "")
	if _, err := io.ReadAll(body); err != nil {
		t.Fatal(err)
	}
	_ = body.Close()
	first.Observe([]byte(`{"usage":{"reasoning_tokens":9}}`))
	record := r.buildRecord(usage.Detail{OutputTokens: 10}, false)
	if o := record.ReasoningObservation; o == nil || o.Effort != "present" || o.Tokens != "present" || record.ReasoningEffort != "xhigh" {
		t.Fatalf("observation=%+v, effort=%s", o, record.ReasoningEffort)
	}
	second.Truncate()
	if second.ReasoningTokensState(0) != "" {
		t.Fatal("truncated metering reported zero")
	}
	if r.buildRecordForModel("side", usage.Detail{}, false, usage.Failure{}).ReasoningObservation != nil {
		t.Fatal("side model inherited primary observation")
	}
}

func TestReasoningUsageUnrecognizedRequest(t *testing.T) {
	for _, body := range []string{`{"messages":[],"reasoning_effort":null}`, `{"messages":[],"think":true}`, `{"prompt":"image"}`, `{"messages":[`} {
		r := NewUsageReporter(t.Context(), "openai", "model", nil)
		r.SetTranslatedRequestMetadata([]byte(body), "openai")
		if r.buildRecord(usage.Detail{}, false).ReasoningObservation != nil {
			t.Fatal("unrecognized selector became a provider default")
		}
	}
}
