package usage

import (
	"container/heap"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"strconv"
	"strings"
	"time"
	_ "time/tzdata"

	coreusage "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/usage"
)

const QueryVersion = 1
const MaxQueryPageSize = 200

// Version 2 adds caller-requested Ultrafast to the existing FAST/STD classes.
const serviceTierVersion = 2

var ErrQueryInvalid = errors.New("invalid usage query")
var ErrQueryExpired = errors.New("usage query boundary expired")

func newQueryGeneration() string { return rand.Text() }

type QueryIdentity struct {
	Source    string `json:"source"`
	AuthIndex string `json:"auth_index"`
}

type QueryFilter struct {
	RequestKind       *string         `json:"request_kind,omitempty"`
	ClientTransport   *string         `json:"client_transport,omitempty"`
	UpstreamTransport *string         `json:"upstream_transport,omitempty"`
	CompactionMode    *string         `json:"compaction_mode,omitempty"`
	SummaryModel      *string         `json:"summary_model,omitempty"`
	PlanningRequests  *uint32         `json:"planning_requests,omitempty"`
	InferenceRequests *uint32         `json:"inference_requests,omitempty"`
	Model             *string         `json:"model,omitempty"`
	API               *string         `json:"api,omitempty"`
	AuthIndex         *string         `json:"auth_index,omitempty"`
	Identities        []QueryIdentity `json:"identities,omitempty"`
	Tier              string          `json:"tier,omitempty"`
	TierFlow          string          `json:"tier_flow,omitempty"`
	Effort            *string         `json:"effort,omitempty"`
	EffortDefault     *bool           `json:"effort_default,omitempty"`
	Failed            *bool           `json:"failed,omitempty"`
	Cached            *bool           `json:"cached,omitempty"`
	CacheReadState    string          `json:"cache_read_state,omitempty"`
	CacheWriteState   string          `json:"cache_write_state,omitempty"`
	Metric            string          `json:"metric,omitempty"`
	Minimum           *float64        `json:"minimum,omitempty"`
	Maximum           *float64        `json:"maximum,omitempty"`
}

// 规则由 Panel 当前价格配置生成；Core 只分类，不存储单价或历史金额。
type QueryPriceRule struct {
	LongThreshold *int64 `json:"long_threshold,omitempty"`
}

type QueryRequest struct {
	Bound          string                    `json:"bound,omitempty"`
	FromMS         *int64                    `json:"from_ms,omitempty"`
	ToMS           *int64                    `json:"to_ms,omitempty"`
	NowMS          int64                     `json:"now_ms,omitempty"`
	Timezone       string                    `json:"timezone,omitempty"`
	Modules        []string                  `json:"modules,omitempty"`
	Filter         QueryFilter               `json:"filter,omitempty"`
	Limit          int                       `json:"limit,omitempty"`
	Cursor         string                    `json:"cursor,omitempty"`
	IncludeOptions bool                      `json:"include_options,omitempty"`
	Rules          map[string]QueryPriceRule `json:"rules,omitempty"`
	HourFromMS     *int64                    `json:"hour_from_ms,omitempty"`

	// Omitted by clients that consume the original two-tier price groups.
	ServiceTierVersion int `json:"service_tier_version,omitempty"`
}

type queryBound struct {
	Evicted    uint64 `json:"e,omitempty"`
	Generation string `json:"g"`
	Sequence   uint64 `json:"s"`
}

func (s *RequestStatistics) queryBoundLocked() queryBound {
	return queryBound{Generation: s.queryGeneration, Sequence: s.querySequence, Evicted: s.retention.evicted}
}

type queryCursor struct {
	Bound     string `json:"b"`
	Filter    string `json:"f"`
	Timestamp int64  `json:"t"`
	Sequence  uint64 `json:"s"`
}

type QueryCapabilities struct {
	ExecutionVersion int      `json:"execution_version"`
	Version          int      `json:"version"`
	Bound            string   `json:"bound"`
	NowMS            int64    `json:"now_ms"`
	Models           []string `json:"models"`
	MaxPageSize      int      `json:"max_page_size"`
	AnalyticsVersion int      `json:"analytics_version"`
	MaxAnalyticsRows int      `json:"max_analytics_rows"`
	// RequestSizeVersion advertises the detail size-field contract.
	RequestSizeVersion          uint32 `json:"request_size_version"`
	UpstreamTargetVersion       int    `json:"upstream_target_version"`
	CacheObservationVersion     int    `json:"cache_observation_version"`
	ReasoningObservationVersion int    `json:"reasoning_observation_version"`
	ExportVersion               int    `json:"export_version"`
	MaxExportPageSize           int    `json:"max_export_page_size"`
	ServiceTierVersion          int    `json:"service_tier_version"`
}

