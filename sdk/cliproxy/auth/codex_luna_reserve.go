package auth

import (
	"context"
	"encoding/json"
	"errors"
	"math"
	"net/http"
	"strings"
	"time"

	"github.com/router-for-me/CLIProxyAPI/v8/internal/auth/codex"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/registry"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/thinking"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/diagnostics"
	cliproxyexecutor "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
	log "github.com/sirupsen/logrus"
)

// CodexLunaReserveModel is the wire model. normal_model_slug is only a label.
const CodexLunaReserveModel = "gpt-reserve"

func isLunaReserveModel(model string) bool {
	base := strings.TrimSpace(thinking.ParseSuffix(model).ModelName)
	return strings.EqualFold(base[strings.LastIndexByte(base, '/')+1:], CodexLunaReserveModel)
}

func personalReservePlan(plan string) bool {
	switch strings.ToLower(strings.TrimSpace(plan)) {
	case "plus", "pro", "prolite", "pro_lite", "pro-lite":
		return true
	}
	return false
}

// CodexLunaReserveCandidate only gates catalog registration. A plan never
// establishes entitlement to use the separate inference bucket.
func CodexLunaReserveCandidate(a *Auth) bool {
	if a == nil || !strings.EqualFold(a.Provider, "codex") || a.AuthKind() != AuthKindOAuth ||
		IsCodexUseSIWC(a) || a.Attributes["api_key"] != "" || strings.TrimSpace(a.Attributes["base_url"]) != "" {
		return false
	}
	account, _ := a.Metadata["account_id"].(string)
	token, _ := a.Metadata["access_token"].(string)
	baseURL, _ := a.Metadata["base_url"].(string)
	if strings.TrimSpace(baseURL) != "" {
		return false
	}
	plan := a.Attributes["plan_type"]
	if plan == "" {
		plan, _ = a.Metadata["plan_type"].(string)
	}
	return personalReservePlan(plan) && strings.TrimSpace(account) != "" && strings.TrimSpace(token) != ""
}

type lunaReserveUsageReader interface {
	CodexLunaReserveUsage(context.Context, *Auth) ([]byte, error)
}

type lunaReserveUnavailable struct{}

func (lunaReserveUnavailable) Error() string {
	return "Luna Reserve is not available for this Codex account"
}
func (lunaReserveUnavailable) StatusCode() int                 { return http.StatusTooManyRequests }
func (lunaReserveUnavailable) ModelFallbackZeroDispatch() bool { return true }

type reserveWindow struct {
	ResetAt     int64       `json:"reset_at"`
	ResetAfter  json.Number `json:"reset_after_seconds"`
	UsedPercent float64     `json:"used_percent"`
}

// 以收到额度响应的时间为基准，绝对时间优先。相对时间为零表示已到期。
func (w *reserveWindow) reset(now time.Time) (time.Time, bool) {
	const maxDateMS = 8_640_000_000_000_000
	switch {
	case w.ResetAt < 0 || w.ResetAt > maxDateMS:
		return time.Time{}, false
	case w.ResetAt > 1_000_000_000_000:
		return time.UnixMilli(w.ResetAt), true
	case w.ResetAt > 0:
		return time.Unix(w.ResetAt, 0), true
	case w.ResetAfter == "":
		return time.Time{}, true
	}
	seconds, err := w.ResetAfter.Float64()
	ms := math.Round(seconds * 1000)
	if err != nil || seconds < 0 || ms > float64(maxDateMS-now.UnixMilli()) {
		return time.Time{}, false
	}
	return time.UnixMilli(now.UnixMilli() + int64(ms)), true
}

type reserveLimit struct {
	Allowed   *bool          `json:"allowed"`
	Reached   *bool          `json:"limit_reached"`
	Primary   *reserveWindow `json:"primary_window"`
	Secondary *reserveWindow `json:"secondary_window"`
}

