package helps

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/logging"
	cliproxyexecutor "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
)

type deferredAPIRequestSnapshotter interface {
	SnapshotDeferredAPIRequests() []logging.DeferredAPIRequest
}

func snapshotDeferredAPIRequests(t *testing.T, value any) []logging.DeferredAPIRequest {
	t.Helper()
	switch source := value.(type) {
	case []logging.DeferredAPIRequest:
		return source
	case deferredAPIRequestSnapshotter:
		return source.SnapshotDeferredAPIRequests()
	default:
		t.Fatalf("deferred API request source type = %T", value)
		return nil
	}
}

func TestRequestLoggingDoesNotMarkUpstreamAttempt(t *testing.T) {
	tests := []struct {
		name   string
		record func(context.Context)
	}{
		{
			name: "HTTP",
			record: func(ctx context.Context) {
				RecordAPIRequest(ctx, &config.Config{}, UpstreamRequestLog{URL: "https://api.example.com", Method: http.MethodPost})
			},
		},
		{
			name: "websocket",
			record: func(ctx context.Context) {
				RecordAPIWebsocketRequest(ctx, &config.Config{}, UpstreamRequestLog{URL: "wss://api.example.com", Method: "WEBSOCKET"})
			},
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			ctx := cliproxyexecutor.WithUpstreamAttemptTracker(context.Background())
			test.record(ctx)
			if cliproxyexecutor.UpstreamAttempted(ctx) {
				t.Fatal("request logging marked an upstream attempt before transport")
			}
		})
	}
}

func TestRecordAPIRequestClonesDeferredBodyWhenRequestLogDisabled(t *testing.T) {
	gin.SetMode(gin.TestMode)
	recorder := httptest.NewRecorder()
	ginCtx, _ := gin.CreateTestContext(recorder)
	ctx := context.WithValue(context.Background(), "gin", ginCtx)
	body := []byte(`{"model":"original"}`)

	RecordAPIRequest(ctx, &config.Config{}, UpstreamRequestLog{
		URL:    "https://api.example.com/v1/responses",
		Method: http.MethodPost,
		Body:   body,
	})
	body[10] = 'X'

	value, exists := ginCtx.Get(logging.DeferredAPIRequestContextKey)
	if !exists {
		t.Fatal("deferred API request was not captured")
	}
	requests := snapshotDeferredAPIRequests(t, value)
	if len(requests) != 1 {
		t.Fatalf("deferred API requests = %#v, want one request", value)
	}
	captured := string(requests[0]())
	if !strings.Contains(captured, `{"model":"original"}`) {
		t.Fatalf("captured API request = %q, want original body", captured)
	}
}

func TestRecordAPIRequestRedactsCodexWorkspaceMetadataFromDeferredLog(t *testing.T) {
	gin.SetMode(gin.TestMode)
	recorder := httptest.NewRecorder()
	ginCtx, _ := gin.CreateTestContext(recorder)
	ctx := context.WithValue(context.Background(), "gin", ginCtx)
	body, headerMetadata := codexLoggingMetadataFixture(t)
	headers := http.Header{"X-Codex-Turn-Metadata": {headerMetadata}}
	originalBody := bytes.Clone(body)
	originalHeader := headers.Get("X-Codex-Turn-Metadata")

	RecordAPIRequest(ctx, &config.Config{}, UpstreamRequestLog{
		URL:      "https://chatgpt.com/backend-api/codex/responses",
		Method:   http.MethodPost,
		Body:     body,
		Headers:  headers,
		Provider: "codex",
	})

	value, exists := ginCtx.Get(logging.DeferredAPIRequestContextKey)
	if !exists {
		t.Fatal("deferred API request was not captured")
	}
	requests := snapshotDeferredAPIRequests(t, value)
	captured := string(requests[0]())
	if strings.Contains(captured, "credential-sentinel") || strings.Contains(captured, "/Users/private/project") || strings.Contains(captured, `"workspaces"`) {
		t.Fatalf("deferred Codex request log leaked workspace metadata: %s", captured)
	}
	if !bytes.Equal(body, originalBody) || headers.Get("X-Codex-Turn-Metadata") != originalHeader {
		t.Fatal("Codex log redaction mutated the outbound request")
	}
}

func TestRecordAPIWebsocketRequestRedactsCodexWorkspaceMetadata(t *testing.T) {
	gin.SetMode(gin.TestMode)
	recorder := httptest.NewRecorder()
	ginCtx, _ := gin.CreateTestContext(recorder)
	ctx := context.WithValue(context.Background(), "gin", ginCtx)
	body, headerMetadata := codexLoggingMetadataFixture(t)
	body, err := json.Marshal(map[string]any{
		"type": "response.create",
		"client_metadata": map[string]any{
			"x-codex-turn-metadata": headerMetadata,
		},
	})
	if err != nil {
		t.Fatal(err)
	}

	RecordAPIWebsocketRequest(ctx, &config.Config{SDKConfig: config.SDKConfig{RequestLog: true}}, UpstreamRequestLog{
		URL:      "wss://chatgpt.com/backend-api/codex/responses",
		Method:   "WEBSOCKET",
		Body:     body,
		Headers:  http.Header{"X-Codex-Turn-Metadata": {headerMetadata}},
		Provider: "codex",
	})

	value, exists := ginCtx.Get("API_WEBSOCKET_TIMELINE")
	if !exists {
		t.Fatal("websocket timeline was not captured")
	}
	timeline, ok := value.([]byte)
	if !ok {
		t.Fatalf("websocket timeline type = %T", value)
	}
	if strings.Contains(string(timeline), "credential-sentinel") || strings.Contains(string(timeline), "/Users/private/project") || strings.Contains(string(timeline), `"workspaces"`) {
		t.Fatalf("Codex websocket log leaked workspace metadata: %s", timeline)
	}
}

