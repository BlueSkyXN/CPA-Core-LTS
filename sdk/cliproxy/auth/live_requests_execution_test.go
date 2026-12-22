package auth

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"sync/atomic"
	"testing"
	"time"

	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/flowcontrol"
)

func awaitLiveExecution(t *testing.T, m *Manager, ready func(LiveRequestsSnapshot) bool) LiveRequestsSnapshot {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for {
		s := m.LiveRequestsSnapshot(10)
		if ready(s) {
			return s
		}
		if time.Now().After(deadline) {
			t.Fatalf("live execution did not reach expected state: %+v", s)
		}
		time.Sleep(time.Millisecond)
	}
}

func assertLiveExecutionFinished(t *testing.T, m *Manager) {
	t.Helper()
	waitForInFlightCount(t, m, 0)
	s := awaitLiveExecution(t, m, func(s LiveRequestsSnapshot) bool { return s.Total == 0 })
	if s.ActiveAccounts != 0 || len(s.Accounts) != 0 || len(s.Requests) != 0 || s.Streaming != 0 || s.Queued != 0 || s.Retrying != 0 {
		t.Fatalf("state retained after execution: %+v", s)
	}
}

func TestLiveRequestsQueueToExecution(t *testing.T) {
	for _, version := range []int{1, 2, 3} {
		t.Run(fmt.Sprintf("v%d", version), func(t *testing.T) {
			m, e, a := flowFixture(t, flowcontrol.Config{
				Enabled: true, Version: version, Queue: flowcontrol.QueueConfig{MaxWaiting: 2, MaxWaitMS: 10000},
				Rules: []flowcontrol.Rule{{ID: "one", Stage: "request", Scope: "global", MaxConcurrent: 1}},
			})
			slot, err := m.flowControl.Acquire(t.Context(), flowcontrol.Identity{Stage: flowcontrol.Request}, 0)
			if err != nil {
				t.Fatal(err)
			}
			defer slot.Release()

			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			done := make(chan error, 1)
			go func() {
				_, execErr := m.ExecuteCount(ctx, []string{e.Identifier()}, executor.Request{Model: "flow-model"}, executor.Options{})
				done <- execErr
			}()
			waitFlow(t, m, func(s flowcontrol.Snapshot) bool { return s.Waiting == 1 })
			queued := m.LiveRequestsSnapshot(10)
			if queued.Queued != 1 || queued.Total != 1 || len(queued.Requests) != 1 || queued.ActiveAccounts != 0 || len(queued.Accounts) != 0 || e.calls.Load() != 0 {
				t.Fatalf("unexpected queue snapshot: %+v", queued)
			}
			before := queued.Requests[0]
			if before.Stage != "queued" || before.Attempts != 0 || before.AccountRef != "" || before.ID == "" || before.Operation != "count" || before.Model != "flow-model" {
				t.Fatalf("unexpected queued request: %+v", before)
			}
			// V1/V2 acquire the request permit before the existing v8 scope begins.
			v8 := m.InFlightSnapshot()
			if version < 3 && v8.InFlight != 0 || version == 3 && v8.InFlight != 1 {
				t.Fatalf("changed v8 in-flight accounting for v%d: %+v", version, v8)
			}
			slot.Release()
			running := awaitLiveExecution(t, m, func(s LiveRequestsSnapshot) bool { return e.calls.Load() == 1 && s.Total == 1 && s.ActiveAccounts == 1 })
			request := running.Requests[0]
			if request.ID != before.ID || !request.StartedAt.Equal(before.StartedAt) || request.Stage != "waiting" || request.Attempts != 1 || request.Operation != "count" || request.AccountRef != FlowAccountReference(a) || running.Queued != 0 {
				t.Fatalf("lost request identity or attributed the wrong account: %+v", running)
			}
			close(e.finish)
			if err := <-done; err != nil {
				t.Fatal(err)
			}
			assertLiveExecutionFinished(t, m)
		})
	}
}

