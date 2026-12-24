package diagnostics

import (
	"bytes"
	"compress/gzip"
	"encoding/json"
	"io"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/MoeForge/moego/ojson"
	"github.com/klauspost/compress/zstd"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/usage"
)

const MaxResponseFrame = 2 << 20

type Attempt struct {
	Number               int                     `json:"number"`
	DecisionID           string                  `json:"decision_id,omitempty"`
	ExecutionID          string                  `json:"execution_id"`
	Provider             string                  `json:"provider"`
	PluginID             string                  `json:"plugin_id,omitempty"`
	Protocol             string                  `json:"protocol,omitempty"`
	Model                string                  `json:"model"`
	AuthIndex            string                  `json:"auth_index,omitempty"`
	AuthType             string                  `json:"auth_type,omitempty"`
	Transport            string                  `json:"transport"`
	Endpoint             string                  `json:"endpoint"`
	RouteScope           string                  `json:"route_scope,omitempty"`
	CacheReferences      []CacheRouteReference   `json:"cache_references,omitempty"`
	CacheWriteByTTL      map[string]int64        `json:"cache_write_by_ttl,omitempty"`
	CacheControl         *CacheControl           `json:"cache_control,omitempty"`
	PreviousResponse     string                  `json:"previous_response_digest,omitempty"`
	PreviousSource       string                  `json:"previous_source,omitempty"`
	ResponseIDs          []string                `json:"response_ids,omitempty"`
	SessionHeaderHash    string                  `json:"session_header_hash,omitempty"`
	StartedAt            time.Time               `json:"started_at"`
	Status               int                     `json:"status,omitempty"`
	Outcome              string                  `json:"outcome"`
	Input                *Payload                `json:"input,omitempty"`
	Request              Payload                 `json:"request"`
	ResponseID           string                  `json:"response_id,omitempty"`
	ResponseModel        string                  `json:"response_model,omitempty"`
	ResponseStatus       string                  `json:"response_status,omitempty"`
	ObservationState     string                  `json:"observation_state"`
	ComparisonIDSent     string                  `json:"comparison_id_sent"`
	DiagnosticReturned   bool                    `json:"diagnostic_returned"`
	Diagnostic           *Diagnostic             `json:"diagnostic,omitempty"`
	InputTokens          *int64                  `json:"input_tokens,omitempty"`
	CacheObservation     *usage.CacheObservation `json:"cache_observation,omitempty"`
	InputTransformations int                     `json:"input_transformations,omitempty"`
	ResponseTruncated    bool                    `json:"response_truncated"`
}
type Diagnostic struct {
	Type                     string `json:"type"`
	Reason                   string `json:"reason,omitempty"`
	CacheMissedTokens        *int64 `json:"cache_missed_tokens,omitempty"`
	ComparisonReusableTokens *int64 `json:"comparison_reusable_tokens,omitempty"`
}

func (a Attempt) hasOfficialCacheLoss() bool {
	d := a.Diagnostic
	if !a.DiagnosticReturned || d == nil || d.Type == "comparison_response_not_found" || d.Type == "unavailable" {
		return false
	}
	return d.Type == "cache_miss" || d.CacheMissedTokens != nil && *d.CacheMissedTokens > 0
}

type Execution struct {
	PluginID                                 string
	Input                                    *Payload
	Ref                                      *Ref
	ID, Provider, Model, AuthIndex, AuthType string
}

var cacheTTLs = [4]string{"5m", "30m", "1h", "12h"}

type attemptState struct {
	initialized          bool
	provider             string
	requestReason        string
	status               int
	outcome              string
	observationState     string
	responseID           string
	responseIDs          []string
	responseModel        string
	responseStatus       string
	cacheWriteByTTL      [4]int64
	cacheWriteByTTLSet   [4]bool
	cacheObservation     *usage.CacheObservation
	diagnosticReturned   bool
	diagnostic           *Diagnostic
	inputTokens          *int64
	inputTransformations int
	responseTruncated    bool
}

