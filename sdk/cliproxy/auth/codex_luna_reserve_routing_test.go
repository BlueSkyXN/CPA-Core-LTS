package auth

import (
	"context"
	"errors"
	"net/http"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/diagnostics"
	ex "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/flowcontrol"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/session"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/usage"
	log "github.com/sirupsen/logrus"
)

func reserveDecisions(t *testing.T, m *Manager, ctx context.Context) []diagnostics.Event {
	t.Helper()
	trace, ok := m.CacheDiagnostics(diagnostics.FromContext(ctx).ID())
	if !ok {
		t.Fatal("missing request trace")
	}
	var decisions []diagnostics.Event
	for _, event := range trace.Events {
		if event.Method == "luna_reserve" {
			decisions = append(decisions, event)
		}
	}
	return decisions
}

func TestLunaReserveSourceEligibility(t *testing.T) {
	for _, tc := range []string{"unauthorized", "unrecoverable", "account_hold", "other_caller", "transient", "active"} {
		t.Run(tc, func(t *testing.T) {
			m, e := newReserveManager(t, true, "a.json", "b.json")
			b, _ := m.GetByID("b.json")
			switch tc {
			case "unauthorized":
				b.Unavailable, b.Status, b.LastError = true, StatusError, &Error{HTTPStatus: 401, Code: "unauthorized"}
			case "unrecoverable":
				b.Metadata["expired"] = time.Now().Add(-time.Hour).UTC().Format(time.RFC3339)
				b.RequiresSignIn = true
			case "account_hold":
				b.Unavailable, b.Status, b.NextRetryAfter = true, StatusError, time.Now().Add(time.Minute)
				b.Quota = QuotaState{Exceeded: true, Reason: "credential_quota", NextRecoverAt: b.NextRetryAfter}
				b.LastError = &Error{HTTPStatus: 429, Code: "insufficient_quota"}
			case "other_caller":
				cfg := m.runtimeConfigSnapshot().CloneForRuntime()
				cfg.ResourceAllowlists = &config.ResourceAllowlists{AuthFiles: map[string][]string{"b.json": {session.CallerScope("other")}}}
				m.SetConfig(cfg)
			case "transient":
				b.Unavailable, b.Status, b.NextRetryAfter = true, StatusError, time.Now().Add(time.Minute)
				b.LastError = &Error{HTTPStatus: 503}
			}
			if _, err := m.Update(t.Context(), b); err != nil {
				t.Fatal(err)
			}
			ctx := usage.WithCapturedIdentity(t.Context(), "caller", "config-inline")
			ctx = m.cacheDiagnostics.Begin(ctx, tc, "", "", "gpt-5", "", nil)
			e.failures["a.json|gpt-5|"] = &codexContinuityUsageLimitError{time.Minute}
			resp, err := m.Execute(ctx, []string{"codex"}, ex.Request{Model: "gpt-5"}, ex.Options{})
			switch tc {
			case "active":
				if err != nil || string(resp.Payload) != "b.json|gpt-5|" || e.probes.Load() != 0 {
					t.Fatalf("ordinary alternative ignored: %v %v", err, e.calls)
				}
			case "transient":
				d := reserveDecisions(t, m, ctx)
				if err == nil || e.probes.Load() != 0 || len(d) != 1 || d[0].Reason != "pool_not_exhausted" {
					t.Fatalf("transient failure: %v %v %+v", err, e.calls, d)
				}
			default:
				if err != nil || string(resp.Payload) != "a.json|gpt-reserve|" || e.probes.Load() != 1 {
					t.Fatalf("unavailable source blocked fallback: %v %v", err, e.calls)
				}
			}
		})
	}
}

