package auth

import (
	"context"
	"github.com/MoeForge/moego/ojson"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	internalconfig "github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/registry"
	cliproxyexecutor "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
)

type codexContinuityTestClock struct {
	mu  sync.Mutex
	now time.Time
}

type codexContinuityReloadStore struct {
	auth *Auth
}

func (s *codexContinuityReloadStore) List(context.Context) ([]*Auth, error) {
	if s == nil || s.auth == nil {
		return nil, nil
	}
	return []*Auth{s.auth.Clone()}, nil
}

func (*codexContinuityReloadStore) Save(context.Context, *Auth) (string, error) { return "", nil }
func (*codexContinuityReloadStore) Delete(context.Context, string) error        { return nil }

type codexContinuityUsageLimitError struct {
	retryAfter time.Duration
}

func (*codexContinuityUsageLimitError) Error() string { return "usage limit reached" }
func (*codexContinuityUsageLimitError) StatusCode() int {
	return http.StatusTooManyRequests
}
func (*codexContinuityUsageLimitError) ModelFallbackReason() string {
	return internalconfig.CodexModelFallbackTriggerUsageLimit
}
func (e *codexContinuityUsageLimitError) RetryAfter() *time.Duration {
	if e == nil {
		return nil
	}
	retryAfter := e.retryAfter
	return &retryAfter
}

func (c *codexContinuityTestClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.now
}

func (c *codexContinuityTestClock) Advance(d time.Duration) {
	c.mu.Lock()
	c.now = c.now.Add(d)
	c.mu.Unlock()
}

func codexContinuityTestPolicy(threshold int) internalconfig.EffectiveCodexRateLimitContinuityConfig {
	if threshold <= 0 {
		threshold = 2
	}
	return internalconfig.EffectiveCodexRateLimitContinuityConfig{
		Enabled:                      true,
		ObservationWindowSeconds:     10,
		EstablishedSuccessThreshold:  threshold,
		EstablishedSessionTTLSeconds: 3600,
	}
}

func newCodexContinuityTestStore(clock *codexContinuityTestClock) *codexRateLimitContinuityStore {
	store := newCodexRateLimitContinuityStore()
	store.now = clock.Now
	return store
}

func TestCodexRateLimitContinuityFirstUsageLimitConfirmsImmediately(t *testing.T) {
	clock := &codexContinuityTestClock{now: time.Unix(1700000000, 0)}
	store := newCodexContinuityTestStore(clock)
	cfg := codexContinuityTestPolicy(2)
	key := codexRateLimitContinuityKey{authID: "auth-a", model: "gpt-5"}
	prior, _ := store.begin(key, "execution:old")
	store.observe(prior, true, "", cfg)
	stream, _ := store.begin(key, "execution:stream")
	fresh, _ := store.begin(key, "execution:fresh")
	if got := store.observe(fresh, false, internalconfig.CodexModelFallbackTriggerUsageLimit, cfg); got != codexRateLimitContinuityNormal {
		t.Fatalf("first limit was suppressed: %v", got)
	}
	for _, id := range []string{"execution:old", "execution:fresh", "execution:stream"} {
		if _, ok := store.begin(key, id); ok {
			t.Fatalf("allowed %s through confirmed quota", id)
		}
	}
	if got := store.observe(stream, true, "", cfg); got != codexRateLimitContinuityRecordOnly {
		t.Fatal("late completion cleared a newer cooldown")
	}
	if allowed, confirmed := store.candidateDisposition(key); allowed || !confirmed {
		t.Fatal("first failure did not confirm")
	}
}

func TestCodexRateLimitContinuityFailedRecoveryRearmsCooldown(t *testing.T) {
	store := newCodexRateLimitContinuityStore()
	cfg := codexContinuityTestPolicy(2)
	key := codexRateLimitContinuityKey{authID: "auth-a", model: "gpt-5"}
	for i := 0; i < 3; i++ {
		attempt, ok := store.begin(key, "execution:old")
		if !ok || (i > 0 && attempt.canaryToken == 0) {
			t.Fatalf("probe %d: %+v", i, attempt)
		}
		if _, ok := store.begin(key, "execution:old"); i > 0 && ok {
			t.Fatal("same session bypassed single probe")
		}
		if got := store.observe(attempt, false, "usage-limit", cfg); got != codexRateLimitContinuityNormal {
			t.Fatalf("unexpected disposition %v", got)
		}
		if !store.reopenConfirmed(key, attempt.generation+1) {
			t.Fatal("missing cooldown generation")
		}
	}
}

func TestCodexRateLimitContinuityRecoveredGenerationRejectsStaleFailure(t *testing.T) {
	clock := &codexContinuityTestClock{now: time.Unix(1_700_000_000, 0)}
	store := newCodexContinuityTestStore(clock)
	cfg := codexContinuityTestPolicy(2)
	key := codexRateLimitContinuityKey{authID: "auth-a", model: "gpt-5"}
	staleFresh, _ := store.begin(key, "execution:stale")
	failingFresh, _ := store.begin(key, "execution:failing")
	store.observe(failingFresh, false, internalconfig.CodexModelFallbackTriggerUsageLimit, cfg)
	if !store.reopenConfirmed(key, failingFresh.generation+1) {
		t.Fatal("cannot reopen")
	}
	canary, _ := store.begin(key, "execution:canary")
	store.observe(canary, true, "", cfg)
	if got := store.observe(staleFresh, false, internalconfig.CodexModelFallbackTriggerUsageLimit, cfg); got != codexRateLimitContinuityRecordOnly {
		t.Fatalf("stale failure observe() = %v, want record-only", got)
	}
	store.mu.Lock()
	state := store.states[key]
	store.mu.Unlock()
	if state == nil || state.phase != codexRateLimitContinuityHealthy {
		t.Fatalf("recovered state = %+v", state)
	}
}

func TestCodexRateLimitContinuityOnlyOneConcurrentCanary(t *testing.T) {
	clock := &codexContinuityTestClock{now: time.Unix(1_700_000_000, 0)}
	store := newCodexContinuityTestStore(clock)
	key := codexRateLimitContinuityKey{authID: "auth-a", model: "gpt-5"}
	store.states[key] = &codexRateLimitContinuityState{
		phase:        codexRateLimitContinuityFreshBlocked,
		observeUntil: clock.Now().Add(-time.Second),
	}

	var allowed atomic.Int32
	var wg sync.WaitGroup
	for i := 0; i < 32; i++ {
		wg.Add(1)
		go func(index int) {
			defer wg.Done()
			attempt, ok := store.begin(key, "execution:canary-"+time.Unix(int64(index), 0).Format(time.RFC3339))
			if ok && attempt.canaryToken != 0 {
				allowed.Add(1)
			}
		}(i)
	}
	wg.Wait()
	if got := allowed.Load(); got != 1 {
		t.Fatalf("allowed canaries = %d, want 1", got)
	}
}

func TestCodexRateLimitContinuityAbandonedCanaryRequiresNewObservationWindow(t *testing.T) {
	clock := &codexContinuityTestClock{now: time.Unix(1_700_000_000, 0)}
	store := newCodexContinuityTestStore(clock)
	cfg := codexContinuityTestPolicy(2)
	key := codexRateLimitContinuityKey{authID: "auth-a", model: "gpt-5"}
	store.states[key] = &codexRateLimitContinuityState{
		phase:        codexRateLimitContinuityFreshBlocked,
		generation:   1,
		observeUntil: clock.Now().Add(-time.Second),
	}
	canary, allowed := store.begin(key, "execution:canary")
	if !allowed || canary.canaryToken == 0 {
		t.Fatalf("canary = %+v allowed=%t", canary, allowed)
	}
	store.abandon(canary, cfg)
	if allowed, _ := store.candidateDisposition(key); allowed {
		t.Fatal("next canary was allowed immediately after abandonment")
	}
	clock.Advance(11 * time.Second)
	if allowed, _ := store.candidateDisposition(key); !allowed {
		t.Fatal("next canary was not allowed after the new observation window")
	}
}

func TestCodexRateLimitContinuityActiveAttemptsDrainAfterChurn(t *testing.T) {
	clock := &codexContinuityTestClock{now: time.Unix(1_700_000_000, 0)}
	store := newCodexContinuityTestStore(clock)
	cfg := codexContinuityTestPolicy(2)
	key := codexRateLimitContinuityKey{authID: "auth-a", model: "gpt-5"}

	for i := 0; i < 512; i++ {
		sessionID := "execution:churn-" + time.Unix(int64(i), 0).Format(time.RFC3339Nano)
		attempt, allowed := store.begin(key, sessionID)
		if !allowed || attempt.attemptToken == 0 {
			t.Fatalf("begin %d = %+v allowed=%t", i, attempt, allowed)
		}
		if i%2 == 0 {
			store.observe(attempt, true, "", cfg)
		} else {
			store.abandon(attempt, cfg)
		}
	}

	store.mu.Lock()
	defer store.mu.Unlock()
	if got := len(store.activeAttempts); got != 0 {
		t.Fatalf("active attempts after churn = %d, want 0", got)
	}
	state := store.states[key]
	if state == nil {
		t.Fatal("continuity state missing after churn")
	}
	if got := len(state.inFlight); got != 0 {
		t.Fatalf("in-flight sessions after churn = %d, want 0", got)
	}
}

func TestCodexRateLimitContinuitySameSessionDifferentModelIsFresh(t *testing.T) {
	clock := &codexContinuityTestClock{now: time.Unix(1_700_000_000, 0)}
	store := newCodexContinuityTestStore(clock)
	cfg := codexContinuityTestPolicy(2)
	modelA := codexRateLimitContinuityKey{authID: "auth-a", model: "gpt-a"}
	modelB := codexRateLimitContinuityKey{authID: "auth-a", model: "gpt-b"}
	attemptA, _ := store.begin(modelA, "execution:same")
	store.observe(attemptA, true, "", cfg)
	attemptB, allowed := store.begin(modelB, "execution:same")
	if !allowed || attemptB.canaryToken != 0 {
		t.Fatalf("model B attempt = %+v allowed=%t, want fresh", attemptB, allowed)
	}
}

