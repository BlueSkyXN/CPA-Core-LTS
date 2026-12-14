package pluginhost

import (
	"context"
	"encoding/json"
	"errors"
	"path/filepath"
	"strings"
	"testing"

	"github.com/router-for-me/CLIProxyAPI/v8/internal/auth/copilot"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/kvstore"
	coreauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	coreexecutor "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginabi"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginapi"
	sdktranslator "github.com/router-for-me/CLIProxyAPI/v8/sdk/translator"
)

type fakeCopilotContinuationResolver struct {
	fn func(context.Context, pluginapi.CopilotContinuationRequest) (pluginapi.CopilotContinuationResponse, error)
}

func (f fakeCopilotContinuationResolver) CopilotContinuationOwner(ctx context.Context, req pluginapi.CopilotContinuationRequest) (pluginapi.CopilotContinuationResponse, error) {
	return f.fn(ctx, req)
}

func TestHostCallCopilotKVSecurityAndOperations(t *testing.T) {
	host := New()
	host.runtimeConfig = &config.Config{}
	host.runtimeConfig.Home.Enabled = true

	// Enable local bbolt too, to verify callCopilotKV NEVER falls back to local bbolt.
	localDB := filepath.Join(t.TempDir(), "local.db")
	if errCfg := kvstore.ConfigureLocal(true, localDB); errCfg != nil {
		t.Fatalf("ConfigureLocal: %v", errCfg)
	}
	t.Cleanup(func() { _ = kvstore.ShutdownLocal() })

	homeBolt, errOpen := kvstore.OpenBoltStore(filepath.Join(t.TempDir(), "home.db"))
	if errOpen != nil {
		t.Fatalf("OpenBoltStore: %v", errOpen)
	}
	t.Cleanup(func() { _ = homeBolt.Close() })

	var homeActive bool
	var homeErr error
	prevHome := kvstore.RegisterHomeProvider(func() (kvstore.KVClient, bool, error) {
		if !homeActive {
			return nil, false, nil
		}
		if homeErr != nil {
			return nil, true, homeErr
		}
		return homeBolt, true, nil
	})
	t.Cleanup(func() { kvstore.RegisterHomeProvider(prevHome) })

	instance := &hostCallbackInstance{}
	callCtx := withHostCallbackIdentity(context.Background(), copilot.Provider, instance)

	// 1. Non-Home callback context (without copilotHomeKVKey) must be rejected.
	nonHomeID, closeNonHome := host.callbackContexts.open(context.Background(), copilot.Provider, instance)
	t.Cleanup(closeNonHome)
	rawReq, _ := json.Marshal(pluginapi.CopilotKVRequest{
		HostCallbackID: nonHomeID,
		Op:             pluginapi.CopilotKVOpGet,
		Key:            "copilot:fusion:v1:plan:abc",
	})
	if _, err := host.callFromPlugin(callCtx, pluginabi.MethodHostCopilotKV, rawReq); err == nil {
		t.Fatal("expected non-Home callback context to be rejected")
	}

	// 2. Bind via bindCopilotExecution with EMPTY payload rules -> copilotHomeKVKey must still be attached!
	adapter := newCurrentExecutorAdapterForTest(host, copilot.Provider, &fakeExecutor{identifier: copilot.Provider},
		[]sdktranslator.Format{sdktranslator.FormatOpenAI}, []sdktranslator.Format{sdktranslator.FormatOpenAI})
	adapter.provider = copilot.Provider
	adapter.homeAuthProvider = copilot.Provider
	adapter.copilotV1 = fakeCopilotContinuationResolver{fn: func(context.Context, pluginapi.CopilotContinuationRequest) (pluginapi.CopilotContinuationResponse, error) {
		return pluginapi.CopilotContinuationResponse{}, nil
	}}
	auth := &coreauth.Auth{
		ID:                "copilot-home-1",
		Provider:          copilot.Provider,
		Status:            coreauth.StatusActive,
		RegistrationEpoch: 7,
		CredentialVersion: 3,
		Metadata:          map[string]any{"base_url": "https://api.githubcopilot.com", "access_token": "tok"},
	}
	execReq := pluginapi.ExecutorRequest{Model: copilot.FusionHighModel}
	boundCtx := adapter.bindCopilotExecution(context.Background(), auth, preparedExecutorCall{copilotEngine: true}, &execReq)
	if execReq.Copilot == nil || !execReq.Copilot.Home || execReq.Copilot.RegistrationEpoch != 7 || execReq.Copilot.CredentialVersion != 3 {
		t.Fatalf("unexpected CopilotExecutionContext: %+v", execReq.Copilot)
	}
	if execReq.Copilot.PhasePolicy {
		t.Fatalf("expected PhasePolicy=false when cfg.Payload is empty")
	}

	homeCallbackID, closeHomeCB := host.callbackContexts.open(boundCtx, copilot.Provider, instance)
	t.Cleanup(closeHomeCB)

	invokeKV := func(ctx context.Context, req pluginapi.CopilotKVRequest) (pluginapi.CopilotKVResponse, error) {
		raw, _ := json.Marshal(req)
		out, err := host.callFromPlugin(ctx, pluginabi.MethodHostCopilotKV, raw)
		if err != nil {
			return pluginapi.CopilotKVResponse{}, err
		}
		var env pluginabi.Envelope
		if err := json.Unmarshal(out, &env); err != nil {
			t.Fatalf("unmarshal envelope: %v", err)
		}
		if !env.OK {
			return pluginapi.CopilotKVResponse{}, env.Error
		}
		var resp pluginapi.CopilotKVResponse
		if err := json.Unmarshal(env.Result, &resp); err != nil {
			t.Fatalf("unmarshal kv response: %v", err)
		}
		return resp, nil
	}

	// 3. Other plugin cannot hijack copilot's callback ID.
	otherCtx := withHostCallbackIdentity(context.Background(), "other-plugin", &hostCallbackInstance{})
	if _, err := invokeKV(otherCtx, pluginapi.CopilotKVRequest{
		HostCallbackID: homeCallbackID,
		Op:             pluginapi.CopilotKVOpGet,
		Key:            "copilot:fusion:v1:plan:abc",
	}); err == nil {
		t.Fatal("expected cross-plugin callback hijack to fail")
	}

	// 4. Key prefix and TTL validation.
	for _, badKey := range []string{"", "antigravity:key", "copilot:fusion:v1:", "copilot:fusion:v1:has space", "copilot:fusion:v1:" + strings.Repeat("a", 300)} {
		if _, err := invokeKV(callCtx, pluginapi.CopilotKVRequest{
			HostCallbackID: homeCallbackID,
			Op:             pluginapi.CopilotKVOpGet,
			Key:            badKey,
		}); err == nil {
			t.Fatalf("expected invalid key %q to fail", badKey)
		}
	}
	if _, err := invokeKV(callCtx, pluginapi.CopilotKVRequest{
		HostCallbackID: homeCallbackID,
		Op:             pluginapi.CopilotKVOpSet,
		Key:            "copilot:fusion:v1:plan:ttl",
		Value:          []byte(`{}`),
		PXMs:           0,
	}); err == nil {
		t.Fatal("expected zero TTL set to fail")
	}

	// 5. Inactive Home KV returns Unavailable=true and NEVER falls back to local bbolt.
	homeActive = false
	resp, err := invokeKV(callCtx, pluginapi.CopilotKVRequest{
		HostCallbackID: homeCallbackID,
		Op:             pluginapi.CopilotKVOpGet,
		Key:            "copilot:fusion:v1:plan:abc",
	})
	if err != nil || !resp.Unavailable || resp.Active {
		t.Fatalf("inactive Home KV got (%+v, %v), want Active=false Unavailable=true", resp, err)
	}

	// 6. Active Home KV returning error reports Unavailable=true.
	homeActive = true
	homeErr = errors.New("redis down")
	resp, err = invokeKV(callCtx, pluginapi.CopilotKVRequest{
		HostCallbackID: homeCallbackID,
		Op:             pluginapi.CopilotKVOpGet,
		Key:            "copilot:fusion:v1:plan:abc",
	})
	if err != nil || !resp.Unavailable {
		t.Fatalf("errored Home KV got (%+v, %v), want Unavailable=true", resp, err)
	}

	// 7. Healthy Home KV: Set NX, Get, CAS success & CAS conflict.
	homeErr = nil
	const key = "copilot:fusion:v1:plan:test-1"
	setResp, err := invokeKV(callCtx, pluginapi.CopilotKVRequest{
		HostCallbackID: homeCallbackID,
		Op:             pluginapi.CopilotKVOpSet,
		Key:            key,
		Value:          []byte(`{"step":1}`),
		NX:             true,
		PXMs:           60000,
	})
	if err != nil || !setResp.Active || setResp.Unavailable || !setResp.OK {
		t.Fatalf("Set NX failed: (%+v, %v)", setResp, err)
	}
	setDup, err := invokeKV(callCtx, pluginapi.CopilotKVRequest{
		HostCallbackID: homeCallbackID,
		Op:             pluginapi.CopilotKVOpSet,
		Key:            key,
		Value:          []byte(`{"step":2}`),
		NX:             true,
		PXMs:           60000,
	})
	if err != nil || setDup.OK {
		t.Fatalf("duplicate Set NX should return OK=false: (%+v, %v)", setDup, err)
	}
	getResp, err := invokeKV(callCtx, pluginapi.CopilotKVRequest{
		HostCallbackID: homeCallbackID,
		Op:             pluginapi.CopilotKVOpGet,
		Key:            key,
	})
	if err != nil || !getResp.Found || string(getResp.Value) != `{"step":1}` {
		t.Fatalf("Get mismatch: (%+v, %v)", getResp, err)
	}
	casConflict, err := invokeKV(callCtx, pluginapi.CopilotKVRequest{
		HostCallbackID: homeCallbackID,
		Op:             pluginapi.CopilotKVOpCAS,
		Key:            key,
		Expected:       []byte(`{"step":999}`),
		ExpectedExists: true,
		Value:          []byte(`{"step":2}`),
		TTLMs:          60000,
	})
	if err != nil || casConflict.OK {
		t.Fatalf("CAS with stale expected should return OK=false: (%+v, %v)", casConflict, err)
	}
	casOK, err := invokeKV(callCtx, pluginapi.CopilotKVRequest{
		HostCallbackID: homeCallbackID,
		Op:             pluginapi.CopilotKVOpCAS,
		Key:            key,
		Expected:       []byte(`{"step":1}`),
		ExpectedExists: true,
		Value:          []byte(`{"step":2}`),
		TTLMs:          60000,
	})
	if err != nil || !casOK.OK {
		t.Fatalf("CAS with matching expected should succeed: (%+v, %v)", casOK, err)
	}
	// Verify local bbolt was NOT written.
	homeActive = false
	localClient, _, _ := kvstore.CurrentKVClient()
	if _, foundLocal, _ := localClient.KVGet(context.Background(), key); foundLocal {
		t.Fatal("Copilot Home KV unexpectedly wrote to local bbolt")
	}
}