func TestLunaReserveStreamSelectionAfterSourceRetry(t *testing.T) {
	m, e := newReserveManager(t, true, "a.json", "b.json")
	m.SetRetryConfig(3, time.Second, 1)
	m.SetPluginScheduler(&testContinuityScheduler{hasContinuity: true})
	limit := &codexContinuityUsageLimitError{time.Minute}
	for _, id := range []string{"a.json", "b.json"} {
		m.MarkResult(t.Context(), Result{AuthID: id, Provider: "codex", Model: CodexLunaReserveModel, Error: &Error{HTTPStatus: 429}, RetryAfter: limit.RetryAfter(), ModelFallbackReason: limit.ModelFallbackReason()})
		e.failures[id+"|gpt-5|"] = limit
	}
	ctx := WithRequestContinuitySession(m.cacheDiagnostics.Begin(t.Context(), "retry", "", "", "gpt-5", "", nil))
	res, err := m.ExecuteStream(ctx, []string{"codex"}, ex.Request{Model: "gpt-5"}, ex.Options{Stream: true})
	if res != nil {
		for chunk := range res.Chunks {
			if chunk.Err != nil {
				err = chunk.Err
			}
		}
	}
	d := reserveDecisions(t, m, ctx)
	if continuitySessionFromContext(ctx).codexAttemptsUsed == 0 || len(e.calls) != 2 || statusCodeFromError(err) != 429 || e.probes.Load() != 0 {
		t.Fatalf("unexpected source path: %v %v", err, e.calls)
	}
	if len(d) != 1 || d[0].Reason != "model_cooldown" || d[0].DecisionID == "" {
		t.Fatalf("missing target selection evidence: %+v", d)
	}
}

func TestLunaReserveOptionalFieldsAndReset(t *testing.T) {
	now := time.Unix(1800000000, 0)
	a := &Auth{Metadata: map[string]any{"account_id": "account"}}
	for _, tc := range []struct {
		window string
		ttl    time.Duration
		reason string
	}{
		{`"reset_after_seconds":3`, 3 * time.Second, ""},
		{`"reset_after_seconds":12.3456`, 12346 * time.Millisecond, ""},
		{`"reset_at":1800000009,"reset_after_seconds":2`, 9 * time.Second, ""},
		{`"reset_at":1800000005000`, 5 * time.Second, ""},
		{`"reset_after_seconds":0`, 0, "expired_window"},
		{`"reset_after_seconds":-1`, 0, "invalid_response"},
		{`"reset_after_seconds":1e20`, 0, "invalid_response"},
		{`"reset_at":-1`, 0, "invalid_response"},
	} {
		for _, ordinary := range []bool{false, true} {
			body := strings.Replace(reserveUsageOK, `"used_percent":2`, tc.window, 1)
			if ordinary {
				body = strings.Replace(reserveUsageOK, `"allowed":false`, `"allowed":false,"secondary_window":{`+tc.window+`}`, 1)
			}
			d := assessLunaReserve(a, []byte(body), now)
			if d.reason != tc.reason || (tc.ttl > 0 && (!d.until.Equal(now.Add(tc.ttl)) || d.result != "eligible")) {
				t.Errorf("%s: %+v", tc.window, d)
			}
		}
	}
	hook := setupTestLoggerHook(t)
	log.SetLevel(log.DebugLevel)
	for _, key := range []string{"rate_limit_upsell", "additional_rate_limits", "user_id", "normal"} {
		d := assessLunaReserve(a, []byte(strings.Replace(reserveUsageOK, key, "omitted", 1)), now)
		recordLunaReserve(t.Context(), nil, "invalid model", "probe", d, nil)
		entry := hook.LastEntry()
		if (key == "user_id") != (entry.Level == log.WarnLevel) {
			t.Errorf("%s level %v", key, entry.Level)
		}
		if entry.Data["source_model"] != nil || entry.Data["reason"] == "" {
			t.Errorf("empty log fields for %s", key)
		}
	}
}