func queryEncode(value any) string {
	b, _ := json.Marshal(value)
	return base64.RawURLEncoding.EncodeToString(b)
}
func queryDecode(value string, target any) error {
	if len(value) > 4096 {
		return ErrQueryInvalid
	}
	b, err := base64.RawURLEncoding.DecodeString(value)
	if err != nil {
		return ErrQueryInvalid
	}
	if json.Unmarshal(b, target) != nil {
		return ErrQueryInvalid
	}
	return nil
}

func (s *RequestStatistics) QueryCapabilities() QueryCapabilities {
	s.mu.RLock()
	defer s.mu.RUnlock()
	names := map[string]bool{}
	for _, api := range s.apis {
		for name := range api.Models {
			names[name] = true
		}
	}
	models := make([]string, 0, len(names))
	for name := range names {
		models = append(models, name)
	}
	sort.Strings(models)
	return QueryCapabilities{
		Version: QueryVersion, ServiceTierVersion: serviceTierVersion, Bound: queryEncode(s.queryBoundLocked()),
		NowMS: time.Now().UnixMilli(), Models: models, MaxPageSize: MaxQueryPageSize,
		AnalyticsVersion: AnalyticsVersion, MaxAnalyticsRows: MaxAnalyticsRows,
		ExecutionVersion: 1, RequestSizeVersion: coreusage.RequestSizeVersionV1, CacheObservationVersion: 1, ReasoningObservationVersion: 1,
		UpstreamTargetVersion: 1,
		ExportVersion:         QueryExportVersion, MaxExportPageSize: MaxQueryExportPageSize,
	}
}

type QueryPriceGroup struct {
	Model      string `json:"model"`
	Tier       string `json:"tier"`
	Evidence   string `json:"evidence"`
	Band       string `json:"band"`
	Requests   int64  `json:"requests"`
	Tokens     int64  `json:"tokens"`
	Prompt     int64  `json:"prompt"`
	CacheRead  int64  `json:"cache_read"`
	CacheWrite int64  `json:"cache_write"`
	Output     int64  `json:"output"`
}
type queryPriceKey struct{ model, tier, evidence, band string }

type QueryRatio struct {
	Numerator   float64 `json:"numerator"`
	Denominator float64 `json:"denominator"`
	Samples     int64   `json:"samples"`
}

type QueryMetrics struct {
	Requests       int64             `json:"requests"`
	Success        int64             `json:"success"`
	Failure        int64             `json:"failure"`
	Tokens         int64             `json:"tokens"`
	Input          int64             `json:"input"`
	Output         int64             `json:"output"`
	Reasoning      int64             `json:"reasoning"`
	CacheRead      int64             `json:"cache_read"`
	CacheWrite     int64             `json:"cache_write"`
	Prompt         int64             `json:"prompt"`
	LatencyMS      float64           `json:"latency_ms"`
	LatencySamples int64             `json:"latency_samples"`
	TTFBSamples    int64             `json:"ttfb_samples"`
	OutputTPS      QueryRatio        `json:"output_tps"`
	AverageTPS     QueryRatio        `json:"average_tps"`
	VisibleTPS     QueryRatio        `json:"visible_tps"`
	ReasoningRatio QueryRatio        `json:"reasoning_ratio"`
	Prices         []QueryPriceGroup `json:"prices,omitempty"`
	prices         map[queryPriceKey]*QueryPriceGroup
}

func addQueryRatio(r *QueryRatio, numerator, denominator float64) {
	r.Numerator += numerator
	r.Denominator += denominator
	r.Samples++
}