func TestCodexRateLimitStableSessionIDPrefersAllowedConversationOverRequestID(t *testing.T) {
	opts := cliproxyexecutor.Options{
		Headers:         http.Header{"X-Client-Request-Id": []string{"ephemeral"}},
		OriginalRequest: []byte(`{"metadata":{"user_id":"generic"},"conversation_id":"conversation-1"}`),
	}
	if got := codexRateLimitStableSessionID(opts); got != "conv:conversation-1" {
		t.Fatalf("stable session id = %q, want conversation ID", got)
	}
	opts.Headers.Set("Session-Id", "codex-session")
	if got := codexRateLimitStableSessionID(opts); got != "codex:codex-session" {
		t.Fatalf("stable session id = %q, want Codex session header", got)
	}
}

func TestCodexRateLimitStableSessionIDMatchesSelectorClaudePriority(t *testing.T) {
	opts := cliproxyexecutor.Options{
		Headers: http.Header{
			"X-Session-ID":        []string{"header-session"},
			"X-Client-Request-Id": []string{"ephemeral"},
		},
		OriginalRequest: []byte(`{"metadata":{"user_id":"user_hash_account__session_123e4567-e89b-12d3-a456-426614174000"},"conversation_id":"conversation-1"}`),
	}
	if got := codexRateLimitStableSessionID(opts); got != "claude:123e4567-e89b-12d3-a456-426614174000" {
		t.Fatalf("stable session id = %q, want Claude session before header", got)
	}
}

func TestCodexRateLimitContinuitySettingsChangedIgnoresLegacyLeases(t *testing.T) {
	base := &internalconfig.Config{
		Routing: internalconfig.RoutingConfig{SessionAffinity: true, SessionAffinityTTL: "1h"},
		Codex: internalconfig.CodexConfig{RateLimitContinuity: internalconfig.CodexRateLimitContinuityConfig{
			Enabled:                      true,
			ObservationWindowSeconds:     10,
			EstablishedSuccessThreshold:  2,
			EstablishedSessionTTLSeconds: 3600,
		}},
	}
	if codexRateLimitContinuitySettingsChanged(base, base) {
		t.Fatal("unchanged config reported a continuity contract change")
	}
	legacy := *base
	legacy.Codex.RateLimitContinuity.EstablishedSessionTTLSeconds++
	legacy.Codex.RateLimitContinuity.EstablishedSuccessThreshold++
	if codexRateLimitContinuitySettingsChanged(base, &legacy) {
		t.Fatal("obsolete lease controls affected admission")
	}
	for _, tc := range []struct {
		name   string
		mutate func(*internalconfig.Config)
	}{
		{name: "enabled", mutate: func(cfg *internalconfig.Config) { cfg.Codex.RateLimitContinuity.Enabled = false }},
		{name: "observation window", mutate: func(cfg *internalconfig.Config) { cfg.Codex.RateLimitContinuity.ObservationWindowSeconds++ }},
		{name: "home mode", mutate: func(cfg *internalconfig.Config) { cfg.Home.Enabled = true }},
		{name: "affinity enabled", mutate: func(cfg *internalconfig.Config) { cfg.Routing.SessionAffinity = false }},
		{name: "affinity TTL", mutate: func(cfg *internalconfig.Config) { cfg.Routing.SessionAffinityTTL = "30m" }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			changed := *base
			tc.mutate(&changed)
			if !codexRateLimitContinuitySettingsChanged(base, &changed) {
				t.Fatalf("%s change did not invalidate continuity state", tc.name)
			}
		})
	}
}

func TestManagerCodexRateLimitContinuitySelectorReplacementClearsState(t *testing.T) {
	executor := &codexContinuityTestExecutor{failures: make(map[string]error)}
	manager := newCodexContinuityManager(t, executor, []string{"auth-a"}, []string{"gpt-5"}, 2)
	sessionID := "selector-replacement"
	if _, err := manager.Execute(context.Background(), []string{"codex"}, cliproxyexecutor.Request{Model: "gpt-5"}, codexContinuityOptions(sessionID)); err != nil {
		t.Fatalf("establish Execute() error = %v", err)
	}

	key := codexRateLimitContinuityKey{authID: "auth-a", model: "gpt-5"}
	manager.codexRateLimitContinuity.mu.Lock()
	before := manager.codexRateLimitContinuity.states[key]
	manager.codexRateLimitContinuity.mu.Unlock()
	if before == nil {
		t.Fatal("missing state before selector replacement")
	}
	previous, _ := manager.selector.(*SessionAffinitySelector)
	manager.SetSelector(NewSessionAffinitySelectorWithConfig(SessionAffinityConfig{
		Fallback: &FillFirstSelector{},
		TTL:      100 * time.Millisecond,
	}))
	if previous != nil {
		previous.Stop()
	}

	manager.codexRateLimitContinuity.mu.Lock()
	stateCount := len(manager.codexRateLimitContinuity.states)
	activeCount := len(manager.codexRateLimitContinuity.activeAttempts)
	manager.codexRateLimitContinuity.mu.Unlock()
	if stateCount != 0 || activeCount != 0 {
		t.Fatalf("selector replacement retained continuity state: states=%d active=%d", stateCount, activeCount)
	}
}

func TestCodexRateLimitContinuityLifecycleClearDoesNotResurrectFromInFlightResult(t *testing.T) {
	clock := &codexContinuityTestClock{now: time.Unix(1_700_000_000, 0)}
	cfg := codexContinuityTestPolicy(2)
	key := codexRateLimitContinuityKey{authID: "auth-a", model: "gpt-5"}
	for _, tc := range []struct {
		name  string
		clear func(*codexRateLimitContinuityStore)
	}{
		{name: "global clear", clear: func(s *codexRateLimitContinuityStore) { s.clear() }},
		{name: "auth removal", clear: func(s *codexRateLimitContinuityStore) { s.removeAuth("auth-a") }},
		{name: "session close", clear: func(s *codexRateLimitContinuityStore) { s.removeSession("execution:in-flight") }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			store := newCodexContinuityTestStore(clock)
			attempt, allowed := store.begin(key, "execution:in-flight")
			if !allowed || attempt.attemptToken == 0 {
				t.Fatalf("begin = %+v allowed=%t", attempt, allowed)
			}
			tc.clear(store)
			if got := store.observe(attempt, true, "", cfg); got != codexRateLimitContinuityRecordOnly {
				t.Fatalf("in-flight completion disposition = %v, want record-only", got)
			}
			store.mu.Lock()
			state, exists := store.states[key]
			attemptExists := false
			if state != nil {
				_, attemptExists = state.inFlight["execution:in-flight"]
			}
			store.mu.Unlock()
			if tc.name == "session close" {
				if attemptExists {
					t.Fatal("session-close stale completion recreated in-flight state")
				}
			} else if exists {
				t.Fatal("stale in-flight completion recreated continuity state")
			}
		})
	}
}

func TestManagerCodexRateLimitContinuityLifecycleEntrypointsDoNotResurrectAttempts(t *testing.T) {
	newAttempt := func(t *testing.T) (*Manager, context.Context, codexRateLimitContinuityKey) {
		t.Helper()
		executor := &codexContinuityTestExecutor{failures: make(map[string]error)}
		manager := newCodexContinuityManager(t, executor, []string{"auth-a"}, []string{"gpt-5"}, 2)
		auth, _ := manager.GetByID("auth-a")
		ctx, allowed := manager.beginCodexRateLimitContinuityAttempt(context.Background(), auth, "codex", "gpt-5", codexContinuityOptions("entrypoint"))
		if !allowed {
			t.Fatal("begin rejected")
		}
		return manager, ctx, codexRateLimitContinuityKey{authID: "auth-a", model: "gpt-5"}
	}
	for _, tc := range []struct {
		name  string
		clear func(*Manager)
	}{
		{name: "session close", clear: func(m *Manager) { m.CloseExecutionSession("entrypoint") }},
		{name: "hot reload", clear: func(m *Manager) {
			m.SetConfig(&internalconfig.Config{Routing: internalconfig.RoutingConfig{SessionAffinity: true, SessionAffinityTTL: "10m"}, Codex: internalconfig.CodexConfig{RateLimitContinuity: internalconfig.CodexRateLimitContinuityConfig{Enabled: true, ObservationWindowSeconds: 11, EstablishedSuccessThreshold: 2, EstablishedSessionTTLSeconds: 3600}}})
		}},
		{name: "load", clear: func(m *Manager) {
			m.SetStore(&countingStore{})
			if err := m.Load(context.Background()); err != nil {
				t.Fatalf("Load() error = %v", err)
			}
		}},
		{name: "auth removal", clear: func(m *Manager) { m.invalidateSessionAffinity("auth-a") }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			manager, ctx, key := newAttempt(t)
			tc.clear(manager)
			manager.MarkResult(ctx, Result{AuthID: "auth-a", Provider: "codex", Model: "gpt-5", Success: true})
			manager.codexRateLimitContinuity.mu.Lock()
			state := manager.codexRateLimitContinuity.states[key]
			pending := 0
			if state != nil {
				pending = state.inFlight["execution:entrypoint"]
			}
			manager.codexRateLimitContinuity.mu.Unlock()
			if pending != 0 {
				t.Fatalf("%s stale completion recreated attempt: %v", tc.name, pending)
			}
		})
	}
}

