package auth

import (
	"context"
	"github.com/MoeForge/moego/ojson"
	"net/http"
	"strings"
	"sync"
	"time"

	internalconfig "github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	cliproxyexecutor "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
)

type codexRateLimitContinuityKey struct {
	authID string
	model  string
}

type codexRateLimitContinuityState struct {
	phase        codexRateLimitContinuityPhase
	generation   uint64
	observeUntil time.Time

	inFlight map[string]int

	canaryToken uint64
}

type codexRateLimitContinuityPhase uint8

const (
	codexRateLimitContinuityHealthy codexRateLimitContinuityPhase = iota
	codexRateLimitContinuityFreshBlocked
	codexRateLimitContinuityConfirmedCooldown
)

type codexRateLimitContinuityStore struct {
	mu             sync.Mutex
	states         map[codexRateLimitContinuityKey]*codexRateLimitContinuityState
	nextToken      uint64
	nextAttempt    uint64
	activeAttempts map[uint64]codexRateLimitContinuityAttempt
	now            func() time.Time
}

type codexRateLimitContinuityAttempt struct {
	key        codexRateLimitContinuityKey
	sessionID  string
	generation uint64

	canaryToken  uint64
	attemptToken uint64
}

type codexRateLimitContinuityAttemptContextKey struct{}
type codexRateLimitContinuityLifecycleContextKey struct{}

type codexRateLimitContinuityDisposition uint8

const (
	codexRateLimitContinuityNormal codexRateLimitContinuityDisposition = iota
	codexRateLimitContinuityRecordOnly
)

type codexRateLimitObservationPendingError struct {
	confirmed bool
}

func (e codexRateLimitObservationPendingError) Error() string {
	if e.confirmed {
		return "codex auth/model has a confirmed usage-limit cooldown"
	}
	return "codex auth/model is under quota recovery observation"
}

func (codexRateLimitObservationPendingError) StatusCode() int { return http.StatusTooManyRequests }

func (codexRateLimitObservationPendingError) ModelFallbackReason() string {
	return internalconfig.CodexModelFallbackTriggerUsageLimit
}

// ModelFallbackZeroDispatch lets fallback orchestration distinguish local
// continuity admission from an upstream attempt. It must not consume usage,
// cooldown, selected-auth callback, or ordered-target budget.
func (codexRateLimitObservationPendingError) ModelFallbackZeroDispatch() bool { return true }

func newCodexRateLimitContinuityStore() *codexRateLimitContinuityStore {
	return &codexRateLimitContinuityStore{
		states:         make(map[codexRateLimitContinuityKey]*codexRateLimitContinuityState),
		activeAttempts: make(map[uint64]codexRateLimitContinuityAttempt),
		now:            time.Now,
	}
}

func (m *Manager) advanceCodexRateLimitContinuityLifecycleLocked() {
	if m == nil {
		return
	}
	m.codexRateLimitContinuityLifecycle++
	if m.codexRateLimitContinuityLifecycle == 0 {
		m.codexRateLimitContinuityLifecycle++
	}
}

func (m *Manager) withCodexRateLimitContinuityLifecycle(ctx context.Context) context.Context {
	if m == nil {
		return ctx
	}
	m.mu.RLock()
	generation := m.codexRateLimitContinuityLifecycle
	m.mu.RUnlock()
	if ctx == nil {
		ctx = context.Background()
	}
	return context.WithValue(ctx, codexRateLimitContinuityLifecycleContextKey{}, generation)
}

func codexRateLimitContinuityLifecycleFromContext(ctx context.Context) (uint64, bool) {
	if ctx == nil {
		return 0, false
	}
	switch value := ctx.Value(codexRateLimitContinuityLifecycleContextKey{}).(type) {
	case uint64:
		return value, true
	case uint:
		return uint64(value), true
	case int:
		if value >= 0 {
			return uint64(value), true
		}
	}
	return 0, false
}

func (s *codexRateLimitContinuityStore) currentTime() time.Time {
	if s == nil || s.now == nil {
		return time.Now()
	}
	return s.now()
}

