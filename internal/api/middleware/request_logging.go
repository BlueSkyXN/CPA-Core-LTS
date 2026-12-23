// Package middleware provides HTTP middleware components for the CLI Proxy API server.
// This file contains the request logging middleware that captures comprehensive
// request and response data when enabled through configuration.
package middleware

import (
	"bytes"
	"compress/gzip"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net/http"
	"strings"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/klauspost/compress/zstd"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/codexmetadata"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/logging"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/util"
	log "github.com/sirupsen/logrus"
)

const (
	maxErrorOnlyCapturedRequestBodyBytes       int64 = 1 << 20 // 1 MiB
	maxDeferredErrorRequestBodyBytes           int64 = 1 << 20 // 1 MiB preview
	maxCapturedZstdWindowBytes                       = 8 << 20
	authenticatedRequestBodyCapturerContextKey       = "CPA_AUTHENTICATED_REQUEST_BODY_CAPTURER"
)

// RequestLoggingMiddleware creates a Gin middleware that logs HTTP requests and responses.
// It captures detailed information about the request and response, including headers and body,
// and uses the provided RequestLogger to record this data. When full request logging is disabled,
// large and unknown-size bodies retain only a bounded preview for error logs.
func RequestLoggingMiddleware(logger logging.RequestLogger) gin.HandlerFunc {
	return func(c *gin.Context) {
		if logger == nil {
			c.Next()
			return
		}

		if shouldSkipMethodForRequestLogging(c.Request) {
			c.Next()
			return
		}

		path := c.Request.URL.Path
		if !shouldLogRequest(path) {
			c.Next()
			return
		}

		loggerEnabled := logger.IsEnabled()
		hasMatchedRoute := c.FullPath() != ""
		captureBody := hasMatchedRoute && shouldCaptureRequestBody(loggerEnabled, c.Request)

		// Capture request information
		requestInfo, err := captureRequestInfo(c, false)
		if err != nil {
			var maxBytesErr *http.MaxBytesError
			if errors.As(err, &maxBytesErr) {
				c.AbortWithStatusJSON(http.StatusRequestEntityTooLarge, gin.H{"error": err.Error()})
				return
			}
			// Log error but continue processing
			// In a real implementation, you might want to use a proper logger here
			c.Next()
			return
		}

		// Create response writer wrapper
		wrapper := NewResponseWriterWrapper(c.Writer, logger, requestInfo)
		wrapper.ginContext = c
		if !loggerEnabled {
			wrapper.logOnErrorOnly = true
			deferredAPICapture := logging.NewDeferredAPICapture()
			wrapper.deferredAPICapture = deferredAPICapture
			c.Request = c.Request.WithContext(logging.WithDeferredAPICapture(c.Request.Context(), deferredAPICapture))
			c.Set(logging.DeferredAPIResponseContextKey, deferredAPICapture)
		}
		c.Writer = wrapper
		attachRequestLogSources(c, logger, loggerEnabled && hasMatchedRoute)
		capture := attachDeferredRequestBodyCapture(c.Request, requestInfo, false)
		if capture != nil {
			defer capture.Cleanup()
		} else if !captureBody && requestHasBody(c.Request) {
			requestInfo.Body = []byte(requestBodyOmittedMarker(c.Request))
		}

		if captureBody {
			c.Set(authenticatedRequestBodyCapturerContextKey, func() {
				captured, errCapture := captureRequestInfo(c, true)
				if errCapture != nil {
					var maxBytesErr *http.MaxBytesError
					if errors.As(errCapture, &maxBytesErr) {
						c.Header("Connection", "close")
						c.AbortWithStatusJSON(http.StatusRequestEntityTooLarge, gin.H{"error": errCapture.Error()})
					}
					return
				}
				requestInfo.Body = captured.Body
				requestInfo.deferredBodyCapture = nil
			})
		}

		// Finalize logging after request processing, even if a downstream handler panics
		// and unwinds to an outer recovery middleware.
		defer func() {
			recovered := recover()
			if recovered != nil && !isAbortHandlerPanic(recovered) {
				wrapper.panicked = true
				if !wrapper.ResponseWriter.Written() {
					wrapper.statusCode = http.StatusInternalServerError
					if wrapper.streamWriter != nil {
						_ = wrapper.streamWriter.WriteStatus(http.StatusInternalServerError, wrapper.headers)
					}
				}
			}
			if errFinalize := wrapper.Finalize(c); errFinalize != nil {
				// Log error but don't interrupt the response
				// In a real implementation, you might want to use a proper logger here
			}
			if recovered != nil {
				panic(recovered)
			}
		}()

		// Process the request
		c.Next()
	}
}