func TestManagerCodexRateLimitContinuityLifecycleResetAfterAdmissionBlocksDispatch(t *testing.T) {
	for _, tc := range []struct {
		name  string
		reset func(*testing.T, *Manager, string)
	}{
		{
			name: "load",
			reset: func(t *testing.T, manager *Manager, _ string) {
				t.Helper()
				auth, ok := manager.GetByID("auth-a")
				if !ok || auth == nil {
					t.Fatal("auth-a missing before Load")
				}
				manager.SetStore(&codexContinuityReloadStore{auth: auth})
				if err := manager.Load(context.Background()); err != nil {
					t.Fatalf("Load() error = %v", err)
				}
			},
		},
		{
			name: "remove",
			reset: func(_ *testing.T, manager *Manager, _ string) {
				manager.Remove(context.Background(), "auth-a")
			},
		},
		{
			name: "close execution session",
			reset: func(_ *testing.T, manager *Manager, sessionID string) {
				manager.CloseExecutionSession(sessionID)
			},
		},
		{
			name: "changed config",
			reset: func(_ *testing.T, manager *Manager, _ string) {
				manager.SetConfig(&internalconfig.Config{
					Routing: internalconfig.RoutingConfig{SessionAffinity: true},
					Codex: internalconfig.CodexConfig{RateLimitContinuity: internalconfig.CodexRateLimitContinuityConfig{
						Enabled:                      true,
						ObservationWindowSeconds:     11,
						EstablishedSuccessThreshold:  2,
						EstablishedSessionTTLSeconds: 3600,
					}},
				})
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			executor := &codexContinuityTestExecutor{failures: make(map[string]error)}
			manager := newCodexContinuityManager(t, executor, []string{"auth-a"}, []string{"gpt-5"}, 2)
			sessionID := "lifecycle-race"
			if _, err := manager.Execute(context.Background(), []string{"codex"}, cliproxyexecutor.Request{Model: "gpt-5"}, codexContinuityOptions(sessionID)); err != nil {
				t.Fatalf("establish Execute() error = %v", err)
			}

			beforeCalls := len(executor.snapshot())
			var callbackCalls atomic.Int32
			opts := codexContinuityOptions(sessionID)
			opts.Metadata[cliproxyexecutor.SelectedAuthCallbackMetadataKey] = func(string) {
				callbackCalls.Add(1)
			}
			var once sync.Once
			manager.continuityBeforeDispatchHook = func() {
				once.Do(func() { tc.reset(t, manager, sessionID) })
			}
			_, err := manager.Execute(context.Background(), []string{"codex"}, cliproxyexecutor.Request{Model: "gpt-5"}, opts)
			manager.continuityBeforeDispatchHook = nil
			if err == nil {
				t.Fatal("Execute() error = nil after lifecycle reset")
			}
			if got := len(executor.snapshot()); got != beforeCalls {
				t.Fatalf("executor calls after lifecycle reset = %d, want %d", got, beforeCalls)
			}
			if got := callbackCalls.Load(); got != 0 {
				t.Fatalf("selected-auth callback calls = %d, want 0", got)
			}
			if _, published := opts.Metadata[cliproxyexecutor.SelectedAuthMetadataKey]; published {
				t.Fatal("selected auth metadata was published for zero-dispatch request")
			}

			key := codexRateLimitContinuityKey{authID: "auth-a", model: "gpt-5"}
			manager.codexRateLimitContinuity.mu.Lock()
			state := manager.codexRateLimitContinuity.states[key]

			inFlight := 0
			if state != nil {

				inFlight = state.inFlight["execution:"+sessionID]
			}
			activeAttempts := len(manager.codexRateLimitContinuity.activeAttempts)
			manager.codexRateLimitContinuity.mu.Unlock()
			if inFlight != 0 || activeAttempts != 0 {
				t.Fatalf("lifecycle reset resurrected continuity state: in-flight=%d active=%d", inFlight, activeAttempts)
			}
		})
	}
}

func TestManagerCodexRateLimitContinuityInactiveScopesBypassLifecycleAndCanonicalGuards(t *testing.T) {
	for _, tc := range []struct {
		name string
		cfg  *internalconfig.Config
		opts cliproxyexecutor.Options
		want bool
	}{
		{
			name: "default off",
			cfg:  &internalconfig.Config{Routing: internalconfig.RoutingConfig{SessionAffinity: true}},
			opts: codexContinuityOptions("default-off"),
			want: true,
		},
		{
			name: "home runtime auth",
			cfg: &internalconfig.Config{
				Home:    internalconfig.HomeConfig{Enabled: true},
				Routing: internalconfig.RoutingConfig{SessionAffinity: true},
				Codex: internalconfig.CodexConfig{RateLimitContinuity: internalconfig.CodexRateLimitContinuityConfig{
					Enabled: true,
				}},
			},
			opts: codexContinuityOptions("home"),
			want: true,
		},
		{
			name: "no stable session",
			cfg: &internalconfig.Config{
				Routing: internalconfig.RoutingConfig{SessionAffinity: true},
				Codex: internalconfig.CodexConfig{RateLimitContinuity: internalconfig.CodexRateLimitContinuityConfig{
					Enabled: true,
				}},
			},
			opts: cliproxyexecutor.Options{},
			want: true,
		},
		{
			name: "active continuity requires canonical auth",
			cfg: &internalconfig.Config{
				Routing: internalconfig.RoutingConfig{SessionAffinity: true},
				Codex: internalconfig.CodexConfig{RateLimitContinuity: internalconfig.CodexRateLimitContinuityConfig{
					Enabled: true,
				}},
			},
			opts: codexContinuityOptions("active"),
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			selector := NewSessionAffinitySelector(&FillFirstSelector{})
			manager := NewManager(nil, selector, nil)
			t.Cleanup(selector.Stop)
			manager.SetConfig(tc.cfg)
			ctx := manager.withCodexRateLimitContinuityLifecycle(context.Background())
			manager.mu.Lock()
			manager.advanceCodexRateLimitContinuityLifecycleLocked()
			manager.mu.Unlock()
			_, allowed := manager.beginCodexRateLimitContinuityAttempt(ctx, &Auth{ID: "runtime-only", Provider: "codex"}, "codex", "gpt-5", tc.opts)
			if allowed != tc.want {
				t.Fatalf("begin allowed = %t, want %t", allowed, tc.want)
			}
		})
	}
}

func TestManagerCodexRateLimitContinuityHomeCodexDispatchBypassesContinuity(t *testing.T) {
	executor := &codexContinuityTestExecutor{failures: make(map[string]error)}
	manager := NewManager(nil, NewSessionAffinitySelector(&FillFirstSelector{}), nil)
	t.Cleanup(func() {
		if selector, ok := manager.selector.(*SessionAffinitySelector); ok {
			selector.Stop()
		}
	})
	manager.SetRetryConfig(0, 0, 0)
	manager.SetConfig(&internalconfig.Config{
		Home:    internalconfig.HomeConfig{Enabled: true},
		Routing: internalconfig.RoutingConfig{SessionAffinity: true},
		Codex: internalconfig.CodexConfig{RateLimitContinuity: internalconfig.CodexRateLimitContinuityConfig{
			Enabled: true,
		}},
	})
	manager.RegisterExecutor(executor)
	sessionID := "home-codex"
	homeAuth := &Auth{
		ID:       "home-codex-auth",
		Provider: "codex",
		Status:   StatusActive,
		Attributes: map[string]string{
			"websockets":                  "true",
			homeUpstreamModelAttributeKey: "gpt-5",
		},
	}
	homeAuth.EnsureIndex()
	manager.rememberHomeRuntimeAuth(sessionID, homeAuth)

	opts := codexContinuityOptions(sessionID)
	opts.Metadata[cliproxyexecutor.PinnedAuthMetadataKey] = homeAuth.ID
	resp, err := manager.Execute(cliproxyexecutor.WithDownstreamWebsocket(context.Background()), []string{"codex"}, cliproxyexecutor.Request{Model: "gpt-5"}, opts)
	if err != nil || string(resp.Payload) != "home-codex-auth|gpt-5|home-codex" {
		t.Fatalf("Execute() response/error = %q/%v", resp.Payload, err)
	}
	if calls := executor.snapshot(); len(calls) != 1 || calls[0] != "home-codex-auth|gpt-5|home-codex" {
		t.Fatalf("executor calls = %#v, want one Home Codex dispatch", calls)
	}
}

func TestManagerCodexRateLimitContinuityUnrelatedSessionCloseDoesNotBlockDispatch(t *testing.T) {
	executor := &codexContinuityTestExecutor{failures: make(map[string]error)}
	manager := newCodexContinuityManager(t, executor, []string{"auth-a"}, []string{"gpt-5"}, 2)
	var once sync.Once
	manager.continuityBeforeDispatchHook = func() {
		once.Do(func() { manager.CloseExecutionSession("unrelated") })
	}
	defer func() { manager.continuityBeforeDispatchHook = nil }()
	resp, err := manager.Execute(context.Background(), []string{"codex"}, cliproxyexecutor.Request{Model: "gpt-5"}, codexContinuityOptions("session-b"))
	if err != nil || string(resp.Payload) != "auth-a|gpt-5|session-b" {
		t.Fatalf("Execute() response/error = %q/%v", resp.Payload, err)
	}
	if calls := executor.snapshot(); len(calls) != 1 {
		t.Fatalf("executor calls = %#v, want one dispatch", calls)
	}
}

func TestManagerCodexRateLimitContinuityUnrelatedAuthRemovalDoesNotBlockDispatch(t *testing.T) {
	executor := &codexContinuityTestExecutor{failures: make(map[string]error)}
	manager := newCodexContinuityManager(t, executor, []string{"auth-a", "auth-b"}, []string{"gpt-5"}, 2)
	var once sync.Once
	manager.continuityBeforeDispatchHook = func() {
		once.Do(func() { manager.Remove(context.Background(), "auth-a") })
	}
	defer func() { manager.continuityBeforeDispatchHook = nil }()
	opts := codexContinuityOptions("session-b")
	opts.Metadata[cliproxyexecutor.PinnedAuthMetadataKey] = "auth-b"
	resp, err := manager.Execute(context.Background(), []string{"codex"}, cliproxyexecutor.Request{Model: "gpt-5"}, opts)
	if err != nil || string(resp.Payload) != "auth-b|gpt-5|session-b" {
		t.Fatalf("Execute() response/error = %q/%v", resp.Payload, err)
	}
	if calls := executor.snapshot(); len(calls) != 1 || calls[0] != "auth-b|gpt-5|session-b" {
		t.Fatalf("executor calls = %#v, want auth-b only", calls)
	}
}

