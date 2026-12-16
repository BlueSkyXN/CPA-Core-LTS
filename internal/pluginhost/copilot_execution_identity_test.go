package pluginhost

import (
	"context"
	"testing"

	coreexecutor "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginapi"
	sdktranslator "github.com/router-for-me/CLIProxyAPI/v8/sdk/translator"
)

func TestCopilotEngineIdentity(t *testing.T) {
	for _, tc := range []struct {
		file, provider string
		v1, want       bool
	}{
		{"cpa-provider-copilot.so", "copilot", true, true},
		{"copilot.dylib", "copilot", true, true},
		{"cpa-provider-copilot-v0.3.3.so", "copilot", true, true},
		{"copilot-v0.3.3-rc.1.dll", "copilot", true, true},
		{"cpa-provider-copilot-vnext.so", "copilot", true, false},
		{"cpa-provider-copilot-extra.so", "copilot", true, false},
		{"copilot-other.so", "copilot", true, false},
		{"other.so", "copilot", true, false},
		{"copilot.so", "other", true, false},
		{"cpa-provider-copilot.so", "cpa-provider-copilot", true, false},
		{"cpa-provider-copilot.so", "copilot", false, false},
		{"copilot.so", "copilot", false, false},
	} {
		file, ok := pluginFileFromPath(tc.file, "")
		if !ok {
			t.Fatalf("discovery rejected %s", tc.file)
		}
		record := capabilityRecord{id: file.ID, path: file.Path, version: file.Version}
		record.plugin.Metadata.Name = "cpa-provider-copilot"
		if tc.v1 {
			record.plugin.Capabilities.CopilotExecutionV1 = fakeCopilotContinuationResolver{}
		}
		a := newExecutorAdapterRegistration(New(), record, tc.provider, &fakeExecutor{identifier: tc.provider}).adapter
		if a.hasCopilotEngine() != tc.want || a.UsageExecutorType() != "plugin:"+file.ID {
			t.Errorf("%s provider=%s v1=%t: engine=%t attribution=%s", tc.file, tc.provider, tc.v1, a.hasCopilotEngine(), a.UsageExecutorType())
		}
	}
}

func TestCopilotContinuationAfterReplacement(t *testing.T) {
	h := New()
	old := newCurrentExecutorAdapterForTest(h, "cpa-provider-copilot", &fakeExecutor{identifier: "copilot"}, nil, nil)
	old.provider = "copilot"
	old.copilotV1 = fakeCopilotContinuationResolver{fn: func(context.Context, pluginapi.CopilotContinuationRequest) (pluginapi.CopilotContinuationResponse, error) {
		return pluginapi.CopilotContinuationResponse{AuthID: "original"}, nil
	}}
	req := coreexecutor.Request{Model: "copilot/fusion-max", Payload: []byte(`{"previous_response_id":"resp_fixture","input":"follow"}`)}
	opts := coreexecutor.Options{SourceFormat: sdktranslator.FormatOpenAIResponse, Metadata: map[string]any{coreexecutor.CallerScopeMetadataKey: "caller"}}
	if owner, err := old.ContinuationAuth(t.Context(), req, opts); err != nil || owner != "original" {
		t.Fatalf("before replacement: %q, %v", owner, err)
	}
	setHostSnapshotForTest(h, true, capabilityRecord{id: old.pluginID, path: "cpa-provider-copilot-v0.3.3.so", version: "0.3.3"})
	if owner, err := old.ContinuationAuth(t.Context(), req, opts); err != nil || owner != "" {
		t.Fatalf("stale owner: %q, %v", owner, err)
	}
}
