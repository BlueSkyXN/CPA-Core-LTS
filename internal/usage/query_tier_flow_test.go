package usage

import (
	"context"
	"errors"
	"reflect"
	"testing"
	"time"

	coreusage "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/usage"
)

func TestUsageQueryTierFlowAndEffortParity(t *testing.T) {
	s := NewRequestStatistics()
	records := []coreusage.Record{
		{RequestServiceTier: "priority", EffectiveServiceTier: "priority", ReasoningEffort: "high"},
		{RequestServiceTier: "standard", ResponseServiceTier: "standard", ReasoningEffort: "high"},
		{RequestServiceTier: "priority", ResponseServiceTier: "default", ReasoningEffort: " HIGH "},
		{RequestServiceTier: "default", EffectiveServiceTier: "priority", ReasoningEffort: "high"},
		{RequestServiceTier: "priority", OutboundServiceTier: "default", ReasoningEffort: "medium"},
		{ServiceTier: "priority", ReasoningEffort: "custom:42"},
		{},
		{RequestServiceTier: "priority", ResponseServiceTier: "future-tier", ReasoningEffort: "medium"},
	}
	for i, r := range records {
		r.APIKey, r.Model, r.Source, r.AuthIndex = "synthetic-api", "model-a", "synthetic-source", "1"
		r.RequestedAt = time.UnixMilli(1800000000000 + int64(i))
		r.Latency = time.Second
		r.Detail = coreusage.Detail{InputTokens: 100, OutputTokens: 20, TotalTokens: 120}
		s.Record(context.Background(), r)
	}
	cap := s.QueryCapabilities()
	var partition int64
	for _, test := range []struct {
		flow string
		want int64
	}{{"fast", 2}, {"std", 2}, {"fast_to_std", 3}, {"std_to_fast", 1}} {
		t.Run(test.flow, func(t *testing.T) {
			q := QueryRequest{Bound: cap.Bound, NowMS: cap.NowMS, Filter: QueryFilter{TierFlow: test.flow}, IncludeOptions: true, Limit: 1}
			a := analyticsRead(t, s, q)
			d, err := s.QueryDetails(context.Background(), q)
			if err != nil || a.Total != test.want || d.Total != test.want || a.Data.Cache.Requests != test.want {
				t.Fatalf("flow %s: aggregate=%d details=%+v err=%v", test.flow, a.Total, d, err)
			}
			if !reflect.DeepEqual(a.Options.Efforts, []string{"", "custom:42", "high", "medium"}) {
				t.Fatalf("effort directory was filtered: %+v", a.Options.Efforts)
			}
			seen := map[string]bool{}
			for {
				for _, item := range d.Items {
					if queryServiceTierFlow(item.Detail, q.ServiceTierVersion) != test.flow || seen[item.ID] {
						t.Fatal("mixed tier flow or repeated page")
					}
					seen[item.ID] = true
				}
				if d.NextCursor == "" {
					break
				}
				q.Cursor = d.NextCursor
				d, err = s.QueryDetails(context.Background(), q)
				if err != nil {
					t.Fatal(err)
				}
			}
			if int64(len(seen)) != test.want {
				t.Fatal("pagination lost rows")
			}
			q.Cursor = ""
			summary, err := s.QuerySummary(context.Background(), q, true)
			if err != nil || summary.Totals.Requests != test.want {
				t.Fatal("summary differs from analytics")
			}
			partition += test.want
		})
	}
	if partition != int64(len(records)) {
		t.Fatal("tier flows do not partition all rows")
	}
	for _, test := range []struct {
		effort string
		want   int64
	}{{"high", 1}, {" HIGH ", 1}, {"medium", 2}, {"", 0}} {
		q := QueryRequest{Bound: cap.Bound, NowMS: cap.NowMS, Filter: QueryFilter{TierFlow: "fast_to_std", Effort: &test.effort}}
		if a := analyticsRead(t, s, q); a.Total != test.want {
			t.Fatalf("effort %q: %d", test.effort, a.Total)
		}
	}
	empty := ""
	if a := analyticsRead(t, s, QueryRequest{Filter: QueryFilter{Effort: &empty}}); a.Total != 1 {
		t.Fatal("missing effort was not isolated")
	}
	// 既有 tier 仍按最终档位分组，不因新增互斥条件而改变旧调用者的语义。
	if a := analyticsRead(t, s, QueryRequest{Filter: QueryFilter{Tier: "fast"}}); a.Total != 3 {
		t.Fatal("legacy fast changed")
	}
	if a := analyticsRead(t, s, QueryRequest{Filter: QueryFilter{Tier: "std"}}); a.Total != 5 {
		t.Fatal("legacy std changed")
	}
	if _, err := s.QueryAnalytics(context.Background(), QueryRequest{Filter: QueryFilter{TierFlow: "unknown"}}); !errors.Is(err, ErrQueryInvalid) {
		t.Fatal("invalid flow accepted")
	}
}

