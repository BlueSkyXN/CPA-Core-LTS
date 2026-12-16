package pluginhost

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/MoeForge/moego/ojson"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/auth/copilot"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	coreauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	coreexecutor "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
	sdktranslator "github.com/router-for-me/CLIProxyAPI/v8/sdk/translator"
)

func copilotRouteAdapterForTest(t *testing.T, routeProtocols ...sdktranslator.Format) (*Host, *executorAdapter) {
	t.Helper()
	host := New()
	host.runtimeConfig = &config.Config{}
	adapter := newCurrentExecutorAdapterForTest(host, "copilot-route-plugin", &fakeExecutor{identifier: "copilot"},
		[]sdktranslator.Format{sdktranslator.FormatOpenAI}, []sdktranslator.Format{sdktranslator.FormatOpenAI})
	adapter.provider = "copilot"
	adapter.routeProtocols = routeProtocols
	return host, adapter
}

func copilotRoutedAdapterForTest(t *testing.T) (*Host, *executorAdapter) {
	return copilotRouteAdapterForTest(t, sdktranslator.FormatOpenAI, sdktranslator.FormatClaude, sdktranslator.FormatOpenAIResponse)
}

func copilotCatalogAuthForTest(id string, models ...copilot.Model) *coreauth.Auth {
	auth := &coreauth.Auth{ID: id, Provider: "copilot", Status: coreauth.StatusActive}
	auth.CopilotCatalog = copilot.NewCatalog(models, time.Now())
	return auth
}

func TestCopilotPluginRoutePlanFollowsAccountEndpoints(t *testing.T) {
	_, adapter := copilotRoutedAdapterForTest(t)
	responses := copilotCatalogAuthForTest("account-responses", copilot.Model{ID: "gpt-5.6-sol", Endpoints: []string{copilot.Responses}})
	chat := copilotCatalogAuthForTest("account-chat", copilot.Model{ID: "gpt-5.6-sol", Endpoints: []string{copilot.Chat}})
	req := coreexecutor.Request{Model: "copilot/gpt-5.6-sol", Payload: []byte(`{"model":"gpt-5.6-sol","messages":[{"role":"user","content":"hi"}]}`)}

	plannedResponses := adapter.PlanRequestRoute(responses, req, coreexecutor.Options{})
	if format := adapter.RequestToFormat(req, plannedResponses); format != sdktranslator.FormatOpenAIResponse {
		t.Fatalf("responses account planned format = %q, want %q", format, sdktranslator.FormatOpenAIResponse)
	}
	plan, ok := copilotPluginRoutePlan(plannedResponses)
	if !ok || plan.route.Endpoint != copilot.Responses || plan.route.Info == nil || plan.route.Info.ID != "gpt-5.6-sol" {
		t.Fatalf("responses account plan = %+v", plan.route)
	}

	// A second account advertising Chat for the same model is re-planned per attempt.
	plannedChat := adapter.PlanRequestRoute(chat, req, coreexecutor.Options{})
	if format := adapter.RequestToFormat(req, plannedChat); format != sdktranslator.FormatOpenAI {
		t.Fatalf("chat account planned format = %q, want %q", format, sdktranslator.FormatOpenAI)
	}
	if plan, _ := copilotPluginRoutePlan(plannedChat); plan.route.Endpoint != copilot.Chat {
		t.Fatalf("chat account plan endpoint = %q, want %q", plan.route.Endpoint, copilot.Chat)
	}
	// Switching back to the first account restores its protocol.
	if format := adapter.RequestToFormat(req, adapter.PlanRequestRoute(responses, req, coreexecutor.Options{})); format != sdktranslator.FormatOpenAIResponse {
		t.Fatalf("switch back planned format = %q, want %q", format, sdktranslator.FormatOpenAIResponse)
	}
	// The account snapshot never reopens a route the account does not advertise.
	other := copilotCatalogAuthForTest("account-other", copilot.Model{ID: "kimi-k3", Endpoints: []string{copilot.Chat}})
	if _, planned := copilotPluginRoutePlan(adapter.PlanRequestRoute(other, coreexecutor.Request{Model: "copilot/gpt-5.6-sol"}, coreexecutor.Options{})); planned {
		t.Fatal("model missing from the account directory must stay unrouted")
	}
}