func (s *attemptState) syncFromAttempt(v *Attempt) {
	s.initialized = true
	s.provider = v.Provider
	s.requestReason = v.Request.Reason
	s.status = v.Status
	s.outcome = v.Outcome
	s.observationState = v.ObservationState
	s.responseID = v.ResponseID
	s.responseIDs = slices.Clone(v.ResponseIDs)
	s.responseModel = v.ResponseModel
	s.responseStatus = v.ResponseStatus
	s.cacheWriteByTTL = [4]int64{}
	s.cacheWriteByTTLSet = [4]bool{}
	for i, ttl := range cacheTTLs {
		if val, ok := v.CacheWriteByTTL[ttl]; ok {
			s.cacheWriteByTTL[i] = val
			s.cacheWriteByTTLSet[i] = true
		}
	}
	s.cacheObservation = v.CacheObservation.Clone()
	s.diagnosticReturned = v.DiagnosticReturned
	s.diagnostic = cloneDiagnostic(v.Diagnostic)
	s.inputTokens = usage.CloneInt64Ptr(v.InputTokens)
	s.inputTransformations = v.InputTransformations
	s.responseTruncated = v.ResponseTruncated
}

func int64PtrEqual(a, b *int64) bool {
	if a == nil || b == nil {
		return a == b
	}
	return *a == *b
}

func cacheTokenObservationEqual(a, b usage.CacheTokenObservation) bool {
	return a.State == b.State && a.Source == b.Source && int64PtrEqual(a.Value, b.Value)
}

func cacheObservationsEqual(a, b *usage.CacheObservation) bool {
	if a == nil || b == nil {
		return a == b
	}
	return a.Version == b.Version &&
		cacheTokenObservationEqual(a.Read, b.Read) &&
		cacheTokenObservationEqual(a.Write, b.Write)
}

func diagnosticsEqual(a, b *Diagnostic) bool {
	if a == nil || b == nil {
		return a == b
	}
	return a.Type == b.Type &&
		a.Reason == b.Reason &&
		int64PtrEqual(a.CacheMissedTokens, b.CacheMissedTokens) &&
		int64PtrEqual(a.ComparisonReusableTokens, b.ComparisonReusableTokens)
}

func cloneDiagnostic(d *Diagnostic) *Diagnostic {
	if d == nil {
		return nil
	}
	out := *d
	out.CacheMissedTokens = usage.CloneInt64Ptr(d.CacheMissedTokens)
	out.ComparisonReusableTokens = usage.CloneInt64Ptr(d.ComparisonReusableTokens)
	return &out
}

type AttemptRef struct {
	mu                 sync.Mutex
	ref                *Ref
	number             int
	provider           string
	protocol           string
	plugin             bool
	pluginInput        *int64
	observeUsage       func(*usage.CacheObservation)
	reasoningState     string
	reasoningCount     int64
	reasoningTruncated bool
	state              attemptState
}

// WithUsageObserver shares wire parsing with the execution's metering, even
// when the bounded diagnostic store did not retain this attempt.
func (a *AttemptRef) WithUsageObserver(provider string, observe func(*usage.CacheObservation)) *AttemptRef {
	if a == nil {
		a = &AttemptRef{}
	}
	a.mu.Lock()
	a.provider = provider
	a.observeUsage = observe
	a.mu.Unlock()
	return a
}

