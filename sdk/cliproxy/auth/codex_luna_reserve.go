package auth

import (
	"context"
	"encoding/json"
	"net/http"
	"strings"
	"time"

	"github.com/router-for-me/CLIProxyAPI/v8/internal/auth/codex"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/registry"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/thinking"
	cliproxyexecutor "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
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
	ResetAt     int64   `json:"reset_at"`
	UsedPercent float64 `json:"used_percent"`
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

// Validate the identity and both meters from the same response. A missing
// allowed field, a conflicting meter or a second Reserve row is ambiguous.
func lunaReserveEligibleUntil(a *Auth, data []byte, now time.Time) time.Time {
	var usage reserveUsage
	account, _ := a.Metadata["account_id"].(string)
	if json.Unmarshal(data, &usage) != nil || account == "" || usage.AccountID != account ||
		strings.TrimSpace(usage.UserID) == "" || !personalReservePlan(usage.Plan) || usage.Upsell.Banner != "luna_reserve" ||
		usage.Ordinary.Allowed == nil || *usage.Ordinary.Allowed || (usage.Ordinary.Reached != nil && !*usage.Ordinary.Reached) {
		return time.Time{}
	}
	user, _ := a.Metadata["user_id"].(string)
	if user != "" && user != usage.UserID {
		return time.Time{}
	}
	if id, _ := a.Metadata["id_token"].(string); id != "" {
		if claims, err := codex.ParseJWTToken(id); err == nil {
			info := claims.CodexAuthInfo
			if info.ChatgptAccountID != "" && info.ChatgptAccountID != account {
				return time.Time{}
			}
			if info.ChatgptUserID != "" && info.ChatgptUserID != usage.UserID {
				return time.Time{}
			}
		}
	}
	var reserve *reserveLimit
	for i := range usage.Additional {
		row := &usage.Additional[i]
		if row.Name != CodexLunaReserveModel {
			continue
		}
		if reserve != nil || row.Feature != "base_model_inference" {
			return time.Time{}
		}
		reserve = &row.Limit
	}
	if reserve == nil || reserve.Allowed == nil || !*reserve.Allowed || reserve.Reached == nil || *reserve.Reached {
		return time.Time{}
	}
	until := now.Add(30 * time.Second)
	for _, window := range []*reserveWindow{usage.Ordinary.Primary, usage.Ordinary.Secondary, reserve.Primary, reserve.Secondary} {
		if window == nil {
			continue
		}
		if (window == reserve.Primary || window == reserve.Secondary) && window.UsedPercent >= 100 {
			return time.Time{}
		}
		if reset := time.Unix(window.ResetAt, 0); window.ResetAt > 0 && reset.Before(until) {
			until = reset
		}
	}
	return until
}

// Cache only the decision. A config publication, replacement credential or
// quota error invalidates even an in-flight check. No network I/O under mu.
type lunaReserveCheck struct {
	generation, epoch, version uint64
	done                       chan struct{}
	allowed                    bool
	until                      time.Time
}

func (m *Manager) checkLunaReserve(ctx context.Context, reader lunaReserveUsageReader, a *Auth, auto bool) error {
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		m.mu.Lock()
		cfg := m.runtimeConfigSnapshot()
		current := m.auths[a.ID]
		if cfg == nil || cfg.Home.Enabled || !cfg.Codex.LunaReserve.Enabled || (auto && !cfg.Codex.LunaReserve.AutoFallback) ||
			!CodexLunaReserveCandidate(current) || current.generation != a.generation ||
			current.RegistrationEpoch != a.RegistrationEpoch || current.CredentialVersion != a.CredentialVersion ||
			current.Metadata["account_id"] != a.Metadata["account_id"] {
			m.mu.Unlock()
			return lunaReserveUnavailable{}
		}
		now := time.Now()
		if blocked, _, _ := isAuthBlockedForModel(current, CodexLunaReserveModel, now); blocked {
			m.mu.Unlock()
			return lunaReserveUnavailable{}
		}
		if prior := m.lunaReserve[a.ID]; prior != nil && prior.generation == a.generation &&
			prior.epoch == a.RegistrationEpoch && prior.version == a.CredentialVersion {
			if done := prior.done; done != nil {
				m.mu.Unlock()
				select {
				case <-ctx.Done():
					return ctx.Err()
				case <-done:
					continue
				}
			}
			if now.Before(prior.until) {
				allowed := prior.allowed
				m.mu.Unlock()
				if allowed {
					return nil
				}
				return lunaReserveUnavailable{}
			}
		}
		if m.lunaReserve == nil {
			m.lunaReserve = make(map[string]*lunaReserveCheck)
		}
		entry := &lunaReserveCheck{generation: a.generation, epoch: a.RegistrationEpoch, version: a.CredentialVersion, done: make(chan struct{})}
		m.lunaReserve[a.ID] = entry
		m.mu.Unlock()

		probeCtx, cancel := context.WithTimeout(m.WithAuthTransport(ctx, a), 6*time.Second)
		data, err := reader.CodexLunaReserveUsage(probeCtx, a)
		cancel()
		now = time.Now()
		var until time.Time
		if err == nil {
			until = lunaReserveEligibleUntil(a, data, now)
		}
		m.mu.Lock()
		valid := m.lunaReserve[a.ID] == entry
		close(entry.done)
		entry.done = nil
		entry.allowed, entry.until = now.Before(until), until
		if !entry.allowed {
			entry.until = now.Add(5 * time.Second)
		}
		if valid && ctx.Err() != nil {
			delete(m.lunaReserve, a.ID)
		}
		m.mu.Unlock()
		if !valid {
			return lunaReserveUnavailable{}
		}
		// Recheck the current auth, policy and any concurrent cooldown.
	}
}

func (m *Manager) admitCheckedExecutor(ctx context.Context, executor ProviderExecutor, a *Auth, req cliproxyexecutor.Request, opts cliproxyexecutor.Options) (context.Context, error) {
	if a != nil && strings.EqualFold(a.Provider, "codex") && (isLunaReserveModel(req.Model) || isLunaReserveModel(authSelectionModelFromOptions(opts, req.Model))) {
		reader, ok := executor.(lunaReserveUsageReader)
		auto := codexModelFallbackMetadataString(opts.Metadata, cliproxyexecutor.CodexModelFallbackSourceModelMetadataKey) != ""
		if !ok || !isLunaReserveModel(req.Model) || (auto && !isLunaReserveModel(authSelectionModelFromOptions(opts, req.Model))) ||
			!CodexLunaReserveCandidate(a) || IsCodexUseSIWCForRequest(ctx, a, opts.Headers) ||
			!codexModelFallbackRequestEligible([]string{"codex"}, opts) {
			m.abandonCodexRateLimitContinuityAttempt(ctx)
			return ctx, lunaReserveUnavailable{}
		}
		if err := m.checkLunaReserve(ctx, reader, a, auto); err != nil {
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