func TestCopilotPluginRoutePlanFallsBackToOfficialCatalog(t *testing.T) {
	_, adapter := copilotRoutedAdapterForTest(t)
	// LTS plugin credentials carry no upstream API token, so no account snapshot exists.
	plugin := &coreauth.Auth{ID: "plugin-account", Provider: "copilot", Status: coreauth.StatusActive, Metadata: map[string]any{"type": "copilot", "github_token": "gho_secret"}}
	for _, tc := range []struct {
		model, endpoint string
		format          sdktranslator.Format
	}{
		{"copilot/claude-sonnet-5", copilot.Messages, sdktranslator.FormatClaude},
		{"copilot/gpt-6-astra(high)", copilot.Responses, sdktranslator.FormatOpenAIResponse},
		{"copilot/gemini-4-carbon", copilot.Chat, sdktranslator.FormatOpenAI},
	} {
		opts := adapter.PlanRequestRoute(plugin, coreexecutor.Request{Model: tc.model}, coreexecutor.Options{})
		plan, ok := copilotPluginRoutePlan(opts)
		if !ok || plan.route.Endpoint != tc.endpoint || adapter.RequestToFormat(coreexecutor.Request{Model: tc.model}, opts) != tc.format {
			t.Fatalf("%s: plan ok=%v endpoint=%q format=%q, want %q %q", tc.model, ok, plan.route.Endpoint, plan.route.Format, tc.endpoint, tc.format)
		}
	}
	// A model outside the official catalog keeps the plugin's negotiated Chat format.
	opts := adapter.PlanRequestRoute(plugin, coreexecutor.Request{Model: "copilot/unknown-model"}, coreexecutor.Options{})
	if _, planned := copilotPluginRoutePlan(opts); planned {
		t.Fatal("unknown model must not receive a plan")
	}
	if format := adapter.RequestToFormat(coreexecutor.Request{Model: "copilot/unknown-model"}, opts); format != sdktranslator.FormatOpenAI {
		t.Fatalf("unknown model format = %q, want negotiated chat", format)
	}
}

func TestCopilotPluginRoutePlanRequiresPluginOptIn(t *testing.T) {
	_, adapter := copilotRouteAdapterForTest(t)
	auth := copilotCatalogAuthForTest("account", copilot.Model{ID: "gpt-5.6-sol", Endpoints: []string{copilot.Responses}})
	req := coreexecutor.Request{Model: "copilot/gpt-5.6-sol"}
	opts := adapter.PlanRequestRoute(auth, req, coreexecutor.Options{})
	if _, planned := copilotPluginRoutePlan(opts); planned {
		t.Fatal("a plugin without executor_route_protocols must never be planned")
	}
	if format := adapter.RequestToFormat(req, opts); format != sdktranslator.FormatOpenAI {
		t.Fatalf("legacy plugin format = %q, want declared chat", format)
	}
	// A planned protocol the plugin did not accept is dropped rather than forced.
	_, chatOnly := copilotRouteAdapterForTest(t, sdktranslator.FormatOpenAI)
	if _, planned := copilotPluginRoutePlan(chatOnly.PlanRequestRoute(auth, req, coreexecutor.Options{})); planned {
		t.Fatal("a route protocol outside the plugin's declared list must not be planned")
	}
}