func TestImportedEffectiveTierAcrossQueryVersions(t *testing.T) {
	for _, tc := range []struct {
		name, input, stored, legacy, flow, tier, evidence string
	}{
		{"known UF", " UltraFast ", "ultrafast", "", "fast", "fast", "request"},
		{"unknown tier", " Future-Tier ", "Future-Tier", "Future-Tier", "fast_to_std", "std", "assumed"},
		{"known standard", " DEFAULT ", "standard", "standard", "fast_to_std", "std", "effective"},
		{"omitted tier", "", "", "", "fast", "fast", "request"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := NewRequestStatistics()
			d := RequestDetail{Timestamp: time.Now(), RequestServiceTier: "priority", EffectiveServiceTier: tc.input}
			snap := StatisticsSnapshot{APIs: map[string]APISnapshot{
				"test": {Models: map[string]ModelSnapshot{"model": {Details: []RequestDetail{d}}}},
			}}
			if _, err := s.MergeSnapshot(snap); err != nil {
				t.Fatal(err)
			}
			for _, version := range []int{0, 2, 1} {
				q := QueryRequest{ServiceTierVersion: version, Filter: QueryFilter{TierFlow: tc.flow}}
				pricing, err := s.QuerySummary(t.Context(), q, true)
				if err != nil {
					t.Fatal(err)
				}
				if prices := pricing.Totals.Prices; len(prices) != 1 || prices[0].Tier != tc.tier || prices[0].Evidence != tc.evidence {
					t.Fatalf("version %d: prices=%+v", version, prices)
				}
				page, err := s.QueryDetails(t.Context(), q)
				if err != nil {
					t.Fatal(err)
				}
				export, err := s.QueryExport(t.Context(), q)
				if err != nil {
					t.Fatal(err)
				}
				wantEffective := tc.legacy
				if version == 2 {
					wantEffective = tc.stored
				}
				for _, items := range [][]QueryItem{page.Items, export.Items} {
					if len(items) != 1 || items[0].Detail.RequestServiceTier != "priority" || items[0].Detail.EffectiveServiceTier != wantEffective {
						t.Fatalf("version %d: want one priority request with effective tier %q, got %+v", version, wantEffective, items)
					}
				}
			}
			backup, _ := s.ExportSnapshot()
			restored := NewRequestStatistics()
			if _, err := restored.MergeSnapshot(backup); err != nil {
				t.Fatal(err)
			}
			got := restored.Snapshot().APIs["test"].Models["model"].Details[0]
			if got.EffectiveServiceTier != tc.stored {
				t.Fatalf("backup round trip: effective tier = %q, want %q", got.EffectiveServiceTier, tc.stored)
			}
		})
	}
}

func TestRequestedUltrafastUnicode(t *testing.T) {
	for _, tc := range []struct{ value, want string }{
		{"\tUltRaFaSt ", "ultrafast"}, {"\u0085ultrafast\u0085", "ultrafast"},
		{"\uFEFFultrafast", "std"}, {"ultrafa\u017ft", "std"},
	} {
		d := RequestDetail{RequestServiceTier: tc.value, ResponseServiceTier: "default"}
		if tier, _ := queryServiceTier(d, serviceTierVersion); tier != tc.want {
			t.Errorf("%q: tier=%q, want %q", tc.value, tier, tc.want)
		}
	}
}