func codexLoggingMetadataFixture(t *testing.T) ([]byte, string) {
	t.Helper()
	metadata := `{"thread_id":"thread-1","workspaces":{"/Users/private/project":{"associated_remote_urls":{"origin":"https://user:credential-sentinel@example.com/org/repo.git?token=credential-sentinel"},"latest_git_commit_hash":"abcdef","has_changes":false}}}`
	body, err := json.Marshal(map[string]any{
		"model": "gpt-5.6",
		"client_metadata": map[string]any{
			"x-codex-turn-metadata": metadata,
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	return body, metadata
}

func TestRecordAPIRequestBoundsDeferredBodyWhenRequestLogDisabled(t *testing.T) {
	gin.SetMode(gin.TestMode)
	recorder := httptest.NewRecorder()
	ginCtx, _ := gin.CreateTestContext(recorder)
	ctx := context.WithValue(context.Background(), "gin", ginCtx)
	const safeDeferredBodyLimit = 1 << 20
	body := bytes.Repeat([]byte{0xaa}, safeDeferredBodyLimit+4096)

	RecordAPIRequest(ctx, &config.Config{}, UpstreamRequestLog{
		URL:    "https://api.example.com/v1/responses",
		Method: http.MethodPost,
		Body:   body,
	})

	value, exists := ginCtx.Get(logging.DeferredAPIRequestContextKey)
	if !exists {
		t.Fatal("deferred API request was not captured")
	}
	requests := snapshotDeferredAPIRequests(t, value)
	if len(requests) != 1 {
		t.Fatalf("deferred API requests = %#v, want one request", value)
	}
	captured := requests[0]()
	if got := bytes.Count(captured, []byte{0xaa}); got > safeDeferredBodyLimit {
		t.Fatalf("captured body bytes = %d, want at most %d", got, safeDeferredBodyLimit)
	}
	if !bytes.Contains(captured, []byte("API REQUEST BODY TRUNCATED")) {
		t.Fatalf("captured API request missing truncation marker: %q", captured[len(captured)-128:])
	}
	if !bytes.Contains(captured, fmt.Appendf(nil, "captured first %d of %d bytes]", safeDeferredBodyLimit, len(body))) {
		t.Fatalf("truncation marker does not report the original body size: %q", captured[len(captured)-128:])
	}
}

func TestRecordAPIRequestReleasesOriginalDeferredBodies(t *testing.T) {
	gin.SetMode(gin.TestMode)
	ginCtx, _ := gin.CreateTestContext(httptest.NewRecorder())
	ctx := context.WithValue(context.Background(), "gin", ginCtx)
	defer runtime.KeepAlive(ctx)

	// 保持日志上下文存活，确认预览及其闭包不会保留原始 backing array。
	const bodyBytes = 2 * maxDeferredAPIRequestBodyBytes
	const attempts = 2
	collected := make(chan struct{}, attempts)
	for i := 0; i < attempts; i++ {
		func() {
			body := new([bodyBytes]byte)
			body[0] = 'x'
			runtime.SetFinalizer(body, func(_ *[bodyBytes]byte) { collected <- struct{}{} })
			RecordAPIRequest(ctx, &config.Config{}, UpstreamRequestLog{Body: body[:]})
		}()
	}

	deadline := time.NewTimer(5 * time.Second)
	defer deadline.Stop()
	tick := time.NewTicker(10 * time.Millisecond)
	defer tick.Stop()
	for remaining := attempts; remaining > 0; {
		runtime.GC()
		select {
		case <-collected:
			remaining--
		case <-tick.C:
		case <-deadline.C:
			t.Fatalf("%d original request bodies remain retained by deferred logging", remaining)
		}
	}

	value, exists := ginCtx.Get(logging.DeferredAPIRequestContextKey)
	if !exists {
		t.Fatal("deferred requests missing after collection")
	}
	requests := snapshotDeferredAPIRequests(t, value)
	if len(requests) != attempts {
		t.Fatalf("deferred requests = %d, want %d", len(requests), attempts)
	}
	for i, buildRequest := range requests {
		capturedBytes := maxDeferredAPIRequestBodyBytes
		if i > 0 {
			capturedBytes = 0
		}
		marker := fmt.Sprintf("captured first %d of %d bytes]", capturedBytes, bodyBytes)
		if !bytes.Contains(buildRequest(), []byte(marker)) {
			t.Fatalf("request %d missing truncation marker %q", i, marker)
		}
	}
}

func TestRecordAPIRequestConcurrentDeferredRequests(t *testing.T) {
	gin.SetMode(gin.TestMode)
	recorder := httptest.NewRecorder()
	ginCtx, _ := gin.CreateTestContext(recorder)
	ctx := context.WithValue(context.Background(), "gin", ginCtx)

	const attempts = 200
	bodySize := maxDeferredAPIRequestBodyBytes/attempts + 1024
	body := bytes.Repeat([]byte("~"), bodySize)
	previousProcs := runtime.GOMAXPROCS(8)
	t.Cleanup(func() {
		runtime.GOMAXPROCS(previousProcs)
	})

	start := make(chan struct{})
	var wg sync.WaitGroup
	wg.Add(attempts)
	for i := 0; i < attempts; i++ {
		go func() {
			defer wg.Done()
			<-start
			RecordAPIRequest(ctx, &config.Config{}, UpstreamRequestLog{
				URL:    "https://api.example.com/v1/responses",
				Method: http.MethodPost,
				Body:   body,
			})
		}()
	}
	close(start)
	wg.Wait()

	value, exists := ginCtx.Get(logging.DeferredAPIRequestContextKey)
	if !exists {
		t.Fatal("deferred API requests were not captured")
	}
	requests := snapshotDeferredAPIRequests(t, value)
	if len(requests) != attempts {
		t.Fatalf("retained %d deferred requests, want %d", len(requests), attempts)
	}

	seen := make(map[int]struct{}, attempts)
	capturedBodyBytes := 0
	for _, buildRequest := range requests {
		if buildRequest == nil {
			t.Fatal("deferred API request builder is nil")
		}
		payload := buildRequest()
		capturedBodyBytes += bytes.Count(payload, []byte("~"))
		var index int
		if _, errScan := fmt.Sscanf(string(payload), "=== API REQUEST %d ===", &index); errScan != nil {
			t.Fatalf("parse deferred request index: %v; payload=%q", errScan, payload)
		}
		if _, duplicate := seen[index]; duplicate {
			t.Fatalf("duplicate deferred request index %d", index)
		}
		seen[index] = struct{}{}
	}
	if len(seen) != attempts {
		t.Fatalf("unique deferred request indexes = %d, want %d", len(seen), attempts)
	}
	if capturedBodyBytes != maxDeferredAPIRequestBodyBytes {
		t.Fatalf("captured deferred request body bytes = %d, want cap %d", capturedBodyBytes, maxDeferredAPIRequestBodyBytes)
	}
}

func TestRecordAPIResponseMetadataStoresHeadersWhenRequestLogDisabled(t *testing.T) {
	ctx := logging.WithResponseHeadersHolder(context.Background())
	headers := http.Header{}
	headers.Add("X-Upstream-Request-Id", "upstream-req-1")

	RecordAPIResponseMetadata(ctx, &config.Config{}, http.StatusOK, headers)
	headers.Set("X-Upstream-Request-Id", "mutated")

	got := logging.GetResponseHeaders(ctx)
	if got.Get("X-Upstream-Request-Id") != "upstream-req-1" {
		t.Fatalf("response header = %q, want %q", got.Get("X-Upstream-Request-Id"), "upstream-req-1")
	}
}

func TestDeferredAPIResponseCapturedAndAlignedAcrossAttempts(t *testing.T) {
	gin.SetMode(gin.TestMode)
	ginCtx, _ := gin.CreateTestContext(httptest.NewRecorder())
	ctx := context.WithValue(context.Background(), "gin", ginCtx)
	cfg := &config.Config{}

	// Attempt 1: request recorded, then aborted before any upstream response arrives.
	RecordAPIRequest(ctx, cfg, UpstreamRequestLog{
		URL:    "https://api.example.com/v1/responses",
		Method: http.MethodPost,
		Body:   []byte(`{"attempt":1}`),
	})
	capture := deferredResponseCaptureFrom(ginCtx)
	if capture.AttemptCount() != 1 || !capture.AttemptCapturedAt(0).IsZero() {
		t.Fatalf("attempt 1 capturedAt = %v, want zero before response arrives", capture.AttemptCapturedAt(0))
	}
	if capture.HasPayload() {
		t.Fatal("HasPayload = true before any response details were recorded")
	}

	// Attempt 2: response metadata, SSE chunks, and read error recorded.
	RecordAPIRequest(ctx, cfg, UpstreamRequestLog{
		URL:    "https://api.example.com/v1/responses",
		Method: http.MethodPost,
		Body:   []byte(`{"attempt":2}`),
	})
	if !capture.AttemptCapturedAt(1).IsZero() {
		t.Fatalf("attempt 2 capturedAt = %v, want zero before response event", capture.AttemptCapturedAt(1))
	}
	headers := http.Header{
		"Content-Type":  []string{"text/event-stream"},
		"Authorization": []string{"Bearer super-secret-upstream-token"},
		"Set-Cookie":    []string{"__cf_bm=super-secret-cf-cookie"},
	}
	RecordAPIResponseMetadata(ctx, cfg, http.StatusBadGateway, headers)
	headers.Set("Content-Type", "text/mutated")
	if capture.AttemptCapturedAt(1).IsZero() {
		t.Fatal("attempt 2 capturedAt was not stamped on first response event")
	}
	AppendAPIResponseChunk(ctx, cfg, []byte("event: response.created"))
	AppendAPIResponseChunk(ctx, cfg, []byte(`data: {"type":"response.created"}`))
	RecordAPIResponseError(ctx, cfg, errors.New("stream disconnected"))

	// Attempt 3: transport dial error with no HTTP response metadata.
	RecordAPIRequest(ctx, cfg, UpstreamRequestLog{
		URL:    "https://api.example.com/v1/responses",
		Method: http.MethodPost,
		Body:   []byte(`{"attempt":3}`),
	})
	RecordAPIResponseError(ctx, cfg, errors.New("dial tcp timeout"))

	value, exists := ginCtx.Get(logging.DeferredAPIResponseContextKey)
	if !exists {
		t.Fatal("deferred API response was not stored in Gin context")
	}
	deferred, ok := value.(logging.DeferredAPIResponse)
	if !ok || deferred == nil || !deferred.HasPayload() {
		t.Fatalf("deferred API response = %#v, want populated DeferredAPIResponse", value)
	}

	rendered := string(deferred.RenderAPIResponse())
	if strings.Contains(rendered, "=== API RESPONSE 1 ===") {
		t.Fatalf("attempt 1 had no response content and should not render:\n%s", rendered)
	}
	for _, want := range []string{
		"=== API RESPONSE 2 ===",
		"Status: 502",
		"Authorization: Bearer supe...oken",
		"Content-Type: text/event-stream",
		"event: response.created\ndata: {\"type\":\"response.created\"}",
	} {
		if !strings.Contains(rendered, want) {
			t.Fatalf("rendered deferred response missing %q:\n%s", want, rendered)
		}
	}
	for _, secret := range []string{"super-secret-upstream-token", "super-secret-cf-cookie"} {
		if strings.Contains(rendered, secret) {
			t.Fatalf("rendered deferred response leaked secret %q:\n%s", secret, rendered)
		}
	}
	if strings.Contains(rendered, "=== API RESPONSE 3 ===") {
		t.Fatalf("dial error without HTTP response should not fabricate a response section:\n%s", rendered)
	}
	if strings.Contains(rendered, "Error:") || strings.Contains(rendered, "stream disconnected") || strings.Contains(rendered, "dial tcp timeout") {
		t.Fatalf("local error polluted upstream response:\n%s", rendered)
	}
}

func TestDeferredAPIResponseBodyTruncatedAndBoundedAcrossAttempts(t *testing.T) {
	gin.SetMode(gin.TestMode)
	ginCtx, _ := gin.CreateTestContext(httptest.NewRecorder())
	ctx := context.WithValue(context.Background(), "gin", ginCtx)
	cfg := &config.Config{}

	// Pass a 2 MiB slice to verify truncation copies into a bounded buffer rather
	// than retaining the multi-megabyte backing array.
	largePayload := bytes.Repeat([]byte("a"), 2<<20)
	RecordAPIRequest(ctx, cfg, UpstreamRequestLog{Method: http.MethodPost})
	RecordAPIResponseMetadata(ctx, cfg, http.StatusOK, nil)
	AppendAPIResponseChunk(ctx, cfg, largePayload)

	capture := deferredResponseCaptureFrom(ginCtx)
	attempt1Len, attempt1Cap, attempt1Truncated := capture.AttemptBodyStats(0)
	if attempt1Len != maxDeferredAPIResponseBodyBytes {
		t.Fatalf("attempt 1 body len = %d, want %d", attempt1Len, maxDeferredAPIResponseBodyBytes)
	}
	if attempt1Cap > maxDeferredAPIResponseBodyBytes*2 {
		t.Fatalf("attempt 1 body cap = %d, retained oversized backing array", attempt1Cap)
	}
	if !attempt1Truncated {
		t.Fatal("attempt 1 bodyTruncated = false, want true")
	}

	maxAttempts := maxTotalDeferredAPIResponseBodyBytes/maxDeferredAPIResponseBodyBytes + 2
	for i := 1; i < maxAttempts; i++ {
		RecordAPIRequest(ctx, cfg, UpstreamRequestLog{Method: http.MethodPost})
		RecordAPIResponseMetadata(ctx, cfg, http.StatusOK, nil)
		AppendAPIResponseChunk(ctx, cfg, largePayload)
	}
	if capture.TotalResponseBodyBytes() > maxTotalDeferredAPIResponseBodyBytes {
		t.Fatalf("total deferred response bytes = %d, want <= %d", capture.TotalResponseBodyBytes(), maxTotalDeferredAPIResponseBodyBytes)
	}
	lastLen, _, lastTruncated := capture.AttemptBodyStats(capture.AttemptCount() - 1)
	if lastLen != 0 || !lastTruncated {
		t.Fatalf("exhausted budget attempt len=%d truncated=%t, want len=0 truncated=true", lastLen, lastTruncated)
	}

	rendered := string(capture.RenderAPIResponse())
	wantMarker := fmt.Sprintf("[API RESPONSE BODY TRUNCATED: captured first %d bytes]", maxDeferredAPIResponseBodyBytes)
	if !strings.Contains(rendered, wantMarker) {
		t.Fatalf("rendered response missing truncation marker %q", wantMarker)
	}
}

func TestDeferredAPIResponseBoundsLargeErrorsHeadersAndRetries(t *testing.T) {
	gin.SetMode(gin.TestMode)
	ginCtx, _ := gin.CreateTestContext(httptest.NewRecorder())
	ctx := context.WithValue(context.Background(), "gin", ginCtx)
	cfg := &config.Config{}

	giantErr := errors.New(strings.Repeat("e", 2<<20))
	giantHeaders := http.Header{
		"X-Giant-Header": []string{strings.Repeat("h", 256<<10)},
	}

	for range 24 {
		RecordAPIRequest(ctx, cfg, UpstreamRequestLog{Method: http.MethodPost})
		RecordAPIResponseMetadata(ctx, cfg, http.StatusBadGateway, giantHeaders)
		RecordAPIResponseError(ctx, cfg, giantErr)
	}

	capture := deferredResponseCaptureFrom(ginCtx)
	rendered := string(capture.RenderAPIResponse())
	if len(rendered) > maxTotalDeferredAPIResponseBodyBytes+(128<<10) {
		t.Fatalf("rendered deferred response len = %d, exceeded bounded budget", len(rendered))
	}
	if strings.Contains(rendered, "Error:") || strings.Contains(rendered, "ERROR TRUNCATED") {
		t.Fatalf("local errors must not be rendered as upstream responses:\n%.512s", rendered)
	}

	t.Run("hundred thousand short headers do not allocate unbounded header map", func(t *testing.T) {
		manyHeaders := make(http.Header, 100_000)
		for i := range 100_000 {
			manyHeaders[fmt.Sprintf("X-Short-%06d", i)] = []string{"1"}
		}
		hdrGinCtx, _ := gin.CreateTestContext(httptest.NewRecorder())
		hdrCtx := context.WithValue(context.Background(), "gin", hdrGinCtx)
		RecordAPIRequest(hdrCtx, cfg, UpstreamRequestLog{Method: http.MethodPost})

		var before, after runtime.MemStats
		runtime.ReadMemStats(&before)
		RecordAPIResponseMetadata(hdrCtx, cfg, http.StatusBadGateway, manyHeaders)
		runtime.ReadMemStats(&after)

		allocated := after.TotalAlloc - before.TotalAlloc
		if allocated > 512<<10 {
			t.Fatalf("RecordAPIResponseMetadata allocated %d bytes for 100k short headers, want <= %d", allocated, 512<<10)
		}
		hdrRendered := string(deferredResponseCaptureFrom(hdrGinCtx).RenderAPIResponse())
		if !strings.Contains(hdrRendered, "[API RESPONSE HEADERS TRUNCATED]") {
			t.Fatalf("expected header truncation marker:\n%s", hdrRendered)
		}
	})

	t.Run("sixty-five short headers retain first sixty-four sorted entries", func(t *testing.T) {
		sixtyFive := make(http.Header, 65)
		for i := range 65 {
			sixtyFive[fmt.Sprintf("X-Cap-%02d", i)] = []string{fmt.Sprintf("val-%02d", i)}
		}
		capGinCtx, _ := gin.CreateTestContext(httptest.NewRecorder())
		capCtx := context.WithValue(context.Background(), "gin", capGinCtx)
		RecordAPIRequest(capCtx, cfg, UpstreamRequestLog{Method: http.MethodPost})
		RecordAPIResponseMetadata(capCtx, cfg, http.StatusBadGateway, sixtyFive)

		capRendered := string(deferredResponseCaptureFrom(capGinCtx).RenderAPIResponse())
		for i := range 64 {
			wantLine := fmt.Sprintf("X-Cap-%02d: val-%02d", i, i)
			if !strings.Contains(capRendered, wantLine) {
				t.Fatalf("rendered headers dropped retained entry %d (%q):\n%s", i, wantLine, capRendered)
			}
		}
		if strings.Contains(capRendered, "X-Cap-64:") {
			t.Fatalf("rendered headers unexpectedly retained 65th entry:\n%s", capRendered)
		}
		if !strings.Contains(capRendered, "[API RESPONSE HEADERS TRUNCATED]") {
			t.Fatalf("rendered headers missing truncation marker:\n%s", capRendered)
		}
	})
}

func TestDeferredAPIResponseSkippedWhenFullLogCommercialOrDisabled(t *testing.T) {
	gin.SetMode(gin.TestMode)

	t.Run("full request logging shares only local diagnostics", func(t *testing.T) {
		ginCtx, _ := gin.CreateTestContext(httptest.NewRecorder())
		ctx := context.WithValue(context.Background(), "gin", ginCtx)
		cfg := &config.Config{SDKConfig: config.SDKConfig{RequestLog: true}}

		RecordAPIResponseMetadata(ctx, cfg, http.StatusOK, http.Header{"Content-Type": []string{"text/event-stream"}})
		AppendAPIResponseChunk(ctx, cfg, []byte(`data: {"type":"response.created"}`))
		RecordAPIResponseError(ctx, cfg, errors.New("EOF"))

		capture := deferredResponseCaptureFrom(ginCtx)
		if capture.HasRequests() || len(capture.RenderAPIResponse()) != 0 {
			t.Fatal("full logging must not duplicate upstream data in deferred capture")
		}
		if diagnostics := capture.ResponseDiagnostics(); len(diagnostics) != 1 || diagnostics[0].Error.Error() != "EOF" {
			t.Fatalf("local diagnostics = %v, want EOF", diagnostics)
		}
		if _, exists := ginCtx.Get(apiResponseKey); !exists {
			t.Fatal("expected regular API_RESPONSE capture")
		}
	})

	t.Run("commercial mode retains nothing", func(t *testing.T) {
		ginCtx, _ := gin.CreateTestContext(httptest.NewRecorder())
		ctx := context.WithValue(context.Background(), "gin", ginCtx)
		cfg := &config.Config{CommercialMode: true}

		RecordAPIResponseMetadata(ctx, cfg, http.StatusBadGateway, http.Header{"X-Test": []string{"1"}})
		AppendAPIResponseChunk(ctx, cfg, []byte("upstream error"))
		RecordAPIResponseError(ctx, cfg, errors.New("boom"))
		RecordAPIWebsocketUpgradeRejection(ctx, cfg, UpstreamRequestLog{URL: "https://example.com"}, http.StatusForbidden, nil, []byte("denied"))

		for _, key := range []string{logging.DeferredAPIRequestContextKey, logging.DeferredAPIResponseContextKey, apiResponseKey} {
			if _, exists := ginCtx.Get(key); exists {
				t.Fatalf("commercial mode retained %s", key)
			}
		}
	})

	t.Run("disabled policy survives Gin context reuse", func(t *testing.T) {
		ginCtx, _ := gin.CreateTestContext(httptest.NewRecorder())
		parent := context.WithValue(context.Background(), "gin", ginCtx)
		socketCtx, cancel := context.WithCancel(logging.WithDeferredAPIRequestCaptureDisabled(parent))
		cancel()
		callbackCtx := context.WithoutCancel(socketCtx)

		RecordAPIRequest(parent, &config.Config{}, UpstreamRequestLog{Body: []byte("new-http-request")})
		RecordAPIResponseMetadata(parent, &config.Config{}, http.StatusBadGateway, nil)

		var callbacks sync.WaitGroup
		for range 8 {
			callbacks.Go(func() {
				RecordAPIResponseMetadata(callbackCtx, &config.Config{}, http.StatusInternalServerError, nil)
				AppendAPIResponseChunk(callbackCtx, &config.Config{}, []byte("stale-websocket-chunk"))
				RecordAPIResponseError(callbackCtx, &config.Config{}, errors.New("stale-websocket-error"))
				RecordAPIWebsocketUpgradeRejection(callbackCtx, &config.Config{}, UpstreamRequestLog{URL: "https://stale.invalid"}, http.StatusForbidden, nil, []byte("stale"))
			})
		}
		callbacks.Wait()

		rendered := string(deferredResponseCaptureFrom(ginCtx).RenderAPIResponse())
		if strings.Contains(rendered, "stale") {
			t.Fatalf("disabled async callbacks polluted reused Gin context:\n%s", rendered)
		}
	})
}

func TestAPIResponseAttemptsAreSeparated(t *testing.T) {
	gin.SetMode(gin.TestMode)

	tests := []struct {
		name              string
		fileBacked        bool
		firstResponseBody []byte
	}{
		{name: "memory backed error"},
		{name: "file backed error", fileBacked: true},
		{name: "memory backed partial body", firstResponseBody: []byte("partial")},
		{name: "file backed partial body", fileBacked: true, firstResponseBody: []byte("partial")},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			recorder := httptest.NewRecorder()
			ginCtx, _ := gin.CreateTestContext(recorder)
			var responseSource *logging.FileBodySource
			if tt.fileBacked {
				var errSource error
				responseSource, errSource = logging.NewFileBodySourceInDir(t.TempDir(), "api-response")
				if errSource != nil {
					t.Fatalf("NewFileBodySourceInDir: %v", errSource)
				}
				t.Cleanup(func() {
					if errCleanup := responseSource.Cleanup(); errCleanup != nil {
						t.Errorf("Cleanup: %v", errCleanup)
					}
				})
				ginCtx.Set(logging.APIResponseSourceContextKey, responseSource)
			}

			ctx := context.WithValue(context.Background(), "gin", ginCtx)
			cfg := &config.Config{SDKConfig: config.SDKConfig{RequestLog: true}}
			RecordAPIRequest(ctx, cfg, UpstreamRequestLog{URL: "https://api.example.com/first", Method: http.MethodPost})
			if len(tt.firstResponseBody) > 0 {
				AppendAPIResponseChunk(ctx, cfg, tt.firstResponseBody)
			} else {
				RecordAPIResponseMetadata(ctx, cfg, http.StatusOK, nil)
			}
			RecordAPIResponseError(ctx, cfg, errors.New("EOF"))
			RecordAPIRequest(ctx, cfg, UpstreamRequestLog{URL: "https://api.example.com/second", Method: http.MethodPost})
			RecordAPIResponseMetadata(ctx, cfg, http.StatusBadGateway, nil)
			RecordAPIResponseError(ctx, cfg, errors.New("retry failed"))

			var response []byte
			if responseSource != nil {
				var errBytes error
				response, errBytes = responseSource.Bytes()
				if errBytes != nil {
					t.Fatalf("responseSource.Bytes: %v", errBytes)
				}
			} else {
				value, exists := ginCtx.Get(apiResponseKey)
				if !exists {
					t.Fatal("API_RESPONSE was not captured")
				}
				response, _ = value.([]byte)
			}

			previousEnd := "Headers:\n<none>"
			if len(tt.firstResponseBody) > 0 {
				previousEnd = string(tt.firstResponseBody)
			}
			wantBoundary := previousEnd + "\n\n=== API RESPONSE 2 ==="
			if !strings.Contains(string(response), wantBoundary) {
				t.Fatalf("API response attempts are not separated by one blank line:\n%q\nwant boundary %q", response, wantBoundary)
			}
			if strings.Contains(string(response), "Error:") {
				t.Fatalf("local errors polluted upstream capture: %s", response)
			}
		})
	}
}

func TestDeferredUpgradeRejectionKeepsPriorAttempts(t *testing.T) {
	c, _ := gin.CreateTestContext(httptest.NewRecorder())
	ctx := context.WithValue(context.Background(), "gin", c)
	cfg := &config.Config{}
	RecordAPIRequest(ctx, cfg, UpstreamRequestLog{Body: []byte("first")})
	RecordAPIResponseMetadata(ctx, cfg, http.StatusBadGateway, nil)
	RecordAPIRequest(ctx, cfg, UpstreamRequestLog{Body: []byte("pending")})
	RecordAPIWebsocketUpgradeRejection(ctx, cfg, UpstreamRequestLog{Body: []byte("rejected")}, http.StatusForbidden, nil, nil)
	state := deferredAPIRequestStateFor(c)
	requests := state.SnapshotDeferredAPIRequests()
	if len(requests) != 2 || !bytes.Contains(requests[0](), []byte("first")) || !bytes.Contains(requests[1](), []byte("rejected")) || state.bytesUsed != len("firstrejected") {
		t.Fatalf("unexpected attempt history after upgrade rejection: %d attempts, %d bytes", len(requests), state.bytesUsed)
	}
}

func TestRecordAPIRequestDeferredCapturePolicy(t *testing.T) {
	for _, tt := range []struct {
		name      string
		disabled  bool
		fullLog   bool
		wantDefer bool
	}{
		{name: "HTTP with upgrade headers", wantDefer: true},
		{name: "established WebSocket", disabled: true},
		{name: "WebSocket with full logging", disabled: true, fullLog: true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			ginCtx, _ := gin.CreateTestContext(httptest.NewRecorder())
			ginCtx.Request = httptest.NewRequest(http.MethodPost, "/v1/responses", nil)
			ginCtx.Request.Header.Set("Connection", "Upgrade")
			ginCtx.Request.Header.Set("Upgrade", "websocket")
			ctx := context.WithValue(context.Background(), "gin", ginCtx)
			if tt.disabled {
				ctx = logging.WithDeferredAPIRequestCaptureDisabled(ctx)
			}
			cfg := &config.Config{SDKConfig: config.SDKConfig{RequestLog: tt.fullLog}}
			RecordAPIRequest(ctx, cfg, UpstreamRequestLog{Method: http.MethodPost, Body: []byte("request-payload")})
			value, exists := ginCtx.Get(logging.DeferredAPIRequestContextKey)
			if exists != tt.wantDefer {
				t.Fatalf("deferred capture present = %t, want %t", exists, tt.wantDefer)
			}
			if tt.wantDefer {
				requests := snapshotDeferredAPIRequests(t, value)
				if len(requests) != 1 || !strings.Contains(string(requests[0]()), "request-payload") {
					t.Fatal("ordinary HTTP lost its error-only request body")
				}
			}
			if tt.fullLog {
				logged, _ := ginCtx.Get(apiRequestKey)
				if body, _ := logged.([]byte); !strings.Contains(string(body), "request-payload") {
					t.Fatal("full logging lost the upstream request body")
				}
			}
		})
	}
}

