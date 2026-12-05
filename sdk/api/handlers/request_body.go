package handlers

import (
	"bytes"
	"compress/gzip"
	"errors"
	"fmt"
	"io"
	"math"
	"net/http"
	"strings"

	"github.com/MoeForge/moego/json"
	"github.com/gin-gonic/gin"
	"github.com/klauspost/compress/zstd"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/clienterror"
	sdkconfig "github.com/router-for-me/CLIProxyAPI/v8/sdk/config"
	log "github.com/sirupsen/logrus"
)

const defaultMaxRequestBodyBytes int64 = sdkconfig.DefaultAPIRequestBodyMaxBytes

// ErrRequestBodyTooLarge reports that either the encoded request body or one
// decoded Content-Encoding layer exceeded the API request body limit.
var ErrRequestBodyTooLarge = errors.New("request body too large")

// MaxRequestBodyBytesContextKey stores the configured request body size limit (in bytes) on the Gin context.
const MaxRequestBodyBytesContextKey = "maxRequestBodyBytes"

// maxRequestBodyPreallocBytes caps initial buffer preallocation from Content-Length
// to prevent unbounded memory allocation from spoofed headers while covering typical
// multi-megabyte base64 payloads in a single allocation.
const maxRequestBodyPreallocBytes = 4 << 20

// ReadRawRequestBody reads the raw HTTP request body without Content-Encoding decoding,
// preallocating from Content-Length when available to avoid io.ReadAll slice-doubling copies.
func ReadRawRequestBody(c *gin.Context) ([]byte, error) {
	if c == nil || c.Request == nil || c.Request.Body == nil {
		return nil, errors.New("cannot read nil body")
	}
	maxBytes := c.GetInt64(MaxRequestBodyBytesContextKey)
	return readAllWithContentLengthHint(c.Request.Body, c.Request.ContentLength, maxBytes)
}

func readAllWithContentLengthHint(r io.Reader, contentLength, maxBytes int64) ([]byte, error) {
	if contentLength <= 0 {
		return io.ReadAll(r)
	}
	prealloc := contentLength
	if maxBytes > 0 && prealloc > maxBytes {
		prealloc = maxBytes
	}
	if prealloc > maxRequestBodyPreallocBytes {
		prealloc = maxRequestBodyPreallocBytes
	}
	// Allocate one extra byte so an exact Content-Length body hits EOF without triggering slice growth.
	buf := make([]byte, 0, int(prealloc)+1)
	for {
		if len(buf) == cap(buf) {
			buf = append(buf, 0)[:len(buf)]
		}
		n, err := r.Read(buf[len(buf):cap(buf)])
		buf = buf[:len(buf)+n]
		if err != nil {
			if err == io.EOF {
				err = nil
			}
			return buf, err
		}
	}
}

// ReadRequestBody reads the incoming request body and decodes supported
// Content-Encoding values before handlers inspect JSON fields.
func ReadRequestBody(c *gin.Context) ([]byte, error) {
	return readRequestBodyWithLimit(c, defaultMaxRequestBodyBytes)
}

// ReadRequestBody reads an incoming request using this handler instance's
// hot-reloadable request body limit.
func (h *BaseAPIHandler) ReadRequestBody(c *gin.Context) ([]byte, error) {
	limit := defaultMaxRequestBodyBytes
	if h != nil {
		limit = h.Cfg.EffectiveAPIRequestBodyMaxBytes()
	}
	return readRequestBodyWithLimit(c, limit)
}

func readRequestBodyWithLimit(c *gin.Context, limit int64) ([]byte, error) {
	if c == nil || c.Request == nil || c.Request.Body == nil {
		return nil, nil
	}

	if limit <= 0 {
		limit = defaultMaxRequestBodyBytes
	}

	if maxBytes := c.GetInt64(MaxRequestBodyBytesContextKey); maxBytes > 0 && maxBytes < limit {
		limit = maxBytes
	}
	raw, err := readRequestBodyWithLengthHint(c.Request.Body, limit, c.Request.ContentLength)
	if err != nil {
		return nil, err
	}

	encoding := ""
	if c != nil && c.Request != nil {
		encoding = strings.TrimSpace(c.Request.Header.Get("Content-Encoding"))
	}
	if encoding == "" || strings.EqualFold(encoding, "identity") {
		return raw, nil
	}

	decoded, err := decodeRequestBodyWithLimit(raw, encoding, limit)
	if err != nil {
		if !errors.Is(err, ErrRequestBodyTooLarge) && json.Valid(raw) {
			return raw, nil
		}
		return nil, err
	}
	// The body is now plaintext: drop Content-Encoding so nothing downstream
	// (executors, plugins, header passthrough) decodes or forwards it again.
	c.Request.Header.Del("Content-Encoding")
	return decoded, nil
}

