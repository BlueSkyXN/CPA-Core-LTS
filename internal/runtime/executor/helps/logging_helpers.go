package helps

import (
	"bytes"
	"context"
	"fmt"
	"html"
	"io"
	"net/http"
	"net/url"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/MoeForge/moego/ojson"
	"github.com/gin-gonic/gin"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/codexmetadata"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/logging"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/util"
	log "github.com/sirupsen/logrus"
)

const (
	apiAttemptsKey                       = "API_UPSTREAM_ATTEMPTS"
	apiRequestKey                        = "API_REQUEST"
	apiResponseKey                       = "API_RESPONSE"
	apiWebsocketTimelineKey              = "API_WEBSOCKET_TIMELINE"
	deferredAPIRequestBytesKey           = "DEFERRED_API_REQUEST_BYTES"
	creditsUsedKey                       = "__antigravity_credits_used__"
	maxDeferredAPIRequestBodyBytes       = logging.MaxDeferredAPIRequestBodyBytes
	maxDeferredAPIResponseBodyBytes      = logging.MaxDeferredAPIResponseBodyBytes
	maxTotalDeferredAPIResponseBodyBytes = logging.MaxTotalDeferredAPIResponseBodyBytes
)

var deferredAPIRequestStateInitMu sync.Mutex

// UpstreamRequestLog captures the outbound upstream request details for logging.
type UpstreamRequestLog struct {
	URL        string
	Method     string
	Headers    http.Header
	Body       []byte
	BodyWriter io.WriterTo
	BodyLen    int
	Provider   string
	AuthID     string
	AuthLabel  string
	AuthType   string
	AuthValue  string
}

type deferredAPIRequestState struct {
	mu        sync.Mutex
	requests  []logging.DeferredAPIRequest
	bytesUsed int
}

func (s *deferredAPIRequestState) SnapshotDeferredAPIRequests() []logging.DeferredAPIRequest {
	if s == nil {
		return nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]logging.DeferredAPIRequest(nil), s.requests...)
}

func deferredAPIRequestStateFor(ginCtx *gin.Context) *deferredAPIRequestState {
	if ginCtx == nil {
		return nil
	}
	if value, exists := ginCtx.Get(logging.DeferredAPIRequestContextKey); exists {
		if state, ok := value.(*deferredAPIRequestState); ok {
			return state
		}
	}

	deferredAPIRequestStateInitMu.Lock()
	defer deferredAPIRequestStateInitMu.Unlock()
	if value, exists := ginCtx.Get(logging.DeferredAPIRequestContextKey); exists {
		if state, ok := value.(*deferredAPIRequestState); ok {
			return state
		}
	}
	state := &deferredAPIRequestState{}
	ginCtx.Set(logging.DeferredAPIRequestContextKey, state)
	return state
}

type upstreamAttempt struct {
	mu                   sync.Mutex
	index                int
	request              string
	response             *strings.Builder
	responseSource       *logging.FileBodySource
	responseIntroWritten bool
	statusWritten        bool
	headersWritten       bool
	bodyStarted          bool
	bodyHasContent       bool
	prevWasSSEEvent      bool
	trailingNewlines     int
}

func requestLogCaptureEnabled(cfg *config.Config) bool {
	return cfg != nil && cfg.RequestLog && !cfg.CommercialMode
}

const RedactedCompactionBody = "[REDACTED COMPACTION]"

type compactionLogKey struct{}

// ContainsCompactionCapsule 标记响应或错误中可还原为明文摘要的 CPA 胶囊。
func ContainsCompactionCapsule(payload []byte) bool {
	return bytes.Contains(payload, []byte(antigravityCompactionCapsulePrefix))
}

// CompactionLogScanner 跨 Write 检测日志中的胶囊。只保存可能的前缀长度，
// 不保留响应内容，也不推迟发送客户端数据。
type CompactionLogScanner struct{ matched int }

func (s *CompactionLogScanner) Contains(chunk []byte) bool {
	const prefix = antigravityCompactionCapsulePrefix
	if ContainsCompactionCapsule(chunk) {
		return true
	}
	if s.matched > 0 {
		var boundary [2 * (len(prefix) - 1)]byte
		n := copy(boundary[:], prefix[:s.matched])
		n += copy(boundary[n:], chunk)
		if ContainsCompactionCapsule(boundary[:n]) {
			return true
		}
		if len(chunk) < len(prefix) {
			chunk = boundary[:n]
		}
	}
	// 仅末尾不足一个完整标记的部分可能与下一片拼成胶囊。
	for n := min(len(chunk), len(prefix)-1); n > 0; n-- {
		if chunk[len(chunk)-n] == prefix[0] && bytes.Equal(chunk[len(chunk)-n:], []byte(prefix[:n])) {
			s.matched = n
			return false
		}
	}
	s.matched = 0
	return false
}

// RequiresCompactionRedaction 在翻译、展开或裁剪前判断这一轮是否含压缩历史。
func RequiresCompactionRedaction(alt string, payload, original []byte) bool {
	return alt == "responses/compact" || HasResponsesCompactionItem(payload) || HasResponsesCompactionTrigger(payload) || HasResponsesCompactionItem(original) || HasResponsesCompactionTrigger(original)
}

// WithWebsocketTurnRedaction 只传递当前轮的标记，不覆盖整条连接的 Gin 日志设置。
func WithWebsocketTurnRedaction(ctx context.Context, redact bool) context.Context {
	if ctx == nil {
		ctx = context.Background()
	}
	if redact == CompactionLogRedacted(ctx) {
		return ctx
	}
	return context.WithValue(ctx, compactionLogKey{}, redact)
}

// WithCompactionLogPolicy marks a summary or replay before protocol conversion.
// The client sent an opaque checkpoint, but upstream request and response bodies
// can contain its plaintext. Preserve transport metadata and usage separately.
func WithCompactionLogPolicy(ctx context.Context, alt string, payload, original []byte) context.Context {
	if CompactionLogRedacted(ctx) || !RequiresCompactionRedaction(alt, payload, original) {
		return ctx
	}
	if ctx == nil {
		ctx = context.Background()
	}
	// The bounded error preview may end before a trailing trigger. Set the
	// request's log override here, while the complete payload is available.
	if c := ginContextFrom(ctx); c != nil {
		c.Set(logging.RequestBodyOverrideContextKey, RedactedCompactionBody)
	}
	return context.WithValue(ctx, compactionLogKey{}, true)
}

// CompactionLogRedacted 供双工响应保存当前轮的布尔标记，避免保留请求上下文。
func CompactionLogRedacted(ctx context.Context) bool {
	return ctx != nil && ctx.Value(compactionLogKey{}) == true
}