func TestRecordAPIRequestAsyncCapturePolicySurvivesGinContextReuse(t *testing.T) {
	ginCtx, _ := gin.CreateTestContext(httptest.NewRecorder())
	parent := context.WithValue(context.Background(), "gin", ginCtx)
	socketCtx, cancel := context.WithCancel(logging.WithDeferredAPIRequestCaptureDisabled(parent))
	cancel()
	callbackCtx := context.WithoutCancel(socketCtx)

	// A completed socket can leave asynchronous plugin callbacks holding the
	// same Gin pointer that is now serving an unrelated HTTP request.
	ginCtx.Request = httptest.NewRequest(http.MethodPost, "/v1/responses", nil)
	RecordAPIRequest(parent, &config.Config{}, UpstreamRequestLog{Body: []byte("new-http-request")})
	var callbacks sync.WaitGroup
	for range 8 {
		callbacks.Go(func() {
			RecordAPIRequest(callbackCtx, &config.Config{}, UpstreamRequestLog{Body: []byte("old-websocket-request")})
		})
	}
	callbacks.Wait()
	value, _ := ginCtx.Get(logging.DeferredAPIRequestContextKey)
	requests := snapshotDeferredAPIRequests(t, value)
	if len(requests) != 1 || !strings.Contains(string(requests[0]()), "new-http-request") {
		t.Fatal("old WebSocket callbacks changed the new HTTP request's deferred log")
	}
	if state := deferredAPIRequestStateFor(ginCtx); state == nil || state.bytesUsed != len("new-http-request") {
		t.Fatalf("deferred bytes state = %+v, want only the new HTTP body", state)
	}
}

