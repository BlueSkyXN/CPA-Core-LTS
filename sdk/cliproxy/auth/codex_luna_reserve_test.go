package auth

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/logging"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/registry"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/diagnostics"
	cliproxyexecutor "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/usage"
	log "github.com/sirupsen/logrus"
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
	check := func(data string) time.Time { return assessLunaReserve(a, []byte(data), now).until }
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
			if err := m.checkLunaReserve(t.Context(), e, a, "gpt-5"); err != nil {
				t.Errorf("check: %v", err)
			}
		})
	}
	<-start
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if !errors.Is(m.checkLunaReserve(ctx, e, a, "gpt-5"), context.Canceled) {
		t.Fatal("waiter ignored cancellation")
	}
	close(release)
	wg.Wait()
	if e.probes.Load() != 1 {
		t.Fatalf("probes=%d", e.probes.Load())
	}
	m.SetConfig(&config.Config{})
	if m.checkLunaReserve(t.Context(), e, a, "gpt-5") == nil {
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
			ctx := m.cacheDiagnostics.Begin(t.Context(), "reload", "", "", "gpt-5", "", nil)
			go func() { done <- m.checkLunaReserve(ctx, e, a, "gpt-5") }()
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
			trace, _ := m.CacheDiagnostics(diagnostics.FromContext(ctx).ID())
			if len(trace.Events) != 1 || trace.Events[0].Result != "blocked" || trace.Events[0].Reason != "invalidated" || m.lunaReserve[a.ID] != nil {
				t.Fatalf("invalidated check was attributed or cached: %+v", trace.Events)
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
		_, _, models, _ := m.codexModelFallbackPlan(t.Context(), []string{"codex"}, req, cliproxyexecutor.Options{}, err)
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

func TestLunaReserveDecisionReasons(t *testing.T) {
	a := &Auth{Metadata: map[string]any{"account_id": "account", "user_id": "user"}}
	for _, tc := range []struct{ from, to, result, reason string }{
		{reserveUsageOK, "{", "inconclusive", "invalid_response"},
		{reserveUsageOK, "{}", "inconclusive", "missing_identity"},
		{`"account"`, `"other"`, "inconclusive", "identity_mismatch"},
		{`"user"`, `"other"`, "inconclusive", "identity_mismatch"},
		{`"plus"`, `"team"`, "ineligible", "plan"},
		{`"allowed":false`, `"allowed":true`, "inconclusive", "ordinary_conflict"},
		{`"allowed":false,"limit_reached":true`, `"allowed":true,"limit_reached":false`, "ineligible", "ordinary_available"},
		{`"allowed":true`, `"allowed":false`, "inconclusive", "reserve_conflict"},
		{`"allowed":true,"limit_reached":false`, `"allowed":false,"limit_reached":true`, "ineligible", "reserve_exhausted"},
		{`"limit_reached":false`, `"unused":false`, "inconclusive", "missing_reserve_limit"},
		{"luna_reserve", "other", "ineligible", "no_offer"},
		{"gpt-reserve", "other", "ineligible", "no_reserve_bucket"},
		{`"used_percent":2`, `"reset_at":100`, "inconclusive", "expired_window"},
		{`"used_percent":2`, `"used_percent":100`, "inconclusive", "reserve_conflict"},
		{`}]}`, `},{"limit_name":"gpt-reserve","metered_feature":"base_model_inference"}]}`, "inconclusive", "reserve_conflict"},
	} {
		data := strings.Replace(reserveUsageOK, tc.from, tc.to, 1)
		got := assessLunaReserve(a, []byte(data), time.Unix(100, 0))
		if got.result != tc.result || got.reason != tc.reason {
			t.Errorf("%s -> %s: got %+v, want %s/%s", tc.from, tc.to, got, tc.result, tc.reason)
		}
	}
}

func TestLunaReserveDecisionLifetime(t *testing.T) {
	for _, tc := range []struct {
		name, result string
		ttl          time.Duration
	}{
		{"available", "eligible", 30 * time.Second},
		{"reset", "eligible", 3 * time.Second},
		{"denied", "ineligible", 5 * time.Second},
		{"invalid", "inconclusive", 5 * time.Second},
		{"transport", "probe_error", 5 * time.Second},
		{"timeout", "probe_error", 5 * time.Second},
	} {
		t.Run(tc.name, func(t *testing.T) {
			m, e := newReserveManager(t, true, "reserve-ttl")
			a, _ := m.GetByID("reserve-ttl")
			synctest.Test(t, func(t *testing.T) {
				e.usage = func(ctx context.Context, _ *Auth) ([]byte, error) {
					switch tc.name {
					case "reset":
						reset := strconv.FormatInt(time.Now().Add(tc.ttl).Unix(), 10)
						return []byte(strings.Replace(reserveUsageOK, `"used_percent":2`, `"reset_at":`+reset, 1)), nil
					case "denied":
						return []byte(strings.Replace(reserveUsageOK, "plus", "team", 1)), nil
					case "invalid":
						return []byte("{"), nil
					case "transport":
						return nil, errors.New("unavailable")
					case "timeout":
						<-ctx.Done()
						return nil, ctx.Err()
					}
					return []byte(reserveUsageOK), nil
				}
				start := time.Now()
				d, source := m.resolveLunaReserve(t.Context(), e, a, true)
				if d.result != tc.result || source != "probe" || m.lunaReserve[a.ID].decision != d || d.until.Sub(time.Now()) != tc.ttl {
					t.Fatalf("initial decision: %+v (%s)", d, source)
				}
				if tc.name == "timeout" && (d.reason != "timeout" || time.Since(start) != 6*time.Second) {
					t.Fatalf("timeout classified as %+v after %s", d, time.Since(start))
				}
				time.Sleep(tc.ttl - time.Nanosecond)
				if got, s := m.resolveLunaReserve(t.Context(), e, a, true); s != "cache" || got != d || e.probes.Load() != 1 {
					t.Fatalf("cached decision: %+v (%s)", got, s)
				}
				time.Sleep(time.Nanosecond)
				if got, s := m.resolveLunaReserve(t.Context(), e, a, true); s != "probe" || got.result != tc.result || e.probes.Load() != 2 {
					t.Fatalf("expired decision: %+v (%s)", got, s)
				}
			})
		})
	}
}

func TestLunaReserveWaitersAndCancellation(t *testing.T) {
	m, e := newReserveManager(t, true, "reserve-waiters")
	a, _ := m.GetByID("reserve-waiters")
	synctest.Test(t, func(t *testing.T) {
		release := make(chan struct{})
		e.usage = func(ctx context.Context, _ *Auth) ([]byte, error) {
			select {
			case <-ctx.Done():
				return nil, ctx.Err()
			case <-release:
				return nil, errors.New("unavailable")
			}
		}
		start := func(ctx context.Context) <-chan string {
			done := make(chan string, 1)
			go func() {
				d, source := m.resolveLunaReserve(ctx, e, a, true)
				done <- source + "/" + d.result + "/" + d.reason
			}()
			synctest.Wait()
			return done
		}
		ctx, cancel := context.WithCancel(t.Context())
		first := start(ctx)
		cancel()
		if got := <-first; got != "local/blocked/canceled" || m.lunaReserve[a.ID] != nil {
			t.Fatalf("canceled leader: %s", got)
		}
		leader := start(t.Context())
		waiter := start(t.Context())
		ctx, cancel = context.WithCancel(t.Context())
		abandoned := start(ctx)
		cancel()
		if got := <-abandoned; got != "local/blocked/canceled" {
			t.Fatalf("canceled waiter: %s", got)
		}
		close(release)
		if got := <-leader; got != "probe/probe_error/transport" {
			t.Fatalf("leader: %s", got)
		}
		if got := <-waiter; got != "shared/probe_error/transport" || e.probes.Load() != 2 {
			t.Fatalf("waiter: %s, probes=%d", got, e.probes.Load())
		}
	})
}

func TestLunaReserveDiagnosticsAndLogs(t *testing.T) {
	m, e := newReserveManager(t, true, "private-credential.json")
	a, _ := m.GetByID("private-credential.json")
	a.FileName = "private-file.json"
	e.usage = func(context.Context, *Auth) ([]byte, error) {
		return []byte("private-body"), &Error{HTTPStatus: 503, Message: "private-error-message"}
	}
	hook := setupTestLoggerHook(t)
	log.SetLevel(log.DebugLevel)
	ctx := logging.WithRequestID(t.Context(), "request-12345678")
	ctx = m.cacheDiagnostics.Begin(ctx, "logical", "", "", "gpt-5", "", nil)
	for range 2 {
		err := m.checkLunaReserve(diagnostics.BeginSelection(ctx), e, a, "private-prefix/gpt-5(high)")
		if err == nil || err.Error() != "Luna Reserve is not available for this Codex account" || statusCodeFromError(err) != 429 {
			t.Fatal("unexpected public error")
		}
	}
	id := diagnostics.FromContext(ctx).ID()
	trace, _ := m.CacheDiagnostics(id)
	if len(trace.Events) != 2 || len(trace.Attempts) != 0 || trace.Events[0].DecisionID == trace.Events[1].DecisionID || e.probes.Load() != 1 {
		t.Fatalf("unexpected trace: %+v", trace)
	}
	var output strings.Builder
	raw, _ := json.Marshal(trace)
	output.Write(raw)
	var logged int
	for _, entry := range hook.AllEntries() {
		if entry.Data["operation"] != "luna_reserve" {
			continue
		}
		cache := logged == 1
		if entry.Data["cache_hit"] != cache || entry.Data["diagnostics_id"] != id || entry.Data["request_id"] != "request-12345678" ||
			(!cache && entry.Level != log.WarnLevel) || (cache && entry.Level != log.DebugLevel) {
			t.Fatal("unexpected probe log attribution")
		}
		raw, _ = json.Marshal(entry.Data)
		output.Write(raw)
		formatted, err := (&logging.LogFormatter{}).Format(entry)
		if err != nil || !strings.Contains(string(formatted), "http_status=503") || !strings.Contains(string(formatted), "check_source=") {
			t.Fatal("probe details missing from formatted log")
		}
		output.Write(formatted)
		logged++
	}
	if logged != 2 || strings.Contains(output.String(), "private-") || strings.Contains(output.String(), "fixture") {
		t.Fatalf("unsafe or missing probe evidence, entries=%d", logged)
	}
	for i, source := range []string{"probe", "cache"} {
		ev := trace.Events[i]
		if ev.Method != "luna_reserve" || ev.Result != "probe_error" || ev.Reason != "http_status" || ev.HTTPStatus != 503 ||
			ev.CheckSource != source || ev.Mode != "auto" || ev.SourceModel != "gpt-5" || ev.TargetModel != CodexLunaReserveModel ||
			ev.DecisionID == "" || ev.ExecutionID != "" || ev.AuthIndex == "" || ev.AuthIndex != sessionAffinityAuthLogID(a) || ev.DurationMS == nil {
			t.Errorf("unexpected evidence: %+v", ev)
		}
	}
}

func TestLunaReserveLocalPolicyNotCached(t *testing.T) {
	m, e := newReserveManager(t, false, "reserve-policy")
	a, _ := m.GetByID("reserve-policy")
	if d, s := m.resolveLunaReserve(t.Context(), e, a, true); d.result != "blocked" || s != "local" || e.probes.Load() != 0 || m.lunaReserve[a.ID] != nil {
		t.Fatalf("disabled auto check: %+v (%s)", d, s)
	}
	e.usage = func(context.Context, *Auth) ([]byte, error) {
		return nil, &Error{Code: "luna_reserve_blocked"}
	}
	if d, s := m.resolveLunaReserve(t.Context(), e, a, false); d.result != "blocked" || s != "local" || m.lunaReserve[a.ID] != nil {
		t.Fatalf("executor policy cached: %+v (%s)", d, s)
	}
	e.usage = nil
	if err := m.checkLunaReserve(t.Context(), e, a, ""); err != nil || e.probes.Load() != 2 {
		t.Fatalf("manual check: %v probes=%d", err, e.probes.Load())
	}
}

func TestLunaReserveBlockedBeforeSelection(t *testing.T) {
	m, e := newReserveManager(t, true, "reserve-blocked")
	limit := &codexContinuityUsageLimitError{time.Minute}
	for _, model := range []string{"gpt-5", CodexLunaReserveModel} {
		m.MarkResult(t.Context(), Result{AuthID: "reserve-blocked", Provider: "codex", Model: model, Error: &Error{HTTPStatus: 429}, RetryAfter: limit.RetryAfter(), ModelFallbackReason: limit.ModelFallbackReason()})
	}
	req := cliproxyexecutor.Request{Model: "gpt-5"}
	for _, stream := range []bool{false, true} {
		ctx := m.cacheDiagnostics.Begin(t.Context(), strconv.FormatBool(stream), "", "", req.Model, "", nil)
		var err error
		if stream {
			_, err = m.executeStreamCodexModelFallback(ctx, []string{"codex"}, req, cliproxyexecutor.Options{}, limit)
		} else {
			_, err = m.executeCodexModelFallback(ctx, []string{"codex"}, req, cliproxyexecutor.Options{}, limit)
		}
		if err != limit || e.probes.Load() != 0 || len(e.calls) != 0 {
			t.Fatalf("stream=%t: err=%v probes=%d calls=%v", stream, err, e.probes.Load(), e.calls)
		}
		// Other mapped targets and ordinary selection failures do not belong to Reserve.
		recordLunaReserveSelectionBlock(ctx, "mapped", withCodexModelFallbackMetadata(cliproxyexecutor.Options{}, req.Model, "mapped", ""), &Error{Code: "auth_not_found"})
		recordLunaReserveSelectionBlock(ctx, CodexLunaReserveModel, cliproxyexecutor.Options{}, &Error{Code: "auth_not_found"})
		trace, _ := m.CacheDiagnostics(diagnostics.FromContext(ctx).ID())
		count := 0
		var selection string
		for _, ev := range trace.Events {
			if ev.Method == "selection" && ev.Result == "failed" {
				selection = ev.DecisionID
			}
			if ev.Method != "luna_reserve" {
				continue
			}
			count++
			if ev.AuthIndex != "" || ev.DurationMS != nil || ev.Reason != "model_cooldown" || ev.Result != "blocked" || ev.Mode != "auto" || ev.DecisionID == "" || ev.DecisionID != selection {
				t.Fatalf("stream=%t: unexpected block: %+v", stream, ev)
			}
		}
		if count != 1 {
			t.Fatalf("stream=%t: %+v", stream, trace.Events)
		}
	}
}
