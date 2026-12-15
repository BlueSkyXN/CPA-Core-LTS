package pluginhost

import (
	"bytes"
	"context"
	"net/http"
	"testing"
	"time"

	"github.com/MoeForge/moego/ojson"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/runtime/executor/helps"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/usage"
	coreauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/diagnostics"
	coreexecutor "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
	coreusage "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/usage"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginabi"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginapi"
	sdktranslator "github.com/router-for-me/CLIProxyAPI/v8/sdk/translator"
)

type scriptedStreamExecutor struct {
	identifier string
	fn         func(ctx context.Context, req pluginapi.ExecutorRequest) (pluginapi.ExecutorStreamResponse, error)
}

func (s *scriptedStreamExecutor) Identifier() string { return s.identifier }
func (s *scriptedStreamExecutor) Execute(context.Context, pluginapi.ExecutorRequest) (pluginapi.ExecutorResponse, error) {
	return pluginapi.ExecutorResponse{}, nil
}
func (s *scriptedStreamExecutor) ExecuteStream(ctx context.Context, req pluginapi.ExecutorRequest) (pluginapi.ExecutorStreamResponse, error) {
	return s.fn(ctx, req)
}
func (s *scriptedStreamExecutor) CountTokens(context.Context, pluginapi.ExecutorRequest) (pluginapi.ExecutorResponse, error) {
	return pluginapi.ExecutorResponse{}, nil
}
func (s *scriptedStreamExecutor) HttpRequest(context.Context, pluginapi.ExecutorHTTPRequest) (pluginapi.ExecutorHTTPResponse, error) {
	return pluginapi.ExecutorHTTPResponse{}, nil
}