func TestCodexRateLimitContinuitySessionCloseReleasesAttempt(t *testing.T) {
	store := newCodexRateLimitContinuityStore()
	key := codexRateLimitContinuityKey{authID: "auth-a", model: "gpt-5"}
	store.states[key] = &codexRateLimitContinuityState{
		phase:      codexRateLimitContinuityFreshBlocked,
		generation: 1,
	}
	attempt, ok := store.begin(key, "execution:one")
	if !ok || attempt.canaryToken == 0 {
		t.Fatal("expected a recovery attempt")
	}
	store.removeSession("execution:one")
	store.mu.Lock()
	state := store.states[key]
	inFlight := state.inFlight["execution:one"]
	canaryToken := state.canaryToken
	activeAttempts := len(store.activeAttempts)
	store.mu.Unlock()
	if inFlight != 0 || canaryToken != 0 || activeAttempts != 0 {
		t.Fatalf("CloseExecutionSession retained state: in-flight=%d canary=%d active=%d", inFlight, canaryToken, activeAttempts)
	}
}

func TestCodexRateLimitContinuityStaleSuccessAndUsageLimitAreRecordOnly(t *testing.T) {
	clock := &codexContinuityTestClock{now: time.Unix(1_700_000_000, 0)}
	store := newCodexContinuityTestStore(clock)
	cfg := codexContinuityTestPolicy(2)
	key := codexRateLimitContinuityKey{authID: "auth-a", model: "gpt-5"}
	store.states[key] = &codexRateLimitContinuityState{
		phase:      codexRateLimitContinuityConfirmedCooldown,
		generation: 2,
	}
	for _, result := range []struct {
		name    string
		success bool
		reason  string
	}{
		{name: "success", success: true},
		{name: "usage-limit", reason: internalconfig.CodexModelFallbackTriggerUsageLimit},
	} {
		t.Run(result.name, func(t *testing.T) {
			attempt := codexRateLimitContinuityAttempt{key: key, sessionID: "execution:stale-" + result.name, generation: 1}
			if got := store.observe(attempt, result.success, result.reason, cfg); got != codexRateLimitContinuityRecordOnly {
				t.Fatalf("stale %s = %v, want record-only", result.name, got)
			}
		})
	}
}

func TestCodexRateLimitContinuityStaleNonQuotaFailureStillMutatesAvailability(t *testing.T) {
	executor := &codexContinuityTestExecutor{failures: make(map[string]error)}
	manager := newCodexContinuityManager(t, executor, []string{"auth-a"}, []string{"gpt-5"}, 2)
	key := codexRateLimitContinuityKey{authID: "auth-a", model: "gpt-5"}
	manager.codexRateLimitContinuity.states[key] = &codexRateLimitContinuityState{
		phase:      codexRateLimitContinuityConfirmedCooldown,
		generation: 2,
	}
	ctx := context.WithValue(context.Background(), codexRateLimitContinuityAttemptContextKey{}, codexRateLimitContinuityAttempt{
		key: key, sessionID: "execution:stale-401", generation: 1,
	})
	manager.MarkResult(ctx, Result{AuthID: "auth-a", Provider: "codex", Model: "gpt-5", Success: false, Error: &Error{HTTPStatus: http.StatusUnauthorized, Message: "expired"}})
	auth, _ := manager.GetByID("auth-a")
	state := auth.ModelStates["gpt-5"]
	if state == nil || state.NextRetryAfter.IsZero() || !state.Unavailable {
		t.Fatalf("stale 401 did not mutate availability: %+v", state)
	}
}

func TestCodexRateLimitContinuityStaleInvalidGrantStillMutatesAvailability(t *testing.T) {
	executor := &codexContinuityTestExecutor{failures: make(map[string]error)}
	manager := newCodexContinuityManager(t, executor, []string{"auth-a"}, []string{"gpt-5"}, 2)
	key := codexRateLimitContinuityKey{authID: "auth-a", model: "gpt-5"}
	manager.codexRateLimitContinuity.states[key] = &codexRateLimitContinuityState{
		phase:      codexRateLimitContinuityConfirmedCooldown,
		generation: 2,
	}
	ctx := context.WithValue(context.Background(), codexRateLimitContinuityAttemptContextKey{}, codexRateLimitContinuityAttempt{
		key: key, sessionID: "execution:stale-invalid-grant", generation: 1,
	})
	manager.MarkResult(ctx, Result{
		AuthID: "auth-a", Provider: "codex", Model: "gpt-5", Success: false,
		Error: &Error{HTTPStatus: http.StatusBadRequest, Code: "invalid_grant", Message: "invalid_grant"},
	})
	auth, _ := manager.GetByID("auth-a")
	state := auth.ModelStates["gpt-5"]
	if state == nil || state.NextRetryAfter.IsZero() || !state.Unavailable || !strings.Contains(strings.ToLower(state.StatusMessage), "invalid_grant") {
		t.Fatalf("stale invalid_grant did not mutate availability: %+v", state)
	}
}

func TestCodexRateLimitContinuityConfirmedRecoveryReopensAsSingleCanary(t *testing.T) {
	clock := &codexContinuityTestClock{now: time.Unix(1_700_000_000, 0)}
	store := newCodexContinuityTestStore(clock)
	key := codexRateLimitContinuityKey{authID: "auth-a", model: "gpt-5"}
	store.states[key] = &codexRateLimitContinuityState{
		phase:      codexRateLimitContinuityConfirmedCooldown,
		generation: 4,
		inFlight:   map[string]int{"execution:old-three": 1},
	}
	store.reopenConfirmed(key, 4)
	store.mu.Lock()
	state := store.states[key]

	oldInflight := len(state.inFlight)
	store.mu.Unlock()
	if oldInflight != 0 {
		t.Fatalf("confirmed recovery retained stale continuity evidence: in-flight=%d", oldInflight)
	}
	first, allowed := store.begin(key, "execution:recover-1")
	if !allowed || first.canaryToken == 0 {
		t.Fatalf("recovery attempt = %+v allowed=%t, want one canary", first, allowed)
	}
	if _, allowed := store.begin(key, "execution:recover-2"); allowed {
		t.Fatal("confirmed recovery admitted a second fresh request")
	}
}

func TestCodexRateLimitContinuityDispatchRecheckRejectsConfirmedBarrier(t *testing.T) {
	store := newCodexRateLimitContinuityStore()
	key := codexRateLimitContinuityKey{authID: "auth-a", model: "gpt-5"}
	attempt := codexRateLimitContinuityAttempt{key: key, sessionID: "execution:barrier", generation: 1}
	store.states[key] = &codexRateLimitContinuityState{
		phase:      codexRateLimitContinuityConfirmedCooldown,
		generation: 2,
	}
	if allowed, _ := store.dispatchAllowed(attempt); allowed {
		t.Fatal("dispatch recheck admitted request after confirmation")
	}
}

func TestCodexRateLimitContinuityDispatchRecheckReleasesInFlightAttempt(t *testing.T) {
	clock := &codexContinuityTestClock{now: time.Unix(1_700_000_000, 0)}
	store := newCodexContinuityTestStore(clock)
	cfg := codexContinuityTestPolicy(2)
	key := codexRateLimitContinuityKey{authID: "auth-a", model: "gpt-5"}
	attempt, allowed := store.begin(key, "execution:recheck")
	if !allowed {
		t.Fatal("healthy begin rejected")
	}
	store.mu.Lock()
	state := store.states[key]
	state.phase = codexRateLimitContinuityConfirmedCooldown
	state.generation++
	store.mu.Unlock()
	if allowed, confirmed := store.dispatchAllowed(attempt); allowed || !confirmed {
		t.Fatalf("dispatch disposition = allowed=%t confirmed=%t, want rejected confirmed", allowed, confirmed)
	}
	store.abandon(attempt, cfg)
	store.mu.Lock()
	defer store.mu.Unlock()
	if got := store.states[key].inFlight["execution:recheck"]; got != 0 {
		t.Fatalf("in-flight after rejected dispatch = %d, want 0", got)
	}
	if got := len(store.activeAttempts); got != 0 {
		t.Fatalf("active attempts after rejected dispatch = %d, want 0", got)
	}
}

func TestManagerCodexRateLimitContinuityConfirmationBarrierBlocksDispatchAndStaleSuccess(t *testing.T) {
	executor := &codexContinuityTestExecutor{failures: make(map[string]error)}
	manager := newCodexContinuityManager(t, executor, []string{"auth-a"}, []string{"gpt-5"}, 2)
	key := codexRateLimitContinuityKey{authID: "auth-a", model: "gpt-5"}
	manager.codexRateLimitContinuity.states[key] = &codexRateLimitContinuityState{
		phase: codexRateLimitContinuityFreshBlocked, generation: 1,
	}
	confirmCtx := context.WithValue(context.Background(), codexRateLimitContinuityAttemptContextKey{}, codexRateLimitContinuityAttempt{
		key: key, sessionID: "execution:established", generation: 1,
	})
	// Buffer the notification so MarkResult cannot reach the hook before the
	// assertion goroutine begins receiving and lose the non-blocking signal.
	entered := make(chan struct{}, 1)
	release := make(chan struct{})
	manager.continuityTransitionHook = func() {
		select {
		case entered <- struct{}{}:
		default:
		}
		<-release
	}
	marked := make(chan struct{})
	go func() {
		defer close(marked)
		manager.MarkResult(confirmCtx, Result{
			AuthID: "auth-a", Provider: "codex", Model: "gpt-5", Success: false,
			Error:               &Error{HTTPStatus: http.StatusTooManyRequests, Message: "limit"},
			ModelFallbackReason: internalconfig.CodexModelFallbackTriggerUsageLimit,
		})
	}()
	select {
	case <-entered:
	case <-time.After(5 * time.Second):
		t.Fatal("confirmation did not reach manager-lock barrier")
	}
	competingDone := make(chan error, 1)
	go func() {
		_, err := manager.Execute(context.Background(), []string{"codex"}, cliproxyexecutor.Request{Model: "gpt-5"}, codexContinuityOptions("racing-fresh"))
		competingDone <- err
	}()
	select {
	case err := <-competingDone:
		t.Fatalf("competing Execute returned before confirmation barrier release: %v", err)
	case <-time.After(100 * time.Millisecond):
		if got := len(executor.snapshot()); got != 0 {
			t.Fatalf("competing request dispatched during confirmation barrier: %#v", executor.snapshot())
		}
	}
	close(release)
	<-marked
	if err := <-competingDone; err == nil {
		t.Fatal("competing Execute unexpectedly succeeded after confirmed cooldown")
	}
	if got := len(executor.snapshot()); got != 0 {
		t.Fatalf("competing request dispatched after confirmed cooldown: %#v", executor.snapshot())
	}
	manager.continuityTransitionHook = nil
	manager.MarkResult(confirmCtx, Result{AuthID: "auth-a", Provider: "codex", Model: "gpt-5", Success: true})
	auth, _ := manager.GetByID("auth-a")
	state := auth.ModelStates["gpt-5"]
	if state == nil || !state.Quota.Exceeded || state.NextRetryAfter.IsZero() {
		t.Fatalf("stale success cleared confirmed cooldown: %+v", state)
	}
}

