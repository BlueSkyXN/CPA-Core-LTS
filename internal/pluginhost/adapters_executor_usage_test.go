package pluginhost

import (
	"context"
	"net/http"
	"strings"
	"testing"
	"time"

	internallogging "github.com/router-for-me/CLIProxyAPI/v8/internal/logging"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/runtime/executor/helps"
	coreauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	coreexecutor "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
	coreusage "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/usage"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginapi"
	sdktranslator "github.com/router-for-me/CLIProxyAPI/v8/sdk/translator"
)

type noopFormalPluginUsageSink struct{}

func (noopFormalPluginUsageSink) HandleUsage(context.Context, coreusage.Record) {}

func TestPluginExecutorUsageDetailParsesChatUsage(t *testing.T) {
	detail := pluginExecutorUsageDetail(sdktranslator.FormatOpenAI, []byte(`{
		"choices":[],
		"usage":{"prompt_tokens":20,"completion_tokens":3,"total_tokens":23}
	}`))
	if detail.InputTokens != 20 || detail.OutputTokens != 3 || detail.TotalTokens != 23 {
		t.Fatalf("detail = %+v", detail)
	}
}

func TestPluginExecutorUsageReportedMatchesSupportedProviderPaths(t *testing.T) {
	tests := []struct {
		name    string
		format  sdktranslator.Format
		payload string
	}{
		{name: "gemini snake case", format: sdktranslator.FormatGemini, payload: `{"usage_metadata":{"promptTokenCount":1}}`},
		{name: "antigravity nested", format: sdktranslator.FormatAntigravity, payload: `{"response":{"usageMetadata":{"promptTokenCount":1}}}`},
		{name: "interactions total", format: sdktranslator.FormatInteractions, payload: `{"total_usage":{"input_tokens":1}}`},
		{name: "interactions metadata usage", format: sdktranslator.FormatInteractions, payload: `{"metadata":{"usage":{"input_tokens":1}}}`},
		{name: "interactions nested total", format: sdktranslator.FormatInteractions, payload: `{"interaction":{"metadata":{"total_usage":{"input_tokens":1}}}}`},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if !pluginExecutorUsageReported(tt.format, []byte(tt.payload)) {
				t.Fatalf("usage path was not recognized: %s", tt.payload)
			}
		})
	}
}

