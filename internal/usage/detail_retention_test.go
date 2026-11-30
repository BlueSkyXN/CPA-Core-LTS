package usage

import (
	"context"
	"errors"
	"testing"
	"time"

	coreusage "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/usage"
)

func TestUsageDetailLimitGlobalFIFOAndLifetimeTotals(t *testing.T) {
	s := NewRequestStatistics()
	record := func(api, model string, sec int64) {
		s.Record(context.Background(), coreusage.Record{APIKey: api, Model: model, RequestedAt: time.Unix(sec, 0).UTC(), Failed: sec == 2, Detail: coreusage.Detail{TotalTokens: 3}})
	}
	record("a", "m", 4)
	record("a", "n", 1)
	record("b", "m", 2)
	full := s.Snapshot()
	if len(full.APIs["a"].Models["m"].Details) != 1 || s.retention.heads != nil {
		t.Fatal("default should not evict or build an index")
	}
	s.SetDetailLimit(2)
	record("b", "m", 0)
	live := s.Snapshot()
	retained, evicted := s.ExportSnapshot()
	if evicted != 2 || live.TotalRequests != 4 || live.TotalTokens != 12 || live.FailureCount != 1 || live.APIs["a"].TotalRequests != 2 || live.APIs["a"].Models["m"].TotalTokens != 3 || len(live.APIs["a"].Models["n"].Details) != 0 {
		t.Fatalf("lifetime/eviction mismatch: %+v", live)
	}
	rows := retained.APIs["b"].Models["m"].Details
	if len(rows) != 2 || rows[0].Timestamp.Unix() != 2 || rows[1].Timestamp.Unix() != 0 || retained.TotalRequests != 2 || retained.SuccessCount != 1 || retained.TotalTokens != 6 || retained.RequestsByDay["1970-01-01"] != 2 || retained.TokensByHour["00"] != 6 {
		t.Fatalf("wrong retained snapshot: %+v", retained)
	}
	target := NewRequestStatistics()
	receipt, err := target.MergeSnapshot(retained)
	if err != nil || receipt.Added != 2 {
		t.Fatalf("restore: %+v, %v", receipt, err)
	}
	receipt, err = s.MergeSnapshot(retained)
	if err != nil || receipt.Skipped != 2 || receipt.Added != 0 {
		t.Fatalf("retained dedup: %+v, %v", receipt, err)
	}
	if _, err = s.MergeSnapshot(full); !errors.Is(err, ErrUsageImportEvicted) {
		t.Fatalf("older overlapping import: %v", err)
	}
	s.SetDetailLimit(0)
	record("a", "m", 5)
	record("a", "n", 6)
	after, n := s.ExportSnapshot()
	if n != 2 || after.TotalRequests != 4 || s.Snapshot().TotalRequests != 6 {
		t.Fatal("disabling the cap should retain new rows without resurrecting history")
	}
}

func TestUsageDetailLimitBoundedRestoreOrdersAcrossBuckets(t *testing.T) {
	source := NewRequestStatistics()
	for i, key := range []string{"b", "a", "c", "a"} {
		source.Record(context.Background(), coreusage.Record{APIKey: key, Model: "m", RequestedAt: time.Unix(int64(i+1), 0)})
	}
	target := NewRequestStatistics()
	target.SetDetailLimit(2)
	full := source.Snapshot()
	receipt, err := target.MergeSnapshot(full)
	if err != nil || receipt.Added != 4 {
		t.Fatalf("restore: %+v %v", receipt, err)
	}
	rows, evicted := target.ExportSnapshot()
	if evicted != 2 || rows.TotalRequests != 2 || len(rows.APIs["c"].Models["m"].Details) != 1 || rows.APIs["a"].Models["m"].Details[0].Timestamp.Unix() != 4 {
		t.Fatalf("retained imported rows: %+v", rows)
	}
	// Reject a mixed batch before even the newer, provably distinct row is added.
	source.Record(context.Background(), coreusage.Record{APIKey: "z", Model: "m", RequestedAt: time.Unix(5, 0)})
	if _, err := target.MergeSnapshot(source.Snapshot()); !errors.Is(err, ErrUsageImportEvicted) {
		t.Fatalf("ambiguous overlap: %v", err)
	}
	if n, _ := target.Counts(); n != 4 {
		t.Fatal("partially applied import")
	}
}

func TestUsageDetailLimitExpiresPagedAndInFlightQueries(t *testing.T) {
	s := queryFixture(520)
	ctx := context.Background()
	cap := s.QueryCapabilities()
	q := QueryRequest{Bound: cap.Bound, NowMS: cap.NowMS, Limit: 2}
	if _, err := s.QueryExport(ctx, q); err != nil {
		t.Fatal(err)
	}
	if _, err := s.QueryAnalytics(ctx, q); err != nil {
		t.Fatal(err)
	}
	visited := 0
	err := s.walkQueryRows(ctx, &q, func(_, _ string, _ *modelStats, _ int, _ RequestDetail) error {
		visited++
		if visited == 1 {
			s.SetDetailLimit(1)
		}
		return nil
	})
	if !errors.Is(err, ErrQueryExpired) {
		t.Fatalf("mid-scan eviction: %v", err)
	}
	if _, err = s.QueryExport(ctx, q); !errors.Is(err, ErrQueryExpired) {
		t.Fatalf("stale export index: %v", err)
	}
	if _, err = s.QueryAnalytics(ctx, q); !errors.Is(err, ErrQueryExpired) {
		t.Fatalf("stale analytics: %v", err)
	}
	q.Bound = ""
	page, err := s.QueryExport(ctx, q)
	if err != nil || page.Total != 1 || len(page.Items) != 1 {
		t.Fatalf("fresh export: %+v %v", page, err)
	}
}
