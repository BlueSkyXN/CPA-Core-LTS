package executor

import (
	"bytes"
	"context"
	"errors"
	"testing"

	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/runtime/executor/helps"
	auth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	x "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/usage"
	tr "github.com/router-for-me/CLIProxyAPI/v8/sdk/translator"
)

func localSummaryProviders() []compactTestExecutor {
	cfg := &config.Config{}
	return []compactTestExecutor{
		NewClaudeExecutor(cfg), NewOpenAICompatExecutor("openai-compat", cfg),
		NewAntigravityExecutor(cfg), NewKimiExecutor(cfg), NewMetaExecutor(cfg),
		NewDevinExecutor(cfg), NewGeminiExecutor(cfg), NewGeminiVertexExecutor(cfg),
		NewAIStudioExecutor(cfg, "aistudio", nil),
	}
}

func requireRejectedCompaction(t *testing.T, ex compactTestExecutor, body string, wsRetry bool) {
	t.Helper()
	a := &auth.Auth{ID: t.Name(), Provider: ex.Identifier(), Attributes: map[string]string{"api_key": "fixture", "base_url": "http://127.0.0.1:1"}}
	ctx := compactionTransport(t, func(string, []byte) string { t.Error("invalid turn sent upstream"); return "" })
	ctx = helps.WithExecutionUsageSink(ctx, func(r usage.Record) {
		if !r.Failed {
			t.Error("invalid turn recorded as a success")
		}
	})
	req := x.Request{Model: "fixture", Format: tr.FormatOpenAIResponse, Payload: []byte(body)}
	opts := x.Options{SourceFormat: tr.FormatOpenAIResponse, OriginalRequest: req.Payload}
	for _, stream := range []bool{false, true} {
		opts.Stream = stream
		compactTestRun(t, ctx, ex, a, req, opts, 400)
	}
	if wsRetry {
		stream, err := ex.ExecuteStream(x.WithDownstreamWebsocket(ctx), a, req, opts)
		var turn *x.UpstreamWebsocketTurnError
		if stream != nil || !errors.As(err, &turn) || !turn.FullContextRequired || turn.EventID != "ev_retry" {
			t.Fatalf("expected a recoverable websocket rejection, got %v", err)
		}
	}
}

func TestLocalCompactionRequiresUsableHistory(t *testing.T) {
	for _, ex := range localSummaryProviders() {
		t.Run(ex.Identifier(), func(t *testing.T) {
			for _, value := range []string{
				`{"event_id":"ev_retry","previous_response_id":"resp_other","input":[{"type":"compaction_trigger"}]}`,
				`{"event_id":"ev_retry","previous_response_id":"resp_other","input":[{"role":"user","content":"delta"},{"type":"compaction_trigger"}]}`,
				`{"event_id":"ev_retry","type":"response.append","input":[{"role":"user","content":"delta"},{"type":"compaction_trigger"}]}`,
			} {
				requireRejectedCompaction(t, ex, value, true)
			}
			for _, value := range []string{
				`{"input":[{"type":"compaction_trigger"}]}`,
				`{"input":[{"type":"additional_tools"},{"type":"configuration_update"},{"type":"reasoning"},{"type":"compaction_trigger"}]}`,
				`{"input":[{"type":"context_compaction"},{"type":"compaction_trigger"}]}`,
				`{"input":[{"type":"item_reference","id":"msg_older"},{"type":"compaction_trigger"}]}`,
				`{"input":[{"role":"user","content":[{"type":"input_image"},{"type":"input_file","filename":"file"},{"type":"input_audio","input_audio":{"format":"wav"}}]},{"type":"compaction_trigger"}]}`,
				`{"input":[{"type":"compaction_summary","encrypted_content":"foreign"},{"type":"compaction_trigger"}]}`,
				`{"input":[{"role":"user","content":[{"type":"input_text","text":"  "}]},{"type":"compaction_trigger"}]}`,
			} {
				requireRejectedCompaction(t, ex, value, false)
			}
		})
	}
}