// RecordAPIRequest stores the upstream request metadata in Gin context for request logging.
func RecordAPIRequest(ctx context.Context, cfg *config.Config, info UpstreamRequestLog) {
	if cfg == nil || cfg.CommercialMode {
		return
	}
	// LTS: redact credential-bearing Codex request metadata before any capture path.
	if CompactionLogRedacted(ctx) {
		info.Body = []byte(RedactedCompactionBody)
		info.BodyWriter, info.BodyLen = nil, 0
	}
	info = redactCodexUpstreamRequestLog(info)
	// Upstream: honor the request-scoped capture and immutable policy before the
	// pooled Gin context.
	if !cfg.RequestLog {
		if logging.DeferredAPIRequestCaptureDisabled(ctx) {
			return
		}
		if capture := logging.DeferredAPICaptureFromContext(ctx); capture != nil {
			deferAPIRequestToCapture(capture, info)
			return
		}
		ginCtx := ginContextFrom(ctx)
		if ginCtx == nil {
			return
		}
		deferAPIRequest(ginCtx, info)
		return
	}
	ginCtx := ginContextFrom(ctx)
	if ginCtx == nil {
		return
	}

	attempts := getAttempts(ginCtx)
	index := len(attempts) + 1
	builder := newAPIRequestLogBuilder(index, info, time.Now())

	requestText := ""
	writeBodyToBuilder := func(b *strings.Builder) {
		switch {
		case len(info.Body) > 0:
			b.Write(info.Body)
		case info.BodyWriter != nil && info.BodyLen != 0:
			n, errStream := info.BodyWriter.WriteTo(b)
			if errStream != nil {
				log.WithError(errStream).Warn("failed to stream api request body to log builder")
			}
			if n == 0 {
				b.WriteString("<empty>")
			}
		default:
			b.WriteString("<empty>")
		}
	}

	if source, ok := apiRequestSource(ginCtx); ok {
		if errWrite := source.AppendBytes([]byte(builder.String())); errWrite == nil {
			switch {
			case len(info.Body) > 0:
				if errBody := source.AppendBytes(info.Body); errBody != nil {
					log.WithError(errBody).Warn("failed to append api request body log part")
				}
			case info.BodyWriter != nil && info.BodyLen != 0:
				n, errBody := source.AppendWriterTo(info.BodyWriter)
				if errBody != nil {
					log.WithError(errBody).Warn("failed to stream api request body log part")
				} else if n == 0 {
					if errEmpty := source.AppendBytes([]byte("<empty>")); errEmpty != nil {
						log.WithError(errEmpty).Warn("failed to append empty api request log part")
					}
				}
			default:
				if errEmpty := source.AppendBytes([]byte("<empty>")); errEmpty != nil {
					log.WithError(errEmpty).Warn("failed to append empty api request log part")
				}
			}
			if errEnd := source.AppendBytes([]byte("\n\n")); errEnd != nil {
				log.WithError(errEnd).Warn("failed to append api request log terminator")
			}
		} else {
			log.WithError(errWrite).Warn("failed to append api request log part")
			writeBodyToBuilder(builder)
			builder.WriteString("\n\n")
			requestText = builder.String()
		}
	} else {
		writeBodyToBuilder(builder)
		builder.WriteString("\n\n")
		requestText = builder.String()
	}

	attempt := &upstreamAttempt{
		index:          index,
		request:        requestText,
		response:       &strings.Builder{},
		responseSource: apiResponseSourceOrNil(ginCtx),
	}
	attempts = append(attempts, attempt)
	ginCtx.Set(apiAttemptsKey, attempts)
	if mem := memoryResponseCaptureFrom(ginCtx); mem != nil {
		mem.setAttempts(attempts)
	}
	if requestText != "" {
		updateAggregatedRequest(ginCtx, attempts)
	}
}

type deferredAPIRequestLog struct {
	index              int
	capturedAt         time.Time
	reqInfo            UpstreamRequestLog
	bodyEmpty          bool
	bodyTruncated      bool
	originalBodyLength int
}

func newDeferredAPIRequestLog(capturedInfo UpstreamRequestLog, index int, capturedAt time.Time, capturedBody []byte, bodyEmpty, bodyTruncated bool) *deferredAPIRequestLog {
	originalLength := len(capturedInfo.Body)
	if capturedInfo.BodyWriter != nil && originalLength == 0 {
		originalLength = capturedInfo.BodyLen
	}
	reqInfo := capturedInfo
	reqInfo.Body = capturedBody
	reqInfo.BodyWriter = nil
	reqInfo.BodyLen = 0
	return &deferredAPIRequestLog{
		index:              index,
		capturedAt:         capturedAt,
		reqInfo:            reqInfo,
		bodyEmpty:          bodyEmpty,
		bodyTruncated:      bodyTruncated,
		originalBodyLength: originalLength,
	}
}

func (d *deferredAPIRequestLog) WriteTo(w io.Writer) (int64, error) {
	if d == nil || w == nil {
		return 0, nil
	}
	var headerBuf bytes.Buffer
	writeAPIRequestLogHeader(&headerBuf, d.index, d.reqInfo, d.capturedAt)
	var total int64
	nHeader, errHeader := w.Write(headerBuf.Bytes())
	total += int64(nHeader)
	if errHeader != nil {
		return total, errHeader
	}
	if d.bodyEmpty {
		nEmpty, errEmpty := io.WriteString(w, "<empty>")
		total += int64(nEmpty)
		if errEmpty != nil {
			return total, errEmpty
		}
	} else {
		if len(d.reqInfo.Body) > 0 {
			nBody, errBody := w.Write(d.reqInfo.Body)
			total += int64(nBody)
			if errBody != nil {
				return total, errBody
			}
		}
		if d.bodyTruncated {
			nTrunc, errTrunc := io.WriteString(w, fmt.Sprintf("\n[API REQUEST BODY TRUNCATED: captured first %d of %d bytes]", len(d.reqInfo.Body), d.originalBodyLength))
			total += int64(nTrunc)
			if errTrunc != nil {
				return total, errTrunc
			}
		}
	}
	nEnd, errEnd := io.WriteString(w, "\n\n")
	total += int64(nEnd)
	return total, errEnd
}

func (d *deferredAPIRequestLog) Render() []byte {
	if d == nil {
		return nil
	}
	var headerBuf bytes.Buffer
	writeAPIRequestLogHeader(&headerBuf, d.index, d.reqInfo, d.capturedAt)
	bodyLen := len("<empty>")
	var truncMarker string
	if !d.bodyEmpty {
		bodyLen = len(d.reqInfo.Body)
		if d.bodyTruncated {
			truncMarker = fmt.Sprintf("\n[API REQUEST BODY TRUNCATED: captured first %d of %d bytes]", len(d.reqInfo.Body), d.originalBodyLength)
		}
	}
	out := make([]byte, 0, headerBuf.Len()+bodyLen+len(truncMarker)+2)
	out = append(out, headerBuf.Bytes()...)
	if d.bodyEmpty {
		out = append(out, "<empty>"...)
	} else {
		out = append(out, d.reqInfo.Body...)
		if truncMarker != "" {
			out = append(out, truncMarker...)
		}
	}
	out = append(out, '\n', '\n')
	return out
}