func TestLunaReserveAutomaticProbeBudget(t *testing.T) {
	m, e := newReserveManager(t, true, "a.json", "b.json", "c.json")
	a, _ := m.GetByID("a.json")
	b, _ := m.GetByID("b.json")
	c, _ := m.GetByID("c.json")
	synctest.Test(t, func(t *testing.T) {
		e.usage = func(ctx context.Context, _ *Auth) ([]byte, error) { <-ctx.Done(); return nil, ctx.Err() }
		ctx := WithRequestContinuitySession(t.Context())
		start := time.Now()
		for i, auth := range []*Auth{a, b, c} {
			d, _ := m.resolveLunaReserve(ctx, e, auth, true)
			if i == 0 && d.reason != "timeout" || i != 0 && (d.result != "blocked" || d.reason != "probe_budget") {
				t.Errorf("probe %d: %+v", i, d)
			}
		}
		if elapsed := time.Since(start); elapsed != 8*time.Second || e.probes.Load() != 2 || ctx.Err() != nil {
			t.Fatalf("elapsed=%v probes=%d err=%v", elapsed, e.probes.Load(), ctx.Err())
		}
		e.usage = nil
		if d, _ := m.resolveLunaReserve(ctx, e, b, false); d.result != "eligible" {
			t.Fatal("budget poisoned independent check")
		}
		if d, src := m.resolveLunaReserve(ctx, e, b, true); d.result != "eligible" || src != "cache" {
			t.Fatal("budget blocked valid cache")
		}
	})
}

func TestLunaReserveFlowDoesNotHoldAttemptDuringProbe(t *testing.T) {
	m, e := newReserveManager(t, true, "a.json")
	cfg := m.runtimeConfigSnapshot().CloneForRuntime()
	cfg.FlowControl = flowcontrol.Config{Version: 3, Enabled: true, Rules: []flowcontrol.Rule{{ID: "acct", Stage: "attempt", Scope: "account", MaxConcurrent: 1}}}
	m.SetConfig(cfg)
	t.Cleanup(m.CloseFlowControl)
	e.usage = func(context.Context, *Auth) ([]byte, error) {
		if s := m.FlowControlSummary(); s.Attempts != 0 {
			t.Errorf("probe held %d inference slots", s.Attempts)
		}
		return []byte(reserveUsageOK), nil
	}
	e.failures["a.json|gpt-5|"] = &codexContinuityUsageLimitError{time.Minute}
	resp, err := m.Execute(t.Context(), []string{"codex"}, ex.Request{Model: "gpt-5"}, ex.Options{})
	if err != nil || string(resp.Payload) != "a.json|gpt-reserve|" || e.probes.Load() != 1 {
		t.Fatalf("dispatch: %v %v", err, e.calls)
	}
}

func TestLunaReserveManualResourceDenial(t *testing.T) {
	m, e := newReserveManager(t, true, "a.json")
	cfg := m.runtimeConfigSnapshot().CloneForRuntime()
	cfg.ResourceAllowlists = &config.ResourceAllowlists{Models: map[string][]string{CodexLunaReserveModel: {session.CallerScope("other")}}}
	m.SetConfig(cfg)
	_, err := m.Execute(t.Context(), []string{"codex"}, ex.Request{Model: CodexLunaReserveModel}, ex.Options{})
	if !errors.Is(err, ErrResourceAccessDenied) || statusCodeFromError(err) != http.StatusForbidden || len(e.calls) > 0 || e.probes.Load() != 0 {
		t.Fatal("direct access was not denied")
	}
}

func TestLunaReserveZeroDispatchBoundaries(t *testing.T) {
	m, e := newReserveManager(t, true, "a.json")
	cfg := m.runtimeConfigSnapshot().CloneForRuntime()
	cfg.ResourceAllowlists = &config.ResourceAllowlists{AuthFiles: map[string][]string{"a.json": {session.CallerScope("other")}}}
	m.SetConfig(cfg)
	ctx := usage.WithCapturedIdentity(t.Context(), "caller", "config-inline")
	limit := &codexContinuityUsageLimitError{time.Minute}
	m.MarkResult(ctx, Result{AuthID: "a.json", Provider: "codex", Model: "gpt-5", Error: &Error{HTTPStatus: 429}, RetryAfter: limit.RetryAfter(), ModelFallbackReason: limit.ModelFallbackReason()})
	if m.codexModelHasConfirmedUsageLimitCooldown(ctx, "gpt-5", ex.Options{}) {
		t.Fatal("hidden credential counted as quota evidence")
	}
	if skipCodexFallbackTarget(&Error{HTTPStatus: 403}) || skipCodexFallbackTarget(markUpstreamExecutionAttempt(ErrResourceAccessDenied)) {
		t.Fatal("upstream denial was suppressed")
	}
	ctx = m.cacheDiagnostics.Begin(ctx, "pending", "", "", "gpt-5", "", nil)
	opts := withCodexModelFallbackMetadata(ex.Options{}, "gpt-5", CodexLunaReserveModel, "")
	recordLunaReserveSelectionBlock(diagnostics.BeginSelection(ctx), CodexLunaReserveModel, opts, codexRateLimitObservationPendingError{})
	if d := reserveDecisions(t, m, ctx); len(d) != 1 || d[0].Reason != "continuity_observation_pending" || d[0].DurationMS != nil || e.probes.Load() != 0 {
		t.Fatalf("pending observation: %+v", d)
	}
}