func isAbortHandlerPanic(recovered any) bool {
	err, ok := recovered.(error)
	return ok && errors.Is(err, http.ErrAbortHandler)
}

type fileBodySourceFactory interface {
	NewFileBodySource(prefix string) (*logging.FileBodySource, error)
}

type deferredRequestBodyCapture struct {
	body          io.ReadCloser
	buffer        bytes.Buffer
	contentLength int64
	bytesRead     int64
	bytesCaptured int64
	sawEOF        bool
	truncated     bool
}

func attachDeferredRequestBodyCapture(req *http.Request, requestInfo *RequestInfo, bodyCaptured bool) *deferredRequestBodyCapture {
	if bodyCaptured || !requestHasBody(req) || requestInfo == nil {
		return nil
	}
	contentType := strings.ToLower(strings.TrimSpace(req.Header.Get("Content-Type")))
	if strings.HasPrefix(contentType, "multipart/form-data") {
		return nil
	}
	capture := &deferredRequestBodyCapture{
		body:          req.Body,
		contentLength: req.ContentLength,
	}
	req.Body = capture
	requestInfo.deferredBodyCapture = capture
	return capture
}

func (c *deferredRequestBodyCapture) Read(payload []byte) (int, error) {
	if c == nil || c.body == nil {
		return 0, io.EOF
	}
	n, errRead := c.body.Read(payload)
	if errRead == io.EOF {
		c.sawEOF = true
	}
	if n == 0 {
		return n, errRead
	}
	c.bytesRead += int64(n)

	remaining := maxDeferredErrorRequestBodyBytes - c.bytesCaptured
	if remaining <= 0 {
		c.truncated = true
		return n, errRead
	}
	writeLength := int64(n)
	if writeLength > remaining {
		writeLength = remaining
		c.truncated = true
	}
	written, _ := c.buffer.Write(payload[:int(writeLength)])
	c.bytesCaptured += int64(written)
	return n, errRead
}

func (c *deferredRequestBodyCapture) Close() error {
	if c == nil {
		return nil
	}
	if c.body == nil {
		return nil
	}
	return c.body.Close()
}

func (c *deferredRequestBodyCapture) Bytes() ([]byte, string, error) {
	if c == nil {
		return nil, "", nil
	}
	return bytes.Clone(c.buffer.Bytes()), c.statusMarker(), nil
}

func (c *deferredRequestBodyCapture) isComplete() bool {
	return c == nil || c.sawEOF || (c.contentLength >= 0 && c.bytesRead >= c.contentLength)
}

func (c *deferredRequestBodyCapture) statusMarker() string {
	if c == nil {
		return ""
	}
	var markers []string
	if c.truncated {
		if total, known := c.totalBodyBytes(); known {
			markers = append(markers, fmt.Sprintf("[REQUEST BODY TRUNCATED: captured first %d of %d bytes]", c.bytesCaptured, total))
		} else {
			markers = append(markers, fmt.Sprintf("[REQUEST BODY TRUNCATED: captured first %d bytes]", c.bytesCaptured))
		}
	}
	complete := c.sawEOF || (c.contentLength >= 0 && c.bytesRead >= c.contentLength)
	if !complete {
		if c.contentLength >= 0 {
			markers = append(markers, fmt.Sprintf("[REQUEST BODY CAPTURE INCOMPLETE: consumed %d of %d bytes]", c.bytesRead, c.contentLength))
		} else {
			markers = append(markers, fmt.Sprintf("[REQUEST BODY CAPTURE INCOMPLETE: consumed %d bytes from an unknown-length body]", c.bytesRead))
		}
	}
	return strings.Join(markers, "\n")
}

// totalBodyBytes reports the original request body size when it can be known
// without consuming more bytes: the count read to EOF, else the declared
// Content-Length. Chunked bodies that have not reached EOF report unknown.
func (c *deferredRequestBodyCapture) totalBodyBytes() (int64, bool) {
	if c == nil {
		return 0, false
	}
	if c.sawEOF {
		return c.bytesRead, true
	}
	if c.contentLength >= 0 {
		return c.contentLength, true
	}
	return 0, false
}

type lastByteTrackingWriter struct {
	writer   io.Writer
	wrote    bool
	lastByte byte
	writeErr error
}

func (t *lastByteTrackingWriter) Write(payload []byte) (int, error) {
	written, errWrite := t.writer.Write(payload)
	if written > 0 {
		t.wrote = true
		t.lastByte = payload[written-1]
	}
	if errWrite != nil && t.writeErr == nil {
		t.writeErr = errWrite
	}
	return written, errWrite
}