func TestUsageQueryRequestedUltrafast(t *testing.T) {
	s := NewRequestStatistics()
	const model = "gpt-6.2-sol[1m]"
	records := []coreusage.Record{
		{RequestServiceTier: " UltraFast ", OutboundServiceTier: "ultrafast", ResponseServiceTier: "default", EffectiveServiceTier: "standard"},
		{ServiceTier: "ultrafast", ResponseServiceTier: "priority", EffectiveServiceTier: "priority"},
		{ServiceTier: "ultrafast", RequestServiceTier: "priority", ResponseServiceTier: "default"},
		{OutboundServiceTier: "ultrafast", ResponseServiceTier: "default"},
	}
	for i, r := range records {
		r.APIKey, r.Model, r.Source = "test", model, "test"
		r.RequestedAt = time.UnixMilli(1800000000000 + int64(i))
		r.Detail = coreusage.Detail{InputTokens: 1000, TotalTokens: 1000}
		s.Record(context.Background(), r)
	}
	ctx := context.Background()
	cap := s.QueryCapabilities()
	if cap.ServiceTierVersion != 2 {
		t.Fatalf("service_tier_version = %d", cap.ServiceTierVersion)
	}
	for _, tc := range []struct {
		version int
		filter  QueryFilter
		count   int64
	}{
		{2, QueryFilter{TierFlow: "ultrafast"}, 2},
		{2, QueryFilter{Tier: "ultrafast"}, 2},
		{2, QueryFilter{TierFlow: "std"}, 1},
		{2, QueryFilter{TierFlow: "fast_to_std"}, 1},
		{0, QueryFilter{TierFlow: "std"}, 2},
		{0, QueryFilter{TierFlow: "fast"}, 1},
	} {
		q := QueryRequest{Bound: cap.Bound, NowMS: cap.NowMS, Filter: tc.filter, ServiceTierVersion: tc.version}
		page, err := s.QueryDetails(ctx, q)
		if err != nil || page.Total != tc.count {
			t.Fatalf("details %+v: %+v, %v", tc, page, err)
		}
		export, err := s.QueryExport(ctx, q)
		if err != nil || export.Total != tc.count {
			t.Fatalf("export %+v: %+v, %v", tc, export, err)
		}
		if a := analyticsRead(t, s, q); a.Total != tc.count {
			t.Fatalf("analytics %+v: %d", tc, a.Total)
		}
		prices, err := s.QuerySummary(ctx, q, true)
		if err != nil || prices.Totals.Requests != tc.count {
			t.Fatalf("pricing %+v: %+v, %v", tc, prices, err)
		}
		for _, p := range prices.Totals.Prices {
			wantUF := tc.filter.Tier == "ultrafast" || tc.filter.TierFlow == "ultrafast"
			if (p.Tier == "ultrafast") != wantUF || wantUF && (p.Evidence != "request" || p.Prompt != 2000) {
				t.Fatalf("pricing group %+v: %+v", tc, p)
			}
		}
	}
	q := QueryRequest{Bound: cap.Bound, Limit: 1, ServiceTierVersion: 2}
	page, err := s.QueryDetails(ctx, q)
	if err != nil || page.NextCursor == "" {
		t.Fatalf("cursor: %+v, %v", page, err)
	}
	q.Cursor, q.ServiceTierVersion = page.NextCursor, 0
	if _, err := s.QueryDetails(ctx, q); !errors.Is(err, ErrQueryInvalid) {
		t.Fatalf("cursor accepted different tier policy: %v", err)
	}
	for _, q := range []QueryRequest{{ServiceTierVersion: 3}, {Filter: QueryFilter{TierFlow: "ultrafast"}}} {
		if _, err := s.QueryDetails(ctx, q); !errors.Is(err, ErrQueryInvalid) {
			t.Fatalf("unsupported tier policy: %+v, %v", q, err)
		}
	}
}