func (s *codexRateLimitContinuityStore) clear() {
	if s == nil {
		return
	}
	s.mu.Lock()
	s.states = make(map[codexRateLimitContinuityKey]*codexRateLimitContinuityState)
	s.activeAttempts = make(map[uint64]codexRateLimitContinuityAttempt)
	s.mu.Unlock()
}

func (s *codexRateLimitContinuityStore) removeAuth(authID string) {
	if s == nil || strings.TrimSpace(authID) == "" {
		return
	}
	s.mu.Lock()
	for key := range s.states {
		if key.authID == authID {
			delete(s.states, key)
		}
	}
	for token, attempt := range s.activeAttempts {
		if attempt.key.authID == authID {
			delete(s.activeAttempts, token)
		}
	}
	s.mu.Unlock()
}

func codexRateLimitObservationWindow(cfg internalconfig.EffectiveCodexRateLimitContinuityConfig) time.Duration {
	return time.Duration(cfg.ObservationWindowSeconds) * time.Second
}

func ensureCodexRateLimitContinuityState(state *codexRateLimitContinuityState) {
	if state == nil {
		return
	}
	if state.inFlight == nil {
		state.inFlight = make(map[string]int)
	}
}

// The observation window now only bounds recovery retries after a cooldown.
// A successful session never grants permission to start a later request.
func codexRateLimitCanaryEligible(state *codexRateLimitContinuityState, now time.Time) bool {
	return state.phase == codexRateLimitContinuityFreshBlocked && state.canaryToken == 0 && !state.observeUntil.After(now)
}

func advanceCodexRateLimitContinuityGeneration(state *codexRateLimitContinuityState) {
	if state == nil {
		return
	}
	state.generation++
	if state.generation == 0 {
		state.generation = 1
	}
}

func (s *codexRateLimitContinuityStore) candidateDisposition(key codexRateLimitContinuityKey) (allowed, confirmed bool) {
	if s == nil {
		return true, false
	}
	now := s.currentTime()
	s.mu.Lock()
	defer s.mu.Unlock()
	state := s.states[key]
	if state == nil {
		return true, false
	}
	ensureCodexRateLimitContinuityState(state)
	switch state.phase {
	case codexRateLimitContinuityConfirmedCooldown:
		return false, true
	case codexRateLimitContinuityFreshBlocked:
		return codexRateLimitCanaryEligible(state, now), false
	default:
		return true, false
	}
}

func (s *codexRateLimitContinuityStore) begin(key codexRateLimitContinuityKey, sessionID string) (codexRateLimitContinuityAttempt, bool) {
	attempt := codexRateLimitContinuityAttempt{key: key, sessionID: sessionID}
	if s == nil {
		return attempt, true
	}
	now := s.currentTime()
	s.mu.Lock()
	defer s.mu.Unlock()
	state := s.states[key]
	if state == nil {
		state = &codexRateLimitContinuityState{
			generation: 1,
			inFlight:   make(map[string]int),
		}
		s.states[key] = state
	}
	ensureCodexRateLimitContinuityState(state)
	if state.generation == 0 {
		state.generation = 1
	}
	if state.phase != codexRateLimitContinuityHealthy {
		if !codexRateLimitCanaryEligible(state, now) {
			return attempt, false
		}
		s.nextToken++
		if s.nextToken == 0 {
			s.nextToken++
		}
		state.canaryToken = s.nextToken
		attempt.canaryToken = state.canaryToken
	}
	attempt.generation = state.generation
	s.nextAttempt++
	if s.nextAttempt == 0 {
		s.nextAttempt++
	}
	attempt.attemptToken = s.nextAttempt
	// Closing the session must release the same recovery token as observe().
	s.activeAttempts[attempt.attemptToken] = attempt
	state.inFlight[sessionID]++
	return attempt, true
}

func (s *codexRateLimitContinuityStore) attemptCurrentLocked(attempt codexRateLimitContinuityAttempt) bool {
	// token zero is reserved for direct synthetic state-machine tests. Every
	// real dispatch is live only while its bounded active token remains present.
	if attempt.attemptToken == 0 {
		return true
	}
	active, ok := s.activeAttempts[attempt.attemptToken]
	return ok && active.key == attempt.key && active.sessionID == attempt.sessionID
}

