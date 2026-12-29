package executor

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/MoeForge/moego/json"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/registry"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/runtime/executor/helps"
	cliproxyauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	cliproxyexecutor "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/usage"
	sdktranslator "github.com/router-for-me/CLIProxyAPI/v8/sdk/translator"
	log "github.com/sirupsen/logrus"
	logtest "github.com/sirupsen/logrus/hooks/test"
)

func codexStreamChunks(t *testing.T, stream string, buffered bool) []string {
	t.Helper()
	cfg := &config.Config{}
	cfg.Codex.StreamBootstrapBuffering = buffered
	executor := NewCodexExecutor(cfg)
	ctx := context.WithValue(t.Context(), "cliproxy.roundtripper", codexAllocationTransport{stream: stream})
	auth := &cliproxyauth.Auth{Attributes: map[string]string{"api_key": "test"}}
	result, err := executor.ExecuteStream(ctx, auth, cliproxyexecutor.Request{Model: "gpt-5.4", Payload: []byte(`{"model":"gpt-5.4","input":"hello"}`)},
		cliproxyexecutor.Options{Stream: true, SourceFormat: sdktranslator.FormatOpenAIResponse})
	if err != nil {
		t.Fatal(err)
	}
	var chunks []string
	for chunk := range result.Chunks {
		if chunk.Err != nil {
			t.Fatalf("stream error: %v", chunk.Err)
		}
		if len(chunk.Payload) > 0 {
			chunks = append(chunks, string(chunk.Payload))
		}
	}
	return chunks
}

func TestCodexResponsesStreamPreservesSSEBoundaries(t *testing.T) {
	const start = "event: response.created\ndata: " + `{"type":"response.created","response":{"id":"resp_1","model":"gpt-5.4"}}` + "\n\n"
	const done = "event: response.completed\ndata: " + `{"type":"response.completed","response":{"id":"resp_1","status":"completed","output":[]}}` + "\n\n"
	for _, buffered := range []bool{false, true} {
		got := strings.Join(codexStreamChunks(t, start+done, buffered), "")
		if got != start+done {
			t.Errorf("buffered=%t: emitted SSE = %q, want %q", buffered, got, start+done)
		}
		// 首个空行之后的 U+FEFF 已属于字段名，转发时不能让下游再当成流首标记。
		middle := "\n\ufeff" + strings.TrimPrefix(done, "event: response.completed\n")
		if wire := strings.Join(codexStreamChunks(t, "\ufeff"+middle+done, buffered), ""); wire != middle+done {
			t.Errorf("buffered=%t: lost stream start before unknown field: %q", buffered, wire)
		}
	}
}

func TestCodexResponsesTerminalFieldsAndUsage(t *testing.T) {
	const data = `data: {"type":"response.completed","response":{"id":"actual","status":"completed","output":[],"usage":{"input_tokens":13,"output_tokens":6,"total_tokens":19}}}`
	for _, tc := range []struct {
		name, stream string
		failed       bool
	}{
		{"header_first", "event: response.failed\n" + data + "\n\n", true},
		{"no_space", "event:response.error\n" + data + "\n\n", true},
		{"extra_space", "event:  response.failed\n" + data + "\n\n", false},
		{"trailing_space", "event: response.failed \n" + data + "\n\n", false},
		{"leading_tab", "event:\tresponse.failed\n" + data + "\n\n", false},
		{"empty_data_before", "event: response.failed\ndata:\n" + data + "\n\n", true},
		{"empty_data_after", data + "\ndata: \nevent: response.failed\n\n", true},
		{"header_last", data + "\revent: response.failed\r\r", true},
		{"error_over_completion", "event: response.completed\r\n" + data + "\r\nevent: error\r\n\r\n", true},
		{"empty_error_event", "event: response.failed\n\n" + data + "\n\n", false},
		{"no_header", "\ufeff" + data + "\n\n", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, capture := codexUsageCapture(t)
			ctx = context.WithValue(ctx, "cliproxy.roundtripper", codexAllocationTransport{stream: tc.stream})
			req := cliproxyexecutor.Request{Model: "fixture", Payload: []byte(`{"model":"fixture","input":"hello"}`)}
			result, err := NewCodexExecutor(&config.Config{}).ExecuteStream(ctx, &cliproxyauth.Auth{ID: "fixture"}, req, cliproxyexecutor.Options{Stream: true, SourceFormat: sdktranslator.FormatOpenAIResponse})
			if err != nil {
				t.Fatal(err)
			}
			var wire strings.Builder
			for chunk := range result.Chunks {
				if chunk.Err != nil {
					t.Fatal(chunk.Err)
				}
				wire.Write(chunk.Payload)
			}
			rec := capture.await(t)
			if rec.Failed != tc.failed || rec.Detail.InputTokens != 13 || rec.Detail.OutputTokens != 6 || rec.Detail.TotalTokens != 19 {
				t.Fatalf("failed=%t, usage=%+v", rec.Failed, rec.Detail)
			}
			if strings.Count(wire.String(), `"id":"actual"`) != 1 || !strings.HasSuffix(wire.String(), "\n\n") {
				t.Fatalf("incomplete terminal event: %q", wire.String())
			}
			if tc.name == "empty_error_event" && !strings.HasPrefix(wire.String(), "event: response.failed\n\ndata: ") {
				t.Fatalf("empty error event consumed next data: %q", wire.String())
			}
		})
	}
}