func TestCopilotAdapterContinuationAuthHomePropagatesErrorsAndBindsContext(t *testing.T) {
	host := New()
	host.runtimeConfig = &config.Config{}
	host.runtimeConfig.Home.Enabled = true

	var capturedReq pluginapi.CopilotContinuationRequest
	var capturedHomeKVAllowed bool
	wantErr := pluginabi.NewError(pluginabi.ErrorCodeRequestStop, "Copilot: continuation state is temporarily unavailable", 503)

	adapter := newCurrentExecutorAdapterForTest(host, copilot.Provider, &fakeExecutor{identifier: copilot.Provider},
		[]sdktranslator.Format{sdktranslator.FormatOpenAI}, []sdktranslator.Format{sdktranslator.FormatOpenAI})
	adapter.provider = copilot.Provider
	adapter.copilotV1 = fakeCopilotContinuationResolver{fn: func(ctx context.Context, req pluginapi.CopilotContinuationRequest) (pluginapi.CopilotContinuationResponse, error) {
		capturedReq = req
		capturedHomeKVAllowed, _ = ctx.Value(copilotHomeKVKey{}).(bool)
		return pluginapi.CopilotContinuationResponse{}, wantErr
	}}

	req := coreexecutor.Request{
		Model:   copilot.FusionHighModel,
		Payload: []byte(`{"messages":[{"role":"user","content":"hi"},{"role":"tool","tool_call_id":"call_1","content":"ok"}]}`),
	}
	opts := coreexecutor.Options{
		SourceFormat: sdktranslator.FormatOpenAI,
		Metadata: map[string]any{
			coreexecutor.CallerScopeMetadataKey: "caller-1",
		},
	}
	owner, err := adapter.ContinuationAuth(context.Background(), req, opts)
	if owner != "" || err == nil || !errors.Is(err, wantErr) {
		t.Fatalf("ContinuationAuth = (%q, %v), want empty owner and %v", owner, err, wantErr)
	}
	if !capturedReq.Home || !capturedHomeKVAllowed {
		t.Fatalf("expected Home=true and copilotHomeKVKey bound, got req.Home=%v bound=%v", capturedReq.Home, capturedHomeKVAllowed)
	}

	// Non-Home mode keeps Home=false and suppresses non-Home resolver errors cleanly.
	host.runtimeConfig.Home.Enabled = false
	capturedReq = pluginapi.CopilotContinuationRequest{}
	capturedHomeKVAllowed = false
	owner, err = adapter.ContinuationAuth(context.Background(), req, opts)
	if owner != "" || err != nil {
		t.Fatalf("non-Home ContinuationAuth = (%q, %v), want (\"\", nil)", owner, err)
	}
	if capturedReq.Home || capturedHomeKVAllowed {
		t.Fatalf("non-Home should not set Home or copilotHomeKVKey: req.Home=%v bound=%v", capturedReq.Home, capturedHomeKVAllowed)
	}
}