func TestCopilotPluginRoutePlanForcesPlannedProtocol(t *testing.T) {
	_, adapter := copilotRoutedAdapterForTest(t)
	auth := copilotCatalogAuthForTest("account", copilot.Model{ID: "claude-sonnet-5", Endpoints: []string{copilot.Messages}})
	body := []byte(`{"model":"claude-sonnet-5","max_tokens":64,"messages":[{"role":"user","content":"hi"}]}`)
	// A Chat Completions client is translated into the planned Messages protocol and
	// back. The conductor hands the executor the account's canonical model ID.
	req := coreexecutor.Request{Model: "claude-sonnet-5", Payload: body}
	opts := coreexecutor.Options{SourceFormat: sdktranslator.FormatOpenAI, OriginalRequest: body}
	opts = adapter.PlanRequestRoute(auth, req, opts)
	prepared, errPrepare := adapter.prepareExecutorCall(context.Background(), req, opts)
	if errPrepare != nil {
		t.Fatalf("prepareExecutorCall: %v", errPrepare)
	}
	if prepared.inputFormat != sdktranslator.FormatClaude || prepared.outputFormat != sdktranslator.FormatClaude {
		t.Fatalf("planned formats = %q/%q, want claude/claude", prepared.inputFormat, prepared.outputFormat)
	}
	if !strings.Contains(string(prepared.req.Payload), `"messages"`) || ojson.GetBytesNoCopy(prepared.req.Payload, "model").String() != "claude-sonnet-5" {
		t.Fatalf("translated payload = %s", prepared.req.Payload)
	}
	// Without a plan the same adapter negotiates its declared Chat format.
	plain, errPlain := adapter.prepareExecutorCall(context.Background(), req, coreexecutor.Options{SourceFormat: sdktranslator.FormatOpenAI, OriginalRequest: body})
	if errPlain != nil {
		t.Fatalf("prepareExecutorCall without plan: %v", errPlain)
	}
	if plain.inputFormat != sdktranslator.FormatOpenAI || plain.outputFormat != sdktranslator.FormatOpenAI {
		t.Fatalf("negotiated formats = %q/%q, want openai/openai", plain.inputFormat, plain.outputFormat)
	}
}

func TestCopilotPluginRouteMetadataIsJSONSafe(t *testing.T) {
	_, adapter := copilotRoutedAdapterForTest(t)
	auth := copilotCatalogAuthForTest("account", copilot.Model{ID: "gpt-6-astra", Endpoints: []string{copilot.Responses}})
	body := []byte(`{"model":"gpt-6-astra","instructions":"be brief","input":"hi"}`)
	req := coreexecutor.Request{Model: "copilot/gpt-6-astra", Payload: body, Metadata: map[string]any{"keep": "me"}}
	opts := adapter.PlanRequestRoute(auth, req, coreexecutor.Options{SourceFormat: sdktranslator.FormatOpenAIResponse, OriginalRequest: body, Metadata: map[string]any{"kept": true}})
	pluginReq := buildExecutorRequest(adapter.host, adapter.provider, auth, req, opts)
	if _, leaked := pluginReq.Metadata[copilotRouteMetadataKey]; leaked {
		t.Fatal("the in-process plan must not reach the plugin metadata")
	}
	if pluginReq.Metadata["keep"] != "me" || pluginReq.Metadata["kept"] != true {
		t.Fatalf("unrelated metadata lost: %#v", pluginReq.Metadata)
	}
	raw, errMarshal := json.Marshal(pluginReq.Metadata)
	if errMarshal != nil {
		t.Fatalf("plugin metadata is not JSON: %v", errMarshal)
	}
	var decoded map[string]any
	_ = json.Unmarshal(raw, &decoded)
	route, _ := decoded[copilotPluginRouteMetadataKey].(map[string]any)
	if route["endpoint"] != copilot.Responses || route["format"] != sdktranslator.FormatOpenAIResponse.String() || route["model"] != "gpt-6-astra" {
		t.Fatalf("route descriptor = %#v", route)
	}
	// Without a plan the metadata passes through untouched.
	plain := buildExecutorRequest(adapter.host, adapter.provider, auth, req, coreexecutor.Options{})
	if _, present := plain.Metadata[copilotPluginRouteMetadataKey]; present {
		t.Fatal("no descriptor without a plan")
	}
}

