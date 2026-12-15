package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/router-for-me/CLIProxyAPI/v8/internal/auth/copilot"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/kvstore"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/pluginhost"
	coreauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	coreexecutor "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
	coreusage "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/usage"
	sdktranslator "github.com/router-for-me/CLIProxyAPI/v8/sdk/translator"
)

type rewriteOriginRoundTripper struct {
	target *url.URL
	base   http.RoundTripper
}

func (rt rewriteOriginRoundTripper) RoundTrip(req *http.Request) (*http.Response, error) {
	clone := req.Clone(req.Context())
	clone.URL.Scheme = rt.target.Scheme
	clone.URL.Host = rt.target.Host
	clone.Host = rt.target.Host
	return rt.base.RoundTrip(clone)
}

func TestDynamicCopilotPluginHomeKVCrossProcess(t *testing.T) {
	if raceEnabled {
		t.Skip("c-shared dynamic loading starts a second Go runtime; validate it separately from -race")
	}
	if runtime.GOOS == "windows" {
		t.Skip("c-shared dynamic-load smoke is covered on Unix hosts")
	}

	dir := t.TempDir()
	extension := pluginhost.PluginExtension(runtime.GOOS)
	library := filepath.Join(dir, "copilot-v"+pluginVersion+extension)
	buildCmd := exec.Command("go", "build", "-buildmode=c-shared", "-o", library, ".")
	if output, errBuild := buildCmd.CombinedOutput(); errBuild != nil {
		t.Fatalf("c-shared build failed: %v\n%s", errBuild, output)
	}

	var autoCalls, chatCalls atomic.Int32
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		switch req.URL.Path {
		case "/auto":
			autoCalls.Add(1)
			w.Header().Set("Content-Type", "application/json")
			fmt.Fprintf(w, `{"selected_model":{"id":"gpt-4.1","supported_endpoints":["/chat/completions"],"capabilities":{"type":"chat"}},"session_token":"dyn-home-tok","expires_at":%d}`, time.Now().Add(10*time.Minute).Unix())
		case "/chat/completions":
			n := chatCalls.Add(1)
			if req.Header.Get("Copilot-Session-Token") != "dyn-home-tok" {
				t.Errorf("chat call %d missing expected Copilot-Session-Token, got %q", n, req.Header.Get("Copilot-Session-Token"))
			}
			var body map[string]any
			_ = json.NewDecoder(req.Body).Decode(&body)
			if stream, _ := body["stream"].(bool); stream {
				w.Header().Set("Content-Type", "text/event-stream")
				fmt.Fprint(w,
					"data: "+`{"id":"chatcmpl-dyn-1","object":"chat.completion.chunk","choices":[{"index":0,"delta":{"role":"assistant","tool_calls":[{"index":0,"id":"call_dyn_home_1","type":"function","function":{"name":"lookup","arguments":"{}"}}]},"finish_reason":null}]}`+"\n\n"+
						"data: "+`{"id":"chatcmpl-dyn-1","object":"chat.completion.chunk","choices":[{"index":0,"delta":{},"finish_reason":"tool_calls"}],"usage":{"prompt_tokens":9,"completion_tokens":4,"total_tokens":13}}`+"\n\n"+
						"data: [DONE]\n\n")
				return
			}
			w.Header().Set("Content-Type", "application/json")
			fmt.Fprint(w, `{"id":"chatcmpl-dyn-2","object":"chat.completion","choices":[{"index":0,"message":{"role":"assistant","content":"cross-process-home-ok"},"finish_reason":"stop"}],"usage":{"prompt_tokens":11,"completion_tokens":5,"total_tokens":16}}`)
		default:
			http.NotFound(w, req)
		}
	}))
	defer upstream.Close()

	kvDBPath := filepath.Join(dir, "shared-home-kv.db")

	// Process A: writes Fusion plan + link into Home KV across real C-ABI boundary, then exits.
	procA := exec.Command(os.Args[0], "-test.run=^TestDynamicCopilotPluginHomeKVHelper$")
	procA.Env = append(os.Environ(),
		"GO_WANT_COPILOT_HOME_KV_HELPER=process-a",
		"COPILOT_PLUGIN_LIBRARY="+library,
		"COPILOT_HOME_KV_DB="+kvDBPath,
		"COPILOT_UPSTREAM_URL="+upstream.URL,
	)
	if outA, errA := procA.CombinedOutput(); errA != nil {
		t.Fatalf("Process A failed: %v\n%s", errA, outA)
	}
	if autoCalls.Load() != 1 || chatCalls.Load() != 1 {
		t.Fatalf("after Process A: autoCalls=%d chatCalls=%d, want 1, 1", autoCalls.Load(), chatCalls.Load())
	}

	// Process B: completely fresh OS process & Go runtime loads real .dylib, resolves owner & continues from Home KV!
	procB := exec.Command(os.Args[0], "-test.run=^TestDynamicCopilotPluginHomeKVHelper$")
	procB.Env = append(os.Environ(),
		"GO_WANT_COPILOT_HOME_KV_HELPER=process-b",
		"COPILOT_PLUGIN_LIBRARY="+library,
		"COPILOT_HOME_KV_DB="+kvDBPath,
		"COPILOT_UPSTREAM_URL="+upstream.URL,
	)
	if outB, errB := procB.CombinedOutput(); errB != nil {
		t.Fatalf("Process B failed: %v\n%s", errB, outB)
	}
	if autoCalls.Load() != 1 || chatCalls.Load() != 2 {
		t.Fatalf("after Process B: autoCalls=%d chatCalls=%d, want 1 (no re-selection), 2", autoCalls.Load(), chatCalls.Load())
	}
}

