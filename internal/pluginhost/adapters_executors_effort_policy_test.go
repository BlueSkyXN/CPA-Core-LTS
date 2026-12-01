package pluginhost

import (
	"context"
	"testing"

	"github.com/MoeForge/moego/ojson"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/registry"
	coreexecutor "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginapi"
	sdktranslator "github.com/router-for-me/CLIProxyAPI/v8/sdk/translator"
)

type effortPolicyCatalog struct{}

func (effortPolicyCatalog) models() []pluginapi.ModelInfo {
	return []pluginapi.ModelInfo{{
		ID: "glm-5.3", Type: "chat", SupportedGenerationMethods: []string{"chat"},
		Thinking: &pluginapi.ThinkingSupport{Levels: []string{"low", "medium", "high", "max"}},
	}}
}

func (c effortPolicyCatalog) RegisterModels(context.Context, pluginapi.ModelRegistrationRequest) (pluginapi.ModelRegistrationResponse, error) {
	return pluginapi.ModelRegistrationResponse{Provider: "plugin-provider", Models: c.models()}, nil
}

func (c effortPolicyCatalog) StaticModels(context.Context, pluginapi.StaticModelRequest) (pluginapi.ModelResponse, error) {
	return pluginapi.ModelResponse{Provider: "plugin-provider", Models: c.models()}, nil
}

func (c effortPolicyCatalog) ModelsForAuth(context.Context, pluginapi.AuthModelRequest) (pluginapi.ModelResponse, error) {
	return pluginapi.ModelResponse{Provider: "plugin-provider", Models: c.models()}, nil
}

// The LTS reasoning-effort policy rebuilds the provider document. Upstream's
// envelope write-back keys off document identity, so an effort-controlled
// request must still reach the plugin as the top-level body.
func TestPrepareExecutorCallEffortPolicyKeepsTopLevelBody(t *testing.T) {
	cfg := &config.Config{
		ReasoningEffort: []config.ReasoningEffortRule{{Models: []string{"glm-*"}, Mode: "default", Effort: "max"}},
		Payload: config.PayloadConfig{
			Override: []config.PayloadRule{{Models: []config.PayloadModelRule{{Name: "glm-*"}}, Params: map[string]any{"reasoning.effort": "low", "reasoning_effort": "low"}}},
			Filter:   []config.PayloadFilterRule{{Models: []config.PayloadModelRule{{Name: "glm-*"}}, Params: []string{"output_config.effort"}}},
		},
	}
	host := New()
	host.runtimeConfig = cfg
	host.RegisterPluginForTest("effort-policy-plugin", pluginapi.Plugin{Capabilities: pluginapi.Capabilities{
		ModelRegistrar: effortPolicyCatalog{}, Executor: &fakeExecutor{identifier: "effort"},
	}})
	host.RegisterModels(context.Background(), registry.GetGlobalRegistry())
	adapter := newCurrentExecutorAdapterForTest(host, "effort-policy-plugin", &fakeExecutor{identifier: "effort"},
		[]sdktranslator.Format{sdktranslator.FormatClaude}, []sdktranslator.Format{sdktranslator.FormatClaude})
	adapter.provider = "plugin-provider"

	for _, tc := range []struct {
		name, requested string
		want            string
	}{
		{name: "default applies the configured effort", want: "max"},
		{name: "client intent wins over default", requested: "high", want: "high"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			body := []byte(`{"max_tokens":32000,"thinking":{"type":"adaptive"},"messages":[{"role":"user","content":"hello"}],"model":"glm-5.3","stream":false}`)
			if tc.requested != "" {
				body, _ = ojson.SetBytes(body, "output_config.effort", tc.requested)
			}
			prepared, err := adapter.prepareExecutorCall(context.Background(),
				coreexecutor.Request{Model: "glm-5.3", Payload: body},
				coreexecutor.Options{SourceFormat: sdktranslator.FormatClaude, OriginalRequest: body})
			if err != nil {
				t.Fatal(err)
			}
			wire := prepared.req.Payload
			if ojson.GetBytes(wire, "request").Exists() {
				t.Fatalf("effort policy nested the provider body under request: %s", wire)
			}
			if got := ojson.GetBytes(wire, "output_config.effort").String(); got != tc.want {
				t.Fatalf("provider effort = %q, want %q: %s", got, tc.want, wire)
			}
			if ojson.GetBytes(wire, "reasoning_effort").Exists() || ojson.GetBytes(wire, "reasoning.effort").Exists() {
				t.Fatalf("foreign effort fields survived the policy: %s", wire)
			}
		})
	}
}

func TestPrepareExecutorCallPreservesWrappedGeminiOutsideHome(t *testing.T) {
	adapter := newCurrentExecutorAdapterForTest(New(), "gemini-plugin", &fakeExecutor{identifier: "gemini"}, []sdktranslator.Format{sdktranslator.FormatGemini}, []sdktranslator.Format{sdktranslator.FormatGemini})
	body := []byte(`{"request":{"contents":[{"role":"user","parts":[{"text":"hello"}]}]}}`)
	prepared, err := adapter.prepareExecutorCall(t.Context(), coreexecutor.Request{Model: "fixture", Payload: body}, coreexecutor.Options{SourceFormat: sdktranslator.FormatGemini, OriginalRequest: body})
	if err != nil {
		t.Fatal(err)
	}
	if ojson.GetBytesNoCopy(prepared.req.Payload, "request.contents.0.parts.0.text").String() != "hello" || ojson.GetBytesNoCopy(prepared.req.Payload, "request.request").Exists() {
		t.Fatalf("plugin payload: %s", prepared.req.Payload)
	}
}
