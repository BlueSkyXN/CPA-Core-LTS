package pluginhost

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/registry"
	coreauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/diagnostics"
	coreexecutor "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginapi"
	translator "github.com/router-for-me/CLIProxyAPI/v8/sdk/translator"
)

func TestPluginCacheDiagnosticsPerSend(t *testing.T) {
	const provider = "cache-plugin"
	const model = "cache-test-model"
	const upstream = `{"model":"served","system":[{"type":"text","text":"private-prefix","cache_control":{"type":"ephemeral","ttl":"5m"}}],"messages":[]}`
	const start = `{"type":"message_start","message":{"id":"msg_ok","usage":{"input_tokens":992,"cache_read_input_tokens":19008}}}`
	const stop = `{"type":"message_stop"}`
	// 模拟插件返回的执行合计，故意与单次上游读数不同。
	const aggregate = `{"object":"chat.completion","choices":[{"message":{"role":"assistant","content":"ok"}}],"usage":{"prompt_tokens":20200,"completion_tokens":1,"total_tokens":20201,"prompt_tokens_details":{"cached_tokens":19108}}}`
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/v1/messages":
			w.Header().Set("Content-Type", "text/event-stream")
			fmt.Fprintf(w, "data: %s\n\ndata: %s\n\n", start, stop)
		case "/v1/chat/completions":
			w.WriteHeader(503)
			io.WriteString(w, `{"usage":{"prompt_tokens":200,"prompt_tokens_details":{"cached_tokens":100}}}`)
		default:
			io.WriteString(w, `{"id":"private-aux","usage":{"input_tokens":500}}`)
		}
	}))
	defer server.Close()
	for _, streaming := range []bool{false, true} {
		t.Run(fmt.Sprintf("stream=%t", streaming), func(t *testing.T) {
			sink := newTestUsageCapturePlugin(provider)
			registerTestUsagePlugin(t, t.Name(), sink)
			record := normalizeTestCapabilityRecord(capabilityRecord{id: "plugin-cache-fixture"})
			host := newHostWithRecords(record)
			host.declaredSensitive[record.id] = []pluginapi.SensitiveEndpoint{{Method: "POST", PathSuffix: "/private/messages"}}
			send := func(ctx context.Context) error {
				callback, closeCallback := host.openCallbackContext(ctx)
				defer closeCallback()
				for _, path := range []string{"/api/paas/c1f3a7e2/v2/client", "/api/v1/jobToken/exchange", "/auto", "/model/fusion", "/v1/messages/count_tokens", "/private/messages", "/v1/chat/completions"} {
					_, err := host.handleHostHTTPDo(context.Background(), rpcHostHTTPRequest{HostCallbackID: callback, Method: "POST", URL: server.URL + path, Body: []byte(`{"model":"test","messages":[]}`)})
					if err != nil {
						return err
					}
				}
				stream, err := host.newHTTPClient(nil).DoStream(ctx, pluginapi.HTTPRequest{Method: "POST", URL: server.URL + "/v1/messages", Headers: http.Header{"X-Session-Id": {"private-session"}}, Body: []byte(upstream)})
				if err != nil {
					return err
				}
				var got strings.Builder
				for chunk := range stream.Chunks {
					if chunk.Err != nil {
						return chunk.Err
					}
					got.Write(chunk.Payload)
				}
				if got.String() != "data: "+start+"\n\ndata: "+stop+"\n\n" {
					return fmt.Errorf("stream changed")
				}
				return nil
			}
			exec := &fakeExecutor{identifier: provider,
				execute: func(ctx context.Context, _ pluginapi.ExecutorRequest) (pluginapi.ExecutorResponse, error) {
					return pluginapi.ExecutorResponse{Payload: []byte(aggregate)}, send(ctx)
				},
				executeStream: func(ctx context.Context, _ pluginapi.ExecutorRequest) (pluginapi.ExecutorStreamResponse, error) {
					chunks := make(chan pluginapi.ExecutorStreamChunk, 1)
					chunks <- pluginapi.ExecutorStreamChunk{Payload: []byte("data: " + aggregate + "\n\n")}
					close(chunks)
					return pluginapi.ExecutorStreamResponse{Chunks: chunks}, send(ctx)
				},
			}
			formats := []translator.Format{translator.FormatOpenAI}
			adapter := newExecutorAdapterForRecordForTest(host, record, exec, formats, formats)
			adapter.provider = provider
			mgr := coreauth.NewManager(nil, nil, nil)
			mgr.SetConfig(&config.Config{UsageStatisticsEnabled: true})
			mgr.RegisterExecutor(adapter)
			auth := &coreauth.Auth{ID: "cache-fixture", Provider: provider, Status: coreauth.StatusActive}
			if _, err := mgr.Register(t.Context(), auth); err != nil {
				t.Fatal(err)
			}
			registry.GetGlobalRegistry().RegisterClient(auth.ID, provider, []*registry.ModelInfo{{ID: model}})
			defer registry.GetGlobalRegistry().UnregisterClient(auth.ID)
			req := coreexecutor.Request{Model: model, Payload: []byte(`{"model":"cache-test-model","messages":[{"role":"user","content":"private-input"}]}`)}
			opts := coreexecutor.Options{SourceFormat: formats[0], ResponseFormat: formats[0], Stream: streaming, Metadata: map[string]any{coreexecutor.CallerScopeMetadataKey: "caller"}}
			if streaming {
				result, err := mgr.ExecuteStream(t.Context(), []string{provider}, req, opts)
				if err != nil {
					t.Fatal(err)
				}
				for chunk := range result.Chunks {
					if chunk.Err != nil {
						t.Fatal(chunk.Err)
					}
				}
			} else if _, err := mgr.Execute(t.Context(), []string{provider}, req, opts); err != nil {
				t.Fatal(err)
			}
			usage := sink.waitRecord(t, time.Second)
			if usage.Detail.InputTokens != 20200 || usage.Detail.CacheReadTokens != 19108 || usage.Detail.CacheObservation == nil ||
				usage.Detail.CacheObservation.Read.Value == nil || *usage.Detail.CacheObservation.Read.Value != 19108 {
				t.Fatal("wire observation changed execution totals")
			}
			trace, ok := mgr.CacheDiagnostics(usage.DiagnosticsID)
			if !ok || len(trace.Attempts) != 2 {
				t.Fatalf("expected two model sends, got %d", len(trace.Attempts))
			}
			first, last := trace.Attempts[0], trace.Attempts[1]
			if first.Status != 503 || first.Protocol != "chat_completions" || first.InputTokens == nil || *first.InputTokens != 200 ||
				first.CacheObservation == nil || first.CacheObservation.Read.Value == nil || *first.CacheObservation.Read.Value != 100 {
				t.Fatalf("first send: %+v", first)
			}
			if last.PluginID != record.id || last.Protocol != "messages" || last.Provider != provider || last.Model != "served" || last.DecisionID == "" || last.ExecutionID != usage.RequestID || last.AuthIndex != usage.AuthIndex || last.Input == nil || last.ResponseStatus != "completed" || last.Outcome != "body_consumed" {
				t.Fatalf("send identity: %+v", last)
			}
			if last.InputTokens == nil || *last.InputTokens != 20000 || last.CacheObservation == nil ||
				last.CacheObservation.Read.Value == nil || *last.CacheObservation.Read.Value != 19008 ||
				last.CacheObservation.Write.State != "absent" || last.CacheControl == nil ||
				last.CacheControl.FiveMinutes != 1 || last.SessionHeaderHash != diagnostics.Hash("private-session") {
				t.Fatalf("last send: %+v", last)
			}
			rows, _ := mgr.LookupCacheDiagnostics(diagnostics.TraceQuery{ID: usage.RequestID, Focus: "retry"})
			if len(rows) != 1 || rows[0].Attempt != 2 || rows[0].AttemptCount != 2 || rows[0].InputTokens == nil || *rows[0].InputTokens != 20000 {
				t.Fatalf("execution lookup: %+v", rows)
			}
			raw, _ := json.Marshal(trace)
			if strings.Contains(string(raw), "private-") {
				t.Fatal("raw message, session or auxiliary response retained")
			}
		})
	}
}
