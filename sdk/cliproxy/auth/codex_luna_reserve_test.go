package auth

import (
	"context"
	"errors"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/registry"
	cliproxyexecutor "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/usage"
)

const reserveUsageOK = `{"account_id":"account","user_id":"user","plan_type":"plus",
"rate_limit":{"allowed":false,"limit_reached":true},
"rate_limit_upsell":{"banner_type":"luna_reserve"},
"additional_rate_limits":[{"limit_name":"gpt-reserve","metered_feature":"base_model_inference",
"normal_model_slug":"gpt-5.6-luna","rate_limit":{"allowed":true,"limit_reached":false,"primary_window":{"used_percent":2}}}]}`

type reserveExecutor struct {
	*codexContinuityTestExecutor
	probes atomic.Int32
	usage  func(context.Context, *Auth) ([]byte, error)
	alias  string
}

func (e *reserveExecutor) CodexLunaReserveUsage(ctx context.Context, a *Auth) ([]byte, error) {
	e.probes.Add(1)
	if e.usage != nil {
		return e.usage(ctx, a)
	}
	return []byte(reserveUsageOK), nil
}

func (e *reserveExecutor) Execute(ctx context.Context, a *Auth, req cliproxyexecutor.Request, opts cliproxyexecutor.Options) (cliproxyexecutor.Response, error) {
	if req.Model == CodexLunaReserveModel {
		e.alias = usage.RequestedModelAliasFromContext(ctx)
	}
	return e.codexContinuityTestExecutor.Execute(ctx, a, req, opts)
}

type sharedUsageLimit struct {
	*codexContinuityUsageLimitError
}

func (*sharedUsageLimit) IsCredentialScoped() bool { return true }

func newReserveManager(t *testing.T, auto bool, ids ...string) (*Manager, *reserveExecutor) {
	t.Helper()
	m := NewManager(nil, &FillFirstSelector{}, nil)
	m.SetRetryConfig(0, 0, 0)
	m.SetConfig(&config.Config{Codex: config.CodexConfig{LunaReserve: config.CodexLunaReserveConfig{Enabled: true, AutoFallback: auto}}})
	e := &reserveExecutor{codexContinuityTestExecutor: &codexContinuityTestExecutor{failures: make(map[string]error)}}
	m.RegisterExecutor(e)
	reg := registry.GetGlobalRegistry()
	for _, id := range ids {
		reg.RegisterClient(id, "codex", []*registry.ModelInfo{{ID: "gpt-5"}, {ID: "other"}, {ID: CodexLunaReserveModel}})
		t.Cleanup(func() { reg.UnregisterClient(id) })
		_, err := m.Register(context.Background(), &Auth{ID: id, Provider: "codex", Status: StatusActive,
			Attributes: map[string]string{"plan_type": "plus"},
			Metadata:   map[string]any{"access_token": "fixture", "account_id": "account", "user_id": "user"}})
		if err != nil {
			t.Fatal(err)
		}
	}
	return m, e
}

func TestLunaReserveManualAndAuto(t *testing.T) {
	for _, auto := range []bool{true, false} {
		m, e := newReserveManager(t, auto, "reserve-a")
		e.failures["reserve-a|gpt-5|"] = &sharedUsageLimit{&codexContinuityUsageLimitError{time.Minute}}
		req := cliproxyexecutor.Request{Model: "gpt-5"}
		resp, err := m.Execute(t.Context(), []string{"codex"}, req, cliproxyexecutor.Options{})
		if !auto {
			if err == nil || e.probes.Load() != 0 {
				t.Fatalf("automatic fallback disabled: %v, %v", err, e.calls)
			}
			req.Model = CodexLunaReserveModel
			resp, err = m.Execute(t.Context(), []string{"codex"}, req, cliproxyexecutor.Options{})
		}
		if err != nil || string(resp.Payload) != "reserve-a|gpt-reserve|" || e.probes.Load() != 1 {
			t.Fatalf("auto=%t: err=%v, payload=%s, calls=%v probes=%d", auto, err, resp.Payload, e.calls, e.probes.Load())
		}
		if auto && e.alias != "gpt-5" {
			t.Fatalf("original model = %q", e.alias)
		}
		a, _ := m.GetByID("reserve-a")
		for _, model := range []string{"gpt-5", "other"} {
			if !codexModelStateHasConfirmedUsageLimitCooldown(a.ModelStates[model], time.Now()) {
				t.Fatalf("missing shared cooldown on %s: %+v", model, a.ModelStates[model])
			}
		}
		if blocked, _, _ := isAuthBlockedForModel(a, CodexLunaReserveModel, time.Now()); blocked {
			t.Fatal("reserve cooled with ordinary quota")
		}
	}
}