func (s *codexRateLimitContinuityStore) releaseAttemptLocked(state *codexRateLimitContinuityState, attempt codexRateLimitContinuityAttempt) bool {
	if attempt.attemptToken == 0 {
		return false
	}
	if activeAttempt, active := s.activeAttempts[attempt.attemptToken]; !active || activeAttempt.key != attempt.key || activeAttempt.sessionID != attempt.sessionID {
		return false
	}
	delete(s.activeAttempts, attempt.attemptToken)
	if state.inFlight[attempt.sessionID] > 1 {
		state.inFlight[attempt.sessionID]--
	} else {
		delete(state.inFlight, attempt.sessionID)
	}
	return true
}

func (s *codexRateLimitContinuityStore) observe(attempt codexRateLimitContinuityAttempt, success bool, fallbackReason string, cfg internalconfig.EffectiveCodexRateLimitContinuityConfig) codexRateLimitContinuityDisposition {
	if s == nil || attempt.key.authID == "" || attempt.key.model == "" || attempt.sessionID == "" {
		return codexRateLimitContinuityNormal
	}
	now := s.currentTime()
	s.mu.Lock()
	defer s.mu.Unlock()
	state := s.states[attempt.key]
	usageLimit := strings.EqualFold(strings.TrimSpace(fallbackReason), internalconfig.CodexModelFallbackTriggerUsageLimit)
	if !s.attemptCurrentLocked(attempt) {
		if success || usageLimit {
			return codexRateLimitContinuityRecordOnly
		}
		return codexRateLimitContinuityNormal
	}
	if state == nil && !success && !usageLimit {
		return codexRateLimitContinuityNormal
	}
	if state == nil {
		generation := attempt.generation
		if generation == 0 {
			generation = 1
		}
		state = &codexRateLimitContinuityState{
			generation: generation,
		}
		s.states[attempt.key] = state
	}
	if state.generation == 0 {
		state.generation = 1
	}
	ensureCodexRateLimitContinuityState(state)

	s.releaseAttemptLocked(state, attempt)
	if attempt.generation != 0 && attempt.generation != state.generation {
		if success || usageLimit {
			return codexRateLimitContinuityRecordOnly
		}
		return codexRateLimitContinuityNormal
	}
	matchingCanary := attempt.canaryToken != 0 && attempt.canaryToken == state.canaryToken

	if success {
		if matchingCanary {
			advanceCodexRateLimitContinuityGeneration(state)
			state.phase = codexRateLimitContinuityHealthy
			state.observeUntil = time.Time{}
			state.canaryToken = 0
		}
		return codexRateLimitContinuityNormal
	}

	if usageLimit {
		// Only the upstream typed usage limit reaches this branch. Publish the
		// cooldown atomically with MarkResult and fence older completions.
		// Already dispatched streams retain their contexts and may finish.
		advanceCodexRateLimitContinuityGeneration(state)
		state.phase = codexRateLimitContinuityConfirmedCooldown
		state.observeUntil = time.Time{}
		state.canaryToken = 0
		clear(state.inFlight)
		for token, active := range s.activeAttempts {
			if active.key == attempt.key {
				delete(s.activeAttempts, token)
			}
		}
		return codexRateLimitContinuityNormal
	}

	if matchingCanary {
		state.canaryToken = 0
		state.observeUntil = now.Add(codexRateLimitObservationWindow(cfg))
	}
	return codexRateLimitContinuityNormal
}

func (s *codexRateLimitContinuityStore) abandon(attempt codexRateLimitContinuityAttempt, cfg internalconfig.EffectiveCodexRateLimitContinuityConfig) {
	if s == nil {
		return
	}
	now := s.currentTime()
	s.mu.Lock()
	defer s.mu.Unlock()
	state := s.states[attempt.key]
	if state == nil {
		return
	}
	if !s.attemptCurrentLocked(attempt) {
		return
	}
	ensureCodexRateLimitContinuityState(state)
	if !s.releaseAttemptLocked(state, attempt) {
		return
	}
	if attempt.canaryToken != 0 && state.canaryToken == attempt.canaryToken && (attempt.generation == 0 || attempt.generation == state.generation) {
		state.canaryToken = 0
		state.observeUntil = now.Add(codexRateLimitObservationWindow(cfg))
	}
}

