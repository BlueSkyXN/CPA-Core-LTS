package management

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/MoeForge/moego/json"
	"github.com/gin-gonic/gin"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/usage"
	coreusage "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/usage"
)

// 单模型解码，不计夹具构造、全量快照校验与合并。B/op 反映累计分配，非峰值。
func BenchmarkUsageImportSingleModel(b *testing.B) {
	const row = `{"tokens":{"input_tokens":1,"output_tokens":0,"reasoning_tokens":0,"cached_tokens":0,"total_tokens":1}}`
	for _, size := range []int{0, 1, 10000, 100000} {
		b.Run(fmt.Sprintf("rows=%d", size), func(b *testing.B) {
			total := size
			if size == 0 {
				total = 250000
			}
			rows := strings.TrimSuffix(strings.Repeat(row+",", size), ",")
			input := fmt.Sprintf(`{"total_requests":%d,"details":[%s]}`, total, rows)
			b.ReportAllocs()
			b.SetBytes(int64(len(input)))
			for b.Loop() {
				got, err := newUsageImportScratch().decodeSingleModel(json.NewDecoder(strings.NewReader(input)), 3)
				if err != nil || len(got.Details) != size {
					b.Fatalf("details=%d err=%v", len(got.Details), err)
				}
			}
		})
	}
}

func TestUsageImportCapacityFollowsActualDetails(t *testing.T) {
	for _, hint := range []string{"8", "256", "250000", "1125899906842624"} {
		for _, rows := range []string{"", `{"tokens":{"input_tokens":1,"output_tokens":0,"reasoning_tokens":0,"cached_tokens":0,"total_tokens":1}}`} {
			raw := `{"total_requests":` + hint + `,"details":[` + rows + `]}`
			got, err := newUsageImportScratch().decodeSingleModel(json.NewDecoder(strings.NewReader(raw)), 3)
			if err != nil || got.Details == nil || cap(got.Details) > 1 || (len(got.Details) == 0) != (rows == "") {
				t.Fatalf("hint=%s details=%d cap=%d err=%v", hint, len(got.Details), cap(got.Details), err)
			}
		}
	}
}

func TestUsageImportDetailBlockBoundaries(t *testing.T) {
	for _, count := range []int{255, 256, 257, 512, 513} {
		var input strings.Builder
		input.WriteString(`{"total_requests":1,"details":[`)
		for i := 0; i < count; i++ {
			if i > 0 {
				input.WriteByte(',')
			}
			fmt.Fprintf(&input, `{"latency_ms":%d}`, i+1)
		}
		input.WriteString("]}")
		got, err := newUsageImportScratch().decodeSingleModel(json.NewDecoder(strings.NewReader(input.String())), 3)
		if err != nil || len(got.Details) != count {
			t.Fatalf("count=%d details=%d err=%v", count, len(got.Details), err)
		}
		for i, detail := range got.Details {
			if detail.LatencyMs != int64(i+1) {
				t.Fatalf("count=%d wrong detail at index %d", count, i)
			}
		}
	}
}

func TestUsageManagementImportOutOfOrderVersionAndDuplicateKeys(t *testing.T) {
	gin.SetMode(gin.TestMode)
	usage.SetStatisticsEnabled(true)

	// 1. Out-of-order valid v3 payload where "usage" precedes "version".
	stats := usage.NewRequestStatistics()
	h := &Handler{usageStats: stats}
	body := `{"usage":{"total_requests":1,"success_count":1,"failure_count":0,"total_tokens":15,"apis":{"sk-oo":{"total_requests":1,"total_tokens":15,"models":{"gemini-4-argon":{"total_requests":1,"total_tokens":15,"details":[{"timestamp":"2026-12-14T00:00:00Z","source":"acct","auth_index":"idx-1","tokens":{"input_tokens":10,"output_tokens":5,"reasoning_tokens":0,"cached_tokens":0,"total_tokens":15},"failed":false}]}}}},"requests_by_day":{"2026-12-14":1},"requests_by_hour":{"00":1},"tokens_by_day":{"2026-12-14":15},"tokens_by_hour":{"00":15}},"version":3}`
	w := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(w)
	c.Request = httptest.NewRequest(http.MethodPost, "/v0/management/usage/import", strings.NewReader(body))
	h.ImportUsageStatistics(c)
	if w.Code != http.StatusOK {
		t.Fatalf("out-of-order import status = %d body = %s", w.Code, w.Body.String())
	}
	if total, failed := stats.Counts(); total != 1 || failed != 0 {
		t.Fatalf("counts = (%d, %d), want (1, 0)", total, failed)
	}

	// 2. Duplicate key inside detail tokens must be rejected atomically with invalid json.
	dupBody := `{"version":3,"usage":{"apis":{"sk-dup":{"models":{"m":{"details":[{"timestamp":"2026-12-14T00:01:00Z","tokens":{"input_tokens":10,"input_tokens":10,"output_tokens":5,"reasoning_tokens":0,"cached_tokens":0,"total_tokens":15}}]}}}}}}`
	wDup := httptest.NewRecorder()
	cDup, _ := gin.CreateTestContext(wDup)
	cDup.Request = httptest.NewRequest(http.MethodPost, "/v0/management/usage/import", strings.NewReader(dupBody))
	h.ImportUsageStatistics(cDup)
	if wDup.Code != http.StatusBadRequest || !strings.Contains(wDup.Body.String(), `"code":"usage_shape_invalid"`) {
		t.Fatalf("duplicate key import = %d %s, want 400 usage_shape_invalid", wDup.Code, wDup.Body.String())
	}
	if total, _ := stats.Counts(); total != 1 {
		t.Fatalf("failed import polluted store: total=%d", total)
	}

	// 3. Unsupported version with duplicate key later in JSON still rejects as invalid json.
	badVerDup := `{"version":99,"usage":{"apis":{"a":{"models":{}},"a":{"models":{}}}}}`
	wBad := httptest.NewRecorder()
	cBad, _ := gin.CreateTestContext(wBad)
	cBad.Request = httptest.NewRequest(http.MethodPost, "/v0/management/usage/import", strings.NewReader(badVerDup))
	h.ImportUsageStatistics(cBad)
	if wBad.Code != http.StatusBadRequest || !strings.Contains(wBad.Body.String(), `"invalid json"`) {
		t.Fatalf("unsupported version + dup key = %d %s, want 400 invalid json", wBad.Code, wBad.Body.String())
	}
}

