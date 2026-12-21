package pluginhost

import (
	"context"
	"encoding/json"
	"net/http"
	"testing"

	"github.com/MoeForge/moego/ojson"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/auth/copilot"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	coreauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginabi"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginapi"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/translator"
)

func TestCopilotPhaseUsesSelectedExecutorForCodexTools(t *testing.T) {
	const tools = `{"tools":[{"type":"function","name":"exec_command","parameters":{"type":"object","properties":{"yield_time_ms":{"type":"number"}}}},{"type":"function","name":"collaboration-wait_agent","parameters":{"type":"object","properties":{"timeout_ms":{"type":"number"}}}}]}`
	for _, tc := range []struct {
		name, model, override, wantBase, wantFlat string
		mapping, skipOverride, explicit           bool
	}{
		{name: "old plugin GPT", model: "gpt-5.4", wantBase: "number", wantFlat: "number"},
		{name: "old plugin MAI", model: "mai-code-2", wantBase: "integer", wantFlat: "number"},
		{name: "Grok with alias", model: "grok-4.7", mapping: true, wantBase: "integer", wantFlat: "integer"},
		{name: "condition did not match", model: "grok-4.7", mapping: true, override: "gpt-5.4", skipOverride: true, wantBase: "integer", wantFlat: "integer"},
		{name: "rewrite to GPT", model: "grok-4.7", mapping: true, override: "gpt-5.4", wantBase: "number", wantFlat: "number"},
		{name: "explicit type wins", model: "grok-4.7", mapping: true, override: "grok-4.7", explicit: true, wantBase: "integer", wantFlat: "number"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := New()
			instance := &hostCallbackInstance{}
			proto := translator.FormatOpenAIResponse.String()
			selector := config.PayloadModelRule{Name: copilot.ModelPrefix + tc.model, AuthKind: "oauth"}
			cfg := &config.Config{Payload: config.PayloadConfig{Override: []config.PayloadRule{{
				Models: []config.PayloadModelRule{selector}, Params: map[string]any{"max_output_tokens": 128},
			}}}}
			cfg.Client.Codex.ExtraUserAgents = []string{"phase-test"}
			if tc.override != "" {
				if tc.skipOverride {
					selector.Exist = []string{"condition_not_present"}
				}
				params := map[string]any{"model": tc.override}
				if tc.explicit {
					params["tools.1.parameters.properties.timeout_ms.type"] = "number"
				}
				cfg.Payload.Override = append(cfg.Payload.Override, config.PayloadRule{Models: []config.PayloadModelRule{selector}, Params: params})
			}
			binding := copilotPhaseBinding{
				cfg: cfg, auth: &coreauth.Auth{Provider: copilot.Provider, Attributes: map[string]string{coreauth.AttributeAuthKind: coreauth.AuthKindOAuth}},
				selected: tc.model, requested: "alias", source: proto, path: "/v1/responses",
				headers: http.Header{"User-Agent": {"phase-test/1"}},
			}
			id, closeCB := h.callbackContexts.open(context.WithValue(t.Context(), copilotPhaseKey{}, binding), copilot.Provider, instance)
			defer closeCB()
			req := pluginapi.CopilotPhaseRequest{HostCallbackID: id, Model: tc.model, Protocol: proto, SourceProtocol: proto, Payload: []byte(tools)}
			if tc.mapping {
				req.GrokToolNames = map[string]string{"collaboration-wait_agent": "collaboration__wait_agent"}
			}
			raw, err := json.Marshal(req)
			if err != nil {
				t.Fatal(err)
			}
			out, err := h.callCopilotPhase(withHostCallbackIdentity(t.Context(), copilot.Provider, instance), raw)
			if err != nil {
				t.Fatal(err)
			}
			var env pluginabi.Envelope
			if err := json.Unmarshal(out, &env); err != nil {
				t.Fatal(err)
			}
			var result pluginapi.CopilotPhaseResponse
			if err := json.Unmarshal(env.Result, &result); err != nil {
				t.Fatal(err)
			}
			for path, want := range map[string]string{
				"tools.0.parameters.properties.yield_time_ms.type": tc.wantBase,
				"tools.1.parameters.properties.timeout_ms.type":    tc.wantFlat,
			} {
				if got := ojson.GetBytes(result.Payload, path).String(); got != want {
					t.Errorf("%s=%q want %q", path, got, want)
				}
			}
			if ojson.GetBytes(result.Payload, "max_output_tokens").Int() != 128 {
				t.Error("source model and auth-kind rule did not apply")
			}
		})
	}
}