func TestLocalCompactionPluginOwnsTranscript(t *testing.T) {
	req := x.Request{Model: "fixture", Payload: []byte(`{"previous_response_id":"resp_other","input":[{"type":"compaction_trigger"}]}`)}
	a := &auth.Auth{ID: t.Name(), Provider: "openai-compat", Attributes: map[string]string{"base_url": "http://127.0.0.1:1", "api_key": "fixture"}}
	ex := NewOpenAICompatExecutor("openai-compat", &config.Config{})
	calls := 0
	ctx := compactionTransport(t, func(_ string, b []byte) string {
		calls++
		if !bytes.Contains(b, []byte("plugin transcript")) || bytes.Contains(b, []byte("resp_other")) {
			t.Error("plugin transcript lost")
		}
		return chatSummaryReply
	})
	for _, decision := range []x.CompactionHookResponse{
		{Handled: true, Summary: "checkpoint"},
		{Handled: true, SummaryBody: []byte(`{"input":[{"role":"user","content":"plugin transcript"}]}`)},
	} {
		o := x.Options{SourceFormat: tr.FormatOpenAIResponse, CompactionHooks: &x.CompactionHooks{Compact: func(context.Context, x.CompactionHookRequest) x.CompactionHookResponse { return decision }}}
		checkCompactionCapsule(t, compactTestRun(t, ctx, ex, a, req, o, 200), false)
	}
	if calls != 1 {
		t.Fatalf("upstream calls = %d", calls)
	}
}

func TestLocalCompactionRetainedNativeHistory(t *testing.T) {
	for _, tc := range []struct {
		input string
		want  bool
	}{
		{`{"input":[]}`, false},
		{`{"input":[{"role":"user","content":[{"type":"input_image","image_url":"data:image/png;base64,YQ=="}]}]}`, true},
		{`{"input":[{"role":"user","content":[{"type":"input_file","file_id":"file_1"}]}]}`, true},
		{`{"input":[{"role":"user","content":[{"type":"input_audio","input_audio":{"data":"YQ=="}}]}]}`, true},
		{`{"input":" "}`, false},
		{`{"input":[{"type":"context_compaction","id":"marker"}]}`, false},
		{`{"input":[{"type":"context_compaction","encrypted_content":"native"}]}`, true},
		{`{"input":[{"type":"compaction","encrypted_content":"native"}]}`, true},
		{`{"input":[{"type":"function_call_output","output":"result"}]}`, true},
	} {
		if got := helps.HasResponsesCompactionConversationInput([]byte(tc.input)); got != tc.want {
			t.Fatalf("input %s: got %t", tc.input, got)
		}
	}
}

func TestSyntheticCompactionParentRequiresReplay(t *testing.T) {
	cfg := &config.Config{}
	providers := append(localSummaryProviders(), NewGoogleUltraExecutor(cfg), NewXAIExecutor(cfg), NewCodexExecutor(cfg), NewCopilotExecutor(cfg))
	for _, ex := range providers {
		t.Run(ex.Identifier(), func(t *testing.T) {
			requireRejectedCompaction(t, ex, `{"event_id":"ev_retry","previous_response_id":"resp_ag_compact_fixture","input":[{"role":"user","content":"delta"}]}`, true)
		})
	}
	for _, body := range []string{
		`{"previous_response_id":"resp_native"}`,
		`{"input":"resp_ag_compact_fixture"}`,
		`{"input":[{"type":"function_call_output","output":"resp_ag_compact_fixture"}]}`,
	} {
		if err := helps.RejectSyntheticCompactionPreviousResponseID(t.Context(), []byte(body)); err != nil {
			t.Fatal(err)
		}
	}
	compactTestStatus(t, helps.RejectSyntheticCompactionPreviousResponseID(t.Context(), []byte(`{"previous_response_id":"resp_ag_comp\u0061ct_fixture"}`)), 400)
}