func TestUsageManagementStreamingExportConcurrentWritesAndRoundTrip(t *testing.T) {
	gin.SetMode(gin.TestMode)
	usage.SetStatisticsEnabled(true)

	source := usage.NewRequestStatistics()
	base := time.Date(2026, 12, 14, 1, 0, 0, 0, time.UTC)
	for i := 0; i < 100; i++ {
		tb := coreusage.NewIndependentTokenBreakdown(80, 20, 0, 10, 0, 110)
		source.Record(context.Background(), coreusage.Record{
			APIKey:      "sk-stream",
			Model:       "gemini-4-argon",
			Source:      "acct-1",
			AuthIndex:   "idx-1",
			RequestedAt: base.Add(time.Duration(i) * time.Second),
			Latency:     500 * time.Millisecond,
			TTFB:        100 * time.Millisecond,
			Detail: coreusage.Detail{
				InputTokens:     100,
				OutputTokens:    10,
				CachedTokens:    20,
				CacheReadTokens: 20,
				TotalTokens:     110,
				TokenBreakdown:  tb,
				CacheObservation: &coreusage.CacheObservation{
					Version: 1,
					Read:    coreusage.CacheTokenObservation{State: "present", Value: coreusage.Int64Ptr(20), Source: "prompt_tokens_details.cached_tokens"},
					Write:   coreusage.CacheTokenObservation{State: "absent"},
				},
			},
		})
	}

	// Concurrent writer while ExportUsageStatistics streams out (verifies no data race).
	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		for i := 0; i < 50; i++ {
			source.Record(context.Background(), coreusage.Record{
				APIKey:      "sk-concurrent",
				Model:       "claude-fable-5.2",
				RequestedAt: base.Add(time.Duration(1000+i) * time.Second),
				Detail:      coreusage.Detail{InputTokens: 10, OutputTokens: 5, TotalTokens: 15},
			})
		}
	}()

	hSource := &Handler{usageStats: source}
	wExp := httptest.NewRecorder()
	cExp, _ := gin.CreateTestContext(wExp)
	cExp.Request = httptest.NewRequest(http.MethodGet, "/v0/management/usage/export", nil)
	hSource.ExportUsageStatistics(cExp)
	wg.Wait()

	if wExp.Code != http.StatusOK {
		t.Fatalf("export status = %d", wExp.Code)
	}
	var exported usageExportPayload
	if err := json.Unmarshal(wExp.Body.Bytes(), &exported); err != nil {
		t.Fatalf("exported JSON invalid: %v", err)
	}
	if exported.Version != usage.CanonicalExportVersion || exported.Usage.TotalRequests < 100 {
		t.Fatalf("unexpected exported summary: version=%d total=%d", exported.Version, exported.Usage.TotalRequests)
	}

	// Import exported stream into empty target and verify exact parity.
	target := usage.NewRequestStatistics()
	hTarget := &Handler{usageStats: target}
	wImp := httptest.NewRecorder()
	cImp, _ := gin.CreateTestContext(wImp)
	cImp.Request = httptest.NewRequest(http.MethodPost, "/v0/management/usage/import", bytes.NewReader(wExp.Body.Bytes()))
	hTarget.ImportUsageStatistics(cImp)
	if wImp.Code != http.StatusOK {
		t.Fatalf("import status = %d body = %s", wImp.Code, wImp.Body.String())
	}
	gotTotal, gotFailed := target.Counts()
	if gotTotal != exported.Usage.TotalRequests || gotFailed != exported.Usage.FailureCount {
		t.Fatalf("imported counts = (%d, %d), want (%d, %d)", gotTotal, gotFailed, exported.Usage.TotalRequests, exported.Usage.FailureCount)
	}
	// Re-importing the exact same export must skip 100% of rows via zero-alloc usageDedupKey.
	wImp2 := httptest.NewRecorder()
	cImp2, _ := gin.CreateTestContext(wImp2)
	cImp2.Request = httptest.NewRequest(http.MethodPost, "/v0/management/usage/import", bytes.NewReader(wExp.Body.Bytes()))
	hTarget.ImportUsageStatistics(cImp2)
	if wImp2.Code != http.StatusOK || !strings.Contains(wImp2.Body.String(), `"added":0`) {
		t.Fatalf("duplicate re-import = %d %s, want added:0", wImp2.Code, wImp2.Body.String())
	}
}

