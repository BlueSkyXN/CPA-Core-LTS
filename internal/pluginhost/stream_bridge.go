package pluginhost

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"

	coreauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginabi"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginapi"
)

type streamBridge struct {
	next    atomic.Uint64
	mu      sync.Mutex
	streams map[string]*streamBridgeStream
}

const streamBridgeBufferSize = 16

var errStreamBridgeClosed = errors.New("stream is not open")

type streamBridgeStream struct {
	chunks    chan pluginapi.ExecutorStreamChunk
	emits     chan streamBridgeEmit
	closes    chan streamBridgeClose
	closed    chan struct{}
	finished  chan struct{}
	abort     chan struct{}
	closeOnce sync.Once
	abortOnce sync.Once
}

type streamBridgeEmit struct {
	ctx   context.Context
	chunk pluginapi.ExecutorStreamChunk
	done  chan error
}

type streamBridgeClose struct {
	err      error
	accepted chan struct{}
}

type rpcStreamEmitRequest struct {
	StreamID string `json:"stream_id"`
	Payload  []byte `json:"payload,omitempty"`
	Error    string `json:"error,omitempty"`
	// ErrorDetail optionally carries the structured plugin error (status, code,
	// retry-after). It takes precedence over Error when present.
	ErrorDetail *pluginabi.Error `json:"error_detail,omitempty"`
}

type rpcStreamCloseRequest struct {
	StreamID      string `json:"stream_id"`
	Error         string `json:"error,omitempty"`
	ErrorCode     string `json:"error_code,omitempty"`
	Retryable     bool   `json:"retryable,omitempty"`
	HTTPStatus    int    `json:"http_status,omitempty"`
	FailureReason string `json:"failure_reason,omitempty"`
	// ErrorDetail optionally carries the structured plugin error (status, code,
	// retry-after). It takes precedence over Error when present.
	ErrorDetail *pluginabi.Error `json:"error_detail,omitempty"`
}

// rpcStreamError builds the error reported to the client for a plugin stream
// failure. A structured detail keeps the HTTP status and retry metadata that a
// plain message cannot carry.
func rpcStreamError(message string, detail *pluginabi.Error) error {
	if detail != nil {
		partial := decodeStreamPartialUsage(detail.PartialUsage)
		text := strings.TrimSpace(detail.Message)
		if text == "" {
			text = strings.TrimSpace(message)
		}
		if text == "" {
			text = "plugin stream failed"
		}
		if strings.TrimSpace(detail.Code) == coreauth.ErrorCodeConnectionLifecycle {
			cause := &coreauth.Error{Code: strings.TrimSpace(detail.Code), Message: text, Retryable: detail.Retryable, HTTPStatus: detail.HTTPStatus}
			if detail.FailureReason != "" || partial.detail != nil {
				return &streamFailureDiagnostic{cause: cause, reason: detail.FailureReason, streamPartialUsage: partial}
			}
			return cause
		}
		return rpcError{
			streamPartialUsage: partial,
			failureReason:      detail.FailureReason,
			Code:               strings.TrimSpace(detail.Code),
			message:            text,
			statusCode:         detail.HTTPStatus,
			retryAfterSeconds:  detail.RetryAfterSeconds,
			credentialScoped:   detail.CredentialScoped,
		}
	}
	if message != "" {
		return fmt.Errorf("%s", message)
	}
	return nil
}

type streamFailureDiagnostic struct {
	streamPartialUsage
	cause  *coreauth.Error
	reason string
}

func (e *streamFailureDiagnostic) Error() string         { return e.cause.Error() }
func (e *streamFailureDiagnostic) Unwrap() error         { return e.cause }
func (e *streamFailureDiagnostic) StatusCode() int       { return e.cause.StatusCode() }
func (e *streamFailureDiagnostic) IsRequestScoped() bool { return e.cause.IsRequestScoped() }
func (e *streamFailureDiagnostic) FailureReason() string { return e.reason }

func newStreamBridge() *streamBridge {
	return &streamBridge{streams: make(map[string]*streamBridgeStream)}
}

func newStreamBridgeStream() *streamBridgeStream {
	stream := &streamBridgeStream{
		chunks:   make(chan pluginapi.ExecutorStreamChunk),
		emits:    make(chan streamBridgeEmit),
		closes:   make(chan streamBridgeClose),
		closed:   make(chan struct{}),
		finished: make(chan struct{}),
		abort:    make(chan struct{}),
	}
	go stream.run()
	return stream
}