func buildDeferredAPIRequestCallback(capturedInfo UpstreamRequestLog, index int, capturedAt time.Time, capturedBody []byte, bodyEmpty, bodyTruncated bool, originalBodyLength int) logging.DeferredAPIRequest {
	renderer := newDeferredAPIRequestLog(capturedInfo, index, capturedAt, capturedBody, bodyEmpty, bodyTruncated)
	renderer.originalBodyLength = originalBodyLength
	return renderer.Render
}

func deferAPIRequestToCapture(capture *logging.DeferredAPICapture, info UpstreamRequestLog) (logging.DeferredAPIRequest, int, bool) {
	capturedInfo := info
	buildRenderer := func(index int, capturedAt time.Time, capturedBody []byte, bodyEmpty, bodyTruncated bool) logging.DeferredAPIRequestRenderer {
		return newDeferredAPIRequestLog(capturedInfo, index, capturedAt, capturedBody, bodyEmpty, bodyTruncated)
	}
	if len(info.Body) == 0 && info.BodyWriter != nil {
		return capture.RecordRequestRendererFromWriterTo(info.BodyLen, info.BodyWriter, buildRenderer)
	}
	return capture.RecordRequestRenderer(info.Body, buildRenderer)
}

func deferOrReplacePendingAPIRequest(ctx context.Context, cfg *config.Config, info UpstreamRequestLog) {
	if !deferredResponseCaptureEnabled(ctx, cfg) {
		return
	}
	capturedInfo := info
	if capture := logging.DeferredAPICaptureFromContext(ctx); capture != nil {
		capture.RecordOrReplacePendingRequestRenderer(info.Body, func(index int, capturedAt time.Time, capturedBody []byte, bodyEmpty, bodyTruncated bool) logging.DeferredAPIRequestRenderer {
			return newDeferredAPIRequestLog(capturedInfo, index, capturedAt, capturedBody, bodyEmpty, bodyTruncated)
		})
		return
	}
	ginCtx := ginContextFrom(ctx)
	if ginCtx == nil {
		return
	}
	state := deferredAPIRequestStateFor(ginCtx)
	state.mu.Lock()
	defer state.mu.Unlock()
	capture := deferredResponseCaptureFrom(ginCtx)
	fn, bytesUsed, replaced, ok := capture.RecordOrReplacePendingRequestRenderer(info.Body, func(index int, capturedAt time.Time, capturedBody []byte, bodyEmpty, bodyTruncated bool) logging.DeferredAPIRequestRenderer {
		return newDeferredAPIRequestLog(capturedInfo, index, capturedAt, capturedBody, bodyEmpty, bodyTruncated)
	})
	if !ok {
		return
	}
	if replaced && len(state.requests) > 0 {
		state.requests[len(state.requests)-1] = fn
	} else {
		state.requests = append(state.requests, fn)
	}
	state.bytesUsed = bytesUsed
	ginCtx.Set(deferredAPIRequestBytesKey, bytesUsed)
}

// deferAPIRequestLocked records a bounded request preview into the state under
// its lock. It mirrors the capture truncation semantics, including the
// LTS "captured first N of M bytes" marker.
func deferAPIRequestLocked(state *deferredAPIRequestState, info UpstreamRequestLog) logging.DeferredAPIRequest {
	// Gin 兼容路径也只保留已截断的预览，避免闭包引用整个请求文档。
	remaining := max(0, maxDeferredAPIRequestBodyBytes-state.bytesUsed)
	var preview []byte
	length := len(info.Body)
	if length == 0 && info.BodyWriter != nil {
		length = info.BodyLen
		preview, _, _ = logging.CaptureBoundedWriterTo(length, info.BodyWriter, remaining)
	} else {
		preview = bytes.Clone(info.Body[:min(remaining, length)])
	}
	state.bytesUsed += len(preview)
	return buildDeferredAPIRequestCallback(info, len(state.requests)+1, time.Now(), preview, length == 0, len(preview) < length, length)
}

func deferAPIRequest(ginCtx *gin.Context, info UpstreamRequestLog) {
	if ginCtx == nil {
		return
	}
	// LTS: the gin-side deferred list is a mutex-protected state so concurrent
	// upstream attempts never lose entries; upstream's capture still owns the
	// body bounding and the returned byte accounting.
	state := deferredAPIRequestStateFor(ginCtx)
	if state == nil {
		return
	}
	state.mu.Lock()
	defer state.mu.Unlock()
	capture := deferredResponseCaptureFrom(ginCtx)
	if capture == nil {
		// LTS fallback: without a response-scoped capture, the state machine
		// itself bounds the preview across all upstream attempts.
		state.requests = append(state.requests, deferAPIRequestLocked(state, info))
		return
	}
	fn, bytesUsed, ok := deferAPIRequestToCapture(capture, info)
	if !ok {
		return
	}
	state.requests = append(state.requests, fn)
	state.bytesUsed = bytesUsed
	ginCtx.Set(deferredAPIRequestBytesKey, bytesUsed)
	ginCtx.Set(logging.DeferredAPIRequestContextKey, state)
}

func deferredResponseCaptureEnabled(ctx context.Context, cfg *config.Config) bool {
	if cfg == nil || cfg.CommercialMode || cfg.RequestLog {
		return false
	}
	return !logging.DeferredAPIRequestCaptureDisabled(ctx)
}

func resolveDeferredAPICapture(ctx context.Context, cfg *config.Config) *logging.DeferredAPICapture {
	// Check the immutable policy and request-scoped capture before accessing the pooled Gin context.
	if !deferredResponseCaptureEnabled(ctx, cfg) {
		return nil
	}
	if capture := logging.DeferredAPICaptureFromContext(ctx); capture != nil {
		return capture
	}
	ginCtx := ginContextFrom(ctx)
	if ginCtx == nil {
		return nil
	}
	return deferredResponseCaptureFrom(ginCtx)
}

func deferredResponseCaptureFrom(ginCtx *gin.Context) *logging.DeferredAPICapture {
	if value, exists := ginCtx.Get(logging.DeferredAPIResponseContextKey); exists {
		if capture, ok := value.(*logging.DeferredAPICapture); ok && capture != nil {
			return capture
		}
	}
	capture := logging.NewDeferredAPICapture()
	ginCtx.Set(logging.DeferredAPIResponseContextKey, capture)
	return capture
}