func TestCodexResponsesTerminalUsageHonorsExplicitBodyError(t *testing.T) {
	const failure = `"error":{"code":"fixture_error","message":"fixture"},`
	const noError = `"error":null,`
	for _, kind := range []string{"response.completed", "response.done"} {
		for _, tc := range []struct {
			name, outer, nested string
			failed              bool
		}{
			{"absent", "", "", false},
			{"null", noError, noError, false},
			{"metadata", "", `"metadata":{"error":{"code":"fixture_error"}},`, false},
			{"nested", "", failure, true},
			{"outer", failure, "", true},
			{"nested_with_outer_null", noError, failure, true},
			{"outer_with_nested_null", failure, noError, true},
		} {
			t.Run(kind+"/"+tc.name, func(t *testing.T) {
				body := fmt.Sprintf(`{"type":%q,%s"response":{"id":"answer","status":"completed",%s"output":[],"usage":{"input_tokens":13,"output_tokens":6,"total_tokens":19}}}`, kind, tc.outer, tc.nested)
				stream := "event: " + kind + "\ndata: " + body + "\n\n"
				ctx := context.WithValue(t.Context(), "cliproxy.roundtripper", codexAllocationTransport{stream: stream})
				var records []usage.Record
				ctx = helps.WithExecutionUsageSink(ctx, func(rec usage.Record) { records = append(records, rec) })
				auth := &cliproxyauth.Auth{ID: "fixture-auth", Provider: "codex"}
				req := cliproxyexecutor.Request{Model: "fixture", Payload: []byte(`{"model":"fixture","input":"hello"}`)}
				result, err := NewCodexExecutor(&config.Config{}).ExecuteStream(ctx, auth, req, cliproxyexecutor.Options{Stream: true, SourceFormat: sdktranslator.FormatOpenAIResponse})
				if err != nil {
					t.Fatal(err)
				}
				var wire strings.Builder
				for chunk := range result.Chunks {
					if chunk.Err != nil {
						t.Fatal(chunk.Err)
					}
					wire.Write(chunk.Payload)
				}
				if strings.Count(wire.String(), `"id":"answer"`) != 1 || (tc.failed && !strings.Contains(wire.String(), `"code":"fixture_error"`)) {
					t.Fatalf("unexpected terminal payload %q", wire.String())
				}
				if len(records) != 1 {
					t.Fatalf("published %d usage records", len(records))
				}
				rec := records[0]
				if rec.Provider != "codex" || rec.Model != req.Model || rec.AuthID != auth.ID || rec.AuthIndex != auth.EnsureIndex() {
					t.Fatal("unexpected usage attribution")
				}
				if rec.Failed != tc.failed || rec.Detail.InputTokens != 13 || rec.Detail.OutputTokens != 6 || rec.Detail.TotalTokens != 19 {
					t.Fatalf("failed=%t, tokens=%d/%d/%d", rec.Failed, rec.Detail.InputTokens, rec.Detail.OutputTokens, rec.Detail.TotalTokens)
				}
			})
		}
	}
}

func TestCodexResponsesFailedStreamRetainsReportedUsage(t *testing.T) {
	const delta = "event: response.output_text.delta\ndata: " + `{"type":"response.output_text.delta","delta":"visible"}` + "\n\n"
	const counters = `,"usage":{"input_tokens":13,"output_tokens":6,"total_tokens":19}`
	for _, tc := range []struct {
		name, prefix, fields                    string
		input, output, total, cached, reasoning int64
		tier                                    string
	}{
		{"reported", delta, counters, 13, 6, 19, 0, 0, "priority"},
		{"multiline", delta, ",\ndata: " + counters[1:], 13, 6, 19, 0, 0, "priority"},
		{"details_without_total", delta, `,"usage":{"input_tokens":13,"input_tokens_details":{"cached_tokens":7},"output_tokens":6,"output_tokens_details":{"reasoning_tokens":4}}`, 13, 6, 19, 7, 4, "priority"},
		{"total_only", delta, `,"usage":{"total_tokens":19}`, 0, 0, 19, 0, 0, "priority"},
		{"zero", delta, `,"usage":{"input_tokens":0,"output_tokens":0,"total_tokens":0}`, 0, 0, 0, 0, 0, "priority"},
		{"absent", delta, "", 0, 0, 0, 0, 0, ""},
		{"null", delta, `,"usage":null`, 0, 0, 0, 0, 0, ""},
		{"invalid", delta, `,"usage":{"input_tokens":"13","output_tokens":6,"total_tokens":19}`, 0, 0, 0, 0, 0, ""},
		{"before_data", "", counters, 0, 0, 0, 0, 0, ""},
		{"control_only", "id: before\n: keepalive\n", counters, 0, 0, 0, 0, 0, ""},
		{"empty_data", "data:\n\n", counters, 0, 0, 0, 0, 0, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			terminal := "event: response.failed\ndata: " + `{"type":"response.failed","response":{"id":"failed","status":"failed","service_tier":"priority","error":{"code":"internal_error","message":"fixture failure"}` + tc.fields + "}}\n\n"
			ctx, capture := codexUsageCapture(t)
			ctx = usage.WithStream(ctx, true)
			calls := 0
			ctx = context.WithValue(ctx, "cliproxy.roundtripper", roundTripFunc(func(r *http.Request) (*http.Response, error) {
				calls++
				return codexAllocationTransport{stream: tc.prefix + terminal}.RoundTrip(r)
			}))
			auth := &cliproxyauth.Auth{ID: "fixture-auth", Provider: "codex"}
			req := cliproxyexecutor.Request{Model: "fixture", Payload: []byte(`{"model":"fixture","input":"hello"}`)}
			result, err := NewCodexExecutor(&config.Config{}).ExecuteStream(ctx, auth, req, cliproxyexecutor.Options{Stream: true, SourceFormat: sdktranslator.FormatOpenAIResponse})
			if err != nil {
				t.Fatal(err)
			}
			var wire strings.Builder
			var failed error
			for chunk := range result.Chunks {
				if chunk.Err != nil {
					if failed != nil {
						t.Fatal("duplicate terminal error")
					}
					failed = chunk.Err
				}
				wire.Write(chunk.Payload)
			}
			if calls != 1 || failed == nil || statusCodeFromTestError(t, failed) != http.StatusBadGateway ||
				strings.Count(wire.String(), `"delta":"visible"`) != strings.Count(tc.prefix, `"delta":"visible"`) || strings.Contains(wire.String(), "response.completed") {
				t.Fatalf("unexpected delivery: calls=%d error=%v output=%q", calls, failed, wire.String())
			}
			// 等待本次尝试的异步记录，连同错误路径的延迟清理一起检查是否重复发布。
			usage.PublishRecord(ctx, usage.Record{Alias: t.Name(), Model: "dispatch-barrier"})
			rec := capture.await(t)
			if !rec.Failed || rec.Fail.StatusCode != http.StatusBadGateway || !strings.Contains(rec.Fail.Body, "fixture failure") ||
				!rec.Stream || rec.Provider != "codex" || rec.Model != req.Model || rec.AuthID != auth.ID || rec.AuthIndex != auth.EnsureIndex() ||
				rec.RequestID == "" || rec.TraceID != usage.TraceIDFromContext(ctx) {
				t.Fatal("failure or attribution changed")
			}
			d := rec.Detail
			if d.InputTokens != tc.input || d.OutputTokens != tc.output || d.TotalTokens != tc.total ||
				d.CacheReadTokens != tc.cached || d.CachedTokens != tc.cached || d.ReasoningTokens != tc.reasoning || d.ResponseServiceTier != tc.tier {
				t.Errorf("usage=%d/%d/%d cached=%d reasoning=%d tier=%q", d.InputTokens, d.OutputTokens, d.TotalTokens, d.CacheReadTokens, d.ReasoningTokens, d.ResponseServiceTier)
			}
			if capture.await(t).Model != "dispatch-barrier" {
				t.Fatal("duplicate failure usage")
			}
		})
	}
}

