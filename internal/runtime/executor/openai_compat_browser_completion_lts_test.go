package executor

import (
	"cmp"
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"

	"github.com/MoeForge/moego/ojson"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	cliproxyauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	cliproxyexecutor "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
	sdktranslator "github.com/router-for-me/CLIProxyAPI/v8/sdk/translator"
)

const (
	bcMarker  = `::browser-complete{title="Checked example page"}`
	bcUA      = "Codex Desktop/1"
	bcUser    = `{"type":"message","role":"user","content":"Check the page"}`
	bcCUA     = `{"type":"function_call","call_id":"cua-1","namespace":"mcp__cua_repl","name":"js","arguments":"{}"}`
	bcCUAOut  = `{"type":"function_call_output","call_id":"cua-1","output":"ok"}`
	bcExec    = `{"type":"function_call","call_id":"exec-1","name":"exec_command","arguments":"{}"}`
	bcExecOut = `{"type":"function_call_output","call_id":"exec-1","output":"error: failed"}`
)

type browserCompletionCase struct {
	name, input, ua, content, wantText, finish, reasoning, wantPhase, wantStatus string
	stream, noDone, midFail, singleChunk                                         bool
}

type browserCompletionRun struct {
	events   []ojson.Result
	terminal ojson.Result
	status   string
	text     string
	textDone *string
	partDone *string
	itemDone *string
	err      error
}

func TestResponsesControlBrowserCompletion(t *testing.T) {
	base := browserCompletionInput(bcUser, bcCUA, bcCUAOut, bcExec, bcExecOut)
	previous := browserCompletionInput(bcUser, bcCUA, bcCUAOut, bcUser)
	unmatched := browserCompletionInput(bcUser, bcCUA, `{"type":"function_call_output","call_id":"other","output":"ok"}`, bcExec, bcExecOut)
	existing := browserCompletionInput(bcUser, bcCUA, bcCUAOut, fmt.Sprintf(
		`{"type":"message","role":"assistant","phase":"commentary","status":"completed","content":[{"type":"output_text","text":%q}]}`, bcMarker))
	leading := bcMarker + "\nFound the problem and fixed it.\n\nThe request is now recorded."
	middle := "Checked the request.\n" + bcMarker + "\nThe request is now recorded."
	trailing := "Checked the request and updated the records.\n" + bcMarker
	longBody := "Checked the request.\n\n" + strings.Repeat("Detailed verification result. ", 40)
	long := bcMarker + "\n" + longBody
	fenced := "Example:\n```text\n" + bcMarker + "\n```\nDone."
	tildeFenced := "Example:\n~~~~\n" + bcMarker + "\n~~~~\nDone."
	blockquote := "> " + bcMarker + "\nDone."
	backticked := "`" + bcMarker + "` is an example.\nDone."

	for _, tc := range []browserCompletionCase{
		{name: "execute", wantPhase: "commentary"},
		{name: "stream-split", stream: true, wantPhase: "commentary"},
		{name: "stream-split-reasoning", stream: true, reasoning: "Checked the page first.", wantPhase: "commentary"},
		{name: "clean-eof-no-done", stream: true, noDone: true, wantPhase: "commentary"},
		{name: "non-codex", stream: true, ua: "other-client/1"},
		{name: "no-current-turn-cua", stream: true, input: previous},
		{name: "unmatched-cua", stream: true, input: unmatched},
		{name: "existing-browser-complete", stream: true, input: existing},
		{name: "quoted-example", stream: true, content: "Use `::browser-complete{title=\"Checked example page\"}` when done."},
		{name: "stream-suffix", stream: true, content: bcMarker + " followed by text"},
		{name: "exclusive-marker-newline", stream: true, content: bcMarker + "\n", wantPhase: "commentary"},
		{name: "mixed-leading-lf", stream: true, content: leading, wantText: strings.TrimPrefix(leading, bcMarker+"\n")},
		{name: "mixed-leading-crlf", stream: true, content: strings.ReplaceAll(leading, "\n", "\r\n"), wantText: strings.ReplaceAll(strings.TrimPrefix(leading, bcMarker+"\n"), "\n", "\r\n")},
		{name: "mixed-leading-nonstream", content: leading, wantText: strings.TrimPrefix(leading, bcMarker+"\n")},
		{name: "mixed-middle", stream: true, content: middle, wantText: strings.Replace(middle, bcMarker+"\n", "", 1)},
		{name: "mixed-trailing", stream: true, content: trailing, wantText: strings.TrimSuffix(trailing, bcMarker)},
		{name: "mixed-long-body", stream: true, content: long, wantText: longBody},
		{name: "mixed-single-chunk", stream: true, singleChunk: true, content: longBody + "\n::browser-complete{title=\"修复同步并核实入库\"}\n已修复。", wantText: longBody + "\n已修复。", reasoning: "Checked sync."},
		{name: "mixed-late-split", stream: true, content: longBody + "\n" + bcMarker + "\nDone.", wantText: longBody + "\nDone."},
		{name: "mixed-interrupted-candidate", stream: true, content: trailing, midFail: true},
		{name: "oversized-whitespace", stream: true, content: bcMarker + "\n" + strings.Repeat(" ", 515)},
		{name: "mixed-plain-client", stream: true, content: middle, ua: "other-client/1"},
		{name: "mixed-indented-code", stream: true, content: "Example:\n\n    " + bcMarker + "\nDone."},
		{name: "mixed-fenced-then-real", stream: true, content: fenced + "\n" + bcMarker + "\nOK.", wantText: fenced + "\nOK."},
		{name: "mixed-no-current-turn-cua", stream: true, input: previous, content: leading},
		{name: "mixed-unmatched-cua", stream: true, input: unmatched, content: leading},
		{name: "fenced-code", stream: true, content: fenced},
		{name: "tilde-fenced-code", stream: true, content: tildeFenced},
		{name: "blockquote", stream: true, content: blockquote},
		{name: "inline-code", stream: true, content: backticked},
		{name: "over-limit", stream: true, content: `::browser-complete{title="` + strings.Repeat("a", 513) + `"}`},
		{name: "empty-title", stream: true, content: `::browser-complete{title=" "}`},
		{name: "escaped-title", stream: true, content: `::browser-complete{title="Checked \"example\" page"}`, wantPhase: "commentary"},
		{name: "suffixed-body", content: bcMarker + " Explanation follows."},
		{name: "malformed-title", stream: true, content: `::browser-complete{title="Checked "example" page"}`},
		{name: "finish-reason-length", stream: true, finish: "length", wantStatus: "incomplete"},
		{name: "midstream-failure", stream: true, midFail: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			tc.input = cmp.Or(tc.input, base)
			tc.ua = cmp.Or(tc.ua, bcUA)
			tc.content = cmp.Or(tc.content, bcMarker)
			tc.finish = cmp.Or(tc.finish, "stop")
			tc.wantStatus = cmp.Or(tc.wantStatus, "completed")
			assertBrowserCompletionResult(t, tc, runBrowserCompletion(t, newBrowserCompletionServer(t, tc).URL, tc))
		})
	}
}

