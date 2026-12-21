package patquota

import (
	"math"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func TestProjectionPreservesZeroAndRejectsIncompleteBalances(t *testing.T) {
	zero, total, invalid := 0.0, 10.0, math.Inf(1)
	for _, status := range []string{"partial", "auth_rejected", "unsupported", "upstream_error", "rate_limited", "not_configured"} {
		res, failure := Response(status, "Plan", "credits", &total, &total, &zero)
		if failure != status || len(res.Summary) != 0 {
			t.Fatalf("%s was reported as a valid balance", status)
		}
	}
	for _, remaining := range []*float64{nil, &invalid} {
		if _, failure := Response("available", "", "credits", &total, &total, remaining); failure != "partial" {
			t.Fatal("invalid amount was accepted")
		}
	}
	res, failure := Response("available", "", "credits", &total, &total, &zero)
	if failure != "" || len(res.Summary) != 3 || res.Summary[2].Value != 0 {
		t.Fatal("zero missing")
	}
	AddPackage(&res, "example", "A", "", &zero, &zero)
	if len(res.Groups) != 0 {
		t.Fatal("zero capacity should not create a percentage")
	}
	for range 2 {
		AddPackage(&res, "example", "A", "", &total, &zero)
	}
	if res.Groups[0].Buckets[0].Window == res.Groups[0].Buckets[1].Window {
		t.Fatal("repeated package names must keep separate buckets")
	}
}

func TestSharedEntryLoadsOnceAndExpires(t *testing.T) {
	var entry Entry[int]
	var fetches, details atomic.Int32
	fetch := func() int { return int(fetches.Add(1)) }
	enrich := func(value *int) { details.Add(1); *value += 10 }
	var wg sync.WaitGroup
	for range 16 {
		wg.Go(func() { entry.Load(fetch, nil) })
		wg.Go(func() { entry.Load(fetch, enrich) })
	}
	wg.Wait()
	if value, cached := entry.Load(fetch, enrich); value != 11 || !cached || fetches.Load() != 1 || details.Load() != 1 {
		t.Fatal("concurrent quota and details did not share one query")
	}
	entry.fetched = time.Now().Add(-2 * time.Minute)
	if value, cached := entry.Load(fetch, nil); value != 2 || cached {
		t.Fatal("expired billing or details were reused")
	}
}