func TestLiveRequestsCanceledQueueReleasesObservation(t *testing.T) {
	for _, version := range []int{2, 3} {
		t.Run(fmt.Sprintf("v%d", version), func(t *testing.T) {
			m, e, _ := flowFixture(t, flowcontrol.Config{Enabled: true, Version: version,
				Queue: flowcontrol.QueueConfig{MaxWaiting: 2, MaxWaitMS: 10000},
				Rules: []flowcontrol.Rule{{ID: "one", Stage: "request", Scope: "global", MaxConcurrent: 1}},
			})
			slot, err := m.flowControl.Acquire(t.Context(), flowcontrol.Identity{Stage: flowcontrol.Request}, 0)
			if err != nil {
				t.Fatal(err)
			}
			defer slot.Release()
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			done := make(chan error, 1)
			go func() {
				_, err := m.Execute(ctx, []string{e.Identifier()}, executor.Request{Model: "flow-model"}, executor.Options{})
				done <- err
			}()
			waitFlow(t, m, func(s flowcontrol.Snapshot) bool { return s.Waiting == 1 })
			if s := m.LiveRequestsSnapshot(10); s.Queued != 1 || s.Total != 1 {
				t.Fatalf("missing queued execution: %+v", s)
			}
			cancel()
			if err := <-done; !errors.Is(err, context.Canceled) {
				t.Fatalf("unexpected cancellation: %v", err)
			}
			if e.calls.Load() != 0 {
				t.Fatal("canceled queue reached executor")
			}
			assertLiveExecutionFinished(t, m)
		})
	}
}

func TestLiveRequestsFailoverCountsOneOperation(t *testing.T) {
	e := newInFlightFailThenBlockExecutor("live-retry")
	release := func() { e.releaseOnce.Do(func() { close(e.release) }) }
	defer release()
	m := NewManager(nil, &FillFirstSelector{}, nil)
	t.Cleanup(m.CloseFlowControl)
	m.RegisterExecutor(e)
	const model = "live-test"
	for _, suffix := range []string{"-a", "-b"} {
		registerInFlightAuth(t, m, t.Name()+suffix, e.Identifier(), model)
	}
	done := make(chan error, 1)
	go func() {
		_, err := m.Execute(t.Context(), []string{e.Identifier()}, executor.Request{Model: model}, executor.Options{})
		done <- err
	}()
	s := awaitLiveExecution(t, m, func(s LiveRequestsSnapshot) bool {
		return e.calls.Load() == 2 && len(s.Requests) == 1 && s.Requests[0].Attempts == 2
	})
	r := s.Requests[0]
	if s.Total != 1 || s.ActiveAccounts != 1 || len(s.Accounts) != 1 || r.Stage != "waiting" || r.Operation != "execute" || !r.AccountChanged || r.ModelChanged || r.Model != model || r.UpstreamModel != model || r.AccountRef != s.Accounts[0].AccountRef || s.Accounts[0].Active != 1 {
		t.Fatalf("incorrect failover attribution: %+v", s)
	}
	release()
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	assertLiveExecutionFinished(t, m)
}