// TestCopilotArgonResponsesCompatibilityDefaultAndFailoverCacheObservation verifies
// all cache observation states across the pluginhost + Responses translator +
// diagnostics + failover boundary:
//  1. Positive cache read
//  2. Explicit zero cache read
//  3. Absent cache field -> Core usage stays "absent", while downstream Responses
//     SSE still emits compatibility default cached_tokens=0 and diagnostics records
//     chat_to_responses compatibility_default
//  4. Legacy record without CacheObservation stays unknown (nil)
//  5. Account A failure -> Account B failover success keeps per-attempt attribution isolated
func TestCopilotArgonResponsesCompatibilityDefaultAndFailoverCacheObservation(t *testing.T) {
	usage.SetStatisticsEnabled(true)

	streamChunks := func(lines ...string) <-chan pluginapi.ExecutorStreamChunk {
		ch := make(chan pluginapi.ExecutorStreamChunk, len(lines))
		for _, l := range lines {
			ch <- pluginapi.ExecutorStreamChunk{Payload: []byte(l)}
		}
		close(ch)
		return ch
	}

	var nextHandler func(req pluginapi.ExecutorRequest) (pluginapi.ExecutorStreamResponse, error)
	host := New()
	host.runtimeConfig = &config.Config{}
	adapter := newCurrentExecutorAdapterForTest(
		host,
		"copilot",
		&scriptedStreamExecutor{
			identifier: "copilot",
			fn: func(_ context.Context, req pluginapi.ExecutorRequest) (pluginapi.ExecutorStreamResponse, error) {
				return nextHandler(req)
			},
		},
		[]sdktranslator.Format{sdktranslator.FormatOpenAI},
		[]sdktranslator.Format{sdktranslator.FormatOpenAI},
	)
	adapter.provider = "copilot"

	authA := &coreauth.Auth{ID: "argon-acct-a", Index: "idx-a", Provider: "copilot", Status: coreauth.StatusActive}
	authB := &coreauth.Auth{ID: "argon-acct-b", Index: "idx-b", Provider: "copilot", Status: coreauth.StatusActive}

	runResponsesStream := func(auth *coreauth.Auth, reqID string, store *diagnostics.Store) ([]byte, coreusage.Record, string, error) {
		recordCh := make(chan coreusage.Record, 4)
		payload := []byte(`{"model":"gemini-4-argon","stream":true,"input":"ping"}`)
		ctx := helps.WithExecutionUsageSink(context.Background(), func(rec coreusage.Record) {
			recordCh <- rec
		})
		var diagID string
		if store != nil {
			ctx = store.Begin(ctx, reqID, "caller-argon", "sess-argon", "gemini-4-argon", "openai-response", payload)
			diagID = diagnostics.FromContext(ctx).ID()
		}
		res, err := adapter.ExecuteStream(ctx, auth,
			coreexecutor.Request{Model: "gemini-4-argon", Payload: payload},
			coreexecutor.Options{
				Stream:          true,
				SourceFormat:    sdktranslator.FormatOpenAIResponse,
				ResponseFormat:  sdktranslator.FormatOpenAIResponse,
				OriginalRequest: payload,
				Metadata:        map[string]any{coreexecutor.RequestIDMetadataKey: reqID},
			})
		if err != nil {
			select {
			case rec := <-recordCh:
				return nil, rec, diagID, err
			case <-time.After(2 * time.Second):
				t.Fatalf("timed out waiting for failure usage record for %s", reqID)
				return nil, coreusage.Record{}, diagID, err
			}
		}
		var buf bytes.Buffer
		var streamErr error
		for chunk := range res.Chunks {
			if chunk.Err != nil {
				streamErr = chunk.Err
				break
			}
			buf.Write(chunk.Payload)
		}
		select {
		case rec := <-recordCh:
			return buf.Bytes(), rec, diagID, streamErr
		case <-time.After(2 * time.Second):
			t.Fatalf("timed out waiting for usage record for %s", reqID)
			return buf.Bytes(), coreusage.Record{}, diagID, streamErr
		}
	}

	// Case 1-3: positive, explicit zero, and absent (with Responses compatibility default).
	for _, tc := range []struct {
		name              string
		usageJSON         string
		wantReadState     string
		wantReadValue     *int64
		wantCompatDefault bool
	}{
		{
			name:              "positive",
			usageJSON:         `{"prompt_tokens":100,"completion_tokens":10,"total_tokens":110,"prompt_tokens_details":{"cached_tokens":60}}`,
			wantReadState:     "present",
			wantReadValue:     coreusage.Int64Ptr(60),
			wantCompatDefault: false,
		},
		{
			name:              "explicit_zero",
			usageJSON:         `{"prompt_tokens":100,"completion_tokens":10,"total_tokens":110,"prompt_tokens_details":{"cached_tokens":0}}`,
			wantReadState:     "present",
			wantReadValue:     coreusage.Int64Ptr(0),
			wantCompatDefault: false,
		},
		{
			name:              "absent_with_translator_compat_default",
			usageJSON:         `{"prompt_tokens":100,"completion_tokens":10,"total_tokens":110}`,
			wantReadState:     "absent",
			wantReadValue:     nil,
			wantCompatDefault: true,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			nextHandler = func(_ pluginapi.ExecutorRequest) (pluginapi.ExecutorStreamResponse, error) {
				return pluginapi.ExecutorStreamResponse{
					Headers: http.Header{"Content-Type": {"text/event-stream"}},
					Chunks: streamChunks(
						`data: {"id":"cmpl-1","object":"chat.completion.chunk","model":"gemini-4-argon","choices":[{"index":0,"delta":{"role":"assistant","content":"hi"},"finish_reason":null}]}`+"\n\n",
						`data: {"id":"cmpl-1","object":"chat.completion.chunk","model":"gemini-4-argon","choices":[{"index":0,"delta":{},"finish_reason":"stop"}],"usage":`+tc.usageJSON+"}\n\n",
						"data: [DONE]\n\n",
					),
				}, nil
			}
			store := diagnostics.NewStore()
			out, got, diagID, err := runResponsesStream(authA, "req-"+tc.name, store)
			if err != nil {
				t.Fatalf("ExecuteStream failed: %v", err)
			}
			// Downstream Responses completed frame always exposes input_tokens_details.cached_tokens for schema compat.
			var completed ojson.Result
			for _, line := range bytes.Split(out, []byte("\n")) {
				if bytes.HasPrefix(line, []byte("data: ")) {
					ev := ojson.ParseBytes(bytes.TrimPrefix(line, []byte("data: ")))
					if ev.Get("type").String() == "response.completed" {
						completed = ev
					}
				}
			}
			if !completed.Exists() {
				t.Fatalf("missing response.completed frame in:\n%s", out)
			}
			downstreamCached := completed.Get("response.usage.input_tokens_details.cached_tokens")
			if !downstreamCached.Exists() {
				t.Fatalf("downstream Responses payload missing input_tokens_details.cached_tokens: %s", completed.Raw)
			}
			if tc.wantCompatDefault && downstreamCached.Int() != 0 {
				t.Fatalf("compat default downstream cached_tokens = %d, want 0", downstreamCached.Int())
			}

			// Verify Core Usage record preserved true upstream CacheObservation (NOT poisoned by translator default!).
			if got.Detail.CacheObservation == nil {
				t.Fatalf("Core usage CacheObservation is nil")
			}
			if got.Detail.CacheObservation.Read.State != tc.wantReadState {
				t.Fatalf("Core usage Read.State = %q, want %q (obs=%+v)", got.Detail.CacheObservation.Read.State, tc.wantReadState, got.Detail.CacheObservation)
			}
			if tc.wantReadValue == nil {
				if got.Detail.CacheObservation.Read.Value != nil {
					t.Fatalf("Core usage Read.Value = %d, want nil", *got.Detail.CacheObservation.Read.Value)
				}
			} else if got.Detail.CacheObservation.Read.Value == nil || *got.Detail.CacheObservation.Read.Value != *tc.wantReadValue {
				t.Fatalf("Core usage Read.Value = %v, want %d", got.Detail.CacheObservation.Read.Value, *tc.wantReadValue)
			}

			// Verify diagnostics recorded compatibility_default when and only when upstream omitted cached_tokens.
			snap, found := store.Get(diagID)
			if !found {
				t.Fatal("diagnostics record missing")
			}
			sawCompat := false
			for _, ev := range snap.Events {
				if ev.Method == "chat_to_responses" && ev.Result == "compatibility_default" {
					sawCompat = true
				}
			}
			if sawCompat != tc.wantCompatDefault {
				t.Fatalf("diagnostics compatibility_default = %v, want %v (events=%+v)", sawCompat, tc.wantCompatDefault, snap.Events)
			}
		})
	}

	// Case 4: Legacy record without CacheObservation keeps nil (unknown) through usage stats.
	legacyStats := usage.NewRequestStatistics()
	legacyStats.Record(context.Background(), coreusage.Record{
		APIKey: "k", Model: "gemini-4-argon",
		Detail: coreusage.Detail{InputTokens: 100, OutputTokens: 10, TotalTokens: 110},
	})
	if legacyStats.Snapshot().APIs["k"].Models["gemini-4-argon"].Details[0].CacheObservation != nil {
		t.Fatal("legacy record without CacheObservation must remain nil (unknown)")
	}

	// Case 5: Failover — Account A fails with 502, Account B succeeds with cached_tokens=35.
	nextHandler = func(_ pluginapi.ExecutorRequest) (pluginapi.ExecutorStreamResponse, error) {
		return pluginapi.ExecutorStreamResponse{}, pluginabi.NewError("upstream_error", "Copilot upstream failed", http.StatusBadGateway)
	}
	_, recA, _, errA := runResponsesStream(authA, "req-failover-a", nil)
	if errA == nil {
		t.Fatal("expected attempt A to fail")
	}
	nextHandler = func(_ pluginapi.ExecutorRequest) (pluginapi.ExecutorStreamResponse, error) {
		return pluginapi.ExecutorStreamResponse{
			Headers: http.Header{"Content-Type": {"text/event-stream"}},
			Chunks: streamChunks(
				`data: {"id":"cmpl-b","object":"chat.completion.chunk","model":"gemini-4-argon","choices":[{"index":0,"delta":{"role":"assistant","content":"ok-b"},"finish_reason":"stop"}],"usage":{"prompt_tokens":100,"completion_tokens":12,"total_tokens":112,"prompt_tokens_details":{"cached_tokens":35}}}`+"\n\n",
				"data: [DONE]\n\n",
			),
		}, nil
	}
	_, recB, _, errB := runResponsesStream(authB, "req-failover-b", nil)
	if errB != nil {
		t.Fatalf("attempt B failed: %v", errB)
	}
	if !recA.Failed || recA.AuthIndex != "idx-a" || recA.Detail.CacheObservation != nil {
		t.Fatalf("attempt A failure record corrupted: %+v", recA)
	}
	if recB.Failed || recB.AuthIndex != "idx-b" || recB.Detail.CacheObservation == nil || recB.Detail.CacheObservation.Read.State != "present" || *recB.Detail.CacheObservation.Read.Value != 35 {
		t.Fatalf("attempt B failover success record mismatch: %+v", recB)
	}
}
