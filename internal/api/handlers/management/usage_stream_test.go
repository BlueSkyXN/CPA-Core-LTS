package management

import (
	"bytes"
	"context"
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