func TestObserveFormalPluginStreamUsagePublishesSelectedAuthAttribution(t *testing.T) {
	const sinkName = "test:formal-plugin-provider-usage"
	records := make(chan coreusage.Record, 1)
	coreusage.RegisterNamedPlugin(sinkName, coreUsagePluginFunc(func(_ context.Context, record coreusage.Record) {
		if record.Provider == "codebuddy" {
			records <- record
		}
	}))
	t.Cleanup(func() { coreusage.RegisterNamedPlugin(sinkName, noopFormalPluginUsageSink{}) })

	auth := &coreauth.Auth{ID: "auth-1", Provider: "codebuddy"}
	reporter := helps.NewUsageReporter(context.Background(), "codebuddy", "hy3-preview-agent", auth)
	reporter.StartResponseTTFT()
	in := make(chan pluginapi.ExecutorStreamChunk, 2)
	in <- pluginapi.ExecutorStreamChunk{Payload: []byte(`{"choices":[{"delta":{"content":"ok"}}]}`)}
	in <- pluginapi.ExecutorStreamChunk{Payload: []byte(`{"choices":[],"usage":{"prompt_tokens":26,"completion_tokens":8,"total_tokens":34}}`)}
	close(in)
	for range observeFormalPluginStreamUsage(context.Background(), reporter, sdktranslator.FormatOpenAI, in) {
	}

	select {
	case record := <-records:
		if record.Provider != "codebuddy" || record.Model != "hy3-preview-agent" || record.AuthID != "auth-1" || record.AuthIndex == "" {
			t.Fatalf("record attribution = %+v", record)
		}
		if record.UsageProvenance != coreusage.UsageProvenanceProviderReportedUnverified {
			t.Fatalf("record usage provenance = %q", record.UsageProvenance)
		}
		if record.Detail.InputTokens != 26 || record.Detail.OutputTokens != 8 || record.Detail.TotalTokens != 34 {
			t.Fatalf("record detail = %+v", record.Detail)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for formal plugin usage record")
	}
}

func TestNativeResponsesPluginSSEBoundaries(t *testing.T) {
	const provider = "fixture-native-responses"
	const field = "id: note "
	const sample = `data: {"type":"response.completed","response":{"id":"example","usage":{"input_tokens":17,"output_tokens":5,"total_tokens":22}}}` + "\n\n"
	// 一行恰好是 JSON 文本也可能只是 SSE 的未知字段，不能按非流式正文补明细或丢掉换行。
	extension := strings.TrimPrefix(sample, "data: ")
	const real = "event: response.completed\n" + `data: {"type":"response.completed",` + "\n" +
		`data: "response":{"id":"actual","status":"completed","output":[],"usage":{"input_tokens":13,"output_tokens":6,"total_tokens":19}}}` + "\n\n"
	for name, sep := range map[string]string{"lf": "\n", "crlf": "\r\n", "cr": "\r"} {
		t.Run(name, func(t *testing.T) {
			capture := newTestUsageCapturePlugin(provider)
			registerTestUsagePlugin(t, t.Name(), capture)
			chunks := make(chan pluginapi.ExecutorStreamChunk, 5)
			for _, p := range []string{extension, field, sample, real[:len(real)-5], real[len(real)-5:]} {
				chunks <- pluginapi.ExecutorStreamChunk{Payload: []byte(strings.ReplaceAll(p, "\n", sep))}
			}
			close(chunks)
			exec := &fakeExecutor{identifier: provider, executeStream: func(context.Context, pluginapi.ExecutorRequest) (pluginapi.ExecutorStreamResponse, error) {
				return pluginapi.ExecutorStreamResponse{Chunks: chunks}, nil
			}}
			formats := []sdktranslator.Format{sdktranslator.FormatOpenAIResponse}
			adapter := newCurrentExecutorAdapterForTest(New(), "test-native-responses", exec, formats, formats)
			adapter.provider = provider
			stream, err := adapter.ExecuteStream(t.Context(), &coreauth.Auth{ID: "local", Provider: provider}, coreexecutor.Request{Model: "fixture", Payload: []byte(`{"model":"fixture","input":"hello","stream":true}`)}, coreexecutor.Options{SourceFormat: formats[0], ResponseFormat: formats[0], Stream: true})
			if err != nil {
				t.Fatal(err)
			}
			var wire strings.Builder
			for c := range stream.Chunks {
				if c.Err != nil {
					t.Fatal(c.Err)
				}
				wire.Write(c.Payload)
			}
			if got := wire.String(); got != extension+field+sample+real {
				t.Errorf("control value or data changed: %q", got)
			}
			rec := capture.waitRecord(t, 2*time.Second)
			if rec.Failed || rec.AuthID != "local" || rec.Detail.InputTokens != 13 || rec.Detail.OutputTokens != 6 || rec.Detail.TotalTokens != 19 {
				t.Errorf("selected provider usage: auth=%q failed=%t detail=%+v", rec.AuthID, rec.Failed, rec.Detail)
			}
		})
	}
}

func TestFormalUsageReporterSkipsDirectExecutorRoute(t *testing.T) {
	adapter := &executorAdapter{provider: "codebuddy"}
	prepared := preparedExecutorCall{
		req:         coreexecutor.Request{Model: "hy3-preview-agent", Payload: []byte(`{"model":"hy3-preview-agent"}`)},
		inputFormat: sdktranslator.FormatOpenAI,
	}
	if reporter := adapter.formalUsageReporter(context.Background(), nil, prepared); reporter != nil {
		t.Fatal("direct plugin executor route received a second usage reporter")
	}
}

func TestObserveFormalPluginStreamUsageRecordsEmptyAndCancelledStreamsAsFailures(t *testing.T) {
	for _, tt := range []struct {
		name   string
		ctx    func() context.Context
		closed bool
	}{
		{name: "nil stream", ctx: context.Background},
		{name: "empty stream", ctx: context.Background, closed: true},
		{name: "cancelled closed stream", ctx: func() context.Context {
			ctx, cancel := context.WithCancel(context.Background())
			cancel()
			return ctx
		}, closed: true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			const sinkName = "test:formal-plugin-empty-stream-usage"
			records := make(chan coreusage.Record, 1)
			coreusage.RegisterNamedPlugin(sinkName, coreUsagePluginFunc(func(_ context.Context, record coreusage.Record) {
				if record.Provider == "empty-plugin" {
					records <- record
				}
			}))
			t.Cleanup(func() { coreusage.RegisterNamedPlugin(sinkName, noopFormalPluginUsageSink{}) })

			reporter := helps.NewUsageReporter(tt.ctx(), "empty-plugin", "empty-model", &coreauth.Auth{ID: "auth-empty"})
			var input chan pluginapi.ExecutorStreamChunk
			if tt.closed {
				input = make(chan pluginapi.ExecutorStreamChunk)
				close(input)
			}
			for range observeFormalPluginStreamUsage(tt.ctx(), reporter, sdktranslator.FormatOpenAI, input) {
			}
			select {
			case record := <-records:
				if !record.Failed {
					t.Fatalf("empty/cancelled stream recorded success: %+v", record)
				}
			case <-time.After(2 * time.Second):
				t.Fatal("timed out waiting for failure usage record")
			}
		})
	}
}

func TestFormalPluginResponseHeadersReachUsageRecord(t *testing.T) {
	const sinkName = "test:formal-plugin-response-headers"
	const authID = "auth-headers"
	records := make(chan coreusage.Record, 1)
	registerTestUsagePlugin(t, sinkName, coreUsagePluginFunc(func(_ context.Context, record coreusage.Record) {
		if record.Provider == "plugin-provider" && record.AuthID == authID {
			records <- record
		}
	}))

	host := New()
	adapter := newCurrentExecutorAdapterForTest(host, "usage-headers", &fakeExecutor{
		execute: func(context.Context, pluginapi.ExecutorRequest) (pluginapi.ExecutorResponse, error) {
			return pluginapi.ExecutorResponse{
				Payload: []byte(`{"choices":[],"usage":{"prompt_tokens":1,"completion_tokens":2,"total_tokens":3}}`),
				Headers: http.Header{"X-Provider-Request-Id": {"provider-request-1"}},
			}, nil
		},
	}, []sdktranslator.Format{sdktranslator.FormatOpenAI}, []sdktranslator.Format{sdktranslator.FormatOpenAI})
	ctx := internallogging.WithResponseHeadersHolder(context.Background())
	_, errExecute := adapter.Execute(ctx, &coreauth.Auth{ID: authID, Provider: "plugin-provider"}, coreexecutor.Request{
		Model: "model-headers", Payload: []byte(`{"model":"model-headers"}`),
	}, coreexecutor.Options{})
	if errExecute != nil {
		t.Fatal(errExecute)
	}
	select {
	case record := <-records:
		if got := record.ResponseHeaders.Get("X-Provider-Request-Id"); got != "provider-request-1" {
			t.Fatalf("usage response header = %q", got)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for usage response headers")
	}
}
