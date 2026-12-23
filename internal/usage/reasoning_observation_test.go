package usage

import (
	"encoding/json"
	"testing"
	"time"

	coreusage "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/usage"
)

func TestUsageReasoningObservationRoundTripAndFilters(t *testing.T) {
	stats := NewRequestStatistics()
	record := sizedUsageRecord()
	record.Latency = time.Second
	record.Failed, record.Fail = false, coreusage.Failure{}
	for i, tc := range []struct {
		effort string
		count  int64
		obs    *coreusage.ReasoningObservation
	}{
		{"", 0, nil},
		{"", 0, &coreusage.ReasoningObservation{Version: 1, Effort: "absent", Tokens: "absent"}},
		{"max", 0, &coreusage.ReasoningObservation{Version: 1, Effort: "present", Tokens: "present"}},
		{"xhigh", 0, &coreusage.ReasoningObservation{Version: 1, Effort: "present", Tokens: "invalid"}},
		{"high", 1, nil},
	} {
		record.RequestedAt = record.RequestedAt.Add(time.Second)
		record.ReasoningEffort, record.Detail.ReasoningTokens, record.ReasoningObservation = tc.effort, tc.count, tc.obs
		stats.Record(t.Context(), record)
		if i == 1 {
			tc.obs.Tokens = "invalid"
		}
	}
	snapshot := stats.Snapshot()
	details := snapshot.APIs["size-key"].Models["gpt-5.6"].Details
	if details[0].ReasoningObservation != nil || details[1].ReasoningObservation.Tokens != "absent" {
		t.Fatal("capture mutated or fabricated evidence")
	}
	raw, err := json.Marshal(snapshot)
	if err != nil {
		t.Fatal(err)
	}
	var decoded StatisticsSnapshot
	if err = json.Unmarshal(raw, &decoded); err != nil {
		t.Fatal(err)
	}
	target := NewRequestStatistics()
	requireMergeSnapshot(t, target, decoded)
	details[1].ReasoningObservation.Effort = "present"
	if !stats.Snapshot().APIs["size-key"].Models["gpt-5.6"].Details[1].ReasoningObservation.DefaultEffort() {
		t.Fatal("snapshot aliases store")
	}
	if decoded.ValidateCanonicalV3TokenStats() != nil {
		t.Fatal("valid archive rejected")
	}
	decoded.APIs["size-key"].Models["gpt-5.6"].Details[1].ReasoningObservation.Effort = "present"
	if decoded.ValidateCanonicalV3TokenStats() == nil {
		t.Fatal("contradictory archive accepted")
	}
	caps := target.QueryCapabilities()
	if caps.ReasoningObservationVersion != 1 {
		t.Fatal("missing capability")
	}
	zero := float64(0)
	yes, no := true, false
	empty := ""
	for _, tc := range []struct {
		filter QueryFilter
		want   int64
	}{
		{QueryFilter{}, 5},
		{QueryFilter{Effort: &empty}, 2},
		{QueryFilter{Effort: &empty, EffortDefault: &no}, 1},
		{QueryFilter{EffortDefault: &yes}, 1},
		{QueryFilter{Metric: "reasoningTokens", Maximum: &zero}, 1},
		{QueryFilter{Metric: "reasoningTokens", Minimum: &zero}, 2},
		{QueryFilter{Metric: "displayedOutputTokens", Minimum: &zero}, 2},
	} {
		q := QueryRequest{Bound: caps.Bound, NowMS: caps.NowMS, Timezone: "UTC", IncludeOptions: true, Filter: tc.filter}
		r, err := target.QueryDetails(t.Context(), q)
		if err != nil || int64(r.Total) != tc.want || !r.Options.HasDefaultEffort {
			t.Fatalf("filter=%+v, total=%d, err=%v", tc.filter, r.Total, err)
		}
		if r.Options.Metrics.AverageTPS.Samples != 5 || r.Options.Metrics.ReasoningRatio.Samples != 2 || r.Options.Metrics.VisibleTPS.Samples != 2 {
			t.Fatal("unknown zero contributed to derived rates or suppressed output")
		}
		if tc.filter.Metric == "" {
			analytics := analyticsRead(t, target, q)
			if int64(analytics.Total) != tc.want || !analytics.Options.HasDefaultEffort {
				t.Fatal("analytics and details disagree")
			}
		}
	}
}