func assertBrowserCompletionResult(t *testing.T, tc browserCompletionCase, run browserCompletionRun) {
	t.Helper()
	wantText := tc.wantText
	if wantText == "" {
		wantText = tc.content
	}
	if tc.midFail {
		if run.err == nil || run.text != tc.content {
			t.Fatalf("terminal error=%v, text=%q; want error with %q", run.err, run.text, tc.content)
		}
		return
	}
	if run.err != nil || !run.terminal.Exists() || run.status != tc.wantStatus {
		t.Fatalf("error=%v, status=%q, terminal=%v; want %q", run.err, run.status, run.terminal.Exists(), tc.wantStatus)
	}
	msgPath, wantTypes := "output.0", `["message"]`
	if tc.reasoning != "" {
		msgPath, wantTypes = "output.1", `["reasoning","message"]`
		if got := run.terminal.Get("output.0.summary.0.text").String(); got != tc.reasoning {
			t.Errorf("reasoning text = %q, want %q", got, tc.reasoning)
		}
	}
	if got := run.terminal.Get("output.#.type").String(); got != wantTypes {
		t.Errorf("output order types = %s, want %s", got, wantTypes)
	}
	if got := run.terminal.Get(msgPath + ".content.0.text").String(); got != wantText {
		t.Errorf("terminal text = %q, want %q", got, wantText)
	}
	phases := []string{run.terminal.Get(msgPath + ".phase").String()}
	if tc.stream {
		var lifecycle []string
		for i, event := range run.events {
			if i > 0 && event.Get("sequence_number").Int() <= run.events[i-1].Get("sequence_number").Int() {
				t.Fatalf("non-monotonic sequence at %s", event.Get("type"))
			}
			if typ := event.Get("type").String(); (typ == "response.output_item.added" || typ == "response.output_item.done") && event.Get("item.type").String() == "message" {
				lifecycle = append(lifecycle, typ)
				phases = append(phases, event.Get("item.phase").String())
				if event.Get("item.id").String() != run.terminal.Get(msgPath+".id").String() {
					t.Error("message ID changed")
				}
			}
		}
		if !slices.Equal(lifecycle, []string{"response.output_item.added", "response.output_item.done"}) {
			t.Errorf("message events: %v", lifecycle)
		}
		if run.text != wantText {
			t.Errorf("stream text = %q, want %q", run.text, wantText)
		}
		for name, done := range map[string]*string{
			"output_text.done":  run.textDone,
			"content_part.done": run.partDone,
			"output_item.done":  run.itemDone,
		} {
			if done == nil {
				t.Errorf("missing %s message", name)
			} else if *done != wantText {
				t.Errorf("%s text = %q, want %q", name, *done, wantText)
			}
		}
	}
	wantPhases := 1
	if tc.stream {
		wantPhases = 3
	}
	if len(phases) != wantPhases || slices.ContainsFunc(phases, func(phase string) bool { return phase != tc.wantPhase }) {
		t.Errorf("message phases = %q, want %d of %q", phases, wantPhases, tc.wantPhase)
	}
	usage := run.terminal.Get("usage")
	if usage.Get("input_tokens").Int() != 11 || usage.Get("output_tokens").Int() != 7 || usage.Get("total_tokens").Int() != 18 {
		t.Errorf("usage = %s", usage.Raw)
	}
	if tc.reasoning != "" && usage.Get("output_tokens_details.reasoning_tokens").Int() != 3 {
		t.Errorf("reasoning usage = %s", usage.Raw)
	}
}