func TestLunaReserveFlowRejectsExpiredQueuedDecision(t *testing.T) {
	m, e := newReserveManager(t, true, "queued")
	cfg := m.runtimeConfigSnapshot().CloneForRuntime()
	cfg.FlowControl = flowcontrol.Config{Version: 3, Enabled: true, Queue: flowcontrol.QueueConfig{MaxWaiting: 2, MaxWaitMS: 3000}, Rules: []flowcontrol.Rule{{ID: "acct", Stage: "attempt", Scope: "account", MaxConcurrent: 1}}}
	m.SetConfig(cfg)
	t.Cleanup(m.CloseFlowControl)
	a, _ := m.GetByID("queued")
	req := ex.Request{Model: CodexLunaReserveModel}
	permit, err := m.flowControl.Acquire(t.Context(), m.flowIdentity(a, req, ex.Options{}), 0)
	if err != nil {
		t.Fatal(err)
	}
	defer permit.Release()
	ctx := m.cacheDiagnostics.Begin(t.Context(), "queued", "", "", req.Model, "", nil)
	done := make(chan error, 1)
	go func() {
		_, err := m.Execute(ctx, []string{"codex"}, req, ex.Options{})
		done <- err
	}()
	waitFlow(t, m, func(s flowcontrol.Snapshot) bool { return s.Waiting == 1 })
	m.mu.Lock()
	if entry := m.lunaReserve[a.ID]; entry != nil {
		entry.decision.until = time.Now().Add(-time.Second)
	}
	m.mu.Unlock()
	permit.Release()
	err = <-done
	d := reserveDecisions(t, m, ctx)
	if statusCodeFromError(err) != 429 || len(e.calls) != 0 || e.probes.Load() != 1 || len(d) != 2 || d[1].Reason != "expired_window" || m.FlowControlSummary().Attempts != 0 {
		t.Fatalf("queued decision admitted or re-probed: %v calls=%v events=%+v", err, e.calls, d)
	}
}

func TestLunaReserveLocalCapacityDoesNotPoisonCache(t *testing.T) {
	m, e := newReserveManager(t, true, "capacity")
	cfg := m.runtimeConfigSnapshot().CloneForRuntime()
	cfg.FlowControl = flowcontrol.Config{Version: 3, Enabled: true}
	m.SetConfig(cfg)
	t.Cleanup(m.CloseFlowControl)
	a, _ := m.GetByID("capacity")
	synctest.Test(t, func(t *testing.T) {
		m.lunaReserveProbes = make(chan struct{}, 1)
		m.lunaReserveProbes <- struct{}{}
		d, _ := m.resolveLunaReserve(t.Context(), e, a, false)
		if d.reason != "probe_capacity" || e.probes.Load() != 0 || m.lunaReserve[a.ID] != nil {
			t.Fatalf("local queue error: %+v", d)
		}
		<-m.lunaReserveProbes
		if next, _ := m.resolveLunaReserve(t.Context(), e, a, false); next.result != "eligible" || e.probes.Load() != 1 {
			t.Fatal("did not retry after capacity returned")
		}
	})
}