func (e *Execution) Begin(transport, endpoint string, payload []byte, headers http.Header) *AttemptRef {
	if e == nil || e.Ref == nil {
		return nil
	}
	a := Attempt{ExecutionID: e.ID, Provider: bounded(e.Provider), Model: bounded(e.Model), AuthIndex: bounded(e.AuthIndex), AuthType: bounded(e.AuthType), Transport: transport, Endpoint: endpoint, Outcome: "started", ObservationState: "not_observed", ComparisonIDSent: "unknown"}
	if strings.Contains(endpoint, "://") {
		a.Endpoint = EndpointKind(endpoint)
		if u, err := url.Parse(endpoint); err == nil {
			a.Protocol = inferenceProtocol(u.Path)
		}
	}
	a.PluginID = safeToken(e.PluginID)
	if e.PluginID != "" && a.Protocol == "" {
		// Qoder 的自定义 Chat 地址允许任意路径，只认插件写入的请求标识。
		if e.Provider != "qoder" || len(payload) > MaxPayloadBytes ||
			ojson.GetBytesNoCopy(payload, "metadata.context.client_type").Str != "cpa-qoder-direct" ||
			!ojson.GetBytesNoCopy(payload, "messages").IsArray() {
			return nil
		}
		a.Protocol = "chat_completions"
	}
	a.Request = Snapshot(payload)
	if a.PluginID != "" && a.Request.Known {
		if model := safeToken(a.Request.Fields["model"].Value); model != "" {
			a.Model = model
		}
	}
	a.DecisionID = e.Ref.decisionID
	a.Input = e.Input
	a.captureCacheRoute(payload, headers)
	ref := &AttemptRef{ref: e.Ref, provider: a.Provider, protocol: a.Protocol, plugin: a.PluginID != ""}
	ref.state.syncFromAttempt(&a)
	retained := e.Ref.update(func(t *Trace) bool {
		if len(t.Attempts) >= MaxAttempts {
			if t.Truncated {
				return false
			}
			t.Truncated = true
			return true
		}
		a.scopeCacheRoute(t, endpoint)
		a.Number = len(t.Attempts) + 1
		a.StartedAt = e.Ref.store.now()
		ref.number = a.Number
		t.Attempts = append(t.Attempts, a)
		return true
	})
	if !retained || ref.number == 0 {
		return nil
	}
	return ref
}
func (e *Execution) BeginHTTP(req *http.Request) *AttemptRef {
	if e == nil || e.Ref == nil || req == nil {
		return nil
	}
	if e.PluginID != "" && (req.Method != http.MethodPost || req.URL == nil ||
		(e.Provider != "qoder" && inferenceProtocol(req.URL.Path) == "")) {
		return nil
	}
	var body []byte
	reason := "body_unavailable"
	if req.GetBody != nil {
		if reader, err := req.GetBody(); err == nil {
			body, reason = readRequestBody(reader, req.Header.Get("Content-Encoding"))
			_ = reader.Close()
		}
	}
	endpoint := ""
	if req.URL != nil {
		endpoint = req.URL.String()
	}
	a := e.Begin("http", endpoint, body, req.Header)
	if a != nil && reason != "" {
		a.mu.Lock()
		if !a.state.initialized || a.state.requestReason != reason {
			var postState attemptState
			retained := a.update(func(v *Attempt) bool {
				if v.Request.Reason == reason {
					postState.syncFromAttempt(v)
					return false
				}
				v.Request.Reason = reason
				postState.syncFromAttempt(v)
				return true
			})
			if retained {
				a.state = postState
			}
		}
		a.mu.Unlock()
	}
	return a
}

func readRequestBody(body io.Reader, encoding string) ([]byte, string) {
	reader := body
	switch strings.ToLower(strings.TrimSpace(encoding)) {
	case "", "identity":
	case "gzip":
		r, err := gzip.NewReader(body)
		if err != nil {
			return nil, "decode_error"
		}
		defer r.Close()
		reader = r
	case "zstd":
		r, err := zstd.NewReader(body, zstd.WithDecoderConcurrency(1), zstd.WithDecoderMaxMemory(64<<20))
		if err != nil {
			return nil, "decode_error"
		}
		defer r.Close()
		reader = r
	default:
		return nil, "unsupported_encoding"
	}
	b, err := io.ReadAll(io.LimitReader(reader, MaxPayloadBytes+1))
	if err != nil {
		return nil, "decode_error"
	}
	return b, ""
}
func (a *AttemptRef) update(fn func(*Attempt) bool) bool {
	if a == nil || a.ref == nil {
		return false
	}
	found := false
	retained := a.ref.update(func(t *Trace) bool {
		if a.number > 0 && a.number <= len(t.Attempts) {
			found = true
			return fn(&t.Attempts[a.number-1])
		}
		return false
	})
	return found && retained
}