func TestCopilotRetryClearsPriorPlanWhenNextAccountUsesNegotiatedChat(t *testing.T) {
	_, adapter := copilotRouteAdapterForTest(t, sdktranslator.FormatClaude, sdktranslator.FormatOpenAIResponse)
	const model = "gpt-6.2-sol"
	req := coreexecutor.Request{Model: model}
	first := copilotCatalogAuthForTest("first", copilot.Model{ID: model, Endpoints: []string{copilot.Responses}})
	next := copilotCatalogAuthForTest("second", copilot.Model{ID: model, Endpoints: []string{copilot.Chat}})
	previous := adapter.PlanRequestRoute(first, req, coreexecutor.Options{})
	retry := adapter.PlanRequestRoute(next, req, previous)
	if adapter.RequestToFormat(req, previous) != sdktranslator.FormatOpenAIResponse || adapter.RequestToFormat(req, retry) != sdktranslator.FormatOpenAI {
		t.Fatal("retry did not isolate the two attempts' protocols")
	}
}

func TestCopilotCarbonToolImageRelayScope(t *testing.T) {
	const carbon = "gemini-4-carbon"
	body := []byte(`{"model":"visual-alias","input":[
		{"type":"function_call","call_id":"a","name":"read","arguments":"{}"},
		{"type":"custom_tool_call","call_id":"b","name":"view","input":"b"},
		{"type":"function_call_output","call_id":"a","output":[{"type":"input_image","image_url":"https://example.com/a.png"}]},
		{"type":"custom_tool_call_output","call_id":"b","output":[{"type":"input_image","image_url":"https://example.com/b.png"}]},
		{"role":"user","content":"continue"}]}`)
	for _, tc := range []struct {
		name, pluginID, provider, model, plannedModel string
		separate                                      bool
	}{
		{"legacy", "copilot", "copilot", carbon, "", true},
		{"distribution ID", "cpa-provider-copilot", "copilot", carbon, "", true},
		{"similar ID", "cpa-provider-copilot-extra", "copilot", carbon, "", false},
		{"different provider", "cpa-provider-copilot", "other", carbon, "", false},
		{"qualified suffix", "copilot", "copilot", "copilot/gemini-4-carbon(high)", "", true},
		{"alias resolved to Carbon", "copilot", "copilot", "visual-alias", carbon, true},
		{"alias resolved away from Carbon", "copilot", "copilot", carbon, "gemini-4-argon", false},
		{"other Copilot model", "copilot", "copilot", "gemini-4-argon", "", false},
		{"other provider", "other", "other", carbon, "", false},
		{"other plugin", "other", "copilot", carbon, "", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, adapter := copilotRoutedAdapterForTest(t)
			adapter.pluginID, adapter.provider = tc.pluginID, tc.provider
			req := coreexecutor.Request{Model: tc.model, Payload: body}
			opts := coreexecutor.Options{SourceFormat: sdktranslator.FormatOpenAIResponse, OriginalRequest: body}
			if tc.plannedModel != "" {
				auth := copilotCatalogAuthForTest("account", copilot.Model{ID: tc.plannedModel, Endpoints: []string{copilot.Chat}})
				opts = adapter.PlanRequestRoute(auth, coreexecutor.Request{Model: tc.plannedModel}, opts)
				if plan, ok := copilotPluginRoutePlan(opts); !ok || plan.route.Info == nil || plan.route.Info.ID != tc.plannedModel {
					t.Fatal("fixture did not resolve the canonical Chat route")
				}
			}
			prepared, err := adapter.prepareExecutorCall(t.Context(), req, opts)
			if err != nil {
				t.Fatal(err)
			}
			messages := ojson.GetBytesNoCopy(prepared.req.Payload, "messages").Array()
			if len(messages) < 4 || messages[1].Get("tool_call_id").String() != "a" || messages[2].Get("tool_call_id").String() != "b" {
				t.Fatal("lost parallel tool result order")
			}
			if tc.separate {
				if len(messages) != 6 || messages[3].Get("content.1.image_url.url").String() != "https://example.com/a.png" ||
					messages[4].Get("content.1.image_url.url").String() != "https://example.com/b.png" || messages[5].Get("content").String() != "continue" {
					t.Fatal("Carbon requires separate image carriers before the user instruction")
				}
			} else if len(messages) != 4 || messages[3].Get("content.1.text").String() != "Tool call a:" ||
				messages[3].Get("content.3.text").String() != "Tool call b:" || messages[3].Get("content.5.text").String() != "continue" {
				t.Fatal("expected the grouped and attributed upstream relay")
			}
		})
	}
}
