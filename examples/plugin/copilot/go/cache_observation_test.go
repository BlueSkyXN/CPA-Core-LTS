package main

import (
	"fmt"
	"net/http"
	"testing"
	"time"

	"github.com/MoeForge/moego/ojson"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/runtime/executor/helps"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/usage"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/translator"
)

func TestCopilotArgonCacheObservationFieldOrigin(t *testing.T) {
	tests := []struct {
		name           string
		upstreamUsage  string
		wantReadState  string
		wantReadValue  *int64
		wantWriteState string
	}{
		{
			name:           "positive_cache_read",
			upstreamUsage:  `{"prompt_tokens":100,"completion_tokens":20,"total_tokens":120,"prompt_tokens_details":{"cached_tokens":60}}`,
			wantReadState:  "present",
			wantReadValue:  usage.Int64Ptr(60),
			wantWriteState: "absent",
		},
		{
			name:           "explicit_zero_cache_read",
			upstreamUsage:  `{"prompt_tokens":100,"completion_tokens":20,"total_tokens":120,"prompt_tokens_details":{"cached_tokens":0}}`,
			wantReadState:  "present",
			wantReadValue:  usage.Int64Ptr(0),
			wantWriteState: "absent",
		},
		{
			name:           "absent_cache_field",
			upstreamUsage:  `{"prompt_tokens":100,"completion_tokens":20,"total_tokens":120}`,
			wantReadState:  "absent",
			wantReadValue:  nil,
			wantWriteState: "absent",
		},
	}

	for _, tc := range tests {
		for _, stream := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/stream=%t", tc.name, stream), func(t *testing.T) {
				r, host := copilotFixture(t, func(w http.ResponseWriter, req *http.Request) {
					switch req.URL.Path {
					case "/copilot_internal/v2/token":
						copilotTokenFixture(w)
					case "/meta":
						w.WriteHeader(http.StatusNotFound)
					case "/models":
						w.Header().Set("Content-Type", "application/json")
						fmt.Fprint(w, `{"object":"list","data":[{"id":"gemini-4-argon","supported_endpoints":["/chat/completions"],"policy":{"state":"enabled"},"capabilities":{"type":"chat","supports":{"streaming":true}}}]}`)
					case "/chat/completions":
						w.Header().Set("Content-Type", "text/event-stream")
						fmt.Fprintf(w, "data: {\"choices\":[{\"index\":0,\"delta\":{\"content\":\"argon-ok\"},\"finish_reason\":\"stop\"}],\"usage\":%s}\n\ndata: [DONE]\n\n", tc.upstreamUsage)
					default:
						http.NotFound(w, req)
					}
				})
				req := copilotReq("argon-"+tc.name, stream)
				req.Model = "gemini-4-argon"
				req.Payload = []byte(`{"model":"gemini-4-argon","messages":[{"role":"user","content":"hello"}]}`)

				var parsed usage.Detail
				if !stream {
					resp, err := r.executeNative(req)
					if err != nil {
						t.Fatalf("executeNative: %v", err)
					}
					parsed = helps.ParseOpenAIUsage(resp.Payload)
				} else {
					if _, err := r.executeNativeStream(req); err != nil {
						t.Fatalf("executeNativeStream: %v", err)
					}
					end := waitCopilotClose(t, host)
					if end.Error != "" {
						t.Fatalf("stream failed: %+v", end)
					}
					var buf helps.StreamUsageBuffer
					host.mu.Lock()
					for _, chunk := range host.emitted {
						helps.ObservePluginExecutorStreamUsage("openai", chunk, &buf)
					}
					host.mu.Unlock()
					var ok bool
					parsed, ok = buf.Detail()
					if !ok {
						t.Fatal("missing stream usage detail")
					}
				}

				if parsed.CacheObservation == nil {
					t.Fatalf("CacheObservation is nil, want state %s", tc.wantReadState)
				}
				if parsed.CacheObservation.Read.State != tc.wantReadState {
					t.Fatalf("Read.State = %q, want %q (obs=%+v)", parsed.CacheObservation.Read.State, tc.wantReadState, parsed.CacheObservation)
				}
				if tc.wantReadValue == nil {
					if parsed.CacheObservation.Read.Value != nil {
						t.Fatalf("Read.Value = %d, want nil", *parsed.CacheObservation.Read.Value)
					}
				} else if parsed.CacheObservation.Read.Value == nil || *parsed.CacheObservation.Read.Value != *tc.wantReadValue {
					t.Fatalf("Read.Value = %v, want %d", parsed.CacheObservation.Read.Value, *tc.wantReadValue)
				}
				if parsed.CacheObservation.Write.State != tc.wantWriteState {
					t.Fatalf("Write.State = %q, want %q", parsed.CacheObservation.Write.State, tc.wantWriteState)
				}
			})
		}
	}
}