func TestManagerCodexRateLimitContinuityCloseLoadAndAuthRemovalClearState(t *testing.T) {
	store := &countingStore{}
	manager := NewManager(store, NewSessionAffinitySelector(&FillFirstSelector{}), nil)
	t.Cleanup(func() {
		if selector, ok := manager.selector.(*SessionAffinitySelector); ok {
			selector.Stop()
		}
	})
	key := codexRateLimitContinuityKey{authID: "auth-a", model: "gpt-5"}
	putState := func() {
		manager.codexRateLimitContinuity.mu.Lock()
		manager.codexRateLimitContinuity.states[key] = &codexRateLimitContinuityState{inFlight: map[string]int{"execution:close": 1}}
		manager.codexRateLimitContinuity.mu.Unlock()
	}
	putState()
	manager.CloseExecutionSession("close")
	manager.codexRateLimitContinuity.mu.Lock()
	pending := manager.codexRateLimitContinuity.states[key].inFlight["execution:close"]
	manager.codexRateLimitContinuity.mu.Unlock()
	if pending != 0 {
		t.Fatal("CloseExecutionSession did not clear continuity attempt")
	}
	putState()
	if err := manager.Load(context.Background()); err != nil {
		t.Fatalf("Load() error = %v", err)
	}
	manager.codexRateLimitContinuity.mu.Lock()
	count := len(manager.codexRateLimitContinuity.states)
	manager.codexRateLimitContinuity.mu.Unlock()
	if count != 0 {
		t.Fatalf("Load retained %d continuity states", count)
	}
	putState()
	manager.invalidateSessionAffinity("auth-a")
	manager.codexRateLimitContinuity.mu.Lock()
	count = len(manager.codexRateLimitContinuity.states)
	manager.codexRateLimitContinuity.mu.Unlock()
	if count != 0 {
		t.Fatalf("auth removal retained %d continuity states", count)
	}
}

type codexContinuityTestExecutor struct {
	mu              sync.Mutex
	calls           []string
	failures        map[string]error
	streamPayloads  map[string][]cliproxyexecutor.StreamChunk
	streamStarted   chan struct{}
	streamRelease   chan struct{}
	blockExecuteKey string
	executeStarted  chan struct{}
	executeRelease  chan struct{}
}

func (e *codexContinuityTestExecutor) Identifier() string { return "codex" }

func codexContinuitySession(opts cliproxyexecutor.Options) string {
	if sessionID := contextStringValue(opts.Metadata[cliproxyexecutor.ExecutionSessionMetadataKey]); sessionID != "" {
		return sessionID
	}
	return strings.TrimSpace(ojson.GetBytes(opts.OriginalRequest, "conversation_id").String())
}

func (e *codexContinuityTestExecutor) callKey(auth *Auth, req cliproxyexecutor.Request, opts cliproxyexecutor.Options) string {
	authID := ""
	if auth != nil {
		authID = auth.ID
	}
	return authID + "|" + req.Model + "|" + codexContinuitySession(opts)
}

func (e *codexContinuityTestExecutor) record(key string) {
	e.mu.Lock()
	e.calls = append(e.calls, key)
	e.mu.Unlock()
}

func (e *codexContinuityTestExecutor) Execute(ctx context.Context, auth *Auth, req cliproxyexecutor.Request, opts cliproxyexecutor.Options) (cliproxyexecutor.Response, error) {
	key := e.callKey(auth, req, opts)
	e.record(key)
	if key == e.blockExecuteKey && e.executeRelease != nil {
		if e.executeStarted != nil {
			select {
			case e.executeStarted <- struct{}{}:
			default:
			}
		}
		select {
		case <-ctx.Done():
			return cliproxyexecutor.Response{}, ctx.Err()
		case <-e.executeRelease:
		}
	}
	if err := e.failures[key]; err != nil {
		return cliproxyexecutor.Response{}, err
	}
	return cliproxyexecutor.Response{Payload: []byte(key)}, nil
}

func (e *codexContinuityTestExecutor) ExecuteStream(ctx context.Context, auth *Auth, req cliproxyexecutor.Request, opts cliproxyexecutor.Options) (*cliproxyexecutor.StreamResult, error) {
	key := e.callKey(auth, req, opts)
	e.record(key)
	if chunks, ok := e.streamPayloads[key]; ok {
		out := make(chan cliproxyexecutor.StreamChunk)
		go func() {
			defer close(out)
			if e.streamStarted != nil {
				select {
				case e.streamStarted <- struct{}{}:
				default:
				}
			}
			for index, chunk := range chunks {
				if index == 1 && e.streamRelease != nil {
					select {
					case <-ctx.Done():
						return
					case <-e.streamRelease:
					}
				}
				select {
				case <-ctx.Done():
					return
				case out <- chunk:
				}
			}
		}()
		return &cliproxyexecutor.StreamResult{Chunks: out}, nil
	}
	ch := make(chan cliproxyexecutor.StreamChunk, 1)
	if err := e.failures[key]; err != nil {
		ch <- cliproxyexecutor.StreamChunk{Err: err}
	} else {
		ch <- cliproxyexecutor.StreamChunk{Payload: []byte(key)}
	}
	close(ch)
	return &cliproxyexecutor.StreamResult{Chunks: ch}, nil
}

func (e *codexContinuityTestExecutor) Refresh(_ context.Context, auth *Auth) (*Auth, error) {
	return auth, nil
}

func (e *codexContinuityTestExecutor) CountTokens(context.Context, *Auth, cliproxyexecutor.Request, cliproxyexecutor.Options) (cliproxyexecutor.Response, error) {
	return cliproxyexecutor.Response{}, nil
}

func (e *codexContinuityTestExecutor) HttpRequest(context.Context, *Auth, *http.Request) (*http.Response, error) {
	return nil, nil
}

func (e *codexContinuityTestExecutor) snapshot() []string {
	e.mu.Lock()
	defer e.mu.Unlock()
	return append([]string(nil), e.calls...)
}

func newCodexContinuityManager(t *testing.T, executor *codexContinuityTestExecutor, authIDs, models []string, threshold int) *Manager {
	t.Helper()
	manager := NewManager(nil, NewSessionAffinitySelector(&FillFirstSelector{}), nil)
	manager.SetRetryConfig(0, 0, 0)
	manager.SetConfig(&internalconfig.Config{
		Routing: internalconfig.RoutingConfig{SessionAffinity: true},
		Codex: internalconfig.CodexConfig{RateLimitContinuity: internalconfig.CodexRateLimitContinuityConfig{
			Enabled:                      true,
			ObservationWindowSeconds:     10,
			EstablishedSuccessThreshold:  threshold,
			EstablishedSessionTTLSeconds: 3600,
		}},
	})
	manager.RegisterExecutor(executor)
	reg := registry.GetGlobalRegistry()
	for _, authID := range authIDs {
		infos := make([]*registry.ModelInfo, 0, len(models))
		for _, model := range models {
			infos = append(infos, &registry.ModelInfo{ID: model})
		}
		reg.RegisterClient(authID, "codex", infos)
		if _, err := manager.Register(context.Background(), &Auth{ID: authID, Provider: "codex", Status: StatusActive}); err != nil {
			t.Fatalf("Register(%s) error = %v", authID, err)
		}
	}
	t.Cleanup(func() {
		for _, authID := range authIDs {
			reg.UnregisterClient(authID)
		}
		if selector, ok := manager.selector.(*SessionAffinitySelector); ok {
			selector.Stop()
		}
	})
	return manager
}

func codexContinuityOptions(sessionID string) cliproxyexecutor.Options {
	metadata := map[string]any{}
	if sessionID != "" {
		metadata[cliproxyexecutor.ExecutionSessionMetadataKey] = sessionID
	}
	return cliproxyexecutor.Options{Metadata: metadata}
}

func codexContinuityConversationOptions(conversationID string) cliproxyexecutor.Options {
	return cliproxyexecutor.Options{OriginalRequest: []byte(`{"conversation_id":"` + conversationID + `"}`)}
}

func TestManagerSelectAuthForRequestReturnsContinuityContext(t *testing.T) {
	manager := newCodexContinuityManager(
		t,
		&codexContinuityTestExecutor{},
		[]string{"auth-a"},
		[]string{"gpt-5"},
		1,
	)
	selected, resultCtx, err := manager.SelectAuthForRequest(
		context.Background(),
		"codex",
		"gpt-5",
		codexContinuityOptions("search-session"),
	)
	if err != nil {
		t.Fatalf("SelectAuthForRequest() error = %v", err)
	}
	if selected == nil || selected.ID != "auth-a" {
		t.Fatalf("selected = %#v, want auth-a", selected)
	}
	attempt, ok := codexRateLimitContinuityAttemptFromContext(resultCtx)
	if !ok {
		t.Fatal("SelectAuthForRequest() did not return a continuity attempt context")
	}
	lifecycle, hasLifecycle := codexRateLimitContinuityLifecycleFromContext(resultCtx)
	if !hasLifecycle || lifecycle != manager.codexRateLimitContinuityLifecycle {
		t.Fatalf("request lifecycle = %d present=%t, want current lifecycle %d", lifecycle, hasLifecycle, manager.codexRateLimitContinuityLifecycle)
	}
	if attempt.key.authID != selected.ID || attempt.key.model != "gpt-5" || attempt.sessionID != "execution:search-session" {
		t.Fatalf("attempt = %#v, want auth/model/session binding", attempt)
	}
	manager.MarkResult(resultCtx, Result{
		AuthID:   selected.ID,
		Provider: "codex",
		Model:    "gpt-5",
		Success:  true,
	})
}