func codexRateLimitStableSessionID(opts cliproxyexecutor.Options) string {
	// Do not call ExtractSessionID and reject its answer wholesale: it can select
	// a request-id or generic user-id before a later conversation_id. Continuity
	// only accepts durable conversation/session identities.
	if raw := contextStringValue(opts.Metadata[cliproxyexecutor.ExecutionSessionMetadataKey]); raw != "" {
		return "execution:" + raw
	}
	if raw := contextStringValue(opts.Metadata[codexCanonicalSessionMetadataKey]); raw != "" {
		return "codex:" + raw
	}
	// Claude is the next selector priority. Parse only its explicit stable form;
	// generic user/request IDs can never hide the permitted sources below.
	if primary, _ := extractSessionIDs(nil, opts.OriginalRequest, opts.Metadata); strings.HasPrefix(primary, "claude:") && len(primary) > len("claude:") {
		return primary
	}
	// Check each permitted header directly. In particular this must happen even
	// when X-Client-Request-Id (which is intentionally not stable here) is also
	// present.
	if opts.Headers != nil {
		if sessionID := strings.TrimSpace(opts.Headers.Get("X-Session-ID")); sessionID != "" {
			return "header:" + sessionID
		}
		if sessionID := strings.TrimSpace(opts.Headers.Get("Session-Id")); sessionID != "" {
			return "codex:" + sessionID
		}
		if sessionID := strings.TrimSpace(opts.Headers.Get("Session_id")); sessionID != "" {
			return "codex:" + sessionID
		}
		if threadID := strings.TrimSpace(opts.Headers.Get("X-Amp-Thread-Id")); threadID != "" {
			return "amp:" + threadID
		}
	}
	if conversationID := strings.TrimSpace(ojson.GetBytes(opts.OriginalRequest, "conversation_id").String()); conversationID != "" {
		return "conv:" + conversationID
	}
	return ""
}

func (m *Manager) codexRateLimitContinuityPolicy() (internalconfig.EffectiveCodexRateLimitContinuityConfig, bool) {
	if m == nil {
		return internalconfig.EffectiveCodexRateLimitContinuityConfig{}, false
	}
	cfg, _ := m.runtimeConfig.Load().(*internalconfig.Config)
	if cfg == nil || cfg.Home.Enabled || !cfg.Routing.SessionAffinity {
		return internalconfig.EffectiveCodexRateLimitContinuityConfig{}, false
	}
	effective := cfg.Codex.RateLimitContinuity.Effective()
	if !effective.Enabled {
		return effective, false
	}
	m.mu.RLock()
	_, selectorOK := m.selector.(*SessionAffinitySelector)
	m.mu.RUnlock()
	return effective, selectorOK
}

// codexRateLimitContinuityPolicyLocked is the MarkResult variant. The caller
// owns manager.mu, preserving the lock order manager -> continuity store.
func (m *Manager) codexRateLimitContinuityPolicyLocked() (internalconfig.EffectiveCodexRateLimitContinuityConfig, bool) {
	if m == nil {
		return internalconfig.EffectiveCodexRateLimitContinuityConfig{}, false
	}
	cfg, _ := m.runtimeConfig.Load().(*internalconfig.Config)
	if cfg == nil || cfg.Home.Enabled || !cfg.Routing.SessionAffinity {
		return internalconfig.EffectiveCodexRateLimitContinuityConfig{}, false
	}
	effective := cfg.Codex.RateLimitContinuity.Effective()
	if !effective.Enabled {
		return effective, false
	}
	_, selectorOK := m.selector.(*SessionAffinitySelector)
	return effective, selectorOK
}