func TestCodexExecuteStreamTreatsAnEventSplitAcrossDataLinesAsOneEvent(t *testing.T) {
	completed := `{"type":"response.completed","response":{"id":"resp_split","model":"gpt-5.4","status":"completed","output":[{"id":"msg_1","type":"message","role":"assistant","content":[{"type":"output_text","text":"hi"}]}],"usage":{"input_tokens":5,"output_tokens":1,"total_tokens":6}}}`
	cut := strings.Index(completed, `"output":`)
	// With bootstrap buffering, the first output releases the stream before the completed event.
	created := "event: response.created\ndata: {\"type\":\"response.created\",\"response\":{\"id\":\"resp_split\",\"model\":\"gpt-5.4\"}}\n\n" +
		"event: response.output_text.delta\ndata: {\"type\":\"response.output_text.delta\",\"item_id\":\"msg_1\",\"output_index\":0,\"content_index\":0,\"delta\":\"hi\"}\n\n"
	oneLine := created + "event: response.completed\ndata: " + completed + "\n\n"
	split := created + "event: response.completed\ndata: " + completed[:cut] + "\ndata: " + completed[cut:] + "\n\n"
	for _, buffered := range []bool{false, true} {
		t.Run(fmt.Sprintf("buffered=%t", buffered), func(t *testing.T) {
			want := codexStreamChunks(t, oneLine, buffered)
			got := codexStreamChunks(t, split, buffered)
			if fmt.Sprintf("%q", got) != fmt.Sprintf("%q", want) {
				t.Fatalf("split event chunks = %q\nwant the one-line chunks %q", got, want)
			}
			if terminal := want[len(want)-1]; !strings.Contains(terminal, `"response.completed"`) || !json.Valid([]byte(strings.TrimPrefix(terminal, "data: "))) {
				t.Fatalf("last chunk = %q, want a valid response.completed", terminal)
			}
		})
	}
}

func cloneLogHooks(src log.LevelHooks) log.LevelHooks {
	cloned := make(log.LevelHooks, len(src))
	for lvl, hooks := range src {
		cloned[lvl] = append([]log.Hook(nil), hooks...)
	}
	return cloned
}

func TestCodexExecuteStreamPassesADoneSentinelAfterTheCompletedEvent(t *testing.T) {
	origHooks := cloneLogHooks(log.StandardLogger().Hooks)
	hook := new(logtest.Hook)
	log.StandardLogger().AddHook(hook)
	t.Cleanup(func() { log.StandardLogger().ReplaceHooks(origHooks) })

	stream := codexAllocationStream(2, 16) + "data: [DONE]\n\n"
	chunks := codexStreamChunks(t, stream, false)
	sawCompleted := false
	for _, chunk := range chunks {
		if strings.Contains(chunk, `"response.completed"`) {
			sawCompleted = true
		}
	}
	if !sawCompleted {
		t.Fatalf("chunks = %q, want the completed event", chunks)
	}
	for _, entry := range hook.AllEntries() {
		if strings.Contains(entry.Message, "SSE event data is not valid JSON") {
			t.Fatalf("unexpected framing warning: %s", entry.Message)
		}
	}
}