func TestLiveRequestsBootstrapRefreshAndStreamLifetime(t *testing.T) {
	const provider = "codex"
	const model = "live-stream"
	m := NewManager(nil, nil, nil)
	t.Cleanup(m.CloseFlowControl)
	m.SetRetryConfig(0, 0, 0)
	a := registerIssue8873Auth(t, m, provider, model, "initial-fixture")
	refreshing := make(chan LiveRequestsSnapshot, 1)
	chunks := make(chan executor.StreamChunk, 1)
	chunks <- executor.StreamChunk{Payload: []byte("first")}
	defer close(chunks)
	m.RegisterExecutor(&issue8873Executor{
		provider: provider,
		refreshFn: func(_ context.Context, a *Auth) (*Auth, error) {
			refreshing <- m.LiveRequestsSnapshot(10)
			updated := a.Clone()
			updated.Metadata["access_token"] = "refreshed-fixture"
			return updated, nil
		},
		streamFn: func(_ context.Context, _ *Auth, _ executor.Request, _ executor.Options, call int32) (*executor.StreamResult, error) {
			if call == 1 {
				failed := make(chan executor.StreamChunk, 1)
				failed <- executor.StreamChunk{Err: &Error{HTTPStatus: http.StatusUnauthorized, Code: "unauthorized", Message: "token expired"}}
				close(failed)
				return &executor.StreamResult{Chunks: failed}, nil
			}
			return &executor.StreamResult{Chunks: chunks}, nil
		},
	})
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	result, err := m.ExecuteStream(ctx, []string{provider}, executor.Request{Model: model}, executor.Options{Stream: true})
	if err != nil {
		t.Fatal(err)
	}
	select {
	case s := <-refreshing:
		if s.Total != 1 || s.Retrying != 1 || s.ActiveAccounts != 0 || len(s.Requests) != 1 || s.Requests[0].Attempts != 1 || s.Requests[0].AccountRef != "" {
			t.Fatalf("abandoned attempt remained assigned during refresh: %+v", s)
		}
	default:
		t.Fatal("bootstrap failure did not cause refresh")
	}
	if first, ok := <-result.Chunks; !ok || string(first.Payload) != "first" {
		t.Fatal("unexpected stream delivery")
	}
	s := awaitLiveExecution(t, m, func(s LiveRequestsSnapshot) bool {
		return s.Streaming == 1 && len(s.Requests) == 1 && s.Requests[0].Bytes == 5
	})
	r := s.Requests[0]
	if s.Total != 1 || s.ActiveAccounts != 1 || r.Attempts != 2 || r.Operation != "stream" || r.AccountRef != FlowAccountReference(a) || r.AccountChanged || r.FirstByteMS == nil || r.LastActivityMS == nil {
		t.Fatalf("invalid refreshed stream snapshot: %+v", s)
	}
	cancel()
	assertLiveExecutionFinished(t, m)
}

func TestLiveRequestsModelPoolRetryKeepsPublicModel(t *testing.T) {
	const provider = "openai-compatible-live"
	m := NewManager(nil, nil, nil)
	t.Cleanup(m.CloseFlowControl)
	e := newInFlightFailThenBlockExecutor(provider)
	release := func() { e.releaseOnce.Do(func() { close(e.release) }) }
	defer release()
	m.RegisterExecutor(e)
	m.SetConfig(&config.Config{OpenAICompatibility: []config.OpenAICompatibility{{
		Name: "live", Models: []config.OpenAICompatibilityModel{{Name: "first", Alias: "public"}, {Name: "second", Alias: "public"}},
	}}})
	a := &Auth{ID: t.Name(), Provider: provider, Attributes: map[string]string{
		AttributeSource: "config:live[0]", "compat_name": "live", "provider_key": provider,
	}}
	registerRouteFixture(t, m, a, "public")
	done := make(chan error, 1)
	go func() {
		_, err := m.Execute(t.Context(), []string{provider}, executor.Request{Model: "public"}, executor.Options{})
		done <- err
	}()
	s := awaitLiveExecution(t, m, func(s LiveRequestsSnapshot) bool {
		return e.calls.Load() == 2 && len(s.Requests) == 1 && s.Requests[0].Attempts == 2
	})
	r := s.Requests[0]
	if s.Total != 1 || r.Model != "public" || r.UpstreamModel != "second" || !r.ModelChanged || r.AccountChanged || r.AccountRef != FlowAccountReference(a) {
		t.Fatalf("unexpected model pool retry: %+v", s)
	}
	release()
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	assertLiveExecutionFinished(t, m)
}