type deferredRequestBodyWriter struct {
	source       *logging.FileBodySource
	memBytes     []byte
	statusMarker string
}

func (w *deferredRequestBodyWriter) WriteTo(dst io.Writer) (int64, error) {
	if w == nil || dst == nil {
		return 0, nil
	}
	var total int64
	wroteBody := false
	var lastByte byte
	if w.source != nil {
		tracker := &lastByteTrackingWriter{writer: dst}
		n, errSource := w.source.WriteTo(tracker)
		total += n
		if errSource != nil {
			if tracker.writeErr != nil {
				return total, tracker.writeErr
			}
			log.WithError(errSource).Warn("failed to read deferred request body capture")
			return total, nil
		}
		wroteBody = tracker.wrote
		lastByte = tracker.lastByte
	} else if len(w.memBytes) > 0 {
		n, errWrite := dst.Write(w.memBytes)
		total += int64(n)
		if errWrite != nil {
			return total, errWrite
		}
		wroteBody = true
		lastByte = w.memBytes[len(w.memBytes)-1]
	}
	if w.statusMarker != "" {
		if wroteBody && lastByte != '\n' {
			nNL, errNL := io.WriteString(dst, "\n")
			total += int64(nNL)
			if errNL != nil {
				return total, errNL
			}
		}
		nMarker, errMarker := io.WriteString(dst, w.statusMarker)
		total += int64(nMarker)
		if errMarker != nil {
			return total, errMarker
		}
	}
	return total, nil
}

func requestContentEncoding(headers map[string][]string) string {
	for key, values := range headers {
		if strings.EqualFold(key, "Content-Encoding") && len(values) > 0 {
			return values[0]
		}
	}
	return ""
}

func needsRequestBodyLogDecoding(encoding string) bool {
	encoding = strings.TrimSpace(encoding)
	if encoding == "" || strings.EqualFold(encoding, "identity") {
		return false
	}
	parts := strings.Split(encoding, ",")
	for i := len(parts) - 1; i >= 0; i-- {
		enc := strings.ToLower(strings.TrimSpace(parts[i]))
		switch enc {
		case "", "identity":
			continue
		case "zstd", "gzip", "x-gzip":
			return true
		default:
			return false
		}
	}
	return false
}

func (c *deferredRequestBodyCapture) Cleanup() {
	if c == nil {
		return
	}
	body := c.body
	c.buffer = bytes.Buffer{}
	c.body = nil
	if body != nil {
		_ = body.Close()
	}
}

func requestHasBody(req *http.Request) bool {
	return req != nil && req.Body != nil && req.Body != http.NoBody && req.ContentLength != 0
}

func requestBodyOmittedMarker(req *http.Request) string {
	if req == nil || req.ContentLength < 0 {
		return "[REQUEST BODY OMITTED FROM LOG: unknown length or unsupported content type]"
	}
	return fmt.Sprintf("[REQUEST BODY OMITTED FROM LOG: content length %d bytes or unsupported content type]", req.ContentLength)
}

func attachRequestLogSources(c *gin.Context, logger logging.RequestLogger, loggerEnabled bool) {
	if c == nil || !loggerEnabled {
		return
	}
	factory, ok := logger.(fileBodySourceFactory)
	if !ok || factory == nil {
		return
	}
	if source, errSource := factory.NewFileBodySource("api-request"); errSource == nil {
		c.Set(logging.APIRequestSourceContextKey, source)
	}
	if source, errSource := factory.NewFileBodySource("api-response"); errSource == nil {
		c.Set(logging.APIResponseSourceContextKey, source)
	}
	if !isResponsesWebsocketUpgrade(c.Request) {
		return
	}
	if source, errSource := factory.NewFileBodySource("websocket-timeline"); errSource == nil {
		c.Set(logging.WebsocketTimelineSourceContextKey, source)
	}
	if source, errSource := factory.NewFileBodySource("api-websocket-timeline"); errSource == nil {
		c.Set(logging.APIWebsocketTimelineSourceContextKey, source)
	}
}

func shouldSkipMethodForRequestLogging(req *http.Request) bool {
	if req == nil {
		return true
	}
	if req.Method != http.MethodGet {
		return false
	}
	return !isResponsesWebsocketUpgrade(req)
}

func isResponsesWebsocketUpgrade(req *http.Request) bool {
	if req == nil || req.URL == nil {
		return false
	}
	if req.URL.Path != "/v1/responses" && req.URL.Path != "/backend-api/codex/responses" {
		return false
	}
	return strings.EqualFold(strings.TrimSpace(req.Header.Get("Upgrade")), "websocket")
}