type reserveUsage struct {
	AccountID string       `json:"account_id"`
	UserID    string       `json:"user_id"`
	Plan      string       `json:"plan_type"`
	Ordinary  reserveLimit `json:"rate_limit"`
	Upsell    struct {
		Banner string `json:"banner_type"`
	} `json:"rate_limit_upsell"`
	Additional []struct {
		Name    string       `json:"limit_name"`
		Feature string       `json:"metered_feature"`
		Limit   reserveLimit `json:"rate_limit"`
	} `json:"additional_rate_limits"`
}

// Only content-free decision fields survive the probe.
type lunaReserveDecision struct {
	result, reason string
	httpStatus     int
	until          time.Time
}

func reserveDenied(result, reason string) lunaReserveDecision {
	return lunaReserveDecision{result: result, reason: reason}
}

// Validate the identity and both meters from the same response. Only an
// explicit denial is evidence of ineligibility.
func assessLunaReserve(a *Auth, data []byte, now time.Time) lunaReserveDecision {
	var usage reserveUsage
	if json.Unmarshal(data, &usage) != nil {
		return reserveDenied("inconclusive", "invalid_response")
	}
	account, _ := a.Metadata["account_id"].(string)
	if account == "" || usage.AccountID == "" || strings.TrimSpace(usage.UserID) == "" {
		return reserveDenied("inconclusive", "missing_identity")
	}
	user, _ := a.Metadata["user_id"].(string)
	if usage.AccountID != account || (user != "" && user != usage.UserID) {
		return reserveDenied("inconclusive", "identity_mismatch")
	}
	if id, _ := a.Metadata["id_token"].(string); id != "" {
		if claims, err := codex.ParseJWTToken(id); err == nil {
			info := claims.CodexAuthInfo
			if (info.ChatgptAccountID != "" && info.ChatgptAccountID != account) ||
				(info.ChatgptUserID != "" && info.ChatgptUserID != usage.UserID) {
				return reserveDenied("inconclusive", "identity_mismatch")
			}
		}
	}
	if strings.TrimSpace(usage.Plan) == "" {
		return reserveDenied("inconclusive", "missing_plan")
	}
	if !personalReservePlan(usage.Plan) {
		return reserveDenied("ineligible", "plan")
	}
	ordinary := usage.Ordinary
	if ordinary.Allowed == nil {
		return reserveDenied("inconclusive", "missing_ordinary_limit")
	}
	if ordinary.Reached != nil && *ordinary.Allowed == *ordinary.Reached {
		return reserveDenied("inconclusive", "ordinary_conflict")
	}
	if *ordinary.Allowed {
		return reserveDenied("ineligible", "ordinary_available")
	}
	if usage.Upsell.Banner == "" {
		return reserveDenied("inconclusive", "missing_offer")
	}
	if usage.Upsell.Banner != "luna_reserve" {
		return reserveDenied("ineligible", "no_offer")
	}
	if usage.Additional == nil {
		return reserveDenied("inconclusive", "missing_limits")
	}
	var reserve *reserveLimit
	for i := range usage.Additional {
		row := &usage.Additional[i]
		if row.Name != CodexLunaReserveModel {
			continue
		}
		if reserve != nil || row.Feature != "base_model_inference" {
			return reserveDenied("inconclusive", "reserve_conflict")
		}
		reserve = &row.Limit
	}
	if reserve == nil {
		return reserveDenied("ineligible", "no_reserve_bucket")
	}
	if reserve.Allowed == nil || reserve.Reached == nil {
		return reserveDenied("inconclusive", "missing_reserve_limit")
	}
	if *reserve.Allowed == *reserve.Reached {
		return reserveDenied("inconclusive", "reserve_conflict")
	}
	until := now.Add(30 * time.Second)
	for _, window := range []*reserveWindow{ordinary.Primary, ordinary.Secondary, reserve.Primary, reserve.Secondary} {
		if window == nil {
			continue
		}
		if *reserve.Allowed && (window == reserve.Primary || window == reserve.Secondary) && (window.UsedPercent < 0 || window.UsedPercent >= 100) {
			return reserveDenied("inconclusive", "reserve_conflict")
		}
		reset, valid := window.reset(now)
		if !valid {
			return reserveDenied("inconclusive", "invalid_response")
		}
		if !reset.IsZero() && reset.Before(until) {
			until = reset
		}
	}
	if !now.Before(until) {
		return reserveDenied("inconclusive", "expired_window")
	}
	if !*reserve.Allowed {
		return reserveDenied("ineligible", "reserve_exhausted")
	}
	return lunaReserveDecision{result: "eligible", until: until}
}