func (m *QueryMetrics) add(d RequestDetail, model string, rule QueryPriceRule, prices bool, tierVersion int) {
	t := d.Tokens
	m.Requests++
	if d.Failed {
		m.Failure++
	} else {
		m.Success++
	}
	m.Tokens += t.TotalTokens
	m.Input += t.InputTokens
	m.Output += t.OutputTokens
	m.Reasoning += t.ReasoningTokens
	m.CacheRead += t.CacheReadTokens
	m.CacheWrite += t.CacheCreationTokens
	prompt := max(t.InputTokens-t.CacheReadTokens-t.CacheCreationTokens, 0)
	m.Prompt += prompt
	if d.LatencyMs >= 0 {
		m.LatencyMS += float64(d.LatencyMs)
		m.LatencySamples++
	}
	hasTTFB := d.timingFieldPresent(timingTTFBPresent) && d.TTFBMs >= 0
	if hasTTFB {
		m.TTFBSamples++
	}
	outputCount, reasoningCount, knownOutput := performanceOutputTokens(d)
	if knownOutput && outputCount > 0 && d.LatencyMs > 0 {
		output, latency := float64(outputCount), float64(d.LatencyMs)
		addQueryRatio(&m.AverageTPS, output, latency)
		if duration, ok := outputDurationMS(d); ok {
			addQueryRatio(&m.OutputTPS, output, duration)
		}
		if d.reasoningTokensKnown() && reasoningCount <= outputCount {
			addQueryRatio(&m.VisibleTPS, output-float64(reasoningCount), latency)
			addQueryRatio(&m.ReasoningRatio, float64(reasoningCount), output)
		}
	}
	if !prices {
		return
	}
	tier, evidence := queryServiceTier(d, tierVersion)
	band := "short"
	if rule.LongThreshold != nil && t.InputTokens >= *rule.LongThreshold {
		band = "long"
	}
	key := queryPriceKey{model, tier, evidence, band}
	if m.prices == nil {
		m.prices = map[queryPriceKey]*QueryPriceGroup{}
	}
	p := m.prices[key]
	if p == nil {
		p = &QueryPriceGroup{Model: model, Tier: tier, Evidence: evidence, Band: band}
		m.prices[key] = p
	}
	p.Requests++
	p.Tokens += t.TotalTokens
	p.Prompt += prompt
	p.CacheRead += t.CacheReadTokens
	p.CacheWrite += t.CacheCreationTokens
	p.Output += t.OutputTokens
}

func (m *QueryMetrics) finish() {
	for _, p := range m.prices {
		m.Prices = append(m.Prices, *p)
	}
	sort.Slice(m.Prices, func(i, j int) bool {
		a, b := m.Prices[i], m.Prices[j]
		if a.Model != b.Model {
			return a.Model < b.Model
		}
		if a.Tier != b.Tier {
			return a.Tier < b.Tier
		}
		if a.Evidence != b.Evidence {
			return a.Evidence < b.Evidence
		}
		return a.Band < b.Band
	})
	m.prices = nil
}

func classifyQueryServiceTier(s string) string {
	switch strings.ToLower(strings.TrimSpace(s)) {
	case "priority", "fast":
		return "fast"
	case "standard", "default":
		return "std"
	}
	return ""
}

// 与 Panel serviceTier.ts 相同：未知的高优先级证据阻止向低优先级 Fast 回退。
func queryServiceTier(d RequestDetail, tierVersion int) (string, string) {
	classify := classifyQueryServiceTier
	effective, response, outbound, request := strings.TrimSpace(d.EffectiveServiceTier), strings.TrimSpace(d.ResponseServiceTier), strings.TrimSpace(d.OutboundServiceTier), strings.TrimSpace(d.RequestServiceTier)
	if request == "" {
		request = strings.TrimSpace(d.ServiceTier)
	}
	if tierVersion == serviceTierVersion && strings.ToLower(request) == "ultrafast" {
		return "ultrafast", "request"
	}
	if tier := classify(effective); tier != "" {
		if classify(response) == tier {
			return tier, "response"
		}
		if response == "" && classify(outbound) == tier {
			return tier, "outbound"
		}
		return tier, "effective"
	}
	// Older imports dropped canonical UF. Keep their FAST/STD fallback while retaining the raw field.
	if effective != "" && strings.ToLower(effective) != "ultrafast" {
		return "std", "assumed"
	}
	for _, item := range [][2]string{{response, "response"}, {outbound, "outbound"}, {request, "request"}} {
		if tier := classify(item[0]); tier != "" {
			return tier, item[1]
		}
		if item[0] != "" {
			return "std", "assumed"
		}
	}
	return "std", "assumed"
}

// 请求档位与现有解析结果组成互斥分类；缺失请求档位归入解析后的单一档位。
func queryServiceTierFlow(d RequestDetail, tierVersion int) string {
	tier, _ := queryServiceTier(d, tierVersion)
	request := strings.TrimSpace(d.RequestServiceTier)
	if request == "" {
		request = d.ServiceTier
	}
	if requested := classifyQueryServiceTier(request); requested != "" && requested != tier {
		return requested + "_to_" + tier
	}
	return tier
}