func decodeRequestBody(raw []byte, encoding string) ([]byte, error) {
	return decodeRequestBodyWithLimit(raw, encoding, defaultMaxRequestBodyBytes)
}

func decodeRequestBodyWithLimit(raw []byte, encoding string, limit int64) ([]byte, error) {
	parts := strings.Split(encoding, ",")
	body := raw
	for i := len(parts) - 1; i >= 0; i-- {
		enc := strings.ToLower(strings.TrimSpace(parts[i]))
		switch enc {
		case "", "identity":
			continue
		case "zstd":
			decoded, err := decodeZstdRequestBodyWithLimit(body, limit)
			if err != nil {
				return nil, err
			}
			body = decoded
		case "gzip", "x-gzip":
			decoded, err := decodeGzipRequestBody(body, limit)
			if err != nil {
				return nil, err
			}
			body = decoded
		default:
			return nil, fmt.Errorf("unsupported request content encoding: %s", enc)
		}
	}
	return body, nil
}

func decodeGzipRequestBody(raw []byte, maxBytes int64) ([]byte, error) {
	gzReader, errNewReader := gzip.NewReader(bytes.NewReader(raw))
	if errNewReader != nil {
		return nil, fmt.Errorf("failed to create gzip request decoder: %w", errNewReader)
	}
	defer func() {
		if errClose := gzReader.Close(); errClose != nil {
			log.Warnf("failed to close gzip request decoder: %v", errClose)
		}
	}()

	var reader io.Reader = gzReader
	if maxBytes > 0 && maxBytes < math.MaxInt64 {
		reader = io.LimitReader(gzReader, maxBytes+1)
	}
	decoded, errReadAll := io.ReadAll(reader)
	if errReadAll != nil {
		return nil, fmt.Errorf("failed to decode gzip request body: %w", errReadAll)
	}
	if maxBytes > 0 && int64(len(decoded)) > maxBytes {
		return nil, &http.MaxBytesError{Limit: maxBytes}
	}
	return decoded, nil
}

func decodeZstdRequestBody(raw []byte) ([]byte, error) {
	return decodeZstdRequestBodyWithLimit(raw, defaultMaxRequestBodyBytes)
}

func decodeZstdRequestBodyWithLimit(raw []byte, limit int64) ([]byte, error) {
	decoderMemoryLimit := limit
	if decoderMemoryLimit < 1<<20 {
		decoderMemoryLimit = 1 << 20
	}
	decoder, err := zstd.NewReader(
		bytes.NewReader(raw),
		zstd.WithDecoderConcurrency(1),
		zstd.WithDecoderLowmem(true),
		zstd.WithDecoderMaxMemory(uint64(decoderMemoryLimit)),
	)
	if err != nil {
		return nil, fmt.Errorf("failed to create zstd request decoder: %w", err)
	}
	defer decoder.Close()

	decoded, err := readAllRequestBodyWithLimit(decoder, limit)
	if err != nil {
		if errors.Is(err, ErrRequestBodyTooLarge) {
			return nil, err
		}
		return nil, fmt.Errorf("failed to decode zstd request body: %w", err)
	}
	return decoded, nil
}

func readAllRequestBodyWithLimit(reader io.Reader, limit int64) ([]byte, error) {
	return readRequestBodyWithLengthHint(reader, limit, 0)
}

func readRequestBodyWithLengthHint(reader io.Reader, limit, hint int64) ([]byte, error) {
	if reader == nil {
		return nil, nil
	}
	if limit < 0 {
		limit = 0
	}

	readLimit := limit
	if readLimit < 1<<63-1 {
		readLimit++
	}
	body, err := readAllWithContentLengthHint(io.LimitReader(reader, readLimit), hint, limit)
	if err != nil {
		return nil, err
	}
	if int64(len(body)) > limit {
		return nil, fmt.Errorf("%w: limit is %d bytes", ErrRequestBodyTooLarge, limit)
	}
	return body, nil
}

// RequestBodyStatusCode maps request-body read failures to their HTTP status.
func RequestBodyStatusCode(err error) int {
	if errors.Is(err, ErrRequestBodyTooLarge) {
		return http.StatusRequestEntityTooLarge
	}
	return clienterror.HTTPStatusFromErrorOr(err, http.StatusBadRequest)
}