func TestLiveRequestsHedgedRetryCountsDispatchesOnce(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	release := make(chan struct{})
	var calls atomic.Int32
	id := t.Name()
	e := &hedgedRetryTestExecutor{
		behaviors: map[string][]hedgedRetryBehavior{id: {{kind: "retry"}, {kind: "success"}, {kind: "success"}}},
		hedgeMode: retryWithoutPenaltyHedgeModeQuality, maxRetries: 2,
		onExecute: func(string) {
			if calls.Add(1) > 1 {
				select {
				case <-release:
				case <-ctx.Done():
				}
			}
		},
	}
	m, _ := newHedgedRetryTestManager(t, e, id)
	t.Cleanup(m.CloseFlowControl)
	m.SetRetryConfig(0, 0, 0)
	done := make(chan error, 1)
	go func() {
		_, err := m.Execute(ctx, []string{"codex"}, executor.Request{Model: "gpt-5.5"}, executor.Options{})
		done <- err
	}()
	s := awaitLiveExecution(t, m, func(s LiveRequestsSnapshot) bool {
		return calls.Load() == 3 && len(s.Requests) == 1 && s.Requests[0].Attempts == 3
	})
	if s.Total != 1 || s.ActiveAccounts != 1 || len(s.Accounts) != 1 || s.Requests[0].Stage != "waiting" {
		t.Fatalf("hedge created duplicate operations: %+v", s)
	}
	close(release)
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	assertLiveExecutionFinished(t, m)
}

type liveResultObserver struct {
	NoopHook
	manager *Manager
	results chan LiveRequestsSnapshot
}

func (h *liveResultObserver) OnResult(_ context.Context, result Result) {
	if result.Success {
		h.results <- h.manager.LiveRequestsSnapshot(10)
	}
}

func TestLiveRequestsSuccessReleasesBeforeBookkeeping(t *testing.T) {
	h := &liveResultObserver{results: make(chan LiveRequestsSnapshot, 2)}
	m := NewManager(nil, nil, h)
	h.manager = m
	t.Cleanup(m.CloseFlowControl)
	e := &flowFixtureExecutor{finish: make(chan struct{})}
	close(e.finish)
	m.RegisterExecutor(e)
	registerInFlightAuth(t, m, t.Name(), e.Identifier(), "live-model")
	for _, call := range []func(context.Context, []string, executor.Request, executor.Options) (executor.Response, error){m.Execute, m.ExecuteCount} {
		_, err := call(t.Context(), []string{e.Identifier()}, executor.Request{Model: "live-model"}, executor.Options{})
		if err != nil {
			t.Fatal(err)
		}
		select {
		case s := <-h.results:
			if s.Total != 1 || s.ActiveAccounts != 0 || len(s.Accounts) != 0 || s.Retrying != 0 || s.Requests[0].Attempts != 1 {
				t.Fatalf("successful executor still active or marked retrying: %+v", s)
			}
		default:
			t.Fatal("missing successful result")
		}
		assertLiveExecutionFinished(t, m)
	}
}

func TestLiveRequestsStreamSourceEndsBeforeFinalDelivery(t *testing.T) {
	m := NewManager(nil, nil, nil)
	t.Cleanup(m.CloseFlowControl)
	e := &inFlightStreamExecutor{id: "live-source", chunks: make(chan executor.StreamChunk, 1)}
	e.chunks <- executor.StreamChunk{Payload: []byte("final")}
	close(e.chunks)
	m.RegisterExecutor(e)
	registerInFlightAuth(t, m, t.Name(), e.Identifier(), "live-stream")
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	result, err := m.ExecuteStream(ctx, []string{e.Identifier()}, executor.Request{Model: "live-stream"}, executor.Options{Stream: true})
	if err != nil {
		t.Fatal(err)
	}
	// The Manager still holds the last payload until the consumer receives it.
	s := awaitLiveExecution(t, m, func(s LiveRequestsSnapshot) bool { return s.Total == 1 && s.ActiveAccounts == 0 })
	if s.Retrying != 0 || len(s.Accounts) != 0 || len(s.Requests) != 1 || s.Requests[0].Attempts != 1 || s.Requests[0].Bytes != 0 {
		t.Fatalf("unexpected stream state after source closed: %+v", s)
	}
	if chunk, ok := <-result.Chunks; !ok || string(chunk.Payload) != "final" {
		t.Fatal("final payload not delivered")
	}
	if _, ok := <-result.Chunks; ok {
		t.Fatal("unexpected extra payload")
	}
	assertLiveExecutionFinished(t, m)
}