func TestLunaReserveEligibility(t *testing.T) {
	a := &Auth{Metadata: map[string]any{"account_id": "account", "user_id": "user"}}
	now := time.Unix(100, 0)
	check := func(data string) time.Time { return lunaReserveEligibleUntil(a, []byte(data), now) }
	if !check(reserveUsageOK).Equal(now.Add(30 * time.Second)) {
		t.Fatal("missing positive decision")
	}
	if !check(strings.Replace(reserveUsageOK, `"used_percent":2`, `"reset_at":103`, 1)).Equal(time.Unix(103, 0)) {
		t.Fatal("cache exceeded meter reset")
	}
	for _, change := range [][2]string{
		{`"account"`, `"other"`}, {`"user"`, `"other"`}, {`"plus"`, `"team"`}, {`"allowed":false`, `"allowed":true`},
		{`"allowed":true`, `"allowed":false`}, {`"limit_reached":false`, `"limit_reached":true`},
		{"luna_reserve", "other"}, {"gpt-reserve", "other"}, {"base_model_inference", "other"},
		{`"used_percent":2`, `"used_percent":100`}, {`"allowed":false`, `"unknown":false`},
		{`"allowed":true`, `"unknown":true`}, {`"limit_reached":false`, `"unknown":false`},
	} {
		if check(strings.Replace(reserveUsageOK, change[0], change[1], 1)).After(now) {
			t.Errorf("accepted %v", change)
		}
	}
}

func TestLunaReserveDoesNotMaskErrorsOrReplay(t *testing.T) {
	for _, tc := range []struct {
		name    string
		err     error
		payload string
		probes  int32
	}{
		{"generic", &Error{HTTPStatus: 429, Message: "rate_limit_error"}, "", 0},
		{"billing", &Error{HTTPStatus: 429, Message: "insufficient_quota"}, "", 0},
		{"reasoning", &codexContinuityUsageLimitError{time.Minute}, `{"previous_response_id":"prior"}`, 0},
		{"failed_probe", &codexContinuityUsageLimitError{time.Minute}, "", 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			m, e := newReserveManager(t, true, "reserve-err")
			e.failures["reserve-err|gpt-5|"] = tc.err
			e.usage = func(context.Context, *Auth) ([]byte, error) { return nil, errors.New("unavailable") }
			_, err := m.Execute(t.Context(), []string{"codex"}, cliproxyexecutor.Request{Model: "gpt-5", Payload: []byte(tc.payload)}, cliproxyexecutor.Options{})
			if err == nil || e.probes.Load() != tc.probes || len(e.calls) != 1 || err.Error() != tc.err.Error() {
				t.Fatalf("err=%v probes=%d calls=%v", err, e.probes.Load(), e.calls)
			}
		})
	}
}

func TestLunaReserveStreamAndOrdinaryPriority(t *testing.T) {
	m, e := newReserveManager(t, true, "reserve-b", "reserve-c")
	e.failures["reserve-b|gpt-5|"] = &codexContinuityUsageLimitError{time.Minute}
	req := cliproxyexecutor.Request{Model: "gpt-5"}
	resp, err := m.Execute(t.Context(), []string{"codex"}, req, cliproxyexecutor.Options{})
	if err != nil || string(resp.Payload) != "reserve-c|gpt-5|" || e.probes.Load() != 0 {
		t.Fatalf("ordinary alternative: %v, calls=%v", err, e.calls)
	}
	e.failures["reserve-c|gpt-5|"] = &codexContinuityUsageLimitError{time.Minute}
	e.usage = func(_ context.Context, a *Auth) ([]byte, error) {
		if a.ID == "reserve-b" {
			return []byte("{}"), nil
		}
		return []byte(reserveUsageOK), nil
	}
	stream, err := m.ExecuteStream(t.Context(), []string{"codex"}, req, cliproxyexecutor.Options{})
	if err != nil {
		t.Fatalf("stream: %v calls=%v probes=%d", err, e.calls, e.probes.Load())
	}
	chunk := <-stream.Chunks
	if chunk.Err != nil || string(chunk.Payload) != "reserve-c|gpt-reserve|" {
		t.Fatalf("chunk=%+v calls=%v", chunk, e.calls)
	}
	for range stream.Chunks {
	}
}