func lunaReserveProbeFailure(err error) lunaReserveDecision {
	switch errorCodeFromError(err) {
	case "luna_reserve_blocked":
		return reserveDenied("blocked", "executor_policy")
	case "luna_reserve_oversize":
		return reserveDenied("inconclusive", "response_too_large")
	}
	var timeout interface{ Timeout() bool }
	if errors.Is(err, context.DeadlineExceeded) || (errors.As(err, &timeout) && timeout.Timeout()) {
		return reserveDenied("probe_error", "timeout")
	}
	if code := statusCodeFromError(err); code >= 100 && code <= 599 && code != http.StatusOK {
		return lunaReserveDecision{result: "probe_error", reason: "http_status", httpStatus: code}
	}
	return reserveDenied("probe_error", "transport")
}

// Cache only the decision. A config publication, replacement credential or
// quota error invalidates even an in-flight check. No network I/O under mu.
type lunaReserveCheck struct {
	generation, epoch, version uint64
	done                       chan struct{}
	decision                   lunaReserveDecision
}

// 自动回退的所有凭据和合并等待共用一个截止点。不能把这个截止点传给推理或流。
const (
	lunaReserveProbeBudget      = 8 * time.Second
	lunaReserveProbeConcurrency = 8
)

func reserveProbeContext(ctx context.Context, auto bool) (context.Context, context.CancelFunc) {
	if session := continuitySessionFromContext(ctx); auto && session != nil {
		session.reserveBudgetOnce.Do(func() { session.reserveProbeDeadline = time.Now().Add(lunaReserveProbeBudget) })
		return context.WithDeadline(ctx, session.reserveProbeDeadline)
	}
	return ctx, func() {}
}

func (m *Manager) lunaReserveBlockLocked(a *Auth, auto bool, now time.Time) string {
	cfg := m.runtimeConfigSnapshot()
	if cfg == nil || cfg.Home.Enabled || !cfg.Codex.LunaReserve.Enabled || (auto && !cfg.Codex.LunaReserve.AutoFallback) {
		return "policy"
	}
	current := m.auths[a.ID]
	if !CodexLunaReserveCandidate(current) || current.generation != a.generation ||
		current.RegistrationEpoch != a.RegistrationEpoch || current.CredentialVersion != a.CredentialVersion ||
		current.Metadata["account_id"] != a.Metadata["account_id"] {
		return "credential_changed"
	}
	if blocked, _, _ := isAuthBlockedForModel(current, CodexLunaReserveModel, now); blocked {
		return "cooldown"
	}
	return ""
}