func recordDeferredResponseMetadata(ctx context.Context, cfg *config.Config, status int, headers http.Header) {
	if capture := resolveDeferredAPICapture(ctx, cfg); capture != nil {
		capture.RecordResponseMetadata(status, headers)
	}
}

func recordDeferredResponseError(ctx context.Context, cfg *config.Config, err error) {
	if capture := resolveDeferredAPICapture(ctx, cfg); capture != nil {
		capture.RecordResponseError(err)
	}
}

func appendDeferredResponseChunk(ctx context.Context, cfg *config.Config, chunk []byte) {
	if capture := resolveDeferredAPICapture(ctx, cfg); capture != nil {
		capture.AppendResponseChunk(chunk)
	}
}

func newAPIRequestLogBuilder(index int, info UpstreamRequestLog, timestamp time.Time) *strings.Builder {
	builder := &strings.Builder{}
	writeAPIRequestLogHeader(builder, index, info, timestamp)
	return builder
}

func writeAPIRequestLogHeader(w io.StringWriter, index int, info UpstreamRequestLog, timestamp time.Time) {
	_, _ = w.WriteString(fmt.Sprintf("=== API REQUEST %d ===\n", index))
	_, _ = w.WriteString(fmt.Sprintf("Timestamp: %s\n", timestamp.Format(time.RFC3339Nano)))
	if info.URL != "" {
		_, _ = w.WriteString(fmt.Sprintf("Upstream URL: %s\n", info.URL))
	} else {
		_, _ = w.WriteString("Upstream URL: <unknown>\n")
	}
	if info.Method != "" {
		_, _ = w.WriteString(fmt.Sprintf("HTTP Method: %s\n", info.Method))
	}
	if auth := formatAuthInfo(info); auth != "" {
		_, _ = w.WriteString(fmt.Sprintf("Auth: %s\n", auth))
	}
	_, _ = w.WriteString("\nHeaders:\n")
	writeHeadersTo(w, info.Headers)
	_, _ = w.WriteString("\nBody:\n")
}

// RecordAPIResponseMetadata captures upstream response status/header information for the latest attempt.
func RecordAPIResponseMetadata(ctx context.Context, cfg *config.Config, status int, headers http.Header) {
	logging.SetResponseHeaders(ctx, headers)
	if !requestLogCaptureEnabled(cfg) {
		recordDeferredResponseMetadata(ctx, cfg, status, headers)
		return
	}
	ginCtx := ginContextFrom(ctx)
	if ginCtx == nil {
		return
	}
	mem := memoryResponseCaptureFrom(ginCtx)
	if mem != nil {
		mem.mu.Lock()
		defer mem.mu.Unlock()
	}
	attempts, attempt := ensureAttempt(ginCtx)
	ensureResponseIntro(ginCtx, attempt)

	if status > 0 && !attempt.statusWritten {
		writeAttemptResponse(ginCtx, attempt, []byte(fmt.Sprintf("Status: %d\n", status)))
		attempt.statusWritten = true
	}
	if !attempt.headersWritten {
		builder := &strings.Builder{}
		builder.WriteString("Headers:\n")
		writeHeaders(builder, headers)
		writeAttemptResponse(ginCtx, attempt, []byte(builder.String()))
		attempt.headersWritten = true
		writeAttemptResponse(ginCtx, attempt, []byte("\n"))
	}
	if mem != nil && !mem.closed {
		mem.attempts = append(mem.attempts[:0], attempts...)
	}

	updateAggregatedResponseIfMemoryBacked(ginCtx, attempts)
}

func compactionErrorForLog(ctx context.Context, err error) error {
	if CompactionLogRedacted(ctx) || strings.Contains(err.Error(), antigravityCompactionCapsulePrefix) {
		return fmt.Errorf("%s %s", RedactedCompactionBody, logging.SafeErrorDiagnostic(err))
	}
	return err
}

// RecordAPIResponseError retains local failures for the downstream RESPONSE log section.
// API response capture contains upstream data only.
func RecordAPIResponseError(ctx context.Context, cfg *config.Config, err error) {
	if err == nil {
		return
	}
	err = compactionErrorForLog(ctx, err)
	if !requestLogCaptureEnabled(cfg) {
		recordDeferredResponseError(ctx, cfg, err)
		return
	}
	ginCtx := ginContextFrom(ctx)
	if ginCtx == nil {
		return
	}
	capture := logging.DeferredAPICaptureFromContext(ctx)
	if capture == nil {
		capture = deferredResponseCaptureFrom(ginCtx)
	}
	capture.RecordResponseError(err)
	// Prevent handler fallback payloads from fabricating an upstream response on dial errors.
	ginCtx.Set(logging.APIResponseCapturedContextKey, true)
}

// apiResponseMemoryCapture synchronizes in-memory upstream response attempts for
// a single HTTP request so asynchronous stream workers write only to request-owned
// buffers and response finalization snapshots and closes them without touching a
// reused pooled Gin context.
type apiResponseMemoryCapture struct {
	mu       sync.Mutex
	closed   bool
	attempts []*upstreamAttempt
}