type QueryGroup struct {
	API       string       `json:"api,omitempty"`
	Model     string       `json:"model,omitempty"`
	Source    string       `json:"source,omitempty"`
	AuthIndex string       `json:"auth_index,omitempty"`
	StartMS   int64        `json:"start_ms,omitempty"`
	Metrics   QueryMetrics `json:"metrics"`
}
type QueryCompaction struct {
	Metrics  QueryMetrics     `json:"metrics"`
	Failures map[string]int64 `json:"failures"`
}
type QuerySummary struct {
	Compaction *QueryCompaction        `json:"compaction,omitempty"`
	Classified int64                   `json:"classified,omitempty"`
	Version    int                     `json:"version"`
	Bound      string                  `json:"bound"`
	NowMS      int64                   `json:"now_ms"`
	Totals     QueryMetrics            `json:"totals"`
	Groups     map[string][]QueryGroup `json:"groups"`
}
type queryGroupKey struct {
	module, api, model, source, auth string
	start                            int64
}

func validateQuery(q *QueryRequest) (*time.Location, error) {
	if q.NowMS == 0 {
		q.NowMS = time.Now().UnixMilli()
	}
	if q.NowMS < 0 || q.NowMS > 8640000000000000 || (q.FromMS != nil && *q.FromMS < 0) || (q.ToMS != nil && *q.ToMS > 8640000000000000) || (q.FromMS != nil && q.ToMS != nil && *q.FromMS > *q.ToMS) {
		return nil, ErrQueryInvalid
	}
	if q.Limit == 0 {
		q.Limit = 100
	}
	if q.Limit < 1 || q.Limit > MaxQueryPageSize || len(q.Rules) > 4096 || len(q.Filter.Identities) > 4096 {
		return nil, ErrQueryInvalid
	}
	if q.Filter.Minimum != nil && *q.Filter.Minimum < 0 || q.Filter.Maximum != nil && *q.Filter.Maximum < 0 || q.Filter.Minimum != nil && q.Filter.Maximum != nil && *q.Filter.Minimum > *q.Filter.Maximum {
		return nil, ErrQueryInvalid
	}
	f := q.Filter
	if f.RequestKind != nil && *f.RequestKind != "" && *f.RequestKind != "compaction" && *f.RequestKind != "inference" ||
		f.ClientTransport != nil && *f.ClientTransport != "" && *f.ClientTransport != "http" && *f.ClientTransport != "sse" && *f.ClientTransport != "websocket" ||
		f.UpstreamTransport != nil && *f.UpstreamTransport != coreusage.CanonicalUpstreamTransport(*f.UpstreamTransport) ||
		f.CompactionMode != nil && *f.CompactionMode != "" && *f.CompactionMode != "native" && *f.CompactionMode != "cpa" ||
		f.SummaryModel != nil && len(*f.SummaryModel) > 256 {
		return nil, ErrQueryInvalid
	}
	for _, state := range []string{q.Filter.CacheReadState, q.Filter.CacheWriteState} {
		switch state {
		case "", cachePositive, cacheZero, cacheUnknown:
		default:
			return nil, ErrQueryInvalid
		}
	}
	switch q.Filter.Metric {
	case "", "totalInputTokens", "nonCacheReadInputTokens", "totalOutputTokens", "displayedOutputTokens", "reasoningTokens", "cacheReadTokens", "cacheWriteTokens", "totalTokens":
	default:
		return nil, ErrQueryInvalid
	}
	if q.ServiceTierVersion < 0 || q.ServiceTierVersion > serviceTierVersion {
		return nil, ErrQueryInvalid
	}
	if q.ServiceTierVersion != serviceTierVersion && (q.Filter.Tier == "ultrafast" || q.Filter.TierFlow == "ultrafast") {
		return nil, ErrQueryInvalid
	}
	switch q.Filter.Tier {
	case "", "fast", "std", "ultrafast":
	default:
		return nil, ErrQueryInvalid
	}
	switch q.Filter.TierFlow {
	case "", "fast", "std", "fast_to_std", "std_to_fast", "ultrafast":
	default:
		return nil, ErrQueryInvalid
	}
	for _, rule := range q.Rules {
		if rule.LongThreshold != nil && *rule.LongThreshold <= 0 {
			return nil, ErrQueryInvalid
		}
	}
	for _, module := range q.Modules {
		switch module {
		case "models", "api_models", "credentials", "hours", "days", "minutes", "rates", "status", "health":
		default:
			return nil, ErrQueryInvalid
		}
	}
	if q.Timezone == "" {
		q.Timezone = "UTC"
	}
	loc, err := time.LoadLocation(q.Timezone)
	if err != nil {
		return nil, ErrQueryInvalid
	}
	return loc, nil
}