func (m *Manager) resolveLunaReserve(ctx context.Context, reader lunaReserveUsageReader, a *Auth, auto bool) (lunaReserveDecision, string) {
	budgetCtx, release := reserveProbeContext(ctx, auto)
	defer release()
	limitProbes := m.flowControl != nil && m.flowControl.Enabled()
	var waited *lunaReserveCheck
	for {
		if ctx.Err() != nil {
			return reserveDenied("blocked", "canceled"), "local"
		}
		m.mu.Lock()
		now := time.Now()
		if reason := m.lunaReserveBlockLocked(a, auto, now); reason != "" {
			m.mu.Unlock()
			return reserveDenied("blocked", reason), "local"
		}
		if prior := m.lunaReserve[a.ID]; prior != nil && prior.generation == a.generation &&
			prior.epoch == a.RegistrationEpoch && prior.version == a.CredentialVersion {
			if done := prior.done; done != nil {
				waited = prior
				m.mu.Unlock()
				select {
				case <-budgetCtx.Done():
					if ctx.Err() == nil {
						return reserveDenied("blocked", "probe_budget"), "local"
					}
					return reserveDenied("blocked", "canceled"), "local"
				case <-done:
					continue
				}
			}
			if now.Before(prior.decision.until) {
				decision := prior.decision
				m.mu.Unlock()
				if waited == prior {
					return decision, "shared"
				}
				return decision, "cache"
			}
		}
		if budgetCtx.Err() != nil {
			m.mu.Unlock()
			return reserveDenied("blocked", "probe_budget"), "local"
		}
		if m.lunaReserve == nil {
			m.lunaReserve = make(map[string]*lunaReserveCheck)
		}
		entry := &lunaReserveCheck{generation: a.generation, epoch: a.RegistrationEpoch, version: a.CredentialVersion, done: make(chan struct{})}
		m.lunaReserve[a.ID] = entry
		// 在流控的推理许可之外限制并发。等待同一凭据的请求不额外占探测名额。
		var probes chan struct{}
		if limitProbes {
			if m.lunaReserveProbes == nil {
				m.lunaReserveProbes = make(chan struct{}, lunaReserveProbeConcurrency)
			}
			probes = m.lunaReserveProbes
		}
		m.mu.Unlock()

		probeCtx, cancel := context.WithTimeout(m.WithAuthTransport(budgetCtx, a), 6*time.Second)
		decision := m.probeLunaReserve(probeCtx, reader, a, auto, entry, probes)
		cancel()

		// Recheck under the same lock as publication. Only callers that
		// actually read an earlier decision report a cache hit.
		m.mu.Lock()
		defer m.mu.Unlock()
		close(entry.done)
		entry.done = nil
		if m.lunaReserve[a.ID] != entry {
			return reserveDenied("blocked", "invalidated"), "local"
		}
		now = time.Now()
		if ctx.Err() != nil {
			delete(m.lunaReserve, a.ID)
			return reserveDenied("blocked", "canceled"), "local"
		}
		if budgetCtx.Err() != nil {
			delete(m.lunaReserve, a.ID)
			return reserveDenied("blocked", "probe_budget"), "local"
		}
		if reason := m.lunaReserveBlockLocked(a, auto, now); reason != "" {
			delete(m.lunaReserve, a.ID)
			return reserveDenied("blocked", reason), "local"
		}
		if decision.result == "blocked" {
			delete(m.lunaReserve, a.ID)
			return decision, "local"
		}
		if decision.result == "eligible" && !now.Before(decision.until) {
			decision = reserveDenied("inconclusive", "expired_window")
		}
		if decision.result != "eligible" {
			decision.until = now.Add(5 * time.Second)
		}
		entry.decision = decision
		return decision, "probe"
	}
}

func (m *Manager) probeLunaReserve(ctx context.Context, reader lunaReserveUsageReader, a *Auth, auto bool, entry *lunaReserveCheck, probes chan struct{}) lunaReserveDecision {
	if probes != nil {
		select {
		case probes <- struct{}{}:
			defer func() { <-probes }()
		case <-ctx.Done():
			return reserveDenied("blocked", "probe_capacity")
		}
		// 等待探测名额时可能已被撤销，不能继续使用旧凭据发请求。
		m.mu.RLock()
		valid := m.lunaReserve[a.ID] == entry && m.lunaReserveBlockLocked(a, auto, time.Now()) == ""
		m.mu.RUnlock()
		if !valid {
			return reserveDenied("blocked", "invalidated")
		}
		if ctx.Err() != nil {
			return reserveDenied("blocked", "probe_capacity")
		}
	}
	data, err := reader.CodexLunaReserveUsage(ctx, a)
	if ctx.Err() != nil {
		err = ctx.Err()
	}
	if err != nil {
		return lunaReserveProbeFailure(err)
	}
	return assessLunaReserve(a, data, time.Now())
}

func (m *Manager) checkLunaReserve(ctx context.Context, reader lunaReserveUsageReader, a *Auth, sourceModel string) error {
	start := time.Now()
	decision, source := reserveDenied("blocked", "request_policy"), "local"
	if reader != nil {
		decision, source = m.resolveLunaReserve(ctx, reader, a, sourceModel != "")
	}
	duration := time.Since(start).Milliseconds()
	recordLunaReserve(ctx, a, sourceModel, source, decision, &duration)
	if decision.reason == "canceled" {
		return ctx.Err()
	}
	if decision.result != "eligible" {
		return lunaReserveUnavailable{}
	}
	return nil
}

