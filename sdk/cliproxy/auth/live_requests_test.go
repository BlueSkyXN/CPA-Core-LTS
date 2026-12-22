package auth

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/liveactivity"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
)

func TestLiveRequestsPrivacyAcrossRotation(t *testing.T) {
	m := NewManager(nil, nil, nil)
	t.Cleanup(m.CloseFlowControl)
	old := &config.Config{}
	old.APIKeys = []string{"retired-secret", "old-upstream"}
	m.SetConfig(old)
	registerInFlightAuth(t, m, "redaction", "provider", "retired-secret")
	s := m.beginLiveOperation(t.Context(), executor.Request{Model: "retired-secret(private-suffix)"}, executor.Options{}, "stream")
	defer s.end()
	ctx := contextWithInFlightScope(t.Context(), s)
	_, finish := beginLiveAttempt(ctx, &Auth{ID: "private-auth.json", Provider: "future-secret", Index: "not-an-index"}, "old-upstream", executor.Options{})
	defer finish(false)
	next := &config.Config{}
	next.APIKeys = []string{"future-secret"}
	m.SetConfig(next)
	q := m.beginLiveOperation(t.Context(), executor.Request{Model: "unpublished-input"}, executor.Options{}, "execute")
	defer q.end()
	out := m.LiveRequestsSnapshot(100)
	raw, err := json.Marshal(out)
	if err != nil || out.Total != 2 || out.ActiveAccounts != 1 {
		t.Fatal("missing redacted rows")
	}
	for _, value := range []string{"retired-secret", "private-suffix", "old-upstream", "future-secret", "private-auth", "not-an-index", "unpublished-input"} {
		if strings.Contains(string(raw), value) {
			t.Fatal("private data escaped redaction")
		}
	}
}

func TestLiveRequestsLimitTotalsAndDetachedSnapshots(t *testing.T) {
	m := NewManager(nil, nil, nil)
	t.Cleanup(m.CloseFlowControl)
	var first string
	var last *Auth
	for n := 0; n < 202; n++ {
		scope := m.beginLiveOperation(t.Context(), executor.Request{Model: "bounded"}, executor.Options{}, "stream")
		defer scope.end()
		scope.live.row.StartedAt = time.Now().Add(time.Duration(n-300) * time.Second)
		if n == 0 {
			first = scope.live.row.ID
		}
		last = &Auth{ID: fmt.Sprintf("test-auth-%d", n), Provider: "fixture"}
		_, finish := beginLiveAttempt(contextWithInFlightScope(t.Context(), scope), last, "target", executor.Options{})
		defer finish(false)
		scope.forwarded(0)
		scope.forwarded(5)
	}
	// The busiest account must be present even though its requests are beyond the limit.
	s := m.beginLiveOperation(t.Context(), executor.Request{}, executor.Options{}, "execute")
	defer s.end()
	_, finish := beginLiveAttempt(contextWithInFlightScope(t.Context(), s), last, "target", executor.Options{})
	defer finish(false)
	snapshot := m.LiveRequestsSnapshot(1)
	if !snapshot.Partial || snapshot.Total != 203 || snapshot.Streaming != 202 || snapshot.ActiveAccounts != 202 || len(snapshot.Accounts) != 200 || snapshot.Accounts[0].Active != 2 || len(snapshot.Requests) != 1 || snapshot.Requests[0].ID != first {
		t.Fatal("truncation affected aggregation or ordering")
	}
	snapshot.Accounts[0].Active = 900
	*snapshot.Requests[0].FirstByteMS = -99
	fresh := m.LiveRequestsSnapshot(999)
	if len(fresh.Requests) != 200 || fresh.Accounts[0].Active != 2 || *fresh.Requests[0].FirstByteMS < 0 {
		t.Fatal("live snapshots must not alias live state")
	}
	if m.InFlightSnapshot().InFlight != 203 {
		t.Fatal("live reads changed the v8 in-flight count")
	}
}

func TestLiveRequestsIndependentAttemptsAndTiming(t *testing.T) {
	m := NewManager(nil, nil, nil)
	t.Cleanup(m.CloseFlowControl)
	s := m.beginLiveOperation(t.Context(), executor.Request{Model: "public"}, executor.Options{}, "stream")
	defer s.end()
	ctx := contextWithInFlightScope(t.Context(), s)
	a, b := &Auth{ID: "lane-a", Provider: "sample"}, &Auth{ID: "lane-b", Provider: "sample"}
	one, releaseA := beginLiveAttempt(ctx, a, "first", executor.Options{})
	old := liveactivity.FromContext(one).Begin()
	old.Reasoning(0)
	two, releaseB := beginLiveAttempt(ctx, b, "second", executor.Options{})
	current := liveactivity.FromContext(two).Begin()
	current.Answer(17 * time.Millisecond)
	releaseA(true)
	releaseA(true)
	old.Answer(time.Second)
	out := m.LiveRequestsSnapshot(20)
	r := out.Requests[0]
	if out.Total != 1 || out.ActiveAccounts != 1 || r.AccountRef != FlowAccountReference(b) || r.Attempts != 2 || r.TTFTMS != nil || r.TTFAMS == nil || *r.TTFAMS != 17 || r.ModelFallback || !r.ModelChanged || !r.AccountChanged {
		t.Fatalf("attempts were conflated: %+v", r)
	}
	releaseB(true)
	r = m.LiveRequestsSnapshot(1).Requests[0]
	if r.Stage != "retrying" || r.AccountRef != "" || r.TTFAMS != nil {
		t.Fatalf("stale failed assignment: %+v", r)
	}
}

type liveFallbackExecutor struct {
	*codexModelFallbackTestExecutor
	manager *Manager
	sample  LiveRequestsSnapshot
}

func (e *liveFallbackExecutor) Execute(ctx context.Context, a *Auth, req executor.Request, opts executor.Options) (executor.Response, error) {
	if req.Model == "gpt-target" {
		e.sample = e.manager.LiveRequestsSnapshot(10)
	}
	return e.codexModelFallbackTestExecutor.Execute(ctx, a, req, opts)
}

func TestLiveRequestsReportsActualFallbackDispatch(t *testing.T) {
	base := &codexModelFallbackTestExecutor{executeErrs: map[string]error{"gpt-source": &codexFallbackTestError{message: "limit", reason: config.CodexModelFallbackTriggerUsageLimit}}}
	m, _ := newCodexModelFallbackTestManager(t, base, config.CodexModelFallbackReasoningContinuitySameModelOnly)
	t.Cleanup(m.CloseFlowControl)
	e := &liveFallbackExecutor{codexModelFallbackTestExecutor: base, manager: m}
	m.RegisterExecutor(e)
	if _, err := m.Execute(t.Context(), []string{"codex"}, executor.Request{Model: "gpt-source"}, executor.Options{Metadata: map[string]any{executor.AuthSelectionModelMetadataKey: "gpt-source"}}); err != nil {
		t.Fatal(err)
	}
	if len(e.sample.Requests) != 1 {
		t.Fatal("missing target dispatch")
	}
	r := e.sample.Requests[0]
	if !r.ModelFallback || !r.ModelChanged || r.Attempts != 2 || r.Model != "gpt-source" || r.UpstreamModel != "gpt-target" {
		t.Fatalf("fallback not reported accurately: %+v", r)
	}
}