func (s *streamBridgeStream) run() {
	defer func() {
		s.markClosed()
		close(s.chunks)
		close(s.finished)
	}()

	queue := make([]pluginapi.ExecutorStreamChunk, 0, streamBridgeBufferSize)
	for {
		var emitC <-chan streamBridgeEmit
		if len(queue) < streamBridgeBufferSize {
			emitC = s.emits
		}
		var outputC chan pluginapi.ExecutorStreamChunk
		var next pluginapi.ExecutorStreamChunk
		if len(queue) > 0 {
			outputC = s.chunks
			next = queue[0]
		}

		select {
		case <-s.abort:
			return
		case request := <-s.closes:
			s.markClosed()
			close(request.accepted)
			if request.err != nil {
				queue = append(queue, pluginapi.ExecutorStreamChunk{Err: request.err})
			}
			for len(queue) > 0 {
				select {
				case <-s.abort:
					return
				case s.chunks <- queue[0]:
					queue = queue[1:]
				}
			}
			return
		case request := <-emitC:
			if err := request.ctx.Err(); err != nil {
				request.done <- err
				continue
			}
			queue = append(queue, request.chunk)
			request.done <- nil
		case outputC <- next:
			queue = queue[1:]
		}
	}
}

func (s *streamBridgeStream) markClosed() {
	if s == nil {
		return
	}
	s.closeOnce.Do(func() { close(s.closed) })
}

func (s *streamBridgeStream) abortStream() {
	if s == nil {
		return
	}
	s.abortOnce.Do(func() {
		s.markClosed()
		close(s.abort)
	})
}

func (s *streamBridgeStream) emit(ctx context.Context, chunk pluginapi.ExecutorStreamChunk) error {
	if s == nil {
		return errStreamBridgeClosed
	}
	if ctx == nil {
		ctx = context.Background()
	}
	request := streamBridgeEmit{
		ctx:   ctx,
		chunk: chunk,
		done:  make(chan error, 1),
	}
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-s.closed:
		return errStreamBridgeClosed
	case s.emits <- request:
	}
	return <-request.done
}

func (s *streamBridgeStream) closeWithError(err error) {
	if s == nil {
		return
	}
	request := streamBridgeClose{
		err:      err,
		accepted: make(chan struct{}),
	}
	select {
	case <-s.finished:
		return
	case s.closes <- request:
	}
	select {
	case <-request.accepted:
	case <-s.finished:
	}
}

func (b *streamBridge) open(ctx context.Context) (string, <-chan pluginapi.ExecutorStreamChunk, func()) {
	if b == nil {
		chunks := make(chan pluginapi.ExecutorStreamChunk)
		close(chunks)
		return "", chunks, func() {}
	}
	id := strconv.FormatUint(b.next.Add(1), 10)
	stream := newStreamBridgeStream()
	b.mu.Lock()
	b.streams[id] = stream
	b.mu.Unlock()
	cleanup := func() {
		b.mu.Lock()
		if b.streams[id] == stream {
			delete(b.streams, id)
		}
		b.mu.Unlock()
		stream.abortStream()
	}
	if ctx != nil && ctx.Done() != nil {
		// Abort streams canceled before ExecuteStream can install cleanupWhenStreamDone.
		go func() {
			<-ctx.Done()
			cleanup()
		}()
	}
	return id, stream.chunks, cleanup
}

func (b *streamBridge) emit(ctx context.Context, id string, chunk pluginapi.ExecutorStreamChunk) error {
	if b == nil || id == "" {
		return fmt.Errorf("stream id is required")
	}
	b.mu.Lock()
	stream := b.streams[id]
	b.mu.Unlock()
	if stream == nil {
		return fmt.Errorf("stream %s is not open", id)
	}
	if err := stream.emit(ctx, chunk); err != nil {
		if errors.Is(err, errStreamBridgeClosed) {
			return fmt.Errorf("stream %s is not open", id)
		}
		return err
	}
	return nil
}

func (b *streamBridge) close(id string, errorMessage string) {
	b.closeWithError(id, rpcStreamError(errorMessage, nil))
}

func (b *streamBridge) closeWithError(id string, err error) {
	if b == nil || id == "" {
		return
	}
	b.mu.Lock()
	stream := b.streams[id]
	delete(b.streams, id)
	b.mu.Unlock()
	if stream == nil {
		return
	}
	stream.closeWithError(err)
}

// closeStructured preserves the legacy close callback used by existing plugins.
func (b *streamBridge) closeStructured(id, message, code string, retryable bool, status int) {
	b.closeWithDiagnostic(id, message, code, retryable, status, "")
}

func (b *streamBridge) closeWithDiagnostic(id, message, code string, retryable bool, status int, reason string) {
	var err error
	if message != "" {
		err = fmt.Errorf("%s", message)
		if code != "" {
			cause := &coreauth.Error{Code: code, Message: message, Retryable: retryable, HTTPStatus: status}
			err = cause
			if reason != "" {
				err = &streamFailureDiagnostic{cause: cause, reason: reason}
			}
		}
	}
	b.closeWithError(id, err)
}
