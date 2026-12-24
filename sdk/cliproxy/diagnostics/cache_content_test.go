package diagnostics

import (
	"encoding/json"
	"strings"
	"testing"
)

func TestCacheContentLocationsAndBounds(t *testing.T) {
	body := `{"cache_control":{"type":"ephemeral"},"system":[{"text":"private-system","cache_control":{"type":"ephemeral","ttl":"5m"}}],"tools":[{"name":"private-tool","cache_control":{"type":"ephemeral","ttl":"1h"}}],"messages":[{"content":[{"text":"private-message","cache_control":{"type":"ephemeral"}}]},{"copilot_cache_control":{"type":"private-mode","ttl":"private-ttl"}}],"input":[{"output":[{"prompt_cache_breakpoint":{"mode":"explicit"}}]}]}`
	p := Snapshot([]byte(body))
	if !p.Known || p.Markers == nil || len(p.Markers.Items) != 6 || p.Markers.Truncated {
		t.Fatalf("missing locations: %+v", p.Markers)
	}
	for i, path := range []string{"cache_control", "system[0].cache_control", "tools[0].cache_control", "messages[0].content[0].cache_control", "messages[1].copilot_cache_control", "input[0].output[0].prompt_cache_breakpoint"} {
		if got := p.Markers.Items[i].Path; got != path {
			t.Fatalf("got %q, want %q", got, path)
		}
	}
	if p.Markers.Items[1].TTL != "5m" || p.Markers.Items[4].TTL != "other" || p.Markers.Items[5].Mode != "explicit" {
		t.Fatalf("invalid metadata: %+v", p.Markers)
	}
	raw, _ := json.Marshal(p)
	if strings.Contains(string(raw), "private-") {
		t.Fatal("raw content retained")
	}
	items := strings.Repeat(`{"content":"x","copilot_cache_control":{"type":"ephemeral"}},`, 80)
	long := Snapshot([]byte(`{"messages":[` + items + `{}]}`))
	if len(long.Markers.Items) != 16 || !long.Markers.Truncated || long.Sections["messages"].Count != 81 || len(long.Sections["messages"].Digests) != 64 {
		t.Fatal("unbounded or incomplete section")
	}
	if got := Snapshot([]byte(`{"messages":[{"content":"x"}],"messages":[]}`)); got.Known || got.Markers != nil || got.Sections != nil {
		t.Fatal("duplicate section exposed")
	}
}

func TestPluginCacheWireUsage(t *testing.T) {
	for _, tc := range []struct {
		path, first, last, state string
		input, read              int64
	}{
		{"/v1/messages", `{"type":"message","usage":{"input_tokens":3,"cache_read_input_tokens":0,"cache_creation_input_tokens":2}}`, "", "present", 5, 0},
		{"/v1/messages", `{"type":"message_start","message":{"usage":{"input_tokens":3,"cache_read_input_tokens":7}}}`, `{"type":"message_delta","usage":{"cache_creation_input_tokens":2}}`, "present", 12, 7},
		{"/v1/messages", `{"type":"message","usage":{"input_tokens":3,"cache_read_input_tokens":9223372036854775807}}`, "", "present", -1, 9223372036854775807},
		{"/v1/messages", `{"usage":{"input_tokens":6,"cache_read_input_tokens":"0"}}`, "", "invalid", -1, -1},
		{"/chat/completions", `{"usage":{"prompt_tokens":5,"completion_tokens":1}}`, "", "absent", 5, -1},
		{"/responses", `{"type":"response.completed","response":{"id":"result","usage":{"input_tokens":45,"input_tokens_details":{"cached_tokens":20}}}}`, "", "present", 45, 20},
		{"/algo/api/v2/service/pro/sse/agent_chat_generation", `{"body":"{\"raw_usage\":{\"input_tokens\":100,\"prompt_tokens_details\":{\"cached_tokens\":60}}}"}`, "", "present", 100, 60},
	} {
		t.Run(tc.path, func(t *testing.T) {
			store := NewStore()
			ref := FromContext(store.Begin(t.Context(), "req", "scope", "", "model", "openai", []byte("{}")))
			exec := &Execution{Ref: ref, ID: "execution", Provider: "custom", PluginID: "fixture"}
			attempt := exec.Begin("http", "https://example.invalid"+tc.path, []byte("{}"), nil)
			attempt.Observe([]byte(tc.first))
			if tc.last != "" {
				attempt.Observe([]byte(tc.last))
			}
			trace, _ := store.Get(ref.ID())
			got := trace.Attempts[0]
			if got.CacheObservation == nil || got.CacheObservation.Read.State != tc.state || tc.read >= 0 && (got.CacheObservation.Read.Value == nil || *got.CacheObservation.Read.Value != tc.read) {
				t.Fatalf("cache observation = %+v", got.CacheObservation)
			}
			if (got.InputTokens == nil) != (tc.input < 0) || got.InputTokens != nil && *got.InputTokens != tc.input {
				t.Fatalf("total input = %v, want %d", got.InputTokens, tc.input)
			}
			rows, _ := store.Lookup(TraceQuery{Focus: "zero_read"})
			if (len(rows) > 0) != (tc.read == 0) {
				t.Fatalf("incorrect zero-read filter: %+v", rows)
			}
		})
	}
}