func queryTimeMatches(q QueryRequest, d RequestDetail) bool {
	ms := d.Timestamp.UnixMilli()
	if q.FromMS != nil && (ms <= 0 || ms < *q.FromMS) {
		return false
	}
	return q.ToMS == nil || ms > 0 && ms <= *q.ToMS
}
func queryFilterMatches(f QueryFilter, api, model string, d RequestDetail, tierVersion int) bool {
	var e coreusage.Execution
	if d.Execution != nil {
		e = *d.Execution
	}
	if f.RequestKind != nil && *f.RequestKind != e.RequestKind || f.ClientTransport != nil && *f.ClientTransport != e.ClientTransport ||
		f.UpstreamTransport != nil && *f.UpstreamTransport != d.UpstreamTransport || f.CompactionMode != nil && *f.CompactionMode != e.CompactionMode ||
		f.SummaryModel != nil && *f.SummaryModel != e.SummaryModel ||
		f.PlanningRequests != nil && (e.PlanningRequests == nil || *e.PlanningRequests != *f.PlanningRequests) ||
		f.InferenceRequests != nil && (e.InferenceRequests == nil || *e.InferenceRequests != *f.InferenceRequests) {
		return false
	}
	if f.Model != nil && *f.Model != model || f.API != nil && *f.API != api || f.AuthIndex != nil && *f.AuthIndex != d.AuthIndex || f.Failed != nil && *f.Failed != d.Failed {
		return false
	}
	if len(f.Identities) > 0 {
		found := false
		for _, id := range f.Identities {
			if id.Source == d.Source && id.AuthIndex == d.AuthIndex {
				found = true
				break
			}
		}
		if !found {
			return false
		}
	}
	if f.Tier != "" {
		tier, _ := queryServiceTier(d, tierVersion)
		if tier != f.Tier {
			return false
		}
	}
	if f.TierFlow != "" && queryServiceTierFlow(d, tierVersion) != f.TierFlow {
		return false
	}
	if f.EffortDefault != nil && d.ReasoningObservation.DefaultEffort() != *f.EffortDefault {
		return false
	}
	if f.Effort != nil && strings.ToLower(strings.TrimSpace(d.ReasoningEffort)) != strings.ToLower(strings.TrimSpace(*f.Effort)) {
		return false
	}
	t := d.Tokens
	if f.Cached != nil && *f.Cached != (t.CacheReadTokens > 0 || t.CacheCreationTokens > 0) {
		return false
	}
	if f.CacheReadState != "" || f.CacheWriteState != "" {
		cache := observedCache(d)
		if f.CacheReadState != "" && f.CacheReadState != cache.readState ||
			f.CacheWriteState != "" && f.CacheWriteState != cache.writeState {
			return false
		}
	}
	var n int64
	switch f.Metric {
	case "totalInputTokens":
		n = t.InputTokens
	case "nonCacheReadInputTokens":
		n = max(t.InputTokens-t.CacheReadTokens, 0)
	case "totalOutputTokens":
		n = t.OutputTokens
	case "displayedOutputTokens":
		output, reasoning, known := performanceOutputTokens(d)
		if !known || !d.reasoningTokensKnown() {
			return f.Minimum == nil && f.Maximum == nil
		}
		n = max(output-reasoning, 0)
	case "reasoningTokens":
		if !d.reasoningTokensKnown() {
			return f.Minimum == nil && f.Maximum == nil
		}
		n = t.ReasoningTokens
	case "cacheReadTokens":
		n = t.CacheReadTokens
	case "cacheWriteTokens":
		n = t.CacheCreationTokens
	case "totalTokens":
		n = t.TotalTokens
	default:
		return true
	}
	return (f.Minimum == nil || float64(n) >= *f.Minimum) && (f.Maximum == nil || float64(n) <= *f.Maximum)
}

// 在锁内只固定桶和长度，分块复制常量大小的只读值；聚合/编码不持统计锁。
// 既有记录不可变，追加或历史导入由内部序号排除，不建立第二份完整快照。
func (s *RequestStatistics) walkQuery(ctx context.Context, q *QueryRequest, visit func(string, string, RequestDetail) error) error {
	return s.walkQueryRows(ctx, q, func(api, model string, _ *modelStats, _ int, detail RequestDetail) error {
		return visit(api, model, detail)
	})
}