func codexRateLimitContinuitySettingsChanged(oldCfg, newCfg *internalconfig.Config) bool {
	if oldCfg == nil {
		oldCfg = &internalconfig.Config{}
	}
	if newCfg == nil {
		newCfg = &internalconfig.Config{}
	}
	old := oldCfg.Codex.RateLimitContinuity.Effective()
	new := newCfg.Codex.RateLimitContinuity.Effective()
	return old.Enabled != new.Enabled ||
		old.ObservationWindowSeconds != new.ObservationWindowSeconds ||
		oldCfg.Home.Enabled != newCfg.Home.Enabled ||
		oldCfg.Routing.SessionAffinity != newCfg.Routing.SessionAffinity ||
		strings.TrimSpace(oldCfg.Routing.SessionAffinityTTL) != strings.TrimSpace(newCfg.Routing.SessionAffinityTTL)
}

func (s *codexRateLimitContinuityStore) removeSession(sessionID string) {
	s.removeSessionPreservingKey(sessionID, nil)
}

func (s *codexRateLimitContinuityStore) removeSessionPreservingKey(sessionID string, preserve *codexRateLimitContinuityKey) {
	if s == nil || sessionID == "" {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	for token, attempt := range s.activeAttempts {
		if attempt.sessionID != sessionID || (preserve != nil && attempt.key == *preserve) {
			continue
		}
		if state := s.states[attempt.key]; state != nil && attempt.canaryToken != 0 && state.canaryToken == attempt.canaryToken {
			state.canaryToken = 0
		}
		delete(s.activeAttempts, token)
	}
	for key, state := range s.states {
		if state == nil {
			continue
		}
		ensureCodexRateLimitContinuityState(state)

		if preserve == nil || key != *preserve {
			delete(state.inFlight, sessionID)
		}
	}
}

// reopenConfirmed converts an expired persisted cooldown into FreshBlocked.
// It is only called after the caller has verified the auth/model is available,
// so a single canary, rather than a fresh-session stampede, performs recovery.
func (s *codexRateLimitContinuityStore) reopenConfirmed(key codexRateLimitContinuityKey, expectedGeneration uint64) bool {
	if s == nil {
		return false
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	state := s.states[key]
	if state == nil {
		return false
	}
	ensureCodexRateLimitContinuityState(state)
	if state.phase != codexRateLimitContinuityConfirmedCooldown || (expectedGeneration != 0 && state.generation != expectedGeneration) {
		return false
	}
	advanceCodexRateLimitContinuityGeneration(state)
	state.phase = codexRateLimitContinuityFreshBlocked
	state.observeUntil = time.Time{}
	state.canaryToken = 0
	clear(state.inFlight)
	return true
}

func (s *codexRateLimitContinuityStore) dispatchAllowed(attempt codexRateLimitContinuityAttempt) (allowed, confirmed bool) {
	if s == nil || attempt.key.authID == "" {
		return true, false
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	state := s.states[attempt.key]
	if state == nil {
		return false, false
	}
	if !s.attemptCurrentLocked(attempt) {
		return false, false
	}
	ensureCodexRateLimitContinuityState(state)
	confirmed = state.phase == codexRateLimitContinuityConfirmedCooldown
	return !confirmed && (attempt.generation == 0 || attempt.generation == state.generation), confirmed
}

func (m *Manager) codexRateLimitContinuityRequest(opts cliproxyexecutor.Options) (internalconfig.EffectiveCodexRateLimitContinuityConfig, string, bool) {
	effective, ok := m.codexRateLimitContinuityPolicy()
	if !ok {
		return effective, "", false
	}
	sessionID := codexRateLimitStableSessionID(opts)
	return effective, sessionID, sessionID != ""
}

func (m *Manager) filterCodexRateLimitContinuityCandidates(candidates []*Auth, routeModel string, opts cliproxyexecutor.Options) ([]*Auth, error) {
	_, _, ok := m.codexRateLimitContinuityRequest(opts)
	if !ok || m.codexRateLimitContinuity == nil {
		return candidates, nil
	}
	filtered := make([]*Auth, 0, len(candidates))

	removedCodex := false
	removedConfirmed := false
	now := time.Now()
	for _, auth := range candidates {
		if auth == nil || executorKeyFromAuth(auth) != "codex" {
			filtered = append(filtered, auth)
			continue
		}
		modelKey := m.selectionModelKeyForAuth(auth, routeModel)
		key := codexRateLimitContinuityKey{authID: auth.ID, model: modelKey}
		allowed, confirmed := m.codexRateLimitContinuity.candidateDisposition(key)
		if confirmed {
			// Reopen only while holding manager -> continuity locks and only from
			// canonical auth state. A stale candidate clone must not revive a
			// confirmed cooldown after Load/remove/another result changes auth.
			m.mu.Lock()
			canonical := m.auths[auth.ID]
			checkModel := ""
			blocked := true
			if canonical != nil {
				checkModel = m.selectionModelForAuth(canonical, routeModel)
				blocked, _, _ = isAuthBlockedForModel(canonical, checkModel, now)
			}
			if !blocked {
				stateGeneration := uint64(0)
				m.codexRateLimitContinuity.mu.Lock()
				if state := m.codexRateLimitContinuity.states[key]; state != nil {
					stateGeneration = state.generation
				}
				m.codexRateLimitContinuity.mu.Unlock()
				m.codexRateLimitContinuity.reopenConfirmed(key, stateGeneration)
			}
			m.mu.Unlock()
			if blocked {
				removedCodex = true
				removedConfirmed = true
				continue
			}
			allowed, _ = m.codexRateLimitContinuity.candidateDisposition(key)
		}
		if modelKey == "" || allowed {
			filtered = append(filtered, auth)
			continue
		}
		removedCodex = true
	}
	if len(filtered) == 0 && removedCodex {
		return nil, codexRateLimitObservationPendingError{confirmed: removedConfirmed}
	}
	return filtered, nil
}

func (m *Manager) beginCodexRateLimitContinuityAttempt(ctx context.Context, auth *Auth, provider, routeModel string, opts cliproxyexecutor.Options) (context.Context, bool) {
	if m != nil && m.flowControl != nil && m.flowControl.Enabled() {
		if ctx == nil {
			ctx = context.Background()
		}
		return context.WithValue(ctx, flowContinuityContextKey{}, &flowDeferredContinuity{provider: provider, routeModel: routeModel, opts: opts}), true
	}
	return m.beginCodexRateLimitContinuityNow(ctx, auth, provider, routeModel, opts)
}

// beginCodexRateLimitContinuityNow is the pre-existing continuity admission.
// Flow-control delays only its timing; the state machine and decisions stay here.
func (m *Manager) beginCodexRateLimitContinuityNow(ctx context.Context, auth *Auth, provider, routeModel string, opts cliproxyexecutor.Options) (context.Context, bool) {
	if auth == nil || strings.ToLower(strings.TrimSpace(provider)) != "codex" || m.codexRateLimitContinuity == nil {
		return ctx, true
	}
	sessionID := codexRateLimitStableSessionID(opts)
	if sessionID == "" {
		return ctx, true
	}
	// Hold manager -> continuity locks through active-policy validation,
	// canonical auth recheck, selector, and admission. Home/default-off and
	// requests without stable identity must bypass continuity before canonical
	// Core auth checks because their auth may not live in m.auths at all.
	m.mu.RLock()
	cfg, _ := m.runtimeConfig.Load().(*internalconfig.Config)
	_, selectorOK := m.selector.(*SessionAffinitySelector)
	if cfg == nil || cfg.Home.Enabled || !cfg.Routing.SessionAffinity || !selectorOK {
		m.mu.RUnlock()
		return ctx, true
	}
	effective := cfg.Codex.RateLimitContinuity.Effective()
	if !effective.Enabled {
		m.mu.RUnlock()
		return ctx, true
	}
	requestLifecycle, hasLifecycle := codexRateLimitContinuityLifecycleFromContext(ctx)
	canonical := m.auths[auth.ID]
	if (hasLifecycle && requestLifecycle != m.codexRateLimitContinuityLifecycle) || canonical == nil {
		m.mu.RUnlock()
		return ctx, false
	}
	modelKey := m.selectionModelKeyForAuth(canonical, routeModel)
	if modelKey == "" {
		m.mu.RUnlock()
		return ctx, true
	}
	attempt, allowed := m.codexRateLimitContinuity.begin(codexRateLimitContinuityKey{authID: auth.ID, model: modelKey}, sessionID)
	m.mu.RUnlock()
	if !allowed {
		return ctx, false
	}
	if attempt.canaryToken != 0 {
		logEntryWithRequestID(ctx).
			WithField("auth_id", auth.ID).
			WithField("model", modelKey).
			WithField("session", sessionLogIdentity(sessionID)).
			Info("codex rate-limit continuity: reserved recovery probe")
	}
	return context.WithValue(ctx, codexRateLimitContinuityAttemptContextKey{}, attempt), true
}

func (m *Manager) codexRateLimitContinuityDispatchDisposition(ctx context.Context) (allowed, confirmed bool) {
	if m == nil || m.codexRateLimitContinuity == nil {
		return true, false
	}
	attempt, ok := codexRateLimitContinuityAttemptFromContext(ctx)
	if !ok {
		return true, false
	}
	return m.codexRateLimitContinuity.dispatchAllowed(attempt)
}

func codexRateLimitContinuityAttemptFromContext(ctx context.Context) (codexRateLimitContinuityAttempt, bool) {
	if ctx == nil {
		return codexRateLimitContinuityAttempt{}, false
	}
	attempt, ok := ctx.Value(codexRateLimitContinuityAttemptContextKey{}).(codexRateLimitContinuityAttempt)
	if !ok {
		if deferred, found := ctx.Value(flowContinuityContextKey{}).(*flowDeferredContinuity); found {
			deferred.mu.Lock()
			attempt = deferred.attempt
			ok = deferred.activated
			deferred.mu.Unlock()
		}
	}
	return attempt, ok && attempt.key.authID != "" && attempt.key.model != "" && attempt.sessionID != ""
}

func (m *Manager) observeCodexRateLimitContinuityResult(ctx context.Context, result Result) codexRateLimitContinuityDisposition {
	if m == nil || m.codexRateLimitContinuity == nil || strings.ToLower(strings.TrimSpace(result.Provider)) != "codex" {
		return codexRateLimitContinuityNormal
	}
	effective, ok := m.codexRateLimitContinuityPolicyLocked()
	if !ok {
		return codexRateLimitContinuityNormal
	}
	attempt, ok := codexRateLimitContinuityAttemptFromContext(ctx)
	if !ok || attempt.key.authID != result.AuthID {
		return codexRateLimitContinuityNormal
	}
	disposition := m.codexRateLimitContinuity.observe(attempt, result.Success, result.ModelFallbackReason, effective)
	entry := logEntryWithRequestID(ctx).
		WithField("auth_id", result.AuthID).
		WithField("model", attempt.key.model).
		WithField("session", sessionLogIdentity(attempt.sessionID))
	switch {
	case disposition == codexRateLimitContinuityRecordOnly:
		entry.Debug("codex rate-limit continuity: ignored stale result after state generation advanced")
	case result.Success && attempt.canaryToken != 0:
		entry.Info("codex rate-limit continuity: recovery probe succeeded")
	case !result.Success && strings.EqualFold(strings.TrimSpace(result.ModelFallbackReason), internalconfig.CodexModelFallbackTriggerUsageLimit):
		entry.Info("codex rate-limit continuity: confirmed auth/model usage limit")
	case !result.Success && attempt.canaryToken != 0:
		entry.Info("codex rate-limit continuity: canary result was inconclusive")
	}
	return disposition
}

func (m *Manager) abandonCodexRateLimitContinuityAttempt(ctx context.Context) {
	if m == nil || m.codexRateLimitContinuity == nil {
		return
	}
	effective, ok := m.codexRateLimitContinuityPolicy()
	if !ok {
		return
	}
	attempt, ok := codexRateLimitContinuityAttemptFromContext(ctx)
	if !ok {
		return
	}
	m.codexRateLimitContinuity.abandon(attempt, effective)
}