// A failed initial pick has no credential or probe duration. Never derive a
// Reserve decision from a generic zero-dispatch error at the fallback boundary.
func recordLunaReserveSelectionBlock(ctx context.Context, model string, opts cliproxyexecutor.Options, err error) {
	if !codexModelFallbackTargetWave(opts) || !isLunaReserveModel(model) || ctx.Err() != nil {
		return
	}
	sourceModel := codexModelFallbackMetadataString(opts.Metadata, cliproxyexecutor.CodexModelFallbackSourceModelMetadataKey)
	if sourceModel == "" {
		return
	}
	reason := errorCodeFromError(err)
	if _, pending := errors.AsType[codexRateLimitObservationPendingError](err); pending {
		reason = "continuity_observation_pending"
	} else if _, cooldown := errors.AsType[*modelCooldownError](err); cooldown {
		reason = "model_cooldown"
	}
	switch reason {
	case "auth_not_found", "auth_unavailable", "model_cooldown", "resource_access_denied", "continuity_observation_pending":
		recordLunaReserve(ctx, nil, sourceModel, "local", reserveDenied("blocked", reason), nil)
	}
}

func recordLunaReserve(ctx context.Context, a *Auth, sourceModel, source string, decision lunaReserveDecision, duration *int64) {
	mode := "auto"
	if sourceModel == "" {
		mode, sourceModel = "manual", CodexLunaReserveModel
	}
	// Keep route prefixes, reasoning suffixes and arbitrary metadata out of the log.
	sourceModel = strings.TrimSpace(thinking.ParseSuffix(sourceModel).ModelName)
	sourceModel = sourceModel[strings.LastIndexByte(sourceModel, '/')+1:]
	if len(sourceModel) > 192 || strings.IndexFunc(sourceModel, func(r rune) bool {
		return !(r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9' || r == '-' || r == '_' || r == '.')
	}) >= 0 {
		sourceModel = ""
	}
	event := diagnostics.Event{
		Layer: "account", Method: "luna_reserve", AuthIndex: sessionAffinityAuthLogID(a),
		Mode: mode, SourceModel: sourceModel, TargetModel: CodexLunaReserveModel,
		Result: decision.result, Reason: decision.reason, CheckSource: source,
		HTTPStatus: decision.httpStatus, DurationMS: duration,
	}
	diagnostics.Record(ctx, event)
	fields := log.Fields{
		"operation": "luna_reserve", "provider": "codex",
		"mode": mode, "target_model": event.TargetModel,
		"result": event.Result, "check_source": source, "cache_hit": source == "cache",
	}
	if sourceModel != "" {
		fields["source_model"] = sourceModel
	}
	if event.Reason != "" {
		fields["reason"] = event.Reason
	}
	if event.AuthIndex != "" {
		fields["auth_index"] = event.AuthIndex
	}
	if duration != nil {
		fields["duration_ms"] = *duration
	}
	if id := diagnostics.FromContext(ctx).ID(); id != "" {
		fields["diagnostics_id"] = id
	}
	if event.HTTPStatus != 0 {
		fields["http_status"] = event.HTTPStatus
	}
	level := log.DebugLevel
	if source == "probe" {
		switch {
		case decision.reason == "missing_offer" || decision.reason == "missing_limits" || decision.result == "ineligible":
			level = log.InfoLevel
		case decision.result == "probe_error" || decision.result == "inconclusive":
			level = log.WarnLevel
		}
	}
	logEntryWithRequestID(ctx).WithFields(fields).Log(level, "codex luna reserve: eligibility check")
}

func needsLunaReserveCheck(a *Auth, req cliproxyexecutor.Request, opts cliproxyexecutor.Options) bool {
	return a != nil && strings.EqualFold(a.Provider, "codex") && (isLunaReserveModel(req.Model) || isLunaReserveModel(authSelectionModelFromOptions(opts, req.Model)))
}

func (m *Manager) checkReserveRequest(ctx context.Context, executor ProviderExecutor, a *Auth, req cliproxyexecutor.Request, opts cliproxyexecutor.Options) error {
	reader, _ := executor.(lunaReserveUsageReader)
	sourceModel := codexModelFallbackMetadataString(opts.Metadata, cliproxyexecutor.CodexModelFallbackSourceModelMetadataKey)
	if !isLunaReserveModel(req.Model) || (sourceModel != "" && !isLunaReserveModel(authSelectionModelFromOptions(opts, req.Model))) ||
		!CodexLunaReserveCandidate(a) || IsCodexUseSIWCForRequest(ctx, a, opts.Headers) ||
		!codexModelFallbackRequestEligible([]string{"codex"}, opts) {
		reader = nil
	}
	return m.checkLunaReserve(ctx, reader, a, sourceModel)
}

// 排队期间可能换凭据、重载配置或越过额度窗口。持有执行名额时只读本地判定。
func (m *Manager) recheckReserveAfterQueue(ctx context.Context, a *Auth, opts cliproxyexecutor.Options) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	source := codexModelFallbackMetadataString(opts.Metadata, cliproxyexecutor.CodexModelFallbackSourceModelMetadataKey)
	m.mu.RLock()
	now := time.Now()
	reason := m.lunaReserveBlockLocked(a, source != "", now)
	if reason == "" {
		entry := m.lunaReserve[a.ID]
		switch {
		case entry == nil || entry.done != nil || entry.decision.result != "eligible":
			reason = "invalidated"
		case !now.Before(entry.decision.until):
			reason = "expired_window"
		}
	}
	m.mu.RUnlock()
	if reason != "" {
		recordLunaReserve(ctx, a, source, "local", reserveDenied("blocked", reason), nil)
		return lunaReserveUnavailable{}
	}
	return nil
}