func shouldCaptureRequestBody(loggerEnabled bool, req *http.Request) bool {
	if !loggerEnabled || !requestHasBody(req) {
		return false
	}
	contentType := strings.ToLower(strings.TrimSpace(req.Header.Get("Content-Type")))
	if strings.HasPrefix(contentType, "multipart/form-data") {
		return false
	}
	if req.ContentLength <= 0 {
		return false
	}
	return req.ContentLength <= maxErrorOnlyCapturedRequestBodyBytes
}

// captureRequestInfo extracts relevant information from the incoming HTTP request.
// It captures the URL, method, headers, and body. The request body is read and then
// restored so that it can be processed by subsequent handlers.
func captureRequestInfo(c *gin.Context, captureBody bool) (*RequestInfo, error) {
	// Capture URL with sensitive query parameters masked
	maskedQuery := util.MaskSensitiveQuery(c.Request.URL.RawQuery)
	url := c.Request.URL.Path
	if maskedQuery != "" {
		url += "?" + maskedQuery
	}

	// Capture method
	method := c.Request.Method

	// Capture headers
	var headers map[string][]string
	if c.Request.Header != nil {
		headers = c.Request.Header.Clone()
	} else {
		headers = make(map[string][]string)
	}
	headers = codexmetadata.RedactHeadersForLog(headers)

	// Capture request body
	var body []byte
	if captureBody && c.Request.Body != nil {
		// Read the body
		bodyBytes, err := io.ReadAll(io.LimitReader(c.Request.Body, maxErrorOnlyCapturedRequestBodyBytes+1))
		if err != nil {
			return nil, err
		}

		if int64(len(bodyBytes)) > maxErrorOnlyCapturedRequestBodyBytes {
			originalBody := c.Request.Body
			c.Request.Body = &restoredRequestBody{
				Reader: io.MultiReader(bytes.NewReader(bodyBytes), originalBody),
				closer: originalBody,
			}
			truncationMarker := "\n[REQUEST BODY TRUNCATED IN LOG]"
			if c.Request.ContentLength >= 0 {
				truncationMarker = fmt.Sprintf("\n[REQUEST BODY TRUNCATED IN LOG: %d of %d bytes]", maxErrorOnlyCapturedRequestBodyBytes, c.Request.ContentLength)
			}
			body = append(bytes.Clone(bodyBytes[:maxErrorOnlyCapturedRequestBodyBytes]), []byte(truncationMarker)...)
		} else {
			// Restore the body for the actual request processing.
			c.Request.Body = io.NopCloser(bytes.NewReader(bodyBytes))
			captureLimit := maxErrorOnlyCapturedRequestBodyBytes
			if configuredLimit := c.GetInt64("maxRequestBodyBytes"); configuredLimit > 0 && configuredLimit < captureLimit {
				captureLimit = configuredLimit
			}
			body = decodeCapturedRequestBodyForLogWithLimit(bodyBytes, c.Request.Header.Get("Content-Encoding"), captureLimit)
		}
		body = redactCapturedRequestBodyForLog(c.Request.URL.Path, c.Request.Header.Get("Content-Encoding"), body)
	}

	return &RequestInfo{
		URL:       url,
		Method:    method,
		Headers:   headers,
		Body:      body,
		RequestID: logging.GetGinRequestID(c),
		Timestamp: time.Now(),
	}, nil
}

func redactCapturedRequestBodyForLog(path, encoding string, body []byte) []byte {
	encoding = strings.TrimSpace(encoding)
	if isCodexResponsesRequestPath(path) && encoding != "" && !strings.EqualFold(encoding, "identity") && !json.Valid(body) {
		return []byte("[REDACTED ENCODED OR TRUNCATED CODEX REQUEST BODY]")
	}
	return codexmetadata.RedactRequestBodyForLog(body)
}

func isCodexResponsesRequestPath(path string) bool {
	path = strings.TrimSpace(path)
	if index := strings.IndexByte(path, '?'); index >= 0 {
		path = path[:index]
	}
	switch path {
	case "/v1/responses", "/v1/responses/compact", "/v1/images/generations", "/v1/images/edits", "/backend-api/codex/responses", "/backend-api/codex/responses/compact":
		return true
	default:
		return false
	}
}

type restoredRequestBody struct {
	io.Reader
	closer io.Closer
}

func (b *restoredRequestBody) Close() error {
	if b == nil || b.closer == nil {
		return nil
	}
	return b.closer.Close()
}

func decodeCapturedRequestBodyForLog(raw []byte, encoding string) []byte {
	return decodeCapturedRequestBodyForLogWithLimit(raw, encoding, maxErrorOnlyCapturedRequestBodyBytes)
}

