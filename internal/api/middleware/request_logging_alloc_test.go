package middleware

import (
	"bytes"
	"io"
	"net/http"
	"testing"
)

// 保留上游大请求回归入口。LTS 超过阈值后截断预览，不把完整错误请求体写入磁盘。
func TestDeferredRequestBodyCaptureReleasesMemBufAfterSpill(t *testing.T) {
	payload := bytes.Repeat([]byte("Z"), (1<<20)+512*1024)
	req, errReq := http.NewRequest(http.MethodPost, "http://example.com/v1/responses", io.NopCloser(bytes.NewReader(payload)))
	if errReq != nil {
		t.Fatalf("NewRequest: %v", errReq)
	}
	req.ContentLength = int64(len(payload))
	info := &RequestInfo{}
	capture := attachDeferredRequestBodyCapture(req, info, false)
	if capture == nil {
		t.Fatal("expected deferredRequestBodyCapture")
	}
	defer capture.Cleanup()

	readAll, errRead := io.ReadAll(req.Body)
	if errRead != nil {
		t.Fatalf("ReadAll: %v", errRead)
	}
	if !bytes.Equal(readAll, payload) {
		t.Fatalf("read %d bytes, want %d", len(readAll), len(payload))
	}
	if capture.bytesCaptured != maxDeferredErrorRequestBodyBytes || !capture.truncated {
		t.Fatal("large error-only request was not bounded")
	}
	got, marker, err := capture.Bytes()
	if err != nil || marker == "" || !bytes.Equal(got, payload[:maxDeferredErrorRequestBodyBytes]) {
		t.Fatalf("incorrect bounded preview: len=%d marker=%q err=%v", len(got), marker, err)
	}
	capture.Cleanup()
	if capture.buffer.Cap() != 0 || capture.body != nil {
		t.Fatal("cleanup retained the request or preview backing array")
	}
}