type failingGinResponseWriter struct {
	gin.ResponseWriter
	limit   int
	written int
	err     error
	onWrite func(totalWritten int)
	buf     bytes.Buffer
}

func (w *failingGinResponseWriter) Write(p []byte) (int, error) {
	if w.limit >= 0 && w.written+len(p) > w.limit {
		allowed := w.limit - w.written
		if allowed > 0 {
			_, _ = w.buf.Write(p[:allowed])
			w.written += allowed
		}
		return allowed, w.err
	}
	_, _ = w.buf.Write(p)
	w.written += len(p)
	if w.onWrite != nil {
		w.onWrite(w.written)
	}
	return len(p), nil
}

func (w *failingGinResponseWriter) WriteString(s string) (int, error) {
	return w.Write([]byte(s))
}

func (w *failingGinResponseWriter) Written() bool {
	return w.written > 0
}

func seedLargeUsageStats(n int) *usage.RequestStatistics {
	stats := usage.NewRequestStatistics()
	base := time.Date(2026, 12, 14, 1, 0, 0, 123456789, time.UTC)
	for i := 0; i < n; i++ {
		var fail coreusage.Failure
		if i%10 == 0 {
			fail = coreusage.Failure{
				StatusCode: http.StatusBadGateway,
				Code:       "upstream_502",
			}
		}
		stats.Record(context.Background(), coreusage.Record{
			APIKey:      "sk-export-err-test",
			Model:       "gemini-4-argon",
			Source:      "acct-stream",
			AuthIndex:   "idx-stream",
			RequestedAt: base.Add(time.Duration(i) * time.Nanosecond),
			Failed:      i%10 == 0,
			Fail:        fail,
			Detail: coreusage.Detail{
				InputTokens:         100,
				OutputTokens:        25,
				CachedTokens:        10,
				CacheReadTokens:     10,
				CacheCreationTokens: 5,
				TotalTokens:         125,
			},
		})
	}
	return stats
}