func TestManagerConfirmSelectedAuthDispatchRejectsConfirmedBarrierAndAbandons(t *testing.T) {
	manager := newCodexContinuityManager(
		t,
		&codexContinuityTestExecutor{},
		[]string{"auth-a"},
		[]string{"gpt-5"},
		1,
	)
	_, resultCtx, err := manager.SelectAuthForRequest(
		context.Background(),
		"codex",
		"gpt-5",
		codexContinuityOptions("search-session"),
	)
	if err != nil {
		t.Fatalf("SelectAuthForRequest() error = %v", err)
	}
	attempt, ok := codexRateLimitContinuityAttemptFromContext(resultCtx)
	if !ok {
		t.Fatal("SelectAuthForRequest() did not return a continuity attempt")
	}
	manager.codexRateLimitContinuity.mu.Lock()
	state := manager.codexRateLimitContinuity.states[attempt.key]
	state.phase = codexRateLimitContinuityConfirmedCooldown
	manager.codexRateLimitContinuity.mu.Unlock()

	err = manager.ConfirmSelectedAuthDispatch(resultCtx)
	if err == nil {
		t.Fatal("ConfirmSelectedAuthDispatch() succeeded after confirmed cooldown")
	}
	statusError, ok := err.(interface{ StatusCode() int })
	if !ok || statusError.StatusCode() != http.StatusTooManyRequests {
		t.Fatalf("ConfirmSelectedAuthDispatch() error = %#v, want HTTP 429", err)
	}
	manager.codexRateLimitContinuity.mu.Lock()
	defer manager.codexRateLimitContinuity.mu.Unlock()
	if got := len(manager.codexRateLimitContinuity.activeAttempts); got != 0 {
		t.Fatalf("active attempts after rejected dispatch = %d, want 0", got)
	}
	if got := state.inFlight[attempt.sessionID]; got != 0 {
		t.Fatalf("in-flight after rejected dispatch = %d, want 0", got)
	}
}

func TestManagerConfirmSelectedAuthDispatchRejectsLifecycleReset(t *testing.T) {
	manager := newCodexContinuityManager(
		t,
		&codexContinuityTestExecutor{},
		[]string{"auth-a"},
		[]string{"gpt-5"},
		1,
	)
	_, resultCtx, err := manager.SelectAuthForRequest(
		context.Background(),
		"codex",
		"gpt-5",
		codexContinuityOptions("search-session"),
	)
	if err != nil {
		t.Fatalf("SelectAuthForRequest() error = %v", err)
	}
	manager.mu.Lock()
	manager.advanceCodexRateLimitContinuityLifecycleLocked()
	manager.codexRateLimitContinuity.clear()
	manager.mu.Unlock()

	if err = manager.ConfirmSelectedAuthDispatch(resultCtx); err == nil {
		t.Fatal("ConfirmSelectedAuthDispatch() succeeded after lifecycle reset")
	}
}

func TestManagerCodexRateLimitContinuityRechecksPreviouslySuccessfulSessions(t *testing.T) {
	usageLimit := &codexFallbackTestError{message: "usage limit", reason: internalconfig.CodexModelFallbackTriggerUsageLimit}
	executor := &codexContinuityTestExecutor{failures: map[string]error{
		"auth-a|gpt-5|fresh-b": usageLimit,
	}}
	manager := newCodexContinuityManager(t, executor, []string{"auth-a", "auth-b"}, []string{"gpt-5"}, 2)

	if _, err := manager.Execute(context.Background(), []string{"codex"}, cliproxyexecutor.Request{Model: "gpt-5"}, codexContinuityOptions("established-a")); err != nil {
		t.Fatalf("establish Execute() error = %v", err)
	}
	if _, err := manager.Execute(context.Background(), []string{"codex"}, cliproxyexecutor.Request{Model: "gpt-5"}, codexContinuityOptions("fresh-b")); err != nil {
		t.Fatalf("fresh-b Execute() error = %v", err)
	}
	authA, _ := manager.GetByID("auth-a")
	if state := authA.ModelStates["gpt-5"]; state == nil || !state.Quota.Exceeded {
		t.Fatalf("auth-a missing formal cooldown: %+v", state)
	}
	manager.mu.Lock()
	manager.auths["auth-a"].Attributes = map[string]string{"priority": "0"}
	manager.auths["auth-b"].Attributes = map[string]string{"priority": "10"}
	manager.mu.Unlock()
	before := len(executor.snapshot())
	if _, err := manager.Execute(context.Background(), []string{"codex"}, cliproxyexecutor.Request{Model: "gpt-5"}, codexContinuityOptions("fresh-c")); err != nil {
		t.Fatalf("fresh-c Execute() error = %v", err)
	}
	calls := executor.snapshot()[before:]
	if len(calls) != 1 || calls[0] != "auth-b|gpt-5|fresh-c" {
		t.Fatalf("fresh-c calls = %#v, want auth-b only", calls)
	}
	before = len(executor.snapshot())
	if _, err := manager.Execute(context.Background(), []string{"codex"}, cliproxyexecutor.Request{Model: "gpt-5"}, codexContinuityOptions("established-a")); err != nil {
		t.Fatalf("established Execute() error = %v", err)
	}
	calls = executor.snapshot()[before:]
	if len(calls) != 1 || calls[0] != "auth-b|gpt-5|established-a" {
		t.Fatalf("established calls = %#v, want available auth-b", calls)
	}
}

func TestManagerCodexRateLimitContinuityEstablishedFailureConfirmsCooldown(t *testing.T) {
	usageLimit := &codexFallbackTestError{message: "usage limit", reason: internalconfig.CodexModelFallbackTriggerUsageLimit}
	executor := &codexContinuityTestExecutor{failures: make(map[string]error)}
	manager := newCodexContinuityManager(t, executor, []string{"auth-a"}, []string{"gpt-5"}, 2)
	if _, err := manager.Execute(context.Background(), []string{"codex"}, cliproxyexecutor.Request{Model: "gpt-5"}, codexContinuityOptions("established")); err != nil {
		t.Fatalf("establish error = %v", err)
	}
	executor.failures["auth-a|gpt-5|fresh"] = usageLimit
	_, _ = manager.Execute(context.Background(), []string{"codex"}, cliproxyexecutor.Request{Model: "gpt-5"}, codexContinuityOptions("fresh"))
	executor.failures["auth-a|gpt-5|established"] = usageLimit
	_, err := manager.Execute(context.Background(), []string{"codex"}, cliproxyexecutor.Request{Model: "gpt-5"}, codexContinuityOptions("established"))
	if err == nil {
		t.Fatal("established failure error = nil")
	}
	authA, _ := manager.GetByID("auth-a")
	state := authA.ModelStates["gpt-5"]
	if state == nil || !state.Quota.Exceeded || state.Quota.BackoffLevel != 1 {
		t.Fatalf("confirmed state = %+v", state)
	}
}

func TestManagerCodexRateLimitContinuityCanaryFailureBacksOffOnce(t *testing.T) {
	usageLimit := &codexFallbackTestError{message: "usage limit", reason: internalconfig.CodexModelFallbackTriggerUsageLimit}
	executor := &codexContinuityTestExecutor{failures: map[string]error{"auth-a|gpt-5|canary": usageLimit}}
	manager := newCodexContinuityManager(t, executor, []string{"auth-a"}, []string{"gpt-5"}, 2)
	clock := &codexContinuityTestClock{now: time.Unix(1_700_000_000, 0)}
	manager.codexRateLimitContinuity.now = clock.Now
	key := codexRateLimitContinuityKey{authID: "auth-a", model: "gpt-5"}
	manager.codexRateLimitContinuity.states[key] = &codexRateLimitContinuityState{
		phase:        codexRateLimitContinuityFreshBlocked,
		observeUntil: clock.Now().Add(-time.Second),
	}
	_, err := manager.Execute(context.Background(), []string{"codex"}, cliproxyexecutor.Request{Model: "gpt-5"}, codexContinuityOptions("canary"))
	if err == nil {
		t.Fatal("canary error = nil")
	}
	authA, _ := manager.GetByID("auth-a")
	state := authA.ModelStates["gpt-5"]
	if state == nil || state.Quota.BackoffLevel != 1 {
		t.Fatalf("canary state = %+v, want backoff level 1", state)
	}
	if got := len(executor.snapshot()); got != 1 {
		t.Fatalf("executor calls = %d, want 1", got)
	}
}

func TestManagerCodexRateLimitContinuityStaleSuccessDoesNotClearConfirmedCooldown(t *testing.T) {
	executor := &codexContinuityTestExecutor{failures: make(map[string]error)}
	manager := newCodexContinuityManager(t, executor, []string{"auth-a"}, []string{"gpt-5"}, 2)
	now := time.Now()
	manager.mu.Lock()
	authA := manager.auths["auth-a"]
	authA.ModelStates = map[string]*ModelState{
		"gpt-5": {
			Status:         StatusError,
			Unavailable:    true,
			NextRetryAfter: now.Add(time.Minute),
			StatusMessage:  "quota",
			Quota:          QuotaState{Exceeded: true, Reason: "quota", NextRecoverAt: now.Add(time.Minute), BackoffLevel: 1},
		},
	}
	updateAggregatedAvailability(authA, now)
	manager.mu.Unlock()
	key := codexRateLimitContinuityKey{authID: "auth-a", model: "gpt-5"}
	manager.codexRateLimitContinuity.states[key] = &codexRateLimitContinuityState{
		phase:      codexRateLimitContinuityConfirmedCooldown,
		generation: 2,
	}
	staleAttempt := codexRateLimitContinuityAttempt{
		key:        key,
		sessionID:  "execution:established",
		generation: 1,
	}
	ctx := context.WithValue(context.Background(), codexRateLimitContinuityAttemptContextKey{}, staleAttempt)
	manager.MarkResult(ctx, Result{AuthID: "auth-a", Provider: "codex", Model: "gpt-5", Success: true})
	updated, _ := manager.GetByID("auth-a")
	state := updated.ModelStates["gpt-5"]
	if state == nil || !state.Quota.Exceeded || !state.Unavailable {
		t.Fatalf("stale success cleared cooldown: %+v", state)
	}
}