func (s *RequestStatistics) walkQueryRows(ctx context.Context, q *QueryRequest, visit func(string, string, *modelStats, int, RequestDetail) error) error {
	type span struct {
		api, model string
		bucket     *modelStats
		length     int
	}
	s.mu.RLock()
	bound := s.queryBoundLocked()
	if q.Bound != "" {
		if err := queryDecode(q.Bound, &bound); err != nil {
			s.mu.RUnlock()
			return err
		}
		if bound.Generation != s.queryGeneration || bound.Evicted != s.retention.evicted || bound.Sequence > s.querySequence {
			s.mu.RUnlock()
			return ErrQueryExpired
		}
	} else {
		q.Bound = queryEncode(bound)
	}
	spans := make([]span, 0)
	for api, a := range s.apis {
		for model, b := range a.Models {
			spans = append(spans, span{api, model, b, len(b.Details)})
		}
	}
	s.mu.RUnlock()
	var block [256]RequestDetail
	for _, p := range spans {
		for offset := 0; offset < p.length; offset += len(block) {
			if err := ctx.Err(); err != nil {
				return err
			}
			s.mu.RLock()
			if bound.Evicted != s.retention.evicted {
				s.mu.RUnlock()
				return ErrQueryExpired
			}
			n := copy(block[:], p.bucket.Details[offset:min(offset+len(block), p.length)])
			s.mu.RUnlock()
			for i, d := range block[:n] {
				if d.querySequence <= bound.Sequence {
					if err := visit(p.api, p.model, p.bucket, offset+i, d); err != nil {
						return err
					}
				}
			}
		}
	}
	return nil
}