func TestCopilotFusionEngineUsagePreservesAbsentVsExplicitZero(t *testing.T) {
	tests := []struct {
		name           string
		upstreamUsage  string
		format         translator.Format
		wantReadState  string
		wantReadValue  *int64
		wantWriteState string
	}{
		{
			name:           "chat_absent_does_not_fabricate_zero",
			upstreamUsage:  `{"prompt_tokens":40,"completion_tokens":10,"total_tokens":50}`,
			format:         translator.FormatOpenAI,
			wantReadState:  "absent",
			wantReadValue:  nil,
			wantWriteState: "absent",
		},
		{
			name:           "chat_explicit_zero_preserved",
			upstreamUsage:  `{"prompt_tokens":40,"completion_tokens":10,"total_tokens":50,"prompt_tokens_details":{"cached_tokens":0}}`,
			format:         translator.FormatOpenAI,
			wantReadState:  "present",
			wantReadValue:  usage.Int64Ptr(0),
			wantWriteState: "absent",
		},
		{
			name:           "responses_absent_does_not_fabricate_zero",
			upstreamUsage:  `{"prompt_tokens":40,"completion_tokens":10,"total_tokens":50}`,
			format:         translator.FormatOpenAIResponse,
			wantReadState:  "absent",
			wantReadValue:  nil,
			wantWriteState: "absent",
		},
		{
			name:           "responses_positive_preserved",
			upstreamUsage:  `{"prompt_tokens":40,"completion_tokens":10,"total_tokens":50,"prompt_tokens_details":{"cached_tokens":25}}`,
			format:         translator.FormatOpenAIResponse,
			wantReadState:  "present",
			wantReadValue:  usage.Int64Ptr(25),
			wantWriteState: "absent",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			r, _ := copilotFixture(t, func(w http.ResponseWriter, req *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				switch req.URL.Path {
				case "/copilot_internal/v2/token":
					copilotTokenFixture(w)
				case "/models":
					fmt.Fprint(w, `{"data":[{"id":"gpt-4.1","supported_endpoints":["/chat/completions"],"capabilities":{"type":"chat"}}]}`)
				case "/meta":
					fmt.Fprint(w, `{"auto":{"tiers":[{"id":"balance","enabled":true}]}}`)
				case "/copilot_internal/user":
					fmt.Fprint(w, `{"copilot_plan":"individual"}`)
				case "/auto":
					fmt.Fprintf(w, `{"selected_model":{"id":"gpt-4.1","supported_endpoints":["/chat/completions"],"capabilities":{"type":"chat"}},"session_token":"tok","expires_at":%d}`, time.Now().Add(time.Hour).Unix())
				case "/chat/completions":
					fmt.Fprintf(w, `{"id":"c1","object":"chat.completion","choices":[{"index":0,"message":{"role":"assistant","content":"ok"},"finish_reason":"stop"}],"usage":%s}`, tc.upstreamUsage)
				default:
					http.NotFound(w, req)
				}
			})

			req := copilotReq("fusion-"+tc.name, false)
			req.Model = "copilot/fusion-standard"
			req.Format = tc.format.String()
			req.SourceFormat = tc.format.String()
			if tc.format == translator.FormatOpenAIResponse {
				req.Payload = []byte(`{"input":"hello"}`)
			} else {
				req.Payload = []byte(`{"messages":[{"role":"user","content":"hello"}]}`)
			}
			resp, err := r.executeEngine(req, req.Model)
			if err != nil {
				t.Fatalf("executeEngine: %v", err)
			}
			parsed := helps.ParsePluginExecutorResponseUsage(tc.format.String(), resp.Payload)
			if parsed.CacheObservation == nil {
				t.Fatalf("CacheObservation is nil for payload: %s", resp.Payload)
			}
			if parsed.CacheObservation.Read.State != tc.wantReadState {
				t.Fatalf("Read.State = %q, want %q (payload=%s)", parsed.CacheObservation.Read.State, tc.wantReadState, resp.Payload)
			}
			if tc.wantReadValue == nil {
				if parsed.CacheObservation.Read.Value != nil {
					t.Fatalf("Read.Value = %d, want nil", *parsed.CacheObservation.Read.Value)
				}
			} else if parsed.CacheObservation.Read.Value == nil || *parsed.CacheObservation.Read.Value != *tc.wantReadValue {
				t.Fatalf("Read.Value = %v, want %d", parsed.CacheObservation.Read.Value, *tc.wantReadValue)
			}
			if parsed.CacheObservation.Write.State != tc.wantWriteState {
				t.Fatalf("Write.State = %q, want %q (payload=%s)", parsed.CacheObservation.Write.State, tc.wantWriteState, resp.Payload)
			}
		})
	}
}