func TestCodexExecuteNonStreamReadsAnEventSplitAcrossDataLines(t *testing.T) {
	completed := `{"type":"response.completed","response":{"id":"resp_split","object":"response","model":"gpt-5.4","status":"completed","output":[{"id":"msg_1","type":"message","role":"assistant","content":[{"type":"output_text","text":"hi"}]}],"usage":{"input_tokens":5,"output_tokens":1,"total_tokens":6}}}`
	cut := strings.Index(completed, `"output":`)
	stream := "event: response.completed\r\ndata: " + completed[:cut] + "\r\ndata: " + completed[cut:] + "\r\n\r\n"
	executor := NewCodexExecutor(&config.Config{})
	ctx := context.WithValue(t.Context(), "cliproxy.roundtripper", codexAllocationTransport{stream: stream})
	auth := &cliproxyauth.Auth{Attributes: map[string]string{"api_key": "test"}}
	resp, err := executor.Execute(ctx, auth, cliproxyexecutor.Request{Model: "gpt-5.4", Payload: []byte(`{"model":"gpt-5.4","input":"hello"}`)},
		cliproxyexecutor.Options{SourceFormat: sdktranslator.FormatOpenAIResponse})
	if err != nil {
		t.Fatalf("Execute error: %v", err)
	}
	var got struct {
		ID     string            `json:"id"`
		Output []json.RawMessage `json:"output"`
	}
	if errDecode := json.Unmarshal(resp.Payload, &got); errDecode != nil || got.ID != "resp_split" || len(got.Output) != 1 {
		t.Fatalf("payload = %s (decode error %v), want the completed response", resp.Payload, errDecode)
	}
}

func TestCodexExecuteStreamKeepsAnInvalidSplitEventInvalid(t *testing.T) {
	// Split inside a string, so the SSE-joined data has a raw newline in it and is not JSON.
	stream := "event: response.created\ndata: {\"type\":\"response.created\",\"response\":{\"id\":\"resp_bad\",\"model\":\"gpt-5.4\"}}\n\n" +
		"event: response.completed\ndata: {\"type\":\"response.completed\",\"response\":{\"id\":\"resp_bad\",\"status\":\"comp\ndata: leted\",\"output\":[]}}\n\n"
	chunks := codexStreamChunks(t, stream, false)
	last := chunks[len(chunks)-1]
	var values []string
	for _, line := range strings.Split(last, "\n") {
		values = append(values, strings.TrimPrefix(strings.TrimPrefix(line, "data:"), " "))
	}
	if !strings.HasPrefix(last, "data: ") || strings.Count(last, "\ndata: ") != 1 || json.Valid([]byte(strings.Join(values, "\n"))) {
		t.Fatalf("last chunk = %q, want the invalid event's two data lines unchanged", last)
	}
}

func TestCodexExecuteStreamAssemblesSplitEventsWithAndWithoutBootstrapBuffering(t *testing.T) {
	// A handshake event split across three data lines, and a terminal event split across two data lines.
	stream := "event: response.created\ndata: {\"type\":\"response.created\",\"response\":{\"id\":\"resp_split\",\"model\":\"gpt-5.4\"}}\n\n" +
		"data: {\"type\":\"response.in_progress\",\"response\":{\"id\":\"resp_split\",\"output\":[\ndata: {\"x\":1},\ndata: {\"x\":1}]}}\n\n" +
		"data: {\"type\":\"response.completed\",\"response\":{\"id\":\"resp_split\",\"status\":\"completed\",\ndata: \"output\":[]}}\n\n"
	fragments := func(chunks []string) int {
		count := 0
		for _, chunk := range chunks {
			if chunk == `data: {"x":1},` {
				count++
			}
		}
		return count
	}
	for _, buffered := range []bool{false, true} {
		t.Run(fmt.Sprintf("buffered=%t", buffered), func(t *testing.T) {
			chunks := codexStreamChunks(t, stream, buffered)
			if count := fragments(chunks); count != 0 {
				t.Fatalf("buffered=%t: %d fragments emitted, want the event assembled", buffered, count)
			}
			last := chunks[len(chunks)-1]
			if !strings.Contains(last, `"response.completed"`) || !json.Valid([]byte(strings.TrimPrefix(last, "data: "))) {
				t.Fatalf("last chunk = %q, want a valid response.completed", last)
			}
		})
	}
}

func TestCodexExecuteStreamMinimalReproFromIssue6575(t *testing.T) {
	// Minimal reproduction from issue 6575: response.completed immediately follows response.created and is split.
	stream := "event: response.created\ndata: {\"type\":\"response.created\",\"response\":{\"id\":\"r\",\"status\":\"in_progress\",\"output\":[]}}\n\n" +
		"event: response.completed\ndata: {\"type\":\"response.completed\",\"response\":{\"id\":\"r\",\"status\":\"completed\",\ndata: \"output\":[]}}\n\n"
	for _, buffered := range []bool{false, true} {
		t.Run(fmt.Sprintf("buffered=%t", buffered), func(t *testing.T) {
			chunks := codexStreamChunks(t, stream, buffered)
			if len(chunks) == 0 {
				t.Fatal("expected chunks, got none")
			}
			last := chunks[len(chunks)-1]
			if !strings.Contains(last, `"response.completed"`) || !json.Valid([]byte(strings.TrimPrefix(last, "data: "))) {
				t.Fatalf("last chunk = %q, want valid response.completed", last)
			}
		})
	}
}