func TestDynamicCopilotPluginHomeKVHelper(t *testing.T) {
	role := os.Getenv("GO_WANT_COPILOT_HOME_KV_HELPER")
	if role != "process-a" && role != "process-b" {
		return
	}
	library := os.Getenv("COPILOT_PLUGIN_LIBRARY")
	kvDBPath := os.Getenv("COPILOT_HOME_KV_DB")
	upstreamURL, errParse := url.Parse(os.Getenv("COPILOT_UPSTREAM_URL"))
	if errParse != nil {
		t.Fatalf("parse upstream URL: %v", errParse)
	}

	bolt, errOpen := kvstore.OpenBoltStore(kvDBPath)
	if errOpen != nil {
		t.Fatalf("OpenBoltStore: %v", errOpen)
	}
	defer func() { _ = bolt.Close() }()

	var homeDown atomic.Bool
	prevHome := kvstore.RegisterHomeProvider(func() (kvstore.KVClient, bool, error) {
		if homeDown.Load() {
			return nil, true, fmt.Errorf("simulated home kv outage")
		}
		return bolt, true, nil
	})
	defer kvstore.RegisterHomeProvider(prevHome)

	pluginDir := filepath.Dir(library)
	rawConfig := []byte(fmt.Sprintf("plugins:\n  enabled: true\n  dir: %q\n  configs:\n    copilot:\n      enabled: true\n", pluginDir))
	cfg, errCfg := config.ParseConfigBytes(rawConfig)
	if errCfg != nil {
		t.Fatalf("ParseConfigBytes: %v", errCfg)
	}
	cfg.Home.Enabled = true

	host := pluginhost.New()
	applyCtx, cancelApply := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancelApply()
	host.ApplyConfig(applyCtx, cfg)
	defer host.ShutdownAll()

	manager := coreauth.NewManager(nil, nil, nil)
	host.RegisterExecutors(manager, nil)
	host.SetAuthManager(manager)
	copilotExec, ok := manager.Executor(copilot.Provider)
	if !ok || copilotExec == nil {
		t.Fatal("dynamic copilot executor not registered")
	}

	var meta copilot.AutoMetadata
	_ = json.Unmarshal([]byte(`{"enabled":true,"tiers":[{"id":"balance","enabled":true}]}`), &meta)
	auth := &coreauth.Auth{
		ID:                "home-dyn-acct-a",
		Index:             "home-dyn-idx-a",
		Provider:          copilot.Provider,
		Status:            coreauth.StatusActive,
		RegistrationEpoch: 1,
		CredentialVersion: 1,
		CopilotCatalog:    copilot.NewCatalog([]copilot.Model{{ID: "gpt-4.1", Endpoints: []string{copilot.Chat}}}, time.Now()).WithAuto(meta),
		Metadata: map[string]any{
			"access_token": "home-dyn-token-a",
			"base_url":     sharedCopilotOrigin,
		},
	}

	baseCtx := context.WithValue(context.Background(), "cliproxy.roundtripper", http.RoundTripper(rewriteOriginRoundTripper{
		target: upstreamURL,
		base:   http.DefaultTransport,
	}))
	homeCtx := coreusage.WithHomeSelection(baseCtx, coreusage.HomeSelection{Model: copilot.FusionStandardModel})

	switch role {
	case "process-a":
		turn1Payload := []byte(`{"stream":true,"messages":[{"role":"user","content":"start dynamic home fusion"}]}`)
		streamRes, errStream := copilotExec.ExecuteStream(homeCtx, auth,
			coreexecutor.Request{Model: copilot.FusionStandardModel, Payload: turn1Payload},
			coreexecutor.Options{
				Stream:       true,
				SourceFormat: sdktranslator.FormatOpenAI,
				Metadata: map[string]any{
					coreexecutor.RequestIDMetadataKey:         "dyn-req-a-1",
					coreexecutor.CallerScopeMetadataKey:       "dyn-caller-1",
					coreexecutor.WorkspaceIdentityMetadataKey: "dyn-ws-1",
					coreexecutor.ExecutionSessionMetadataKey:  "dyn-sess-1",
				},
			})
		if errStream != nil {
			t.Fatalf("Process A ExecuteStream failed: %v", errStream)
		}
		var sawToolCall bool
		for chunk := range streamRes.Chunks {
			if chunk.Err != nil {
				t.Fatalf("Process A stream chunk err: %v", chunk.Err)
			}
			if bytes.Contains(chunk.Payload, []byte("call_dyn_home_1")) {
				sawToolCall = true
			}
		}
		if !sawToolCall {
			t.Fatal("Process A did not emit expected tool call chunk")
		}
	case "process-b":
		turn2Payload := []byte(`{"stream":false,"messages":[{"role":"user","content":"start dynamic home fusion"},{"role":"assistant","tool_calls":[{"id":"call_dyn_home_1","type":"function","function":{"name":"lookup","arguments":"{}"}}]},{"role":"tool","tool_call_id":"call_dyn_home_1","content":"ok"}]}`)
		opts := coreexecutor.Options{
			SourceFormat: sdktranslator.FormatOpenAI,
			Metadata: map[string]any{
				coreexecutor.RequestIDMetadataKey:         "dyn-req-b-2",
				coreexecutor.CallerScopeMetadataKey:       "dyn-caller-1",
				coreexecutor.WorkspaceIdentityMetadataKey: "dyn-ws-1",
				coreexecutor.ExecutionSessionMetadataKey:  "dyn-sess-1",
			},
		}
		contRouter, ok := copilotExec.(interface {
			ContinuationAuth(context.Context, coreexecutor.Request, coreexecutor.Options) (string, error)
		})
		if !ok {
			t.Fatal("dynamic copilot executor does not implement ContinuationAuth(ctx, req, opts) (string, error)")
		}
		owner, errOwner := contRouter.ContinuationAuth(baseCtx, coreexecutor.Request{Model: copilot.FusionStandardModel, Payload: turn2Payload}, opts)
		if errOwner != nil || owner != "home-dyn-acct-a" {
			t.Fatalf("Process B ContinuationAuth = (%q, %v), want (\"home-dyn-acct-a\", nil)", owner, errOwner)
		}
		resp, errExec := copilotExec.Execute(homeCtx, auth,
			coreexecutor.Request{Model: copilot.FusionStandardModel, Payload: turn2Payload}, opts)
		if errExec != nil {
			t.Fatalf("Process B Execute failed: %v", errExec)
		}
		if !bytes.Contains(resp.Payload, []byte("cross-process-home-ok")) {
			t.Fatalf("Process B Execute unexpected payload: %s", resp.Payload)
		}

		// Simulate Home KV outage on Process B -> ContinuationAuth must fail closed with HTTP 503!
		homeDown.Store(true)
		_, errDown := contRouter.ContinuationAuth(baseCtx, coreexecutor.Request{Model: copilot.FusionStandardModel, Payload: turn2Payload}, opts)
		var statusErr interface{ StatusCode() int }
		if errDown == nil || !strings.Contains(errDown.Error(), "continuation state is temporarily unavailable") {
			t.Fatalf("Process B outage error = %v, want continuation state is temporarily unavailable", errDown)
		}
		if okStatus := func() bool {
			if se, ok := errDown.(interface{ StatusCode() int }); ok {
				statusErr = se
				return true
			}
			return false
		}(); !okStatus || statusErr.StatusCode() != http.StatusServiceUnavailable {
			t.Fatalf("Process B outage status = %v, want 503", errDown)
		}
	}
}