func TestLunaReserveStreamAfterOutput(t *testing.T) {
	m, e := newReserveManager(t, true, "reserve-stream")
	e.streamPayloads = map[string][]cliproxyexecutor.StreamChunk{"reserve-stream|gpt-5|": {{Payload: []byte("partial")}, {Err: &codexContinuityUsageLimitError{time.Minute}}}}
	stream, err := m.ExecuteStream(t.Context(), []string{"codex"}, cliproxyexecutor.Request{Model: "gpt-5"}, cliproxyexecutor.Options{})
	if err != nil {
		t.Fatal(err)
	}
	first, last := <-stream.Chunks, <-stream.Chunks
	if string(first.Payload) != "partial" || last.Err == nil || e.probes.Load() != 0 {
		t.Fatalf("switched after output: %v", e.calls)
	}
	for range stream.Chunks {
	}
}

func TestLunaReserveCacheAndReload(t *testing.T) {
	m, e := newReserveManager(t, true, "reserve-cache")
	a, _ := m.GetByID("reserve-cache")
	start, release := make(chan struct{}), make(chan struct{})
	e.usage = func(ctx context.Context, _ *Auth) ([]byte, error) {
		if e.probes.Load() == 1 {
			close(start)
		}
		select {
		case <-release:
			return []byte(reserveUsageOK), nil
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
	var wg sync.WaitGroup
	for range 12 {
		wg.Go(func() {
			if err := m.checkLunaReserve(t.Context(), e, a, true); err != nil {
				t.Errorf("check: %v", err)
			}
		})
	}
	<-start
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if !errors.Is(m.checkLunaReserve(ctx, e, a, true), context.Canceled) {
		t.Fatal("waiter ignored cancellation")
	}
	close(release)
	wg.Wait()
	if e.probes.Load() != 1 {
		t.Fatalf("probes=%d", e.probes.Load())
	}
	m.SetConfig(&config.Config{})
	if m.checkLunaReserve(t.Context(), e, a, true) == nil {
		t.Fatal("disabled cache accepted")
	}
}

func TestLunaReserveIndependentCooldown(t *testing.T) {
	m, e := newReserveManager(t, true, "reserve-limit")
	e.failures["reserve-limit|gpt-reserve|"] = &sharedUsageLimit{&codexContinuityUsageLimitError{time.Minute}}
	_, err := m.Execute(t.Context(), []string{"codex"}, cliproxyexecutor.Request{Model: CodexLunaReserveModel}, cliproxyexecutor.Options{})
	if err == nil {
		t.Fatal("expected reserve quota failure")
	}
	a, _ := m.GetByID("reserve-limit")
	if blocked, _, _ := isAuthBlockedForModel(a, "gpt-5", time.Now()); blocked {
		t.Fatal("Reserve cooled ordinary models")
	}
	if !codexModelStateHasConfirmedUsageLimitCooldown(a.ModelStates[CodexLunaReserveModel], time.Now()) {
		t.Fatal("missing Reserve cooldown")
	}
	m.MarkResult(t.Context(), Result{AuthID: a.ID, Provider: "codex", Model: "gpt-5", CredentialScope: true, Error: &Error{HTTPStatus: http.StatusTooManyRequests, Message: "insufficient_quota"}})
	a, _ = m.GetByID(a.ID)
	if !a.Quota.Exceeded || a.Quota.Reason != "credential_quota" {
		t.Fatal("account billing did not retain credential scope")
	}
}

func TestLunaReserveAlreadyCoolingAndRecovery(t *testing.T) {
	m, e := newReserveManager(t, true, "reserve-restore")
	e.failures["reserve-restore|gpt-5|"] = &codexContinuityUsageLimitError{time.Minute}
	req := cliproxyexecutor.Request{Model: "gpt-5"}
	for range 2 {
		resp, err := m.Execute(t.Context(), []string{"codex"}, req, cliproxyexecutor.Options{})
		if err != nil || string(resp.Payload) != "reserve-restore|gpt-reserve|" {
			t.Fatalf("cooling: %v, calls=%v", err, e.calls)
		}
	}
	if len(e.calls) != 3 || e.probes.Load() != 1 {
		t.Fatalf("unexpected requests: %v checks=%d", e.calls, e.probes.Load())
	}
	delete(e.failures, "reserve-restore|gpt-5|")
	if _, _, err := m.ResetQuota(t.Context(), "reserve-restore"); err != nil {
		t.Fatal(err)
	}
	resp, err := m.Execute(t.Context(), []string{"codex"}, req, cliproxyexecutor.Options{})
	if err != nil || string(resp.Payload) != "reserve-restore|gpt-5|" {
		t.Fatalf("recovery: %v calls=%v", err, e.calls)
	}
}

func TestLunaReserveInFlightInvalidation(t *testing.T) {
	for _, tc := range []string{"config", "credential"} {
		t.Run(tc, func(t *testing.T) {
			m, e := newReserveManager(t, true, "reserve-reload")
			a, _ := m.GetByID("reserve-reload")
			started, release := make(chan struct{}), make(chan struct{})
			e.usage = func(ctx context.Context, _ *Auth) ([]byte, error) {
				close(started)
				select {
				case <-release:
					return []byte(reserveUsageOK), nil
				case <-ctx.Done():
					return nil, ctx.Err()
				}
			}
			done := make(chan error, 1)
			go func() { done <- m.checkLunaReserve(t.Context(), e, a, true) }()
			<-started
			if tc == "config" {
				m.SetConfig(&config.Config{})
			} else {
				m.Remove(t.Context(), a.ID)
			}
			close(release)
			if err := <-done; err == nil {
				t.Fatal("stale positive result was used")
			}
		})
	}
}

func TestLunaReserveOrderAndTrigger(t *testing.T) {
	m, _ := newReserveManager(t, true, "reserve-order")
	cfg := m.runtimeConfigSnapshot().CloneForRuntime()
	cfg.Codex.ModelFallback = config.CodexModelFallbackConfig{Enabled: true,
		Mappings:      []config.CodexModelFallbackMapping{{From: "gpt-5", To: []string{"gpt-reserve", "mapped"}}},
		GlobalTargets: []string{"global", "gpt-reserve"}}
	m.SetConfig(cfg)
	limit := &codexContinuityUsageLimitError{time.Minute}
	req := cliproxyexecutor.Request{Model: "gpt-5"}
	targets := func(err error) string {
		_, _, models, _ := m.codexModelFallbackPlan([]string{"codex"}, req, cliproxyexecutor.Options{}, err)
		return strings.Join(models, ",")
	}
	if got := targets(limit); got != "mapped" {
		t.Fatalf("unconfirmed targets %s", got)
	}
	m.MarkResult(t.Context(), Result{AuthID: "reserve-order", Provider: "codex", Model: "gpt-5",
		Error: &Error{HTTPStatus: 429}, RetryAfter: limit.RetryAfter(), ModelFallbackReason: limit.ModelFallbackReason()})
	if got := targets(limit); got != "mapped,global,gpt-reserve" {
		t.Fatalf("ordered targets %s", got)
	}
	if got := targets(&Error{HTTPStatus: 429, Message: "unknown"}); strings.Contains(got, "reserve") {
		t.Fatal("untyped 429 activated reserve")
	}
	cfg.Codex.LunaReserve.AutoFallback = false
	m.SetConfig(cfg)
	if got := targets(limit); got != "mapped,global" {
		t.Fatalf("generic mapping bypassed opt-in: %s", got)
	}
}