func TestCodexExecuteStreamSplitHandshakeExceedingLineBudgetReleasesBootstrapWithoutFailover(t *testing.T) {
	// A split in_progress event that spans 50 data lines (> codexBootstrapMaxBufferedFrames of 48), followed by overload.
	var stream strings.Builder
	stream.WriteString("event: response.created\ndata: {\"type\":\"response.created\",\"response\":{\"id\":\"resp_split\",\"model\":\"gpt-5.4\"}}\n\n")
	stream.WriteString("data: {\"type\":\"response.in_progress\",\"response\":{\"id\":\"resp_split\",\"items\":[\n")
	for i := 0; i < 50; i++ {
		stream.WriteString("data: \n")
	}
	stream.WriteString("data: ]}}\n\n")
	// Followed by overload error
	stream.WriteString("event: error\ndata: {\"type\":\"error\",\"error\":{\"type\":\"server_error\",\"code\":\"server_overloaded\",\"message\":\"The server had an error while processing your request.\",\"param\":\"input\"}}\n\n")

	// When bootstrap buffering is enabled, the 50 lines exceeded the line budget (48 frames),
	// so the stream is released and the overload error is delivered in-stream rather than failing over.
	cfg := &config.Config{}
	cfg.Codex.StreamBootstrapBuffering = true
	executor := NewCodexExecutor(cfg)
	ctx := context.WithValue(t.Context(), "cliproxy.roundtripper", codexAllocationTransport{stream: stream.String()})
	auth := &cliproxyauth.Auth{Attributes: map[string]string{"api_key": "test"}}
	result, err := executor.ExecuteStream(ctx, auth, cliproxyexecutor.Request{Model: "gpt-5.4", Payload: []byte(`{"model":"gpt-5.4","input":"hello"}`)},
		cliproxyexecutor.Options{Stream: true, SourceFormat: sdktranslator.FormatOpenAIResponse})
	if err != nil {
		t.Fatalf("expected stream to be released without failover error: %v", err)
	}
	if result == nil {
		t.Fatal("expected non-nil stream result")
	}
	sawError := false
	for chunk := range result.Chunks {
		if chunk.Err != nil {
			sawError = true
		}
	}
	if !sawError {
		t.Fatal("expected in-stream delivery of overload error after budget exhausted")
	}
}

func TestCodexExecuteStreamEventExceedsBudgetWhileAssemblingReleasesStream(t *testing.T) {
	// Line 1: event: response.created
	// Line 2: data: {"type":"response.created",...}
	// Line 3: blank line
	// Line 4: data: {"type":"response.in_progress",...
	// Lines 5-47: 43 empty data lines
	// Line 48: {"key_at_boundary": 123} - exact 48th physical line triggering budget limit
	// Lines 49-50: {"key_after_boundary": 456} and ]}} closing event
	var stream strings.Builder
	stream.WriteString("event: response.created\ndata: {\"type\":\"response.created\",\"response\":{\"id\":\"resp_split\",\"model\":\"gpt-5.4\"}}\n\n")
	stream.WriteString("data: {\"type\":\"response.in_progress\",\"response\":{\"id\":\"resp_split\",\"items\":[\n")
	for i := 0; i < 43; i++ {
		stream.WriteString("data: \n")
	}
	// Line 48: triggers the 48-line frame budget limit during assembly.
	stream.WriteString("data: {\"key_at_boundary\":123},\n")
	// Lines 49-50: streamed in goroutine after bootstrap release.
	stream.WriteString("data: {\"key_after_boundary\":456}\n")
	stream.WriteString("data: ]}}\n") // without blank separator, next line is error
	stream.WriteString("event: error\ndata: {\"type\":\"error\",\"error\":{\"type\":\"server_error\",\"code\":\"server_overloaded\",\"message\":\"overloaded\"}}\n\n")

	cfg := &config.Config{}
	cfg.Codex.StreamBootstrapBuffering = true
	executor := NewCodexExecutor(cfg)
	ctx := context.WithValue(t.Context(), "cliproxy.roundtripper", codexAllocationTransport{stream: stream.String()})
	auth := &cliproxyauth.Auth{Attributes: map[string]string{"api_key": "test"}}
	result, err := executor.ExecuteStream(ctx, auth, cliproxyexecutor.Request{Model: "gpt-5.4", Payload: []byte(`{"model":"gpt-5.4","input":"hello"}`)},
		cliproxyexecutor.Options{Stream: true, SourceFormat: sdktranslator.FormatOpenAIResponse})
	if err != nil {
		t.Fatalf("expected stream to be released without failover error: %v", err)
	}
	if result == nil {
		t.Fatal("expected non-nil stream result")
	}
	sawError := false
	var inProgressChunk string
	for chunk := range result.Chunks {
		if chunk.Err != nil {
			sawError = true
		} else if strings.Contains(string(chunk.Payload), "response.in_progress") {
			inProgressChunk = string(chunk.Payload)
		}
	}
	if !sawError {
		t.Fatal("expected in-stream delivery of overload error after budget exhausted")
	}
	if !strings.Contains(inProgressChunk, `"key_at_boundary":123`) || !strings.Contains(inProgressChunk, `"key_after_boundary":456`) {
		t.Fatalf("inProgressChunk = %q, want both key_at_boundary and key_after_boundary preserved", inProgressChunk)
	}
	if !json.Valid([]byte(strings.TrimPrefix(inProgressChunk, "data: "))) {
		t.Fatalf("inProgressChunk = %q, want valid JSON without dropped lines", inProgressChunk)
	}
}