func TestManagerCodexRateLimitContinuityStaleUsageLimitDoesNotIncreaseBackoff(t *testing.T) {
	executor := &codexContinuityTestExecutor{failures: make(map[string]error)}
	manager := newCodexContinuityManager(t, executor, []string{"auth-a"}, []string{"gpt-5"}, 2)
	now := time.Now()
	deadline := now.Add(time.Minute)
	manager.mu.Lock()
	authA := manager.auths["auth-a"]
	authA.ModelStates = map[string]*ModelState{
		"gpt-5": {
			Status:         StatusError,
			Unavailable:    true,
			NextRetryAfter: deadline,
			StatusMessage:  "quota",
			Quota:          QuotaState{Exceeded: true, Reason: "quota", NextRecoverAt: deadline, BackoffLevel: 1},
		},
	}
	updateAggregatedAvailability(authA, now)
	manager.mu.Unlock()
	key := codexRateLimitContinuityKey{authID: "auth-a", model: "gpt-5"}
	manager.codexRateLimitContinuity.states[key] = &codexRateLimitContinuityState{
		phase:      codexRateLimitContinuityConfirmedCooldown,
		generation: 2,
	}
	staleAttempt := codexRateLimitContinuityAttempt{
		key:        key,
		sessionID:  "execution:established",
		generation: 1,
	}
	ctx := context.WithValue(context.Background(), codexRateLimitContinuityAttemptContextKey{}, staleAttempt)
	retryAfter := 10 * time.Minute
	manager.MarkResult(ctx, Result{
		AuthID: "auth-a", Provider: "codex", Model: "gpt-5", Success: false,
		Error:               &Error{HTTPStatus: http.StatusTooManyRequests, Message: "stale usage limit"},
		RetryAfter:          &retryAfter,
		ModelFallbackReason: internalconfig.CodexModelFallbackTriggerUsageLimit,
	})
	updated, _ := manager.GetByID("auth-a")
	state := updated.ModelStates["gpt-5"]
	if state == nil || state.Quota.BackoffLevel != 1 || !state.NextRetryAfter.Equal(deadline) || !state.Quota.NextRecoverAt.Equal(deadline) {
		t.Fatalf("stale usage-limit changed cooldown: %+v", state)
	}
}

func TestManagerCodexRateLimitContinuityClearsProcessStateWhenDisabled(t *testing.T) {
	executor := &codexContinuityTestExecutor{failures: make(map[string]error)}
	manager := newCodexContinuityManager(t, executor, []string{"auth-a"}, []string{"gpt-5"}, 2)
	key := codexRateLimitContinuityKey{authID: "auth-a", model: "gpt-5"}
	manager.codexRateLimitContinuity.states[key] = &codexRateLimitContinuityState{generation: 1}
	manager.SetConfig(&internalconfig.Config{})
	manager.codexRateLimitContinuity.mu.Lock()
	stateCount := len(manager.codexRateLimitContinuity.states)
	manager.codexRateLimitContinuity.mu.Unlock()
	if stateCount != 0 {
		t.Fatalf("state count after config disable = %d", stateCount)
	}

	manager.codexRateLimitContinuity.states[key] = &codexRateLimitContinuityState{generation: 1}
	oldSelector, _ := manager.selector.(*SessionAffinitySelector)
	manager.SetSelector(&RoundRobinSelector{})
	if oldSelector != nil {
		oldSelector.Stop()
	}
	manager.codexRateLimitContinuity.mu.Lock()
	stateCount = len(manager.codexRateLimitContinuity.states)
	manager.codexRateLimitContinuity.mu.Unlock()
	if stateCount != 0 {
		t.Fatalf("state count after selector disable = %d", stateCount)
	}
}

func TestManagerCodexRateLimitContinuityWithoutStableSessionUsesNormalCooldown(t *testing.T) {
	usageLimit := &codexFallbackTestError{message: "usage limit", reason: internalconfig.CodexModelFallbackTriggerUsageLimit}
	executor := &codexContinuityTestExecutor{failures: map[string]error{"auth-a|gpt-5|": usageLimit}}
	manager := newCodexContinuityManager(t, executor, []string{"auth-a"}, []string{"gpt-5"}, 2)
	opts := cliproxyexecutor.Options{OriginalRequest: []byte(`{"messages":[{"role":"user","content":"hash-only session"}]}`)}
	_, err := manager.Execute(context.Background(), []string{"codex"}, cliproxyexecutor.Request{Model: "gpt-5"}, opts)
	if err == nil {
		t.Fatal("Execute() error = nil")
	}
	authA, _ := manager.GetByID("auth-a")
	state := authA.ModelStates["gpt-5"]
	if state == nil || !state.Quota.Exceeded {
		t.Fatalf("state = %+v, want normal cooldown", state)
	}
}

func TestManagerCodexRateLimitContinuityIgnoresNonUsageLimit429(t *testing.T) {
	for _, tc := range []struct {
		name   string
		reason string
	}{
		{name: "transient"},
		{name: "capacity", reason: internalconfig.CodexModelFallbackTriggerCapacity},
	} {
		t.Run(tc.name, func(t *testing.T) {
			err429 := &codexFallbackTestError{message: tc.name, reason: tc.reason}
			executor := &codexContinuityTestExecutor{failures: map[string]error{"auth-a|gpt-5|fresh": err429}}
			manager := newCodexContinuityManager(t, executor, []string{"auth-a"}, []string{"gpt-5"}, 2)
			_, err := manager.Execute(context.Background(), []string{"codex"}, cliproxyexecutor.Request{Model: "gpt-5"}, codexContinuityOptions("fresh"))
			if err == nil {
				t.Fatal("Execute() error = nil")
			}
			authA, _ := manager.GetByID("auth-a")
			state := authA.ModelStates["gpt-5"]
			if state == nil || !state.Quota.Exceeded {
				t.Fatalf("state = %+v, want normal cooldown", state)
			}
		})
	}
}

func TestManagerCodexRateLimitContinuityPendingFreshSessionUsesModelFallback(t *testing.T) {
	executor := &codexContinuityTestExecutor{failures: make(map[string]error)}
	manager := newCodexContinuityManager(t, executor, []string{"auth-a"}, []string{"gpt-source", "gpt-target"}, 2)
	manager.SetConfig(&internalconfig.Config{
		Routing: internalconfig.RoutingConfig{SessionAffinity: true},
		Codex: internalconfig.CodexConfig{
			RateLimitContinuity: internalconfig.CodexRateLimitContinuityConfig{
				Enabled:                      true,
				ObservationWindowSeconds:     10,
				EstablishedSuccessThreshold:  2,
				EstablishedSessionTTLSeconds: 3600,
			},
			ModelFallback: internalconfig.CodexModelFallbackConfig{
				Enabled: true,
				Mappings: []internalconfig.CodexModelFallbackMapping{
					{From: "gpt-source", To: []string{"gpt-target"}},
				},
			},
		},
	})
	key := codexRateLimitContinuityKey{authID: "auth-a", model: "gpt-source"}
	manager.codexRateLimitContinuity.states[key] = &codexRateLimitContinuityState{
		phase:        codexRateLimitContinuityFreshBlocked,
		observeUntil: time.Now().Add(time.Minute),
	}
	resp, err := manager.Execute(context.Background(), []string{"codex"}, cliproxyexecutor.Request{Model: "gpt-source"}, codexContinuityConversationOptions("fresh"))
	if err != nil {
		t.Fatalf("Execute() error = %v", err)
	}
	if got := string(resp.Payload); got != "auth-a|gpt-target|fresh" {
		t.Fatalf("response payload = %q", got)
	}
	if calls := executor.snapshot(); len(calls) != 1 || calls[0] != "auth-a|gpt-target|fresh" {
		t.Fatalf("calls = %#v, want target only", calls)
	}
}

func TestManagerCodexRateLimitContinuityFreshBlockedDoesNotUseGlobalFallback(t *testing.T) {
	executor := &codexContinuityTestExecutor{failures: make(map[string]error)}
	manager := newCodexContinuityManager(t, executor, []string{"auth-a"}, []string{"gpt-source", "gpt-global"}, 2)
	manager.SetConfig(&internalconfig.Config{
		Routing: internalconfig.RoutingConfig{SessionAffinity: true},
		Codex: internalconfig.CodexConfig{
			RateLimitContinuity: internalconfig.CodexRateLimitContinuityConfig{
				Enabled:                      true,
				ObservationWindowSeconds:     10,
				EstablishedSuccessThreshold:  2,
				EstablishedSessionTTLSeconds: 3600,
			},
			ModelFallback: internalconfig.CodexModelFallbackConfig{
				Enabled:       true,
				GlobalTargets: []string{"gpt-global"},
			},
		},
	})
	key := codexRateLimitContinuityKey{authID: "auth-a", model: "gpt-source"}
	manager.codexRateLimitContinuity.states[key] = &codexRateLimitContinuityState{
		phase:        codexRateLimitContinuityFreshBlocked,
		observeUntil: time.Now().Add(time.Minute),
		inFlight:     make(map[string]int),
	}

	_, err := manager.Execute(context.Background(), []string{"codex"}, cliproxyexecutor.Request{Model: "gpt-source"}, codexContinuityConversationOptions("fresh"))
	if err == nil {
		t.Fatal("Execute() error = nil, want continuity observation pending")
	}
	if calls := executor.snapshot(); len(calls) != 0 {
		t.Fatalf("calls = %#v, want zero dispatch while FreshBlocked", calls)
	}
}