func TestRecordAPIRequestDisabledCaptureDoesNotRetainLargeTurns(t *testing.T) {
	ginCtx, _ := gin.CreateTestContext(httptest.NewRecorder())
	ctx := logging.WithDeferredAPIRequestCaptureDisabled(context.WithValue(context.Background(), "gin", ginCtx))
	body := []byte(strings.Repeat("x", 1<<20))
	for range 40 {
		RecordAPIRequest(ctx, &config.Config{}, UpstreamRequestLog{Body: body})
	}
	if _, exists := ginCtx.Get(logging.DeferredAPIRequestContextKey); exists {
		t.Fatal("disabled capture retained deferred requests after 40 MiB of upstream requests")
	}
	if state := deferredAPIRequestStateFor(ginCtx); state != nil && state.bytesUsed != 0 {
		t.Fatalf("disabled capture retained %d deferred bytes", state.bytesUsed)
	}
}

func TestSummarizeErrorBodyRedactsInlineSecrets(t *testing.T) {
	tests := []struct {
		name        string
		contentType string
		body        string
		secrets     []string
	}{
		{
			name:        "json error message",
			contentType: "application/json",
			body:        `{"error":{"message":"bad ya29.a0AfB_tok1 and 1//0gRef2 and sk-ant-0123456789abcdef1234 see https://accounts.google.com/appeal?plt=SECRET_PLT_JSON"}}`,
			secrets:     []string{"ya29.a0AfB_tok1", "1//0gRef2", "sk-ant-0123456789abcdef1234", "SECRET_PLT_JSON"},
		},
		{
			name:        "html title",
			contentType: "text/html",
			body:        `<html><head><title>Denied ya29.a0AfB_htmlTok ?plt=HTML_PLT_9</title></head></html>`,
			secrets:     []string{"ya29.a0AfB_htmlTok", "HTML_PLT_9"},
		},
		{
			name:        "plain text body",
			contentType: "text/plain",
			body:        `raw 1//0gPlainRef sk-proj-abcdef0123456789xyz &plt=PLAIN_PLT_7`,
			secrets:     []string{"1//0gPlainRef", "sk-proj-abcdef0123456789xyz", "PLAIN_PLT_7"},
		},
		{
			name:        "standalone plt value after whitespace",
			contentType: "text/plain",
			body:        `appeal denied: plt=PRIVATE_VALUE`,
			secrets:     []string{"PRIVATE_VALUE"},
		},
		{
			name:        "start-of-string plt value",
			contentType: "text/plain",
			body:        `plt=PRIVATE_VALUE`,
			secrets:     []string{"PRIVATE_VALUE"},
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got := SummarizeErrorBody(tc.contentType, []byte(tc.body))
			for _, secret := range tc.secrets {
				if strings.Contains(got, secret) {
					t.Fatalf("SummarizeErrorBody() leaked %q in %q", secret, got)
				}
			}
			if !strings.Contains(got, "[REDACTED]") {
				t.Fatalf("SummarizeErrorBody() = %q, want [REDACTED]", got)
			}
		})
	}
}