func TestCodexExecuteStreamEventExceedsTimeBudgetWhileAssemblingReleasesStream(t *testing.T) {
	// Time budget check while assembling a multi-line event.
	t0 := time.Date(2026, 9, 14, 12, 0, 0, 0, time.UTC)
	clock := withMockClock(t, t0)

	bootstrapStarted := make(chan struct{})
	var once sync.Once
	cleanup := setCodexBootstrapNowForTest(func() time.Time {
		now := clock.now()
		once.Do(func() {
			close(bootstrapStarted)
		})
		return now
	})
	t.Cleanup(cleanup)

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = w.Write([]byte("event: response.created\ndata: {\"type\":\"response.created\",\"response\":{\"id\":\"resp_t\"}}\n\n"))
		_, _ = w.Write([]byte("data: {\"type\":\"response.in_progress\",\"response\":{\"id\":\"resp_t\",\"items\":[\n"))
		if f, ok := w.(http.Flusher); ok {
			f.Flush()
		}

		<-bootstrapStarted
		clock.advance(11 * time.Second)

		_, _ = w.Write([]byte("data: {\"t_item\":1}\ndata: ]}}\n\n"))
		_, _ = w.Write([]byte("event: error\ndata: " + codexOverloadEvent + "\n\n"))
		if f, ok := w.(http.Flusher); ok {
			f.Flush()
		}
	}))
	defer server.Close()

	req, opts := codexTestRequest()
	result, err := NewCodexExecutor(codexBufferingConfigWithTimeout(true, "10s")).ExecuteStream(context.Background(), codexTestAuth(server.URL), req, opts)
	if err != nil {
		t.Fatalf("the time budget must release the stream: %v", err)
	}
	if result == nil {
		t.Fatal("expected a stream result once the time budget released the stream")
	}
	body, streamErr := drainChunks(result)
	if streamErr == nil {
		t.Fatal("expected the overload to arrive in-stream after the time budget released")
	}
	if !strings.Contains(body, "response.in_progress") || !strings.Contains(body, `"t_item":1`) {
		t.Fatalf("body = %q, want valid assembled in_progress with t_item:1", body)
	}
}

func TestCodexExecuteStreamSplitCompletedAfterOutputAndClockAdvance(t *testing.T) {
	t0 := time.Date(2026, 9, 14, 12, 0, 0, 0, time.UTC)
	clock := withMockClock(t, t0)

	bootstrapStarted := make(chan struct{})
	var once sync.Once
	cleanup := setCodexBootstrapNowForTest(func() time.Time {
		now := clock.now()
		once.Do(func() {
			close(bootstrapStarted)
		})
		return now
	})
	t.Cleanup(cleanup)

	completed := `{"type":"response.completed","response":{"id":"resp_clock","model":"gpt-5.4","status":"completed","output":[{"id":"msg_1","type":"message","role":"assistant","content":[{"type":"output_text","text":"ok"}]}],"usage":{"input_tokens":5,"output_tokens":2,"total_tokens":7}}}`
	cut := strings.Index(completed, `"output":`)

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = w.Write([]byte("event: response.created\ndata: {\"type\":\"response.created\",\"response\":{\"id\":\"resp_clock\",\"model\":\"gpt-5.4\"}}\n\n"))
		_, _ = w.Write([]byte("event: response.output_text.delta\ndata: {\"type\":\"response.output_text.delta\",\"item_id\":\"msg_1\",\"output_index\":0,\"content_index\":0,\"delta\":\"ok\"}\n\n"))
		if f, ok := w.(http.Flusher); ok {
			f.Flush()
		}

		<-bootstrapStarted
		// Advance clock past the 10s bootstrap timeout.
		clock.advance(20 * time.Second)

		// Send split response.completed.
		_, _ = w.Write([]byte("event: response.completed\ndata: " + completed[:cut] + "\ndata: " + completed[cut:] + "\n\n"))
		if f, ok := w.(http.Flusher); ok {
			f.Flush()
		}
	}))
	defer server.Close()

	req, opts := codexTestRequest()
	result, err := NewCodexExecutor(codexBufferingConfigWithTimeout(true, "10s")).ExecuteStream(context.Background(), codexTestAuth(server.URL), req, opts)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if result == nil {
		t.Fatal("expected non-nil stream result")
	}
	body, streamErr := drainChunks(result)
	if streamErr != nil {
		t.Fatalf("unexpected stream error: %v", streamErr)
	}
	if !strings.Contains(body, "response.completed") || !strings.Contains(body, `"id":"resp_clock"`) {
		t.Fatalf("body = %q, want valid assembled response.completed after clock advance", body)
	}
}