func TestUsageManagementStreamingExportWriteFailureDisconnectAndIntegrity(t *testing.T) {
	gin.SetMode(gin.TestMode)
	usage.SetStatisticsEnabled(true)

	// 1. Mid-stream write failure (>64 KiB payload) surfaces on gin.Context, aborts, and never writes valid closing JSON.
	stats := seedLargeUsageStats(800)
	h := &Handler{usageStats: stats}
	injectedErr := errors.New("simulated broken pipe")
	rec := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(rec)
	c.Request = httptest.NewRequest(http.MethodGet, "/v0/management/usage/export", nil)
	fw := &failingGinResponseWriter{
		ResponseWriter: c.Writer,
		limit:          70 * 1024,
		err:            injectedErr,
	}
	c.Writer = fw
	h.ExportUsageStatistics(c)

	if len(c.Errors) == 0 || !errors.Is(c.Errors[0].Err, injectedErr) {
		t.Fatalf("expected injected write error on gin context, got %v", c.Errors)
	}
	if !c.IsAborted() {
		t.Fatalf("expected gin context to be aborted on write error")
	}
	var check usageExportPayload
	if err := json.Unmarshal(fw.buf.Bytes(), &check); err == nil {
		t.Fatalf("truncated export unexpectedly parsed as valid JSON (%d bytes)", fw.buf.Len())
	}

	// 2. Client already disconnected before export begins: aborts with context.Canceled and writes 0 bytes.
	ctxCanceled, cancelNow := context.WithCancel(context.Background())
	cancelNow()
	recCancel := httptest.NewRecorder()
	cCancel, _ := gin.CreateTestContext(recCancel)
	cCancel.Request = httptest.NewRequest(http.MethodGet, "/v0/management/usage/export", nil).WithContext(ctxCanceled)
	h.ExportUsageStatistics(cCancel)
	if len(cCancel.Errors) == 0 || !errors.Is(cCancel.Errors[0].Err, context.Canceled) {
		t.Fatalf("expected context.Canceled on pre-canceled request, got %v", cCancel.Errors)
	}
	if !cCancel.IsAborted() {
		t.Fatalf("expected pre-canceled export to abort")
	}
	if recCancel.Body.Len() != 0 {
		t.Fatalf("expected 0 body bytes for pre-canceled export, got %d", recCancel.Body.Len())
	}

	// 3. Client disconnects mid-stream: write loop observes ctx.Err(), aborts, and leaves JSON incomplete.
	ctxMid, cancelMid := context.WithCancel(context.Background())
	defer cancelMid()
	recMid := httptest.NewRecorder()
	cMid, _ := gin.CreateTestContext(recMid)
	cMid.Request = httptest.NewRequest(http.MethodGet, "/v0/management/usage/export", nil).WithContext(ctxMid)
	fwMid := &failingGinResponseWriter{
		ResponseWriter: cMid.Writer,
		limit:          -1,
		onWrite: func(total int) {
			if total >= 64*1024 {
				cancelMid()
			}
		},
	}
	cMid.Writer = fwMid
	h.ExportUsageStatistics(cMid)
	if len(cMid.Errors) == 0 || !errors.Is(cMid.Errors[0].Err, context.Canceled) {
		t.Fatalf("expected context.Canceled on mid-stream disconnect, got %v", cMid.Errors)
	}
	if !cMid.IsAborted() {
		t.Fatalf("expected mid-stream disconnect to abort")
	}
	if err := json.Unmarshal(fwMid.buf.Bytes(), &check); err == nil {
		t.Fatalf("mid-stream canceled export unexpectedly parsed as valid JSON (%d bytes)", fwMid.buf.Len())
	}

	// 4. Streaming export integrity: matches standard json.Marshal output semantically across all fields & details.
	snap, evicted := stats.ExportSnapshotReadOnly()
	fixedNow := time.Date(2026, 12, 14, 12, 0, 0, 0, time.UTC)
	payload := usageExportPayload{
		EvictedDetails: evicted,
		Version:        usage.CanonicalExportVersion,
		ExportedAt:     fixedNow,
		Usage:          snap,
	}
	var streamed bytes.Buffer
	if err := writeUsageExportJSON(&streamed, payload); err != nil {
		t.Fatalf("writeUsageExportJSON failed: %v", err)
	}
	var fromStream, fromStd usageExportPayload
	if err := json.Unmarshal(streamed.Bytes(), &fromStream); err != nil {
		t.Fatalf("streamed JSON invalid: %v", err)
	}
	stdBytes, err := json.Marshal(payload)
	if err != nil {
		t.Fatalf("std json.Marshal failed: %v", err)
	}
	if err := json.Unmarshal(stdBytes, &fromStd); err != nil {
		t.Fatalf("std JSON invalid: %v", err)
	}
	if fromStream.Version != fromStd.Version ||
		fromStream.EvictedDetails != fromStd.EvictedDetails ||
		fromStream.Usage.TotalRequests != fromStd.Usage.TotalRequests ||
		fromStream.Usage.SuccessCount != fromStd.Usage.SuccessCount ||
		fromStream.Usage.FailureCount != fromStd.Usage.FailureCount ||
		fromStream.Usage.TotalTokens != fromStd.Usage.TotalTokens {
		t.Fatalf("streamed summary mismatch: got=%+v want=%+v", fromStream.Usage, fromStd.Usage)
	}
	gotDetails := fromStream.Usage.APIs["sk-export-err-test"].Models["gemini-4-argon"].Details
	wantDetails := fromStd.Usage.APIs["sk-export-err-test"].Models["gemini-4-argon"].Details
	if len(gotDetails) != len(wantDetails) || len(gotDetails) != 800 {
		t.Fatalf("details len = %d, want 800", len(gotDetails))
	}
	for i := range wantDetails {
		if !gotDetails[i].Timestamp.Equal(wantDetails[i].Timestamp) ||
			gotDetails[i].Failed != wantDetails[i].Failed ||
			gotDetails[i].FailureReason != wantDetails[i].FailureReason ||
			gotDetails[i].FailureStatus != wantDetails[i].FailureStatus ||
			gotDetails[i].Tokens != wantDetails[i].Tokens {
			t.Fatalf("detail[%d] mismatch:\ngot:  %+v\nwant: %+v", i, gotDetails[i], wantDetails[i])
		}
	}
}