func TestManagerCodexRateLimitContinuityConfirmedCooldownUsesModelFallback(t *testing.T) {
	executor := &codexContinuityTestExecutor{failures: make(map[string]error)}
	manager := newCodexContinuityManager(t, executor, []string{"auth-a"}, []string{"gpt-source", "gpt-target"}, 2)
	manager.SetConfig(&internalconfig.Config{
		Routing: internalconfig.RoutingConfig{SessionAffinity: true},
		Codex: internalconfig.CodexConfig{
			RateLimitContinuity: internalconfig.CodexRateLimitContinuityConfig{Enabled: true},
			ModelFallback: internalconfig.CodexModelFallbackConfig{
				Enabled: true,
				Mappings: []internalconfig.CodexModelFallbackMapping{
					{From: "gpt-source", To: []string{"gpt-target"}},
				},
			},
		},
	})
	now := time.Now()
	manager.mu.Lock()
	manager.auths["auth-a"].ModelStates = map[string]*ModelState{
		"gpt-source": {
			Status:         StatusError,
			Unavailable:    true,
			NextRetryAfter: now.Add(time.Minute),
			Quota:          QuotaState{Exceeded: true, Reason: "quota", NextRecoverAt: now.Add(time.Minute), BackoffLevel: 1},
		},
	}
	manager.mu.Unlock()
	key := codexRateLimitContinuityKey{authID: "auth-a", model: "gpt-source"}
	manager.codexRateLimitContinuity.states[key] = &codexRateLimitContinuityState{
		phase:      codexRateLimitContinuityConfirmedCooldown,
		generation: 2,
	}
	resp, err := manager.Execute(context.Background(), []string{"codex"}, cliproxyexecutor.Request{Model: "gpt-source"}, codexContinuityConversationOptions("fresh"))
	if err != nil {
		t.Fatalf("Execute() error = %v", err)
	}
	if got := string(resp.Payload); got != "auth-a|gpt-target|fresh" {
		t.Fatalf("response payload = %q", got)
	}
}

func TestManagerCodexRateLimitContinuityConcurrentCanaryCallsSelectorCallbackOnce(t *testing.T) {
	started := make(chan struct{}, 1)
	release := make(chan struct{})
	executor := &codexContinuityTestExecutor{
		failures:        make(map[string]error),
		blockExecuteKey: "auth-a|gpt-5|canary-0",
		executeStarted:  started,
		executeRelease:  release,
	}
	manager := newCodexContinuityManager(t, executor, []string{"auth-a"}, []string{"gpt-5"}, 2)
	clock := &codexContinuityTestClock{now: time.Unix(1_700_000_000, 0)}
	manager.codexRateLimitContinuity.now = clock.Now
	key := codexRateLimitContinuityKey{authID: "auth-a", model: "gpt-5"}
	manager.codexRateLimitContinuity.states[key] = &codexRateLimitContinuityState{
		phase:        codexRateLimitContinuityFreshBlocked,
		observeUntil: clock.Now().Add(-time.Second),
	}
	var callbackCalls atomic.Int32
	callback := func(string) { callbackCalls.Add(1) }
	firstDone := make(chan error, 1)
	go func() {
		opts := codexContinuityOptions("canary-0")
		opts.Metadata[cliproxyexecutor.SelectedAuthCallbackMetadataKey] = callback
		_, err := manager.Execute(context.Background(), []string{"codex"}, cliproxyexecutor.Request{Model: "gpt-5"}, opts)
		firstDone <- err
	}()
	select {
	case <-started:
	case <-time.After(5 * time.Second):
		t.Fatal("canary did not start")
	}

	var wg sync.WaitGroup
	var pendingErrors atomic.Int32
	for i := 1; i < 32; i++ {
		wg.Add(1)
		go func(index int) {
			defer wg.Done()
			opts := codexContinuityOptions("canary-" + time.Unix(int64(index), 0).Format("150405"))
			opts.Metadata[cliproxyexecutor.SelectedAuthCallbackMetadataKey] = callback
			_, err := manager.Execute(context.Background(), []string{"codex"}, cliproxyexecutor.Request{Model: "gpt-5"}, opts)
			if modelFallbackReasonFromError(err) == internalconfig.CodexModelFallbackTriggerUsageLimit {
				pendingErrors.Add(1)
			}
		}(i)
	}
	wg.Wait()
	if got := pendingErrors.Load(); got != 31 {
		t.Fatalf("pending errors = %d, want 31", got)
	}
	if got := callbackCalls.Load(); got != 1 {
		t.Fatalf("callback calls before release = %d, want 1", got)
	}
	if got := len(executor.snapshot()); got != 1 {
		t.Fatalf("executor calls before release = %d, want 1", got)
	}
	close(release)
	if err := <-firstDone; err != nil {
		t.Fatalf("canary Execute() error = %v", err)
	}
}

func TestManagerCodexRateLimitContinuityCancelledBeforeDispatchReleasesCanary(t *testing.T) {
	executor := &codexContinuityTestExecutor{failures: make(map[string]error)}
	manager := newCodexContinuityManager(t, executor, []string{"auth-a"}, []string{"gpt-5"}, 2)
	clock := &codexContinuityTestClock{now: time.Unix(1_700_000_000, 0)}
	manager.codexRateLimitContinuity.now = clock.Now
	key := codexRateLimitContinuityKey{authID: "auth-a", model: "gpt-5"}
	manager.codexRateLimitContinuity.states[key] = &codexRateLimitContinuityState{
		phase:        codexRateLimitContinuityFreshBlocked,
		generation:   1,
		observeUntil: clock.Now().Add(-time.Second),
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	_, err := manager.Execute(ctx, []string{"codex"}, cliproxyexecutor.Request{Model: "gpt-5"}, codexContinuityOptions("cancelled-canary"))
	if err == nil {
		t.Fatal("Execute() error = nil")
	}
	manager.codexRateLimitContinuity.mu.Lock()
	state := manager.codexRateLimitContinuity.states[key]
	manager.codexRateLimitContinuity.mu.Unlock()
	if state == nil || state.canaryToken != 0 {
		t.Fatalf("state after cancellation = %+v", state)
	}
	if got := len(executor.snapshot()); got != 0 {
		t.Fatalf("executor calls = %d, want 0", got)
	}
}

func TestManagerCodexRateLimitContinuityLongStreamIsNotCancelledByFresh429(t *testing.T) {
	usageLimit := &codexFallbackTestError{message: "usage limit", reason: internalconfig.CodexModelFallbackTriggerUsageLimit}
	started := make(chan struct{}, 1)
	release := make(chan struct{})
	executor := &codexContinuityTestExecutor{
		failures: map[string]error{"auth-a|gpt-5|fresh": usageLimit},
		streamPayloads: map[string][]cliproxyexecutor.StreamChunk{
			"auth-a|gpt-5|established": {{Payload: []byte("first")}, {Payload: []byte("second")}},
		},
		streamStarted: started,
		streamRelease: release,
	}
	manager := newCodexContinuityManager(t, executor, []string{"auth-a"}, []string{"gpt-5"}, 2)
	if _, err := manager.Execute(context.Background(), []string{"codex"}, cliproxyexecutor.Request{Model: "gpt-5"}, codexContinuityOptions("established")); err != nil {
		t.Fatalf("establish error = %v", err)
	}
	stream, err := manager.ExecuteStream(context.Background(), []string{"codex"}, cliproxyexecutor.Request{Model: "gpt-5"}, codexContinuityOptions("established"))
	if err != nil {
		t.Fatalf("ExecuteStream() error = %v", err)
	}
	first := <-stream.Chunks
	if string(first.Payload) != "first" {
		t.Fatalf("first payload = %q", first.Payload)
	}
	select {
	case <-started:
	default:
	}
	_, _ = manager.Execute(context.Background(), []string{"codex"}, cliproxyexecutor.Request{Model: "gpt-5"}, codexContinuityOptions("fresh"))
	close(release)
	second, ok := <-stream.Chunks
	if !ok || second.Err != nil || string(second.Payload) != "second" {
		t.Fatalf("second chunk = %+v ok=%t", second, ok)
	}
}

func TestManagerCodexRateLimitContinuityEstablishedStreamTerminalUsageLimitPreservesRetryAfter(t *testing.T) {
	retryAfter := 90 * time.Second
	usageLimit := &codexContinuityUsageLimitError{retryAfter: retryAfter}
	executor := &codexContinuityTestExecutor{
		streamPayloads: map[string][]cliproxyexecutor.StreamChunk{
			"auth-a|gpt-5|established": {
				{Payload: []byte("partial")},
				{Err: usageLimit},
			},
		},
	}
	manager := newCodexContinuityManager(t, executor, []string{"auth-a"}, []string{"gpt-5"}, 2)
	if _, err := manager.Execute(context.Background(), []string{"codex"}, cliproxyexecutor.Request{Model: "gpt-5"}, codexContinuityOptions("established")); err != nil {
		t.Fatalf("establish Execute() error = %v", err)
	}
	startedAt := time.Now()
	stream, err := manager.ExecuteStream(context.Background(), []string{"codex"}, cliproxyexecutor.Request{Model: "gpt-5"}, codexContinuityOptions("established"))
	if err != nil {
		t.Fatalf("ExecuteStream() error = %v", err)
	}
	first, ok := <-stream.Chunks
	if !ok || first.Err != nil || string(first.Payload) != "partial" {
		t.Fatalf("first chunk = %+v ok=%t", first, ok)
	}
	terminal, ok := <-stream.Chunks
	if !ok || terminal.Err == nil {
		t.Fatalf("terminal chunk = %+v ok=%t", terminal, ok)
	}
	if got := retryAfterFromError(terminal.Err); got == nil || *got != retryAfter {
		t.Fatalf("terminal RetryAfter = %v, want %v", got, retryAfter)
	}
	if _, ok := <-stream.Chunks; ok {
		t.Fatal("stream remained open after terminal error")
	}

	auth, _ := manager.GetByID("auth-a")
	state := auth.ModelStates["gpt-5"]
	if state == nil || !state.Quota.Exceeded || state.NextRetryAfter.IsZero() || state.Quota.NextRecoverAt.IsZero() {
		t.Fatalf("formal cooldown state = %+v", state)
	}
	if !state.NextRetryAfter.Equal(state.Quota.NextRecoverAt) {
		t.Fatalf("retry time mismatch: model=%v quota=%v", state.NextRetryAfter, state.Quota.NextRecoverAt)
	}
	remaining := state.NextRetryAfter.Sub(startedAt)
	if remaining < retryAfter-2*time.Second || remaining > retryAfter+2*time.Second {
		t.Fatalf("formal cooldown remaining = %v, want about %v", remaining, retryAfter)
	}
}