func TestCodexExecuteStreamMixedFramingCommentInsideSplitEventCountsBudget(t *testing.T) {
	// 46 data lines held in an in_progress event, then 2 comment lines (total 48 lines), then overload.
	var stream strings.Builder
	stream.WriteString("data: {\"type\":\"response.in_progress\",\"items\":[\n")
	for i := 0; i < 46; i++ {
		stream.WriteString("data: \n")
	}
	// 47th line: comment inside the split event
	stream.WriteString(": keepalive-1\n")
	// 48th line: comment inside the split event (hits budget limit)
	stream.WriteString(": keepalive-2\n")
	// 49th line: overload without failover
	stream.WriteString("event: error\ndata: " + codexOverloadEvent + "\n\n")
	// finishes event
	stream.WriteString("data: ]}}\n\n")

	cfg := &config.Config{}
	cfg.Codex.StreamBootstrapBuffering = true
	executor := NewCodexExecutor(cfg)
	ctx := context.WithValue(t.Context(), "cliproxy.roundtripper", codexAllocationTransport{stream: stream.String()})
	auth := &cliproxyauth.Auth{Attributes: map[string]string{"api_key": "test"}}
	result, err := executor.ExecuteStream(ctx, auth, cliproxyexecutor.Request{Model: "gpt-5.4", Payload: []byte(`{"model":"gpt-5.4","input":"hello"}`)},
		cliproxyexecutor.Options{Stream: true, SourceFormat: sdktranslator.FormatOpenAIResponse})
	if err != nil {
		t.Fatalf("expected stream to be released without failover error: %v", err)
	}
	if result == nil {
		t.Fatal("expected non-nil stream result")
	}
	sawError := false
	for chunk := range result.Chunks {
		if chunk.Err != nil {
			sawError = true
		}
	}
	if !sawError {
		t.Fatal("expected in-stream delivery of overload error after mixed framing budget exhausted")
	}
}

func TestCodexExecuteStreamEventExceedsByteBudgetWhileAssemblingReleasesStream(t *testing.T) {
	// A split event whose data lines exceed codexBootstrapMaxBufferedBytes (1 MiB) while assembling,
	// followed by overload.
	var stream strings.Builder
	stream.WriteString("data: {\"type\":\"response.in_progress\",\"items\":[\n")
	// Write 5 data lines of 250KB each = 1.25MB > 1MB limit
	largeChunk := strings.Repeat("x", 250*1024)
	for i := 0; i < 5; i++ {
		fmt.Fprintf(&stream, "data: %q,\n", largeChunk)
	}
	stream.WriteString("data: \"last\"]}\n\n")
	stream.WriteString("event: error\ndata: " + codexOverloadEvent + "\n\n")

	cfg := &config.Config{}
	cfg.Codex.StreamBootstrapBuffering = true
	executor := NewCodexExecutor(cfg)
	ctx := context.WithValue(t.Context(), "cliproxy.roundtripper", codexAllocationTransport{stream: stream.String()})
	auth := &cliproxyauth.Auth{Attributes: map[string]string{"api_key": "test"}}
	result, err := executor.ExecuteStream(ctx, auth, cliproxyexecutor.Request{Model: "gpt-5.4", Payload: []byte(`{"model":"gpt-5.4","input":"hello"}`)},
		cliproxyexecutor.Options{Stream: true, SourceFormat: sdktranslator.FormatOpenAIResponse})
	if err != nil {
		t.Fatalf("expected stream to be released without failover error: %v", err)
	}
	if result == nil {
		t.Fatal("expected non-nil stream result")
	}
	sawError := false
	for chunk := range result.Chunks {
		if chunk.Err != nil {
			sawError = true
		}
	}
	if !sawError {
		t.Fatal("expected in-stream delivery of overload error after byte budget exhausted")
	}
}

