package openai

import (
	"strings"
	"testing"
)

func TestWebsocketPortableCompactionReplacesStaleHistory(t *testing.T) {
	for _, kind := range []string{"compaction", "compaction_summary", "context_compaction"} {
		raw := []byte(`{"type":"response.create","model":"next","input":[{"type":"` + kind + `","encrypted_content":"cpa-ag-compact-v1:invalid"}]}`)
		for _, incremental := range []bool{true, false} {
			got, _, err := normalizeResponsesWebsocketRequestWithLastResponseID(raw, []byte(`{"model":"old","input":[{"role":"user","content":"stale"}]}`), []byte("[]"), "resp_old", incremental, false)
			if err != nil || strings.Contains(string(got), "stale") || strings.Contains(string(got), "resp_old") || !strings.Contains(string(got), "cpa-ag-compact-v1:invalid") {
				t.Fatal("checkpoint lost before executor validation")
			}
		}
	}
}

func TestWebsocketPortableCompactionDoesNotHideAmbiguousParent(t *testing.T) {
	raw := []byte(`{"type":"response.create","model":"new","previous_response_id":"resp_old","input":[{"type":"compaction_summary","encrypted_content":"cpa-ag-compact-v1:invalid"},{"type":"compaction_trigger"}]}`)
	_, _, err := normalizeResponsesWebsocketRequestWithLastResponseID(raw, []byte(`{"model":"old","input":[]}`), []byte("[]"), "resp_old", true, false)
	if err == nil || err.StatusCode != 400 {
		t.Fatal("accepted simultaneous portable history and incremental compaction")
	}
}