func (s *RequestStatistics) QuerySummary(ctx context.Context, q QueryRequest, prices bool) (*QuerySummary, error) {
	loc, err := validateQuery(&q)
	if err != nil {
		return nil, err
	}
	result := &QuerySummary{Version: QueryVersion, NowMS: q.NowMS, Groups: map[string][]QueryGroup{}}
	groups := map[queryGroupKey]*QueryGroup{}
	modules := map[string]bool{}
	for _, m := range q.Modules {
		modules[m] = true
		result.Groups[m] = []QueryGroup{}
	}
	add := func(key queryGroupKey, d RequestDetail, model string) error {
		g := groups[key]
		if g == nil {
			if len(groups) >= 100000 {
				return fmt.Errorf("%w: narrow the query range or modules", ErrQueryInvalid)
			}
			g = &QueryGroup{API: key.api, Model: key.model, Source: key.source, AuthIndex: key.auth, StartMS: key.start}
			groups[key] = g
		}
		g.Metrics.add(d, model, q.Rules[model], prices, q.ServiceTierVersion)
		return nil
	}
	err = s.walkQuery(ctx, &q, func(api, model string, d RequestDetail) error {
		ms := d.Timestamp.UnixMilli()
		// 健康网格始终使用完整会话的最近七天，不受概览的独立时间选择影响。
		if modules["health"] && ms > 0 && ms <= q.NowMS {
			idx := int64(671) - (q.NowMS-ms)/900000
			if idx >= 0 {
				if err := add(queryGroupKey{module: "health", start: q.NowMS - 672*900000 + idx*900000}, d, model); err != nil {
					return err
				}
			}
		}
		if !queryTimeMatches(q, d) || !queryFilterMatches(q.Filter, api, model, d, q.ServiceTierVersion) {
			return nil
		}
		result.Totals.add(d, model, q.Rules[model], prices, q.ServiceTierVersion)
		if d.Execution != nil {
			result.Classified++
			if d.Execution.RequestKind == "compaction" {
				if result.Compaction == nil {
					result.Compaction = &QueryCompaction{Failures: map[string]int64{}}
				}
				c := result.Compaction
				c.Metrics.add(d, model, q.Rules[model], prices, q.ServiceTierVersion)
				if d.Failed {
					reason := d.FailureReason
					if reason == "" {
						reason = "unknown"
					}
					if _, exists := c.Failures[reason]; !exists && len(c.Failures) >= 128 {
						reason = "other"
					}
					c.Failures[reason]++
				}
			}
		}
		keys := make([]queryGroupKey, 0, 8)
		if modules["models"] {
			keys = append(keys, queryGroupKey{module: "models", model: model})
		}
		if modules["api_models"] {
			keys = append(keys, queryGroupKey{module: "api_models", api: api, model: model})
		}
		if modules["credentials"] {
			keys = append(keys, queryGroupKey{module: "credentials", source: d.Source, auth: d.AuthIndex})
		}
		if ms > 0 {
			t := d.Timestamp.In(loc)
			if modules["days"] {
				keys = append(keys, queryGroupKey{module: "days", model: model, start: time.Date(t.Year(), t.Month(), t.Day(), 0, 0, 0, 0, loc).UnixMilli()})
			}
			hourFrom := q.NowMS - 24*3600000
			if q.HourFromMS != nil {
				hourFrom = *q.HourFromMS
			}
			if modules["hours"] && ms >= hourFrom {
				keys = append(keys, queryGroupKey{module: "hours", model: model, start: time.Date(t.Year(), t.Month(), t.Day(), t.Hour(), 0, 0, 0, loc).UnixMilli()})
			}
			if modules["minutes"] && ms >= q.NowMS-3600000 && ms <= q.NowMS {
				idx := min((ms-(q.NowMS-3600000))/60000, 59)
				keys = append(keys, queryGroupKey{module: "minutes", start: q.NowMS - 3600000 + idx*60000})
			}
			if modules["rates"] && ms >= q.NowMS-1800000 && ms <= q.NowMS {
				keys = append(keys, queryGroupKey{module: "rates"})
			}
			if modules["status"] && ms <= q.NowMS {
				idx := int64(19) - (q.NowMS-ms)/600000
				if idx >= 0 {
					keys = append(keys, queryGroupKey{module: "status", source: d.Source, auth: d.AuthIndex, start: q.NowMS - 12000000 + idx*600000})
				}
			}
		}
		for _, key := range keys {
			if err := add(key, d, model); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	result.Bound = q.Bound
	result.Totals.finish()
	if result.Compaction != nil {
		result.Compaction.Metrics.finish()
	}
	for key, g := range groups {
		g.Metrics.finish()
		result.Groups[key.module] = append(result.Groups[key.module], *g)
	}
	for module := range result.Groups {
		sort.Slice(result.Groups[module], func(i, j int) bool {
			a, b := result.Groups[module][i], result.Groups[module][j]
			if a.StartMS != b.StartMS {
				return a.StartMS < b.StartMS
			}
			if a.API != b.API {
				return a.API < b.API
			}
			if a.Model != b.Model {
				return a.Model < b.Model
			}
			if a.Source != b.Source {
				return a.Source < b.Source
			}
			return a.AuthIndex < b.AuthIndex
		})
	}
	return result, nil
}

type QueryItem struct {
	ID     string        `json:"id"`
	API    string        `json:"api"`
	Model  string        `json:"model"`
	Detail RequestDetail `json:"detail"`
}

func (item *QueryItem) prepareForResponse(tierVersion int) {
	item.ID = strconv.FormatUint(item.Detail.querySequence, 10)
	// 旧 Panel 遇到未知 effective 会停止解析。沿用旧 Core 省略 UF 的明细形状，让它继续按原始证据归档。
	if tierVersion < serviceTierVersion && item.Detail.EffectiveServiceTier == "ultrafast" {
		item.Detail.EffectiveServiceTier = ""
	}
}

type QueryOptions struct {
	Models           []string        `json:"models"`
	APIs             []string        `json:"apis"`
	Identities       []QueryIdentity `json:"identities"`
	AuthIndices      []string        `json:"auth_indices"`
	Efforts          []string        `json:"efforts"`
	HasDefaultEffort bool            `json:"has_default_effort,omitempty"`
	Metrics          QueryMetrics    `json:"metrics"`
}
type QueryDetails struct {
	Version    int           `json:"version"`
	Bound      string        `json:"bound"`
	Items      []QueryItem   `json:"items"`
	Total      int64         `json:"total"`
	NextCursor string        `json:"next_cursor,omitempty"`
	Metrics    QueryMetrics  `json:"metrics"`
	Options    *QueryOptions `json:"options,omitempty"`
}
type queryHeap []QueryItem

func (h queryHeap) Len() int { return len(h) }
func queryItemBefore(a, b QueryItem) bool {
	am, bm := a.Detail.Timestamp.UnixMilli(), b.Detail.Timestamp.UnixMilli()
	if am != bm {
		return am > bm
	}
	return a.Detail.querySequence > b.Detail.querySequence
}
func (h queryHeap) Less(i, j int) bool { return queryItemBefore(h[j], h[i]) }
func (h queryHeap) Swap(i, j int)      { h[i], h[j] = h[j], h[i] }
func (h *queryHeap) Push(v any)        { *h = append(*h, v.(QueryItem)) }
func (h *queryHeap) Pop() any          { n := len(*h); v := (*h)[n-1]; *h = (*h)[:n-1]; return v }

func queryFilterID(q QueryRequest) string {
	fingerprint := sha256.Sum256([]byte(queryEncode(struct {
		From, To           *int64
		Filter             QueryFilter
		ServiceTierVersion int `json:",omitempty"`
	}{q.FromMS, q.ToMS, q.Filter, q.ServiceTierVersion})))
	return hex.EncodeToString(fingerprint[:])
}

func (s *RequestStatistics) QueryDetails(ctx context.Context, q QueryRequest) (*QueryDetails, error) {
	if _, err := validateQuery(&q); err != nil {
		return nil, err
	}
	filterID := queryFilterID(q)
	var cursor queryCursor
	if q.Cursor != "" {
		if err := queryDecode(q.Cursor, &cursor); err != nil {
			return nil, err
		}
		if cursor.Bound != q.Bound || cursor.Filter != filterID {
			return nil, ErrQueryInvalid
		}
	}
	r := &QueryDetails{Version: QueryVersion, Items: []QueryItem{}}
	models, apis, auths, efforts := map[string]bool{}, map[string]bool{}, map[string]bool{}, map[string]bool{}
	identities := map[QueryIdentity]bool{}
	if q.IncludeOptions {
		r.Options = &QueryOptions{Models: []string{}, APIs: []string{}, Identities: []QueryIdentity{}, AuthIndices: []string{}, Efforts: []string{}}
	}
	h := &queryHeap{}
	err := s.walkQuery(ctx, &q, func(api, model string, d RequestDetail) error {
		if !queryTimeMatches(q, d) {
			return nil
		}
		if r.Options != nil {
			models[model] = true
			apis[api] = true
			auths[d.AuthIndex] = true
			if d.ReasoningObservation.DefaultEffort() {
				r.Options.HasDefaultEffort = true
			} else {
				efforts[strings.TrimSpace(d.ReasoningEffort)] = true
			}
			identities[QueryIdentity{d.Source, d.AuthIndex}] = true
			r.Options.Metrics.add(d, model, QueryPriceRule{}, false, q.ServiceTierVersion)
		}
		if !queryFilterMatches(q.Filter, api, model, d, q.ServiceTierVersion) {
			return nil
		}
		r.Total++
		r.Metrics.add(d, model, QueryPriceRule{}, false, q.ServiceTierVersion)
		if q.Cursor != "" {
			ms := d.Timestamp.UnixMilli()
			if ms > cursor.Timestamp || ms == cursor.Timestamp && d.querySequence >= cursor.Sequence {
				return nil
			}
		}
		item := QueryItem{API: api, Model: model, Detail: d}
		if h.Len() < q.Limit+1 {
			heap.Push(h, item)
		} else if queryItemBefore(item, (*h)[0]) {
			(*h)[0] = item
			heap.Fix(h, 0)
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	r.Bound = q.Bound
	r.Items = []QueryItem(*h)
	sort.Slice(r.Items, func(i, j int) bool { return queryItemBefore(r.Items[i], r.Items[j]) })
	if len(r.Items) > q.Limit {
		r.Items = r.Items[:q.Limit]
		last := r.Items[len(r.Items)-1]
		r.NextCursor = queryEncode(queryCursor{q.Bound, filterID, last.Detail.Timestamp.UnixMilli(), last.Detail.querySequence})
	}
	for i := range r.Items {
		r.Items[i].Detail = cloneRequestDetail(r.Items[i].Detail)
		r.Items[i].prepareForResponse(q.ServiceTierVersion)
	}
	if r.Options != nil {
		for v := range models {
			r.Options.Models = append(r.Options.Models, v)
		}
		sort.Strings(r.Options.Models)
		for v := range apis {
			r.Options.APIs = append(r.Options.APIs, v)
		}
		sort.Strings(r.Options.APIs)
		for v := range auths {
			r.Options.AuthIndices = append(r.Options.AuthIndices, v)
		}
		sort.Strings(r.Options.AuthIndices)
		for v := range efforts {
			r.Options.Efforts = append(r.Options.Efforts, v)
		}
		sort.Strings(r.Options.Efforts)
		for v := range identities {
			r.Options.Identities = append(r.Options.Identities, v)
		}
		sort.Slice(r.Options.Identities, func(i, j int) bool {
			a, b := r.Options.Identities[i], r.Options.Identities[j]
			if a.Source != b.Source {
				return a.Source < b.Source
			}
			return a.AuthIndex < b.AuthIndex
		})
	}
	return r, nil
}
