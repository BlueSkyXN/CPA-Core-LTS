package helps

import (
	"testing"

	"github.com/MoeForge/moego/ojson"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/usage"
)

func TestCodexDocUsageEffortObservation(t *testing.T) {
	for _, tc := range []struct{ name, body, effort, state string }{
		{"default", `{"input":[{"role":"user","content":"hello"}]}`, "", "absent"},
		{"cached input", `{"input":[{"role":"user","content":"hello"}]}`, "", "absent"},
		{"configuration update", `{"input":[{"type":"configuration_update","reasoning":{"effort":"high"}}]}`, "high", "present"},
		{"explicit", `{"input":[],"reasoning":{"effort":"xhigh"}}`, "xhigh", "present"},
		{"summary only", `{"input":"question","reasoning":{"summary":"auto"}}`, "", "absent"},
		{"null selector", `{"input":[],"reasoning":{"effort":null}}`, "", ""},
		{"unknown selector", `{"input":[],"think":true}`, "", ""},
		{"image", `{"prompt":"image"}`, "", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := NewUsageReporter(t.Context(), "codex", "model", nil)
			doc := ojson.NewDoc([]byte(tc.body))
			var items []ojson.Result
			if tc.name == "cached input" {
				items = doc.Get("input").Array()
			}
			r.SetTranslatedCodexRequestMetadataDoc(doc, items, "codex")
			r.trackAttemptCacheUsage(nil, false).Observe([]byte(`{"type":"response.completed","response":{"usage":{"output_tokens_details":{"reasoning_tokens":0}}}}`))
			rec := r.buildRecord(usage.Detail{OutputTokens: 9}, false)
			o := rec.ReasoningObservation
			if rec.ReasoningEffort != tc.effort || o == nil || o.Effort != tc.state || o.Tokens != "present" {
				t.Fatalf("effort %q, observation %+v, want %q / %q and reported zero", rec.ReasoningEffort, o, tc.effort, tc.state)
			}
		})
	}
}