func TestEngineAgentUsageAndClaudeFormat(t *testing.T) {
	// Absent cache fields must leave CacheReadTokens and CacheCreationTokens nil on partial usage.
	absent := usage.Detail{
		InputTokens:  30,
		OutputTokens: 10,
		TotalTokens:  40,
		CacheObservation: &usage.CacheObservation{
			Version: 1,
			Read:    usage.CacheTokenObservation{State: "absent"},
			Write:   usage.CacheTokenObservation{State: "absent"},
		},
	}
	partialAbsent := engineAgentUsage(absent)
	if partialAbsent.CacheReadTokens != nil || partialAbsent.CacheCreationTokens != nil {
		t.Fatalf("absent cache fields fabricated pointers: %+v", partialAbsent)
	}

	// Explicit zero must preserve pointer to 0.
	explicitZero := usage.Detail{
		InputTokens:  30,
		OutputTokens: 10,
		TotalTokens:  40,
		CacheObservation: &usage.CacheObservation{
			Version: 1,
			Read:    usage.CacheTokenObservation{State: "present", Value: usage.Int64Ptr(0)},
			Write:   usage.CacheTokenObservation{State: "absent"},
		},
	}
	partialZero := engineAgentUsage(explicitZero)
	if partialZero.CacheReadTokens == nil || *partialZero.CacheReadTokens != 0 || partialZero.CacheCreationTokens != nil {
		t.Fatalf("explicit zero partial usage mismatch: %+v", partialZero)
	}

	// Claude Messages formatting writes cache_read_input_tokens / cache_creation_input_tokens only when observed.
	claudePositive := usage.Detail{
		InputTokens:         100,
		OutputTokens:        20,
		CacheReadTokens:     60,
		CacheCreationTokens: 10,
		TotalTokens:         120,
		CacheObservation: &usage.CacheObservation{
			Version: 1,
			Read:    usage.CacheTokenObservation{State: "present", Value: usage.Int64Ptr(60)},
			Write:   usage.CacheTokenObservation{State: "present", Value: usage.Int64Ptr(10)},
		},
	}
	claudeOut := engineUsageJSON([]byte(`{"id":"msg_1","type":"message","usage":{"input_tokens":1,"output_tokens":1}}`), translator.FormatClaude, claudePositive)
	if ojson.GetBytes(claudeOut, "usage.input_tokens").Int() != 30 ||
		ojson.GetBytes(claudeOut, "usage.output_tokens").Int() != 20 ||
		ojson.GetBytes(claudeOut, "usage.cache_read_input_tokens").Int() != 60 ||
		ojson.GetBytes(claudeOut, "usage.cache_creation_input_tokens").Int() != 10 {
		t.Fatalf("unexpected Claude Fusion usage JSON: %s", claudeOut)
	}
	claudeAbsentOut := engineUsageJSON([]byte(`{"id":"msg_2","type":"message","usage":{"input_tokens":1,"output_tokens":1}}`), translator.FormatClaude, absent)
	if ojson.GetBytes(claudeAbsentOut, "usage.cache_read_input_tokens").Exists() || ojson.GetBytes(claudeAbsentOut, "usage.cache_creation_input_tokens").Exists() {
		t.Fatalf("Claude Fusion usage fabricated cache fields when absent: %s", claudeAbsentOut)
	}
}
