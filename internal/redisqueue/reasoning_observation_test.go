package redisqueue

import (
	"encoding/json"
	"testing"

	coreusage "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/usage"
)

func TestUsageQueueReasoningObservation(t *testing.T) {
	withEnabledQueue(t, func() {
		ctx := coreusage.WithReasoningEffort(t.Context(), "max")
		obs := &coreusage.ReasoningObservation{Version: 1, Effort: "absent", Tokens: "present"}
		(&usageQueuePlugin{}).HandleUsage(ctx, coreusage.Record{Provider: "ollama-cloud", Model: "fixture", ReasoningObservation: obs, Detail: coreusage.Detail{OutputTokens: 2}})
		payload := popSinglePayload(t)
		requireStringField(t, payload, "reasoning_effort", "")
		requireIntField(t, requireTokensPayload(t, payload), "reasoning_tokens", 0)
		var got coreusage.ReasoningObservation
		if err := json.Unmarshal(payload["reasoning_observation"], &got); err != nil || got != *obs {
			t.Fatalf("obs=%+v, err=%v", got, err)
		}
	})
}