func decodeCapturedRequestBodyForLogWithLimit(raw []byte, encoding string, limit int64) []byte {
	if len(raw) == 0 || limit <= 0 {
		return raw
	}
	encoding = strings.TrimSpace(encoding)
	if encoding == "" || strings.EqualFold(encoding, "identity") {
		return raw
	}

	parts := strings.Split(encoding, ",")
	body := raw
	for i := len(parts) - 1; i >= 0; i-- {
		enc := strings.ToLower(strings.TrimSpace(parts[i]))
		switch enc {
		case "", "identity":
			continue
		case "zstd":
			decoded, truncated, errDecode := decodeCapturedZstdRequestBodyWithLimit(body, limit)
			if errDecode != nil {
				return raw
			}
			body = decoded
			if truncated {
				if len(body) > 0 && !bytes.HasSuffix(body, []byte("\n")) {
					body = append(body, '\n')
				}
				return append(body, "[DECOMPRESSED REQUEST BODY TRUNCATED]"...)
			}
		case "gzip", "x-gzip":
			decoded, truncated, errDecode := decodeCapturedGzipRequestBodyWithLimit(body, limit)
			if errDecode != nil {
				return raw
			}
			body = decoded
			if truncated {
				if len(body) > 0 && !bytes.HasSuffix(body, []byte("\n")) {
					body = append(body, '\n')
				}
				return append(body, "[DECOMPRESSED REQUEST BODY TRUNCATED]"...)
			}
		default:
			return raw
		}
	}
	return body
}

func decodeCapturedGzipRequestBodyWithLimit(raw []byte, limit int64) ([]byte, bool, error) {
	gzReader, errNewReader := gzip.NewReader(bytes.NewReader(raw))
	if errNewReader != nil {
		return nil, false, fmt.Errorf("failed to create gzip request decoder: %w", errNewReader)
	}
	defer func() { _ = gzReader.Close() }()

	var reader io.Reader = gzReader
	if limit > 0 && limit < math.MaxInt64 {
		reader = io.LimitReader(gzReader, limit+1)
	}
	decoded, errRead := io.ReadAll(reader)
	if errRead != nil {
		return nil, false, fmt.Errorf("failed to decode gzip request body: %w", errRead)
	}
	if int64(len(decoded)) > limit {
		return decoded[:limit], true, nil
	}
	return decoded, false, nil
}

func decodeCapturedZstdRequestBodyWithLimit(raw []byte, limit int64) ([]byte, bool, error) {
	decoderMemoryLimit := limit
	if decoderMemoryLimit < maxCapturedZstdWindowBytes {
		decoderMemoryLimit = maxCapturedZstdWindowBytes
	}
	decoder, errNewReader := zstd.NewReader(
		bytes.NewReader(raw),
		zstd.WithDecoderConcurrency(1),
		zstd.WithDecoderLowmem(true),
		zstd.WithDecoderMaxMemory(uint64(decoderMemoryLimit)),
		zstd.WithDecoderMaxWindow(maxCapturedZstdWindowBytes),
	)
	if errNewReader != nil {
		return nil, false, fmt.Errorf("failed to create zstd request decoder: %w", errNewReader)
	}
	defer decoder.Close()

	var reader io.Reader = decoder
	if limit > 0 && limit < math.MaxInt64 {
		reader = io.LimitReader(decoder, limit+1)
	}
	decoded, errRead := io.ReadAll(reader)
	if errRead != nil {
		return nil, false, fmt.Errorf("failed to decode zstd request body: %w", errRead)
	}
	if int64(len(decoded)) > limit {
		return decoded[:limit], true, nil
	}
	return decoded, false, nil
}

// shouldLogRequest determines whether the request should be logged.
// Skip management endpoints and media uploads to avoid leaking sensitive data.
func shouldLogRequest(path string) bool {
	// Never spool uploaded media, including on malformed multipart requests.
	if path == "/v1/files" {
		return false
	}
	if strings.HasPrefix(path, "/v0/management") || strings.HasPrefix(path, "/v8/management") || strings.HasPrefix(path, "/management") {
		return false
	}

	return true
}

// CaptureAuthenticatedRequestBody runs bounded capture after authentication.
func CaptureAuthenticatedRequestBody(c *gin.Context) {
	if c == nil {
		return
	}
	value, exists := c.Get(authenticatedRequestBodyCapturerContextKey)
	if !exists {
		return
	}
	c.Set(authenticatedRequestBodyCapturerContextKey, nil)
	if capture, ok := value.(func()); ok && capture != nil {
		capture()
	}
}
