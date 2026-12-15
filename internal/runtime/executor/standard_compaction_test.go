package executor

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"testing"

	"github.com/MoeForge/moego/ojson"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/runtime/executor/helps"
	auth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	x "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
	tr "github.com/router-for-me/CLIProxyAPI/v8/sdk/translator"
)

const (
	compactionHistory = `{"type":"message","role":"user","content":[{"type":"input_text","text":"prior request"}]},
 {"type":"function_call","name":"lookup","arguments":"{}","call_id":"call_fixture"},
 {"type":"function_call_output","call_id":"call_fixture","output":"fixture result"}`
	compactionToolset = `"tools":[{"type":"function","name":"lookup","parameters":{"type":"object","properties":{}}},{"type":"function","name":"not_allowed","parameters":{"type":"object"}},{"type":"web_search"}],"tool_choice":{"type":"allowed_tools","mode":"auto","tools":[{"type":"function","name":"lookup"}]}`
	chatSummaryReply  = `{"id":"chatcmpl-x","model":"fixture","object":"chat.completion","choices":[{"index":0,"message":{"role":"assistant","content":"checkpoint"},"finish_reason":"stop"}],"usage":{"prompt_tokens":11,"completion_tokens":3,"total_tokens":14}}`
)

type compactTestExecutor interface {
	summaryExecutor
	ExecuteStream(context.Context, *auth.Auth, x.Request, x.Options) (*x.StreamResult, error)
	CountTokens(context.Context, *auth.Auth, x.Request, x.Options) (x.Response, error)
}

func compactTestRequest(model, mode string) (x.Request, x.Options) {
	input := compactionHistory
	o := x.Options{SourceFormat: tr.FormatOpenAIResponse, Stream: mode == "sse"}
	if mode == "compact" {
		o.Alt = "responses/compact"
	} else {
		input += `,{"type":"compaction_trigger"}`
	}
	payload := fmt.Sprintf(`{"model":%q,"input":[%s],%s,"stream":%t}`, model, input, compactionToolset, o.Stream)
	return x.Request{Model: model, Format: tr.FormatOpenAIResponse, Payload: []byte(payload)}, o
}

func compactionTransport(t *testing.T, answer func(string, []byte) string) context.Context {
	t.Helper()
	return context.WithValue(t.Context(), "cliproxy.roundtripper", roundTripFunc(func(r *http.Request) (*http.Response, error) {
		b, err := io.ReadAll(r.Body)
		if err != nil {
			return nil, err
		}
		reply := answer(r.URL.Path, b)
		return &http.Response{StatusCode: 200, Request: r, Header: http.Header{"Content-Type": {"application/json"}}, Body: io.NopCloser(strings.NewReader(reply))}, nil
	}))
}

func compactTestStatus(t *testing.T, err error, want int) {
	t.Helper()
	var s interface{ StatusCode() int }
	if !errors.As(err, &s) || s.StatusCode() != want {
		t.Fatalf("want status %d, got %v", want, err)
	}
}

func compactTestRun(t *testing.T, ctx context.Context, ex compactTestExecutor, a *auth.Auth, req x.Request, o x.Options, wantStatus int) ojson.Result {
	t.Helper()
	saved, original := bytes.Clone(req.Payload), bytes.Clone(o.OriginalRequest)
	defer func() {
		if !bytes.Equal(saved, req.Payload) || !bytes.Equal(original, o.OriginalRequest) {
			t.Error("modified caller payload")
		}
	}()
	if !o.Stream {
		res, err := ex.Execute(ctx, a, req, o)
		if wantStatus != 200 {
			compactTestStatus(t, err, wantStatus)
			if len(res.Payload) != 0 {
				t.Fatal("returned a failed summary")
			}
			return ojson.Result{}
		}
		if err != nil {
			t.Fatal(err)
		}
		return ojson.ParseBytes(res.Payload)
	}
	stream, err := ex.ExecuteStream(ctx, a, req, o)
	if wantStatus != 200 {
		compactTestStatus(t, err, wantStatus)
		if stream != nil {
			t.Fatal("stream opened before validation")
		}
		return ojson.Result{}
	}
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(stream.Headers.Get("Content-Type"), "text/event-stream") {
		t.Fatal("missing SSE content type")
	}
	var frames []string
	var result ojson.Result
	for chunk := range stream.Chunks {
		if chunk.Err != nil {
			t.Fatal(chunk.Err)
		}
		for line := range strings.SplitSeq(string(chunk.Payload), "\n") {
			if data, ok := strings.CutPrefix(line, "data: "); ok {
				ev := ojson.Parse(data)
				if ev.Get("type").Str != "keepalive" || ex.Identifier() != "xai" {
					frames = append(frames, ev.Get("type").Str)
				}
				if ev.Get("type").Str == "response.completed" {
					result = ev.Get("response")
				}
			}
		}
	}
	if got := strings.Join(frames, ","); got != "response.created,response.in_progress,response.output_item.added,response.output_item.done,response.completed" {
		t.Fatalf("event sequence = %q", got)
	}
	return result
}

func checkCompactionCapsule(t *testing.T, result ojson.Result, stream bool) string {
	t.Helper()
	if (!stream && result.Get("object").Str != "response.compaction") || len(result.Get("output").Array()) != 1 || result.Get("output.0.type").Str != "compaction" {
		t.Fatalf("invalid response shape %s", result.Raw)
	}
	sealed := result.Get("output.0.encrypted_content").Str
	text, err := helps.UnsealAntigravityCompaction(sealed)
	if err != nil || strings.TrimSpace(text) != "checkpoint" {
		t.Fatalf("unexpected summary, err=%v", err)
	}
	return sealed
}

func compactionReplay(model, sealed string) x.Request {
	return x.Request{Model: model, Format: tr.FormatOpenAIResponse, Payload: fmt.Appendf(nil, `{"model":%q,"input":[{"type":"compaction","encrypted_content":%q},{"type":"compaction","encrypted_content":"foreign-fixture"},{"role":"user","content":"continue"}]}`, model, sealed)}
}

func TestStandardCompactionRejectsMissingHistory(t *testing.T) {
	ex := NewGeminiExecutor(&config.Config{})
	a := &auth.Auth{ID: t.Name(), Provider: "gemini", Attributes: map[string]string{"api_key": "fixture"}}
	ctx := compactionTransport(t, func(string, []byte) string { t.Error("unexpected summary request"); return geminiSummaryReply })
	for _, body := range []string{
		`{"input":[{"type":"compaction_trigger"}]}`,
		`{"input":[{"type":"reasoning","summary":[]},{"type":"compaction_trigger"}]}`,
		`{"input":[{"type":"compaction","encrypted_content":"foreign"},{"type":"compaction_trigger"}]}`,
		`{"input":[{"role":"user","content":" "},{"type":"compaction_trigger"}]}`,
		`{"input":[{"role":"user","content":"update"},{"type":"compaction_trigger"}],"previous_response_id":"resp_previous"}`,
		`{"input":[{"type":"compaction","encrypted_content":"cpa-ag-compact-v1:bad"},{"type":"compaction_trigger"}]}`,
	} {
		req := x.Request{Model: "gemini-2.5-pro", Payload: []byte(body)}
		for _, stream := range []bool{false, true} {
			compactTestRun(t, ctx, ex, a, req, x.Options{SourceFormat: tr.FormatOpenAIResponse, Stream: stream}, 400)
		}
	}
}