// RecordUsage backfills finalized usage on the retained send that supplied it.
func (a *AttemptRef) RecordUsage(detail usage.Detail) {
	if a == nil || (detail.InputTokens <= 0 && detail.CacheObservation == nil) {
		return
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.state.initialized {
		nextInput := a.state.inputTokens
		if detail.InputTokens > 0 {
			nextInput = usage.Int64Ptr(detail.InputTokens)
		}
		nextObs := usage.MergeCacheObservations(detail.CacheObservation.Clone(), a.state.cacheObservation)
		if int64PtrEqual(a.state.inputTokens, nextInput) && cacheObservationsEqual(a.state.cacheObservation, nextObs) {
			return
		}
	}
	var postState attemptState
	retained := a.update(func(v *Attempt) bool {
		changed := false
		if detail.InputTokens > 0 && (v.InputTokens == nil || *v.InputTokens != detail.InputTokens) {
			v.InputTokens = usage.Int64Ptr(detail.InputTokens)
			changed = true
		}
		nextObs := usage.MergeCacheObservations(detail.CacheObservation.Clone(), v.CacheObservation)
		if !cacheObservationsEqual(v.CacheObservation, nextObs) {
			v.CacheObservation = nextObs.Clone()
			changed = true
		}
		postState.syncFromAttempt(v)
		return changed
	})
	if retained {
		a.state = postState
	}
}

func (a *AttemptRef) Status(status int, failed bool) {
	if a == nil {
		return
	}
	outcome := "response_received"
	if failed {
		outcome = "transport_error"
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.state.initialized && a.state.status == status && a.state.outcome == outcome {
		return
	}
	var postState attemptState
	retained := a.update(func(v *Attempt) bool {
		if v.Status == status && v.Outcome == outcome {
			postState.syncFromAttempt(v)
			return false
		}
		v.Status = status
		v.Outcome = outcome
		postState.syncFromAttempt(v)
		return true
	})
	if retained {
		a.state = postState
	}
}

func (a *AttemptRef) End(outcome string) {
	if a == nil {
		return
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.state.initialized && a.state.outcome == outcome {
		return
	}
	var postState attemptState
	retained := a.update(func(v *Attempt) bool {
		if v.Outcome == outcome {
			postState.syncFromAttempt(v)
			return false
		}
		v.Outcome = outcome
		postState.syncFromAttempt(v)
		return true
	})
	if retained {
		a.state = postState
	}
}

func (a *AttemptRef) Truncate() {
	if a == nil {
		return
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	a.reasoningTruncated = true
	if a.state.initialized && a.state.responseTruncated {
		return
	}
	var postState attemptState
	retained := a.update(func(v *Attempt) bool {
		if v.ResponseTruncated {
			postState.syncFromAttempt(v)
			return false
		}
		v.ResponseTruncated = true
		postState.syncFromAttempt(v)
		return true
	})
	if retained {
		a.state = postState
	}
}

// Read only the original usage object. Translators can synthesize a zero
// counter, and reasoning text alone doesn't establish a token count.
func (a *AttemptRef) observeReasoningLocked(node ojson.Result, paths ...string) {
	for _, path := range paths {
		v := node.Get(path)
		if !v.Exists() {
			continue
		}
		if n := numberPointer(v); n != nil {
			a.reasoningState, a.reasoningCount = "present", *n
		} else {
			a.reasoningState = "invalid"
		}
		return
	}
	// A partial stream update must not erase a previously reported counter.
	if a.reasoningState == "" {
		a.reasoningState = "absent"
	}
}

// ReasoningTokensState reconciles this attempt's wire evidence with the
// existing provider-specific accounting, without changing its counters.
func (a *AttemptRef) ReasoningTokensState(recorded int64) string {
	if a == nil {
		return ""
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.reasoningTruncated {
		return ""
	}
	if a.reasoningState == "present" && a.reasoningCount == recorded {
		return "present"
	}
	if recorded != 0 {
		return ""
	}
	if a.reasoningState == "present" {
		return "invalid"
	}
	return a.reasoningState
}

func (a *AttemptRef) Observe(data []byte) {
	if a == nil {
		return
	}
	data = bytes.TrimSpace(data)
	data = bytes.TrimSpace(bytes.TrimPrefix(data, []byte("data:")))
	if len(data) > MaxResponseFrame {
		a.Truncate()
		return
	}
	if !json.Valid(data) {
		return
	}
	root := ojson.ParseBytes(data)
	// COSY 可用一层 JSON 字符串封装实际响应，禁止递归解包。
	if a.protocol == "qoder_cosy" {
		if nested := root.Get("body"); nested.Type == ojson.String && json.Valid([]byte(nested.Str)) {
			root = ojson.Parse(nested.Str)
		}
	}
	eventType := root.Get("type").String()
	if r := root.Get("response"); r.IsObject() {
		root = r
	}
	if message := root.Get("message"); eventType == "message_start" && message.IsObject() {
		root = message
	}
	if interaction := root.Get("interaction"); interaction.IsObject() {
		root = interaction
	}
	usageNode := root.Get("usage")
	if a.plugin && !usageNode.IsObject() && root.Get("raw_usage").IsObject() {
		usageNode = root.Get("raw_usage")
	}
	gemini := root.Get("usageMetadata")
	if !gemini.Exists() {
		gemini = root.Get("usage_metadata")
	}
	diagnostic := root.Get("prompt_cache_diagnostics")
	object := root.Get("object").String()
	responseObject := object == "response" || object == "chat.completion" || object == "chat.completion.chunk"
	responseEvent := eventType == "response.created" || eventType == "response.completed" ||
		eventType == "response.done" || eventType == "response.incomplete" || eventType == "response.failed" ||
		eventType == "message" || eventType == "message_start" || eventType == "message_stop"
	if !usageNode.IsObject() && !gemini.IsObject() && !diagnostic.IsObject() && !responseObject && !responseEvent {
		return
	}
	a.mu.Lock()
	provider := a.provider
	observeUsage := a.observeUsage
	hasRef := a.ref != nil
	claude := provider == "claude" || strings.HasPrefix(eventType, "message_")
	if a.plugin {
		// 同一插件可在多种协议间切换。原生执行器的用量观察仍沿用原有解析规则。
		claude = a.protocol == "messages"
	}
	interaction := strings.Contains(eventType, "interaction.") || ojson.GetBytesNoCopy(data, "interaction").IsObject()
	switch {
	case gemini.IsObject():
		a.observeReasoningLocked(gemini, "thoughtsTokenCount", "thoughts_token_count")
	case usageNode.IsObject() && eventType != "response.created" && eventType != "message_start":
		switch {
		case claude:
			a.observeReasoningLocked(usageNode, "output_tokens_details.thinking_tokens", "output_tokens_details.reasoning_tokens", "thinking_tokens")
		case interaction:
			a.observeReasoningLocked(usageNode, "reasoning_tokens", "thoughtsTokenCount", "total_thought_tokens")
		default:
			a.observeReasoningLocked(usageNode, "completion_tokens_details.reasoning_tokens", "output_tokens_details.reasoning_tokens", "reasoning_tokens")
		}
	case a.reasoningState == "" && (eventType == "response.completed" || eventType == "response.done" ||
		eventType == "message_stop" || eventType == "message" || object == "chat.completion" ||
		(object == "chat.completion.chunk" && root.Get("choices.0.finish_reason").Str != "") ||
		(eventType == "" && object == "response")):
		a.reasoningState = "absent"
	}
	a.mu.Unlock()
	var observation *usage.CacheObservation
	switch {
	case gemini.IsObject():
		observation = usage.ObserveGeminiCache(gemini)
	case claude:
		observation = usage.ObserveClaudeCache(usageNode)
	case interaction:
		observation = usage.ObserveInteractionsCache(usageNode)
	case a.plugin:
		observation = usage.ObserveCacheTokens(usageNode,
			[]string{"prompt_tokens_details.cached_tokens", "input_tokens_details.cached_tokens", "prompt_tokens_details.cache_read_tokens", "input_tokens_details.cache_read_tokens", "cache_read_input_tokens", "cached_tokens"},
			[]string{"prompt_tokens_details.cache_creation_tokens", "input_tokens_details.cache_creation_tokens", "prompt_tokens_details.cache_write_tokens", "input_tokens_details.cache_write_tokens", "cache_creation_input_tokens", "cache_creation_tokens"})
	default:
		observation = usage.ObserveOpenAICache(usageNode)
	}
	if observeUsage != nil && observation != nil &&
		(observation.Read.State != "absent" || observation.Write.State != "absent") {
		observeUsage(observation)
	}
	if !hasRef {
		return
	}
	terminalObs := gemini.IsObject() || eventType == "message" || eventType == "response.completed" ||
		eventType == "response.incomplete" || eventType == "response.failed" || eventType == "response.done" ||
		eventType == "" && (object == "response" || object == "chat.completion")
	id := safeToken(root.Get("id").String())
	if id == "" && gemini.IsObject() {
		id = safeToken(root.Get("responseId").String())
	}
	model := safeToken(root.Get("model").String())
	status := safeToken(root.Get("status").String())
	var ttlCounts [4]int64
	var ttlSet [4]bool
	if claude {
		for i, ttl := range cacheTTLs {
			if count := numberPointer(usageNode.Get("cache_creation.ephemeral_" + ttl + "_input_tokens")); count != nil {
				ttlCounts[i] = *count
				ttlSet[i] = true
			}
		}
	}
	var diag *Diagnostic
	if diagnostic.IsObject() {
		diag = &Diagnostic{
			Type:                     safeToken(diagnostic.Get("type").String()),
			Reason:                   safeToken(diagnostic.Get("reason").String()),
			CacheMissedTokens:        numberPointer(diagnostic.Get("cache_missed_tokens")),
			ComparisonReusableTokens: numberPointer(diagnostic.Get("comparison_reusable_tokens")),
		}
	}
	var transformsCount int
	hasTransforms := false
	if transforms := root.Get("input_transformations"); transforms.IsArray() {
		hasTransforms = true
		transformsCount = len(transforms.Array())
	}

	a.mu.Lock()
	defer a.mu.Unlock()
	input := a.state.inputTokens
	if a.plugin {
		input = a.pluginInputTokens(usageNode, gemini, observation, claude)
	}
	if a.state.initialized {
		nextObsState := a.state.observationState
		if nextObsState != "observed" {
			nextObsState = "partial"
		}
		if terminalObs {
			nextObsState = "observed"
		}
		nextRespID := a.state.responseID
		nextRespTruncated := a.state.responseTruncated
		appendID := false
		if id != "" {
			nextRespID = id
			if !slices.Contains(a.state.responseIDs, id) {
				if len(a.state.responseIDs) < 4 {
					appendID = true
				} else {
					nextRespTruncated = true
				}
			}
		}
		nextModel := a.state.responseModel
		if model != "" {
			nextModel = model
		}
		nextStatus := a.state.responseStatus
		if status != "" {
			nextStatus = status
		}
		// Claude supplies the ID in message_start. A consumed partial stream
		// cannot serve as a predecessor until its message_stop is observed.
		if (a.protocol == "messages" || a.protocol == "" && a.state.provider == "claude") && eventType == "message_stop" && nextRespID != "" {
			nextObsState = "observed"
			nextStatus = "completed"
		}
		ttlChanged := false
		for i := range cacheTTLs {
			if ttlSet[i] && (!a.state.cacheWriteByTTLSet[i] || a.state.cacheWriteByTTL[i] != ttlCounts[i]) {
				ttlChanged = true
				break
			}
		}
		nextCacheObs := usage.MergeCacheObservations(a.state.cacheObservation, observation)
		cacheObsChanged := !cacheObservationsEqual(a.state.cacheObservation, nextCacheObs)
		nextDiagReturned := a.state.diagnosticReturned
		nextDiag := a.state.diagnostic
		if diag != nil {
			nextDiagReturned = true
			nextDiag = diag
		}
		diagChanged := nextDiagReturned != a.state.diagnosticReturned || !diagnosticsEqual(a.state.diagnostic, nextDiag)
		nextTransforms := a.state.inputTransformations
		if hasTransforms {
			nextTransforms = transformsCount
		}
		if nextObsState == a.state.observationState &&
			int64PtrEqual(input, a.state.inputTokens) &&
			nextRespID == a.state.responseID &&
			!appendID &&
			nextRespTruncated == a.state.responseTruncated &&
			nextModel == a.state.responseModel &&
			nextStatus == a.state.responseStatus &&
			!ttlChanged &&
			!cacheObsChanged &&
			!diagChanged &&
			nextTransforms == a.state.inputTransformations {
			return
		}
	}

	var postState attemptState
	retained := a.update(func(v *Attempt) bool {
		nextObsState := v.ObservationState
		if nextObsState != "observed" {
			nextObsState = "partial"
		}
		if terminalObs {
			nextObsState = "observed"
		}
		nextRespID := v.ResponseID
		nextRespTruncated := v.ResponseTruncated
		appendID := false
		if id != "" {
			nextRespID = id
			if !slices.Contains(v.ResponseIDs, id) {
				if len(v.ResponseIDs) < 4 {
					appendID = true
				} else {
					nextRespTruncated = true
				}
			}
		}
		nextModel := v.ResponseModel
		if model != "" {
			nextModel = model
		}
		nextStatus := v.ResponseStatus
		if status != "" {
			nextStatus = status
		}
		// Claude supplies the ID in message_start. A consumed partial stream
		// cannot serve as a predecessor until its message_stop is observed.
		if v.isMessages() && eventType == "message_stop" && nextRespID != "" {
			nextObsState = "observed"
			nextStatus = "completed"
		}
		ttlChanged := false
		for i, ttl := range cacheTTLs {
			if ttlSet[i] {
				if cur, ok := v.CacheWriteByTTL[ttl]; !ok || cur != ttlCounts[i] {
					ttlChanged = true
					break
				}
			}
		}
		nextCacheObs := usage.MergeCacheObservations(v.CacheObservation, observation)
		cacheObsChanged := !cacheObservationsEqual(v.CacheObservation, nextCacheObs)
		nextDiagReturned := v.DiagnosticReturned
		nextDiag := v.Diagnostic
		if diag != nil {
			nextDiagReturned = true
			nextDiag = diag
		}
		diagChanged := nextDiagReturned != v.DiagnosticReturned || !diagnosticsEqual(v.Diagnostic, nextDiag)
		nextTransforms := v.InputTransformations
		if hasTransforms {
			nextTransforms = transformsCount
		}
		changed := nextObsState != v.ObservationState ||
			!int64PtrEqual(input, v.InputTokens) ||
			nextRespID != v.ResponseID ||
			appendID ||
			nextRespTruncated != v.ResponseTruncated ||
			nextModel != v.ResponseModel ||
			nextStatus != v.ResponseStatus ||
			ttlChanged ||
			cacheObsChanged ||
			diagChanged ||
			nextTransforms != v.InputTransformations
		if !changed {
			postState.syncFromAttempt(v)
			return false
		}
		v.ObservationState = nextObsState
		v.InputTokens = input
		v.ResponseID = nextRespID
		if appendID {
			v.ResponseIDs = append(v.ResponseIDs, id)
		}
		v.ResponseTruncated = nextRespTruncated
		v.ResponseModel = nextModel
		v.ResponseStatus = nextStatus
		if ttlChanged {
			if v.CacheWriteByTTL == nil {
				v.CacheWriteByTTL = map[string]int64{}
			}
			for i, ttl := range cacheTTLs {
				if ttlSet[i] {
					v.CacheWriteByTTL[ttl] = ttlCounts[i]
				}
			}
		}
		if cacheObsChanged {
			v.CacheObservation = nextCacheObs.Clone()
		}
		if diagChanged {
			v.DiagnosticReturned = nextDiagReturned
			v.Diagnostic = cloneDiagnostic(nextDiag)
		}
		v.InputTransformations = nextTransforms
		postState.syncFromAttempt(v)
		return true
	})
	if retained {
		a.state = postState
	}
}
func numberPointer(v ojson.Result) *int64 {
	if v.Type != ojson.Number {
		return nil
	}
	var n int64
	if json.Unmarshal([]byte(v.Raw), &n) != nil || n < 0 {
		return nil
	}
	return &n
}

// WrapResponse observes only bytes already consumed by the caller. It never
// pre-reads a stream, changes chunks, or buffers before downstream delivery.
func (a *AttemptRef) WrapResponse(body io.ReadCloser, contentType, encoding string) io.ReadCloser {
	if a == nil || body == nil {
		return body
	}
	mediaType, _, _ := strings.Cut(contentType, ";")
	mediaType = strings.ToLower(strings.TrimSpace(mediaType))
	binary := mediaType == "application/octet-stream" || strings.HasPrefix(mediaType, "image/") ||
		strings.HasPrefix(mediaType, "audio/") || strings.HasPrefix(mediaType, "video/")
	if binary && a.ref == nil {
		return body
	}
	if encoding != "" {
		a.mu.Lock()
		if !a.state.initialized || a.state.observationState != "encoded_response" {
			var postState attemptState
			retained := a.update(func(v *Attempt) bool {
				if v.ObservationState == "encoded_response" {
					postState.syncFromAttempt(v)
					return false
				}
				v.ObservationState = "encoded_response"
				postState.syncFromAttempt(v)
				return true
			})
			if retained {
				a.state = postState
			}
		}
		a.mu.Unlock()
	}
	return &observedBody{
		ReadCloser: body, attempt: a, sse: mediaType == "text/event-stream",
		skipPayload: binary || encoding != "",
	}
}

type observedBody struct {
	io.ReadCloser
	mu                               sync.Mutex
	attempt                          *AttemptRef
	buf                              []byte
	event                            []byte
	sse, skipPayload, dropping, done bool
	droppingLine                     bool
	handedOff                        bool
}

// Decoder handoff keeps the same attempt while parsing consumed decoded bytes.
// The raw wrapper still forwards/counts bytes, but no longer parses or ends it.
func (b *observedBody) DecodedDiagnostics() *AttemptRef {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.skipPayload, b.handedOff = true, true
	return b.attempt
}

func (b *observedBody) Read(p []byte) (int, error) {
	n, err := b.ReadCloser.Read(p)
	b.mu.Lock()
	defer b.mu.Unlock()
	if n > 0 && !b.skipPayload && !b.done {
		b.consume(p[:n])
	}
	if err != nil {
		if err == io.EOF {
			b.finish("body_consumed")
		} else {
			b.finish("read_error")
		}
	}
	return n, err
}
func (b *observedBody) Close() error {
	b.mu.Lock()
	b.finish("closed")
	b.mu.Unlock()
	return b.ReadCloser.Close()
}
func (b *observedBody) finish(state string) {
	if b.done {
		return
	}
	b.done = true
	if b.handedOff {
		return
	}
	if !b.skipPayload {
		if b.sse {
			if state == "body_consumed" {
				// Some upstreams finish their last event at a clean EOF.
				if len(b.buf) > 0 {
					b.consumeEventLine(b.buf)
				}
				b.finishEvent()
			} else if len(b.buf) > 0 || len(b.event) > 0 {
				b.attempt.Truncate()
			}
		} else if !b.dropping && len(b.buf) > 0 {
			b.attempt.Observe(b.buf)
		}
	}
	b.attempt.End(state)
}
func (b *observedBody) consume(data []byte) {
	if !b.sse {
		if !b.dropping && len(b.buf)+len(data) <= MaxResponseFrame {
			b.buf = append(b.buf, data...)
		} else {
			b.buf = nil
			b.dropping = true
			b.attempt.Truncate()
		}
		return
	}
	for len(data) > 0 {
		i := bytes.IndexByte(data, '\n')
		part := data
		if i >= 0 {
			part = data[:i]
		}
		if !b.droppingLine {
			if len(b.buf)+len(part) <= MaxResponseFrame {
				b.buf = append(b.buf, part...)
			} else {
				b.buf = nil
				b.dropping, b.droppingLine = true, true
				b.attempt.Truncate()
			}
		}
		if i < 0 {
			return
		}
		if !b.droppingLine {
			b.consumeEventLine(b.buf)
		}
		b.buf = b.buf[:0]
		b.droppingLine = false
		data = data[i+1:]
	}
}

func (b *observedBody) consumeEventLine(line []byte) {
	line = bytes.TrimSuffix(line, []byte{'\r'})
	if len(line) == 0 {
		b.finishEvent()
		return
	}
	value, ok := bytes.CutPrefix(line, []byte("data:"))
	if !ok || b.dropping {
		return
	}
	if len(b.event)+len(value)+1 > MaxResponseFrame {
		b.dropping = true
		b.attempt.Truncate()
		return
	}
	b.event = append(b.event, bytes.TrimPrefix(value, []byte{' '})...)
	b.event = append(b.event, '\n')
}

func (b *observedBody) finishEvent() {
	if !b.dropping && len(b.event) > 0 {
		b.attempt.Observe(b.event)
	}
	b.event = b.event[:0]
	b.dropping = false
}

func EndpointKind(endpoint string) string {
	u, err := url.Parse(endpoint)
	if err != nil {
		return "unknown"
	}
	switch strings.ToLower(u.Hostname()) {
	case "api.openai.com":
		return "openai_public"
	case "chatgpt.com":
		return "chatgpt_codex"
	default:
		return "custom"
	}
}