func (m *Manager) admitCheckedExecutor(ctx context.Context, executor ProviderExecutor, a *Auth, req cliproxyexecutor.Request, opts cliproxyexecutor.Options) (context.Context, error) {
	if needsLunaReserveCheck(a, req, opts) {
		if err := m.checkReserveRequest(ctx, executor, a, req, opts); err != nil {
			m.abandonCodexRateLimitContinuityAttempt(ctx)
			return ctx, err
		}
	}
	return admitExecutorExecution(ctx, executor, a, req, opts)
}

func (m *Manager) splitLunaReserveQuotaLocked(a *Auth, model string, result Result) bool {
	if result.Success || result.ModelFallbackReason != config.CodexModelFallbackTriggerUsageLimit || model == "" ||
		statusCodeFromResult(result.Error) != http.StatusTooManyRequests || isForceCooldownError(result.Error) {
		return false
	}
	cfg := m.runtimeConfigSnapshot()
	return cfg != nil && cfg.Codex.LunaReserve.Enabled && !cfg.Home.Enabled && CodexLunaReserveCandidate(a)
}

// Preserve the ordinary shared limit when model-level cooling is disabled.
// Leave stronger or unrelated holds, disabled routes and Reserve untouched.
func (m *Manager) projectOrdinaryCodexQuotaLocked(a *Auth, model string, now time.Time) {
	source := a.ModelStates[model]
	if !codexModelStateHasConfirmedUsageLimitCooldown(source, now) {
		return
	}
	for _, id := range registry.GetGlobalRegistry().GetModelIDsForClient(a.ID) {
		key := m.selectionModelKeyForAuth(a, id)
		if key == "" || key == model || isLunaReserveModel(key) || isLunaReserveModel(id) {
			continue
		}
		state := ensureModelState(a, key)
		if state.Status == StatusDisabled || isModelStateActiveCooldown(state, now) {
			continue
		}
		state.Status, state.Unavailable, state.UpdatedAt = StatusError, true, now
		state.NextRetryAfter = source.NextRetryAfter
		state.modelFallbackReason = source.modelFallbackReason
		state.cooldownRecordedSeq = source.cooldownRecordedSeq
		applyCooldownFields(&state.Quota, source.Quota)
	}
	updateAggregatedAvailability(a, now)
}