func runBrowserCompletion(t *testing.T, baseURL string, tc browserCompletionCase) browserCompletionRun {
	t.Helper()
	exec := NewOpenAICompatExecutor("openai-compatibility", &config.Config{})
	cred := &cliproxyauth.Auth{Provider: "openai-compatibility", Attributes: map[string]string{"base_url": baseURL + "/v1", "api_key": "test-key"}}
	req := cliproxyexecutor.Request{Model: "test-model", Payload: []byte(tc.input)}
	opts := cliproxyexecutor.Options{Stream: tc.stream, SourceFormat: sdktranslator.FormatOpenAIResponse, ResponseFormat: sdktranslator.FormatOpenAIResponse, Headers: http.Header{"User-Agent": {tc.ua}}}
	var run browserCompletionRun
	if !tc.stream {
		resp, err := exec.Execute(context.Background(), cred, req, opts)
		if err != nil {
			t.Fatal(err)
		}
		run.terminal = ojson.Parse(string(resp.Payload))
		run.status = run.terminal.Get("status").String()
		return run
	}
	result, err := exec.ExecuteStream(context.Background(), cred, req, opts)
	if err != nil {
		t.Fatal(err)
	}
	for chunk := range result.Chunks {
		if chunk.Err != nil {
			run.err = chunk.Err
			continue
		}
		_, raw, ok := strings.Cut(string(chunk.Payload), "data: ")
		raw, _, _ = strings.Cut(raw, "\n")
		raw = strings.TrimSpace(raw)
		if !ok || raw == "" || raw == "[DONE]" {
			continue
		}
		event := ojson.Parse(raw)
		run.events = append(run.events, event)
		switch event.Get("type").String() {
		case "response.output_text.delta":
			run.text += event.Get("delta").String()
		case "response.output_text.done":
			text := event.Get("text").String()
			run.textDone = &text
		case "response.content_part.done":
			if event.Get("part.type").String() == "output_text" {
				text := event.Get("part.text").String()
				run.partDone = &text
			}
		case "response.output_item.done":
			if event.Get("item.type").String() == "message" {
				text := event.Get("item.content.0.text").String()
				run.itemDone = &text
			}
		}
		if slices.Contains([]string{"response.completed", "response.incomplete", "response.failed"}, event.Get("type").String()) {
			run.terminal = event.Get("response")
			run.status = run.terminal.Get("status").String()
		}
	}
	return run
}

func newBrowserCompletionServer(t *testing.T, tc browserCompletionCase) *httptest.Server {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		if !tc.stream {
			w.Header().Set("Content-Type", "application/json")
			_, _ = fmt.Fprintf(w, `{"id":"chatcmpl-test","object":"chat.completion","model":"test-model","choices":[{"index":0,"message":{"role":"assistant","content":%q},"finish_reason":%q}],"usage":{"prompt_tokens":11,"completion_tokens":7,"total_tokens":18,"completion_tokens_details":{"reasoning_tokens":3}}}`, tc.content, tc.finish)
			return
		}
		w.Header().Set("Content-Type", "text/event-stream")
		send := func(format string, args ...any) {
			_, _ = fmt.Fprintf(w, format+"\n\n", args...)
			w.(http.Flusher).Flush()
		}
		for _, delta := range []struct{ field, text string }{{"reasoning_content", tc.reasoning}, {"content", tc.content}} {
			chunks := []string{delta.text}
			if !tc.singleChunk {
				chunks = strings.Split(delta.text, "")
			}
			for _, chunk := range chunks {
				send(`data: {"id":"chatcmpl-test","object":"chat.completion.chunk","model":"test-model","choices":[{"index":0,"delta":{%q:%q},"finish_reason":null}]}`, delta.field, chunk)
			}
		}
		if tc.midFail {
			send(`data: {"error":{"message":"upstream interrupted"}}`)
			return
		}
		send(`data: {"id":"chatcmpl-test","object":"chat.completion.chunk","model":"test-model","choices":[{"index":0,"delta":{},"finish_reason":%q}]}`, tc.finish)
		send(`data: {"id":"chatcmpl-test","object":"chat.completion.chunk","model":"test-model","choices":[],"usage":{"prompt_tokens":11,"completion_tokens":7,"total_tokens":18,"completion_tokens_details":{"reasoning_tokens":3}}}`)
		if !tc.noDone {
			send("data: [DONE]")
		}
	}))
	t.Cleanup(server.Close)
	return server
}

func browserCompletionInput(items ...string) string {
	return `{"model":"test-model","input":[` + strings.Join(items, ",") + `]}`
}