func (c *apiResponseMemoryCapture) setAttempts(attempts []*upstreamAttempt) {
	if c == nil {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.closed {
		return
	}
	c.attempts = append(c.attempts[:0], attempts...)
}

func (c *apiResponseMemoryCapture) SnapshotAPIResponse() []byte {
	if c == nil {
		return nil
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.closed {
		return nil
	}
	return renderAggregatedResponse(c.attempts)
}

func (c *apiResponseMemoryCapture) Close() {
	if c == nil {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	c.closed = true
	c.attempts = nil
}

func memoryResponseCaptureFrom(ginCtx *gin.Context) *apiResponseMemoryCapture {
	if ginCtx == nil {
		return nil
	}
	value, exists := ginCtx.Get(logging.APIResponseSnapshotterContextKey)
	if !exists {
		return nil
	}
	capture, _ := value.(*apiResponseMemoryCapture)
	return capture
}

// APIResponseStreamLogger binds upstream response chunk and error logging to the
// current HTTP request and attempt before an asynchronous stream goroutine starts.
// It retains no *gin.Context reference, so late callbacks after request cancellation
// or Gin context reuse can never race with or pollute a subsequent request.
type APIResponseStreamLogger struct {
	mu             sync.Mutex
	ctx            context.Context
	capture        *logging.DeferredAPICapture
	deferredOnly   bool
	attempt        *upstreamAttempt
	responseSource *logging.FileBodySource
	memoryCapture  *apiResponseMemoryCapture
}

// BindAPIResponseStreamLogger captures the current request's logging targets synchronously
// so an asynchronous stream worker never reads or mutates a pooled Gin context.
func BindAPIResponseStreamLogger(ctx context.Context, cfg *config.Config) *APIResponseStreamLogger {
	if cfg == nil || cfg.CommercialMode {
		return nil
	}
	if !requestLogCaptureEnabled(cfg) {
		capture := resolveDeferredAPICapture(ctx, cfg)
		if capture == nil {
			return nil
		}
		return &APIResponseStreamLogger{
			ctx:          ctx,
			capture:      capture,
			deferredOnly: true,
		}
	}
	ginCtx := ginContextFrom(ctx)
	if ginCtx == nil {
		return nil
	}
	mem := memoryResponseCaptureFrom(ginCtx)
	if mem != nil {
		mem.mu.Lock()
	}
	attempts, attempt := ensureAttempt(ginCtx)
	ensureResponseIntro(ginCtx, attempt)
	capture := logging.DeferredAPICaptureFromContext(ctx)
	if capture == nil {
		capture = deferredResponseCaptureFrom(ginCtx)
	}
	ginCtx.Set(logging.APIResponseCapturedContextKey, true)
	responseSource := attempt.responseSource
	if responseSource == nil {
		responseSource = apiResponseSourceOrNil(ginCtx)
		attempt.responseSource = responseSource
	}
	if responseSource != nil {
		if mem != nil {
			mem.mu.Unlock()
		}
		return &APIResponseStreamLogger{
			ctx:            ctx,
			capture:        capture,
			attempt:        attempt,
			responseSource: responseSource,
		}
	}
	if mem == nil {
		mem = &apiResponseMemoryCapture{
			attempts: append([]*upstreamAttempt(nil), attempts...),
		}
		ginCtx.Set(logging.APIResponseSnapshotterContextKey, mem)
	} else {
		if !mem.closed {
			mem.attempts = append(mem.attempts[:0], attempts...)
		}
		mem.mu.Unlock()
	}
	return &APIResponseStreamLogger{
		ctx:           ctx,
		capture:       capture,
		attempt:       attempt,
		memoryCapture: mem,
	}
}

// AppendChunk appends an upstream response chunk to the bound request attempt.
func (l *APIResponseStreamLogger) AppendChunk(chunk []byte) {
	if l == nil || CompactionLogRedacted(l.ctx) {
		return
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.capture != nil && l.capture.IsClosed() {
		return
	}
	if l.ctx != nil && l.ctx.Err() != nil {
		return
	}
	if l.deferredOnly {
		l.capture.AppendResponseChunk(chunk)
		return
	}
	data := bytes.TrimSpace(chunk)
	if len(data) == 0 {
		return
	}
	if l.responseSource != nil {
		l.attempt.mu.Lock()
		defer l.attempt.mu.Unlock()
		appendChunkToAttempt(l.attempt, data, func(payload []byte) bool {
			updateTrailingNewlines(l.attempt, payload)
			if errWrite := l.responseSource.AppendBytes(payload); errWrite != nil {
				if (l.capture == nil || !l.capture.IsClosed()) && (l.ctx == nil || l.ctx.Err() == nil) {
					log.WithError(errWrite).Warn("failed to append api response log part")
				}
				return false
			}
			return true
		})
		return
	}
	if l.memoryCapture == nil {
		return
	}
	l.memoryCapture.mu.Lock()
	defer l.memoryCapture.mu.Unlock()
	if l.memoryCapture.closed {
		return
	}
	appendChunkToAttempt(l.attempt, data, func(payload []byte) bool {
		updateTrailingNewlines(l.attempt, payload)
		if l.attempt.response == nil {
			l.attempt.response = &strings.Builder{}
		}
		l.attempt.response.Write(payload)
		return true
	})
}

// RecordError retains a local stream failure on the bound request capture.
func (l *APIResponseStreamLogger) RecordError(err error) {
	if l == nil || err == nil || l.capture == nil {
		return
	}
	l.capture.RecordResponseError(compactionErrorForLog(l.ctx, err))
}

// AppendAPIResponseChunk appends an upstream response chunk to Gin context for request logging.
func AppendAPIResponseChunk(ctx context.Context, cfg *config.Config, chunk []byte) {
	if CompactionLogRedacted(ctx) {
		return
	}
	if !requestLogCaptureEnabled(cfg) {
		appendDeferredResponseChunk(ctx, cfg, chunk)
		return
	}
	data := bytes.TrimSpace(chunk)
	if len(data) == 0 {
		return
	}
	ginCtx := ginContextFrom(ctx)
	if ginCtx == nil {
		return
	}
	mem := memoryResponseCaptureFrom(ginCtx)
	if mem != nil {
		mem.mu.Lock()
		defer mem.mu.Unlock()
	}
	attempts, attempt := ensureAttempt(ginCtx)
	ensureResponseIntro(ginCtx, attempt)

	appendChunkToAttempt(attempt, data, func(payload []byte) bool {
		writeAttemptResponse(ginCtx, attempt, payload)
		return true
	})
	if mem != nil && !mem.closed {
		mem.attempts = append(mem.attempts[:0], attempts...)
	}

	updateAggregatedResponseIfMemoryBacked(ginCtx, attempts)
}

func appendChunkToAttempt(attempt *upstreamAttempt, data []byte, write func([]byte) bool) {
	if attempt == nil || len(data) == 0 {
		return
	}
	if !attempt.headersWritten {
		builder := &strings.Builder{}
		builder.WriteString("Headers:\n")
		writeHeaders(builder, nil)
		if !write([]byte(builder.String())) {
			return
		}
		attempt.headersWritten = true
		if !write([]byte("\n")) {
			return
		}
	}
	if !attempt.bodyStarted {
		if !write([]byte("Body:\n")) {
			return
		}
		attempt.bodyStarted = true
	}
	currentChunkIsSSEEvent := bytes.HasPrefix(data, []byte("event:"))
	currentChunkIsSSEData := bytes.HasPrefix(data, []byte("data:"))
	if attempt.bodyHasContent {
		separator := "\n\n"
		if attempt.prevWasSSEEvent && currentChunkIsSSEData {
			separator = "\n"
		}
		if !write([]byte(separator)) {
			return
		}
	}
	if !write(data) {
		return
	}
	attempt.bodyHasContent = true
	attempt.prevWasSSEEvent = currentChunkIsSSEEvent
}

// RecordAPIWebsocketRequest stores an upstream websocket request event in Gin context.
func RecordAPIWebsocketRequest(ctx context.Context, cfg *config.Config, info UpstreamRequestLog) {
	if cfg == nil || cfg.CommercialMode {
		return
	}
	if !cfg.RequestLog {
		RecordAPIRequest(ctx, cfg, info)
		return
	}
	ginCtx := ginContextFrom(ctx)
	if ginCtx == nil {
		return
	}
	info = redactCodexUpstreamRequestLog(info)
	if CompactionLogRedacted(ctx) {
		info.Body = []byte(RedactedCompactionBody)
	}

	builder := &strings.Builder{}
	builder.WriteString(fmt.Sprintf("Timestamp: %s\n", time.Now().Format(time.RFC3339Nano)))
	builder.WriteString("Event: api.websocket.request\n")
	if info.URL != "" {
		builder.WriteString(fmt.Sprintf("Upstream URL: %s\n", info.URL))
	}
	if auth := formatAuthInfo(info); auth != "" {
		builder.WriteString(fmt.Sprintf("Auth: %s\n", auth))
	}
	builder.WriteString("Headers:\n")
	writeHeaders(builder, info.Headers)
	builder.WriteString("\nBody:\n")
	if len(info.Body) > 0 {
		builder.Write(info.Body)
	} else {
		builder.WriteString("<empty>")
	}
	builder.WriteString("\n")

	appendAPIWebsocketTimeline(ginCtx, []byte(builder.String()))
}

func redactCodexUpstreamRequestLog(info UpstreamRequestLog) UpstreamRequestLog {
	if !strings.EqualFold(strings.TrimSpace(info.Provider), "codex") {
		return info
	}
	redacted := info
	redacted.Body = codexmetadata.RedactRequestBodyForLog(info.Body)
	redacted.Headers = http.Header(codexmetadata.RedactHeadersForLog(info.Headers))
	return redacted
}

// RecordAPIWebsocketHandshake stores the upstream websocket handshake response metadata.
func RecordAPIWebsocketHandshake(ctx context.Context, cfg *config.Config, status int, headers http.Header) {
	logging.SetResponseHeaders(ctx, headers)
	if !requestLogCaptureEnabled(cfg) {
		recordDeferredResponseMetadata(ctx, cfg, status, headers)
		return
	}
	ginCtx := ginContextFrom(ctx)
	if ginCtx == nil {
		return
	}

	builder := &strings.Builder{}
	builder.WriteString(fmt.Sprintf("Timestamp: %s\n", time.Now().Format(time.RFC3339Nano)))
	builder.WriteString("Event: api.websocket.handshake\n")
	if status > 0 {
		builder.WriteString(fmt.Sprintf("Status: %d\n", status))
	}
	builder.WriteString("Headers:\n")
	writeHeaders(builder, headers)
	builder.WriteString("\n")

	appendAPIWebsocketTimeline(ginCtx, []byte(builder.String()))
}

// RecordAPIWebsocketUpgradeRejection stores a rejected websocket upgrade as an HTTP attempt.
func RecordAPIWebsocketUpgradeRejection(ctx context.Context, cfg *config.Config, info UpstreamRequestLog, status int, headers http.Header, body []byte) {
	logging.SetResponseHeaders(ctx, headers)
	if cfg == nil || cfg.CommercialMode {
		return
	}
	// Check the immutable policy and request-scoped capture before accessing the pooled Gin context.
	if !cfg.RequestLog {
		if logging.DeferredAPIRequestCaptureDisabled(ctx) {
			return
		}
		if CompactionLogRedacted(ctx) {
			info.Body = []byte(RedactedCompactionBody)
		}
		deferOrReplacePendingAPIRequest(ctx, cfg, info)
		RecordAPIResponseMetadata(ctx, cfg, status, headers)
		AppendAPIResponseChunk(ctx, cfg, body)
		return
	}
	ginCtx := ginContextFrom(ctx)
	if ginCtx == nil {
		return
	}

	RecordAPIRequest(ctx, cfg, info)
	RecordAPIResponseMetadata(ctx, cfg, status, headers)
	AppendAPIResponseChunk(ctx, cfg, body)
}

// WebsocketUpgradeRequestURL converts a websocket URL back to its HTTP handshake URL for logging.
func WebsocketUpgradeRequestURL(rawURL string) string {
	trimmedURL := strings.TrimSpace(rawURL)
	if trimmedURL == "" {
		return ""
	}
	parsed, err := url.Parse(trimmedURL)
	if err != nil {
		return trimmedURL
	}
	switch strings.ToLower(parsed.Scheme) {
	case "ws":
		parsed.Scheme = "http"
	case "wss":
		parsed.Scheme = "https"
	}
	return parsed.String()
}

// AppendAPIWebsocketResponse stores an upstream websocket response frame in Gin context.
func AppendAPIWebsocketResponse(ctx context.Context, cfg *config.Config, payload []byte) {
	if CompactionLogRedacted(ctx) || ContainsCompactionCapsule(payload) {
		return
	}
	if !requestLogCaptureEnabled(cfg) {
		appendDeferredResponseChunk(ctx, cfg, payload)
		return
	}
	data := bytes.TrimSpace(payload)
	if len(data) == 0 {
		return
	}
	ginCtx := ginContextFrom(ctx)
	if ginCtx == nil {
		return
	}
	markAPIResponseTimestamp(ginCtx)

	builder := &strings.Builder{}
	builder.WriteString(fmt.Sprintf("Timestamp: %s\n", time.Now().Format(time.RFC3339Nano)))
	builder.WriteString("Event: api.websocket.response\n")
	builder.Write(data)
	builder.WriteString("\n")

	appendAPIWebsocketTimeline(ginCtx, []byte(builder.String()))
}

// AppendCodexAPIWebsocketResponse stores a codex upstream websocket response frame and merges any
// quota event headers carried by the frame into the request log.
func AppendCodexAPIWebsocketResponse(ctx context.Context, cfg *config.Config, payload []byte) {
	logging.MergeResponseHeaders(ctx, ParseCodexQuotaEventHeaders(payload))
	AppendAPIWebsocketResponse(ctx, cfg, payload)
}

// RecordAPIWebsocketError stores an upstream websocket error event in Gin context.
func RecordAPIWebsocketError(ctx context.Context, cfg *config.Config, stage string, err error) {
	if err == nil {
		return
	}
	err = compactionErrorForLog(ctx, err)
	if !requestLogCaptureEnabled(cfg) {
		stageErr := err
		if trimmed := strings.TrimSpace(stage); trimmed != "" {
			stageErr = fmt.Errorf("%s: %w", trimmed, err)
		}
		recordDeferredResponseError(ctx, cfg, stageErr)
		return
	}
	ginCtx := ginContextFrom(ctx)
	if ginCtx == nil {
		return
	}
	markAPIResponseTimestamp(ginCtx)

	builder := &strings.Builder{}
	builder.WriteString(fmt.Sprintf("Timestamp: %s\n", time.Now().Format(time.RFC3339Nano)))
	builder.WriteString("Event: api.websocket.error\n")
	if trimmed := strings.TrimSpace(stage); trimmed != "" {
		builder.WriteString(fmt.Sprintf("Stage: %s\n", trimmed))
	}
	builder.WriteString(fmt.Sprintf("Error: %s\n", err.Error()))

	appendAPIWebsocketTimeline(ginCtx, []byte(builder.String()))
}

func ginContextFrom(ctx context.Context) *gin.Context {
	ginCtx, _ := ctx.Value("gin").(*gin.Context)
	return ginCtx
}

func getAttempts(ginCtx *gin.Context) []*upstreamAttempt {
	if ginCtx == nil {
		return nil
	}
	if value, exists := ginCtx.Get(apiAttemptsKey); exists {
		if attempts, ok := value.([]*upstreamAttempt); ok {
			return attempts
		}
	}
	return nil
}

func ensureAttempt(ginCtx *gin.Context) ([]*upstreamAttempt, *upstreamAttempt) {
	attempts := getAttempts(ginCtx)
	if len(attempts) == 0 {
		attempt := &upstreamAttempt{
			index:          1,
			response:       &strings.Builder{},
			responseSource: apiResponseSourceOrNil(ginCtx),
		}
		if source, ok := apiRequestSource(ginCtx); ok {
			if errWrite := source.AppendBytes([]byte("=== API REQUEST 1 ===\n<missing>\n\n")); errWrite != nil {
				log.WithError(errWrite).Warn("failed to append missing api request log part")
				attempt.request = "=== API REQUEST 1 ===\n<missing>\n\n"
			}
		} else {
			attempt.request = "=== API REQUEST 1 ===\n<missing>\n\n"
		}
		attempts = []*upstreamAttempt{attempt}
		ginCtx.Set(apiAttemptsKey, attempts)
		if attempt.request != "" {
			updateAggregatedRequest(ginCtx, attempts)
		}
	}
	return attempts, attempts[len(attempts)-1]
}

func ensureResponseIntro(ginCtx *gin.Context, attempt *upstreamAttempt) {
	if attempt == nil || attempt.response == nil || attempt.responseIntroWritten {
		return
	}
	attempts := getAttempts(ginCtx)
	for i := len(attempts) - 1; i >= 0; i-- {
		previousAttempt := attempts[i]
		if previousAttempt == nil || previousAttempt == attempt {
			continue
		}
		previousAttempt.mu.Lock()
		introWritten := previousAttempt.responseIntroWritten
		trailingNewlines := previousAttempt.trailingNewlines
		previousAttempt.mu.Unlock()
		if !introWritten {
			continue
		}
		if missingNewlines := 2 - trailingNewlines; missingNewlines > 0 {
			writeAttemptResponse(ginCtx, attempt, []byte(strings.Repeat("\n", missingNewlines)))
		}
		break
	}
	writeAttemptResponse(ginCtx, attempt, []byte(fmt.Sprintf("=== API RESPONSE %d ===\n", attempt.index)))
	writeAttemptResponse(ginCtx, attempt, []byte(fmt.Sprintf("Timestamp: %s\n", time.Now().Format(time.RFC3339Nano))))
	writeAttemptResponse(ginCtx, attempt, []byte("\n"))
	attempt.responseIntroWritten = true
}

func updateTrailingNewlines(attempt *upstreamAttempt, payload []byte) {
	if attempt == nil || len(payload) == 0 {
		return
	}
	trailingNewlines := 0
	for i := len(payload) - 1; i >= 0 && payload[i] == '\n'; i-- {
		trailingNewlines++
	}
	if trailingNewlines == len(payload) {
		trailingNewlines += attempt.trailingNewlines
	}
	attempt.trailingNewlines = trailingNewlines
}

func writeAttemptResponse(ginCtx *gin.Context, attempt *upstreamAttempt, payload []byte) {
	if attempt == nil || len(payload) == 0 {
		return
	}
	updateTrailingNewlines(attempt, payload)
	if attempt.responseSource == nil {
		attempt.responseSource = apiResponseSourceOrNil(ginCtx)
	}
	if attempt.responseSource != nil {
		if errWrite := attempt.responseSource.AppendBytes(payload); errWrite == nil {
			if ginCtx != nil {
				ginCtx.Set(logging.APIResponseCapturedContextKey, true)
			}
			return
		} else {
			log.WithError(errWrite).Warn("failed to append api response log part")
			attempt.responseSource = nil
		}
	}
	if attempt.response == nil {
		attempt.response = &strings.Builder{}
	}
	attempt.response.Write(payload)
	if ginCtx != nil {
		ginCtx.Set(logging.APIResponseCapturedContextKey, true)
	}
}

func updateAggregatedRequest(ginCtx *gin.Context, attempts []*upstreamAttempt) {
	if ginCtx == nil {
		return
	}
	var builder strings.Builder
	for _, attempt := range attempts {
		builder.WriteString(attempt.request)
	}
	ginCtx.Set(apiRequestKey, []byte(builder.String()))
}

func updateAggregatedResponseIfMemoryBacked(ginCtx *gin.Context, attempts []*upstreamAttempt) {
	if apiResponseSourceOrNil(ginCtx) != nil {
		return
	}
	updateAggregatedResponse(ginCtx, attempts)
}

func renderAggregatedResponse(attempts []*upstreamAttempt) []byte {
	var builder strings.Builder
	for _, attempt := range attempts {
		if attempt == nil || attempt.response == nil {
			continue
		}
		responseText := attempt.response.String()
		if responseText == "" {
			continue
		}
		builder.WriteString(responseText)
	}
	if responseText := builder.String(); responseText != "" && !strings.HasSuffix(responseText, "\n") {
		builder.WriteString("\n")
	}
	if builder.Len() == 0 {
		return nil
	}
	return []byte(builder.String())
}

func updateAggregatedResponse(ginCtx *gin.Context, attempts []*upstreamAttempt) {
	if ginCtx == nil {
		return
	}
	ginCtx.Set(apiResponseKey, renderAggregatedResponse(attempts))
}

func apiRequestSource(ginCtx *gin.Context) (*logging.FileBodySource, bool) {
	return fileBodySourceFromGin(ginCtx, logging.APIRequestSourceContextKey)
}

func apiResponseSourceOrNil(ginCtx *gin.Context) *logging.FileBodySource {
	source, ok := fileBodySourceFromGin(ginCtx, logging.APIResponseSourceContextKey)
	if !ok {
		return nil
	}
	return source
}

func appendAPIWebsocketTimeline(ginCtx *gin.Context, chunk []byte) {
	if ginCtx == nil {
		return
	}
	data := bytes.TrimSpace(chunk)
	if len(data) == 0 {
		return
	}
	if source, ok := apiWebsocketTimelineSource(ginCtx); ok {
		if errAppend := source.AppendPart(data); errAppend == nil {
			return
		} else {
			log.WithError(errAppend).Warn("failed to append api websocket timeline log part")
		}
	}
	if existing, exists := ginCtx.Get(apiWebsocketTimelineKey); exists {
		if existingBytes, ok := existing.([]byte); ok && len(existingBytes) > 0 {
			combined := make([]byte, 0, len(existingBytes)+len(data)+2)
			combined = append(combined, existingBytes...)
			if !bytes.HasSuffix(existingBytes, []byte("\n")) {
				combined = append(combined, '\n')
			}
			combined = append(combined, '\n')
			combined = append(combined, data...)
			ginCtx.Set(apiWebsocketTimelineKey, combined)
			return
		}
	}
	ginCtx.Set(apiWebsocketTimelineKey, bytes.Clone(data))
}

func apiWebsocketTimelineSource(ginCtx *gin.Context) (*logging.FileBodySource, bool) {
	return fileBodySourceFromGin(ginCtx, logging.APIWebsocketTimelineSourceContextKey)
}

func fileBodySourceFromGin(ginCtx *gin.Context, key string) (*logging.FileBodySource, bool) {
	if ginCtx == nil {
		return nil, false
	}
	value, exists := ginCtx.Get(key)
	if !exists {
		return nil, false
	}
	source, ok := value.(*logging.FileBodySource)
	return source, ok && source != nil
}

func markAPIResponseTimestamp(ginCtx *gin.Context) {
	if ginCtx == nil {
		return
	}
	if _, exists := ginCtx.Get("API_RESPONSE_TIMESTAMP"); exists {
		return
	}
	ginCtx.Set("API_RESPONSE_TIMESTAMP", time.Now())
}

func writeHeaders(builder *strings.Builder, headers http.Header) {
	if builder == nil {
		return
	}
	writeHeadersTo(builder, headers)
}

func writeHeadersTo(w io.StringWriter, headers http.Header) {
	if w == nil {
		return
	}
	if len(headers) == 0 {
		_, _ = w.WriteString("<none>\n")
		return
	}
	keys := make([]string, 0, len(headers))
	for key := range headers {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	for _, key := range keys {
		values := headers[key]
		if len(values) == 0 {
			_, _ = w.WriteString(fmt.Sprintf("%s:\n", key))
			continue
		}
		for _, value := range values {
			masked := util.MaskSensitiveHeaderValue(key, value)
			_, _ = w.WriteString(fmt.Sprintf("%s: %s\n", key, masked))
		}
	}
}

func formatAuthInfo(info UpstreamRequestLog) string {
	var parts []string
	if trimmed := strings.TrimSpace(info.Provider); trimmed != "" {
		parts = append(parts, fmt.Sprintf("provider=%s", trimmed))
	}
	if trimmed := strings.TrimSpace(info.AuthID); trimmed != "" {
		parts = append(parts, fmt.Sprintf("auth_id=%s", trimmed))
	}
	if trimmed := strings.TrimSpace(info.AuthLabel); trimmed != "" {
		parts = append(parts, fmt.Sprintf("label=%s", trimmed))
	}

	authType := strings.ToLower(strings.TrimSpace(info.AuthType))
	authValue := strings.TrimSpace(info.AuthValue)
	switch authType {
	case "api_key":
		if authValue != "" {
			parts = append(parts, fmt.Sprintf("type=api_key value=%s", util.HideAPIKey(authValue)))
		} else {
			parts = append(parts, "type=api_key")
		}
	case "oauth":
		parts = append(parts, "type=oauth")
	default:
		if authType != "" {
			if authValue != "" {
				parts = append(parts, fmt.Sprintf("type=%s value=%s", authType, authValue))
			} else {
				parts = append(parts, fmt.Sprintf("type=%s", authType))
			}
		}
	}

	return strings.Join(parts, ", ")
}

func SummarizeErrorBody(contentType string, body []byte) string {
	isHTML := strings.Contains(strings.ToLower(contentType), "text/html")
	if !isHTML {
		trimmed := bytes.TrimSpace(bytes.ToLower(body))
		if bytes.HasPrefix(trimmed, []byte("<!doctype html")) || bytes.HasPrefix(trimmed, []byte("<html")) {
			isHTML = true
		}
	}
	if isHTML {
		if title := extractHTMLTitle(body); title != "" {
			return logging.RedactCredentialSecrets(title)
		}
		return "[html body omitted]"
	}

	// Try to extract error message from JSON response
	if message := extractJSONErrorMessage(body); message != "" {
		return logging.RedactCredentialSecrets(message)
	}

	return logging.RedactCredentialSecrets(string(body))
}

func extractHTMLTitle(body []byte) string {
	lower := bytes.ToLower(body)
	start := bytes.Index(lower, []byte("<title"))
	if start == -1 {
		return ""
	}
	gt := bytes.IndexByte(lower[start:], '>')
	if gt == -1 {
		return ""
	}
	start += gt + 1
	end := bytes.Index(lower[start:], []byte("</title>"))
	if end == -1 {
		return ""
	}
	title := string(body[start : start+end])
	title = html.UnescapeString(title)
	title = strings.TrimSpace(title)
	if title == "" {
		return ""
	}
	return strings.Join(strings.Fields(title), " ")
}

// extractJSONErrorMessage attempts to extract error.message from JSON error responses
func extractJSONErrorMessage(body []byte) string {
	result := ojson.GetBytesNoCopy(body, "error.message")
	if result.Exists() && result.String() != "" {
		return strings.Clone(result.String())
	}
	return ""
}

// logWithRequestID returns a logrus Entry with request_id field populated from context.
// If no request ID is found in context, it returns the standard logger.
func LogWithRequestID(ctx context.Context) *log.Entry {
	if ctx == nil {
		return log.NewEntry(log.StandardLogger())
	}
	requestID := logging.GetRequestID(ctx)
	if requestID == "" {
		return log.NewEntry(log.StandardLogger())
	}
	return log.WithField("request_id", requestID)
}

// MarkCreditsUsed flags the request as having used AI credits for billing.
func MarkCreditsUsed(ctx context.Context) {
	ginCtx := ginContextFrom(ctx)
	if ginCtx != nil {
		ginCtx.Set(creditsUsedKey, true)
	}
}

// CreditsUsed returns true if the request used AI credits.
func CreditsUsed(ctx context.Context) bool {
	ginCtx := ginContextFrom(ctx)
	if ginCtx != nil {
		if val, exists := ginCtx.Get(creditsUsedKey); exists {
			if b, ok := val.(bool); ok {
				return b
			}
		}
	}
	return false
}