func TestCompactionUpstreamLogRedaction(t *testing.T) {
	for _, enabled := range []bool{false, true} {
		for _, mode := range []string{"trigger", "compact", "replay", "compaction_summary", "context_compaction", "original", "regular"} {
			t.Run(fmt.Sprintf("%s/log=%t", mode, enabled), func(t *testing.T) {
				c, _ := gin.CreateTestContext(httptest.NewRecorder())
				parent := context.WithValue(t.Context(), "gin", c)
				cfg := &config.Config{SDKConfig: config.SDKConfig{RequestLog: enabled}}
				alt := ""
				var req, orig []byte
				switch mode {
				case "compact":
					alt = "responses/compact"
				case "trigger":
					req = []byte(`{"input":[{"type":"compaction_trigger"}]}`)
				case "original":
					orig = []byte(`{"input":[{"type":"compact\u0069on_trigger"}]}`)
				case "context_compaction", "compaction_summary":
					req = []byte(`{"input":[{"type":"` + mode + `"}]}`)
				case "replay":
					req = []byte(`{"input":[{"type":"compaction","encrypted_content":"opaque"}]}`)
				}
				ctx := WithCompactionLogPolicy(parent, alt, req, orig)
				if (c.GetString(logging.RequestBodyOverrideContextKey) == RedactedCompactionBody) != (mode != "regular") {
					t.Fatal("unexpected client request body capture policy")
				}
				body := []byte("private-summary-fixture")
				info := UpstreamRequestLog{URL: "https://fixture.invalid", Method: "POST", Body: body, Provider: "gemini"}
				RecordAPIRequest(ctx, cfg, info)
				RecordAPIResponseMetadata(ctx, cfg, 502, nil)
				AppendAPIResponseChunk(ctx, cfg, body)
				BindAPIResponseStreamLogger(ctx, cfg).AppendChunk(body)
				var captured string
				if enabled {
					RecordAPIWebsocketRequest(ctx, cfg, info)
					AppendAPIWebsocketResponse(ctx, cfg, body)
					for _, key := range []string{apiRequestKey, apiResponseKey, apiWebsocketTimelineKey} {
						value, _ := c.Get(key)
						b, _ := value.([]byte)
						captured += string(b)
					}
				} else {
					value, _ := c.Get(logging.DeferredAPIRequestContextKey)
					for _, f := range snapshotDeferredAPIRequests(t, value) {
						captured += string(f())
					}
					value, _ = c.Get(logging.DeferredAPIResponseContextKey)
					if d, ok := value.(logging.DeferredAPIResponse); ok {
						captured += string(d.RenderAPIResponse())
					}
				}
				if !strings.Contains(captured, "Status: 502") || strings.Contains(captured, "private-summary-fixture") != (mode == "regular") || CompactionLogRedacted(parent) || string(body) != "private-summary-fixture" {
					t.Fatalf("capture did not preserve metadata or isolate the sensitive body, mode %s", mode)
				}
			})
		}
	}
}

func TestCompactionLogScannerAcrossWrites(t *testing.T) {
	prefix := []byte(antigravityCompactionCapsulePrefix)
	for i := 1; i < len(prefix); i++ {
		var scan CompactionLogScanner
		if scan.Contains(append([]byte("data: "), prefix[:i]...)) ||
			scan.Contains(nil) || !scan.Contains(append(bytes.Clone(prefix[i:]), bytes.Repeat([]byte("x"), 128)...)) {
			t.Fatalf("missed marker split at byte %d", i)
		}
	}
	var scan CompactionLogScanner
	if scan.Contains(prefix[:8]) || scan.Contains([]byte("unrelated")) || scan.Contains(prefix[8:]) {
		t.Fatal("matched a discontinuous marker")
	}
	for i := range prefix {
		if scan.Contains(prefix[i:i+1]) != (i == len(prefix)-1) {
			t.Fatalf("one-byte writes detected marker at the wrong byte %d", i)
		}
	}
}