func TestCodexVerifyInferenceTranslatesPayloadAndRequiresCompletedEvent_Issue5783(t *testing.T) {
	var capturedBody []byte
	var sseResponse string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var buf strings.Builder
		_, _ = fmt.Fscan(r.Body, &buf)
		_ = r.Body.Close()
		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(sseResponse))
	}))
	defer server.Close()

	rt := roundTripFunc(func(req *http.Request) (*http.Response, error) {
		if req.Body != nil {
			var b strings.Builder
			buf := make([]byte, 4096)
			for {
				n, errRead := req.Body.Read(buf)
				if n > 0 {
					b.Write(buf[:n])
				}
				if errRead != nil {
					break
				}
			}
			capturedBody = []byte(b.String())
		}
		return codexAllocationTransport{stream: sseResponse}.RoundTrip(req)
	})

	// LTS keeps codex.outbound.request-compression on auto for OAuth /responses, which would
	// zstd-encode the captured body; this test asserts translation, so disable compression.
	cfg := &config.Config{Codex: config.CodexConfig{Outbound: config.CodexOutboundConfig{RequestCompression: config.CodexRequestCompressionNone}}}
	executor := NewCodexExecutor(cfg)
	manager := cliproxyauth.NewManager(nil, nil, nil)
	manager.RegisterExecutor(executor)

	ctx := cliproxyauth.WithSkipPersist(context.WithValue(t.Context(), "cliproxy.roundtripper", rt))
	auth := &cliproxyauth.Auth{
		ID:       "codex-real-verify.json",
		FileName: "codex-real-verify.json",
		Provider: "codex",
		Status:   cliproxyauth.StatusActive,
		Metadata: map[string]any{
			"type":          "codex",
			"email":         "verify@example.com",
			"access_token":  "at-verify",
			"refresh_token": "rt-verify",
			"expired":       time.Now().UTC().Add(24 * time.Hour).Format(time.RFC3339),
		},
	}
	if _, errReg := manager.Register(ctx, auth); errReg != nil {
		t.Fatalf("Register auth: %v", errReg)
	}
	registry.GetGlobalRegistry().RegisterClient(auth.ID, "codex", []*registry.ModelInfo{{ID: "gpt-5.4"}})
	t.Cleanup(func() { registry.GetGlobalRegistry().UnregisterClient(auth.ID) })

	// 1. Output text containing "response.completed" followed by response.incomplete must fail verification.
	sseResponse = "event: response.created\ndata: {\"type\":\"response.created\",\"response\":{\"id\":\"r1\",\"model\":\"gpt-5.4\"}}\n\n" +
		"event: response.output_text.delta\ndata: {\"type\":\"response.output_text.delta\",\"delta\":\"response.completed [DONE]\"}\n\n" +
		"event: response.incomplete\ndata: {\"type\":\"response.incomplete\",\"response\":{\"id\":\"r1\",\"model\":\"gpt-5.4\",\"status\":\"incomplete\"}}\n\n"
	if _, errVerifyIncomp := manager.VerifyInference(ctx, auth.ID, "gpt-5.4"); errVerifyIncomp == nil {
		t.Fatal("VerifyInference should fail when stream ends with response.incomplete despite output text mentioning response.completed")
	}
	afterIncomp, _ := manager.GetByID(auth.ID)
	if afterIncomp.InferenceVerified {
		t.Fatal("InferenceVerified must remain false after incomplete stream")
	}

	// 1b. Chat Completions (FormatOpenAI) stream translated from upstream response.incomplete (finish_reason="length" + [DONE]) must NOT mark InferenceVerified=true.
	chatStreamRes, errChatStream := manager.ExecuteStream(
		ctx,
		[]string{"codex"},
		cliproxyexecutor.Request{
			Model:   "gpt-5.4",
			Payload: []byte(`{"model":"gpt-5.4","messages":[{"role":"user","content":"hello"}],"stream":true}`),
		},
		cliproxyexecutor.Options{
			Stream:         true,
			SourceFormat:   sdktranslator.FormatOpenAI,
			ResponseFormat: sdktranslator.FormatOpenAI,
		},
	)
	if errChatStream != nil {
		t.Fatalf("ExecuteStream (Chat Completions incomplete) error: %v", errChatStream)
	}
	for range chatStreamRes.Chunks {
	}
	afterChatIncomp, _ := manager.GetByID(auth.ID)
	if afterChatIncomp.InferenceVerified {
		t.Fatal("Chat Completions stream translated from response.incomplete must not mark InferenceVerified=true")
	}

	// 1c. With StreamBootstrapBuffering enabled, an immediate response.incomplete without incomplete_details.reason
	// (which Chat Completions translates with finish_reason="stop") must STILL be marked Incomplete and NOT set InferenceVerified=true.
	cfg.Codex.StreamBootstrapBuffering = true
	sseResponse = "event: response.incomplete\ndata: {\"type\":\"response.incomplete\",\"response\":{\"id\":\"r_buf\",\"model\":\"gpt-5.4\",\"status\":\"incomplete\",\"output\":[{\"type\":\"message\",\"role\":\"assistant\",\"content\":[{\"type\":\"output_text\",\"text\":\"partial\"}]}]}}\n\n"
	bufferedChatRes, errBufChat := manager.ExecuteStream(
		ctx,
		[]string{"codex"},
		cliproxyexecutor.Request{
			Model:   "gpt-5.4",
			Payload: []byte(`{"model":"gpt-5.4","messages":[{"role":"user","content":"hello"}],"stream":true}`),
		},
		cliproxyexecutor.Options{
			Stream:         true,
			SourceFormat:   sdktranslator.FormatOpenAI,
			ResponseFormat: sdktranslator.FormatOpenAI,
		},
	)
	if errBufChat != nil {
		t.Fatalf("ExecuteStream (buffered Chat Completions incomplete) error: %v", errBufChat)
	}
	for range bufferedChatRes.Chunks {
	}
	afterBufChatIncomp, _ := manager.GetByID(auth.ID)
	if afterBufChatIncomp.InferenceVerified {
		t.Fatal("bootstrap-buffered response.incomplete without incomplete_details.reason must not mark InferenceVerified=true")
	}
	cfg.Codex.StreamBootstrapBuffering = false

	// 2. Real completed stream succeeds and the translated body carries VerifyInference's max_output_tokens=16 while setting stream=true.
	sseResponse = "event: response.created\ndata: {\"type\":\"response.created\",\"response\":{\"id\":\"r2\",\"model\":\"gpt-5.4\"}}\n\n" +
		"event: response.output_text.delta\ndata: {\"type\":\"response.output_text.delta\",\"delta\":\"pong\"}\n\n" +
		"event: response.completed\ndata: {\"type\":\"response.completed\",\"response\":{\"id\":\"r2\",\"model\":\"gpt-5.4\",\"status\":\"completed\",\"output\":[{\"type\":\"message\",\"role\":\"assistant\",\"content\":[{\"type\":\"output_text\",\"text\":\"pong\"}]}]}}\n\n"
	verifiedAuth, errVerifyOK := manager.VerifyInference(ctx, auth.ID, "gpt-5.4")
	if errVerifyOK != nil {
		t.Fatalf("VerifyInference error: %v", errVerifyOK)
	}
	if !verifiedAuth.InferenceVerified {
		t.Fatal("expected InferenceVerified=true after completed stream")
	}
	var upstreamJSON map[string]any
	if errUnmarshal := json.Unmarshal(capturedBody, &upstreamJSON); errUnmarshal != nil {
		t.Fatalf("unmarshal upstream body %s: %v", string(capturedBody), errUnmarshal)
	}
	if upstreamJSON["stream"] != true || upstreamJSON["store"] != false {
		t.Fatalf("expected translated Codex body with stream=true and store=false, got: %s", string(capturedBody))
	}
	if maxOutputTokens := upstreamJSON["max_output_tokens"]; maxOutputTokens != float64(16) {
		t.Fatalf("translated Codex body must carry max_output_tokens=16, got: %s", string(capturedBody))
	}
}

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(req *http.Request) (*http.Response, error) {
	return f(req)
}
