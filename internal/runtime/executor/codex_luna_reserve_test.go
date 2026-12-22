package executor

import (
	"context"
	"errors"
	"io"
	"net/http"
	"strings"
	"testing"
	"testing/iotest"
	"time"

	"github.com/MoeForge/moego/ojson"
	"github.com/klauspost/compress/zstd"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/registry"
	cliproxyauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	cliproxyexecutor "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/usage"
	sdktranslator "github.com/router-for-me/CLIProxyAPI/v8/sdk/translator"
)

func TestLunaReserveUsageRequest(t *testing.T) {
	a := &cliproxyauth.Auth{ID: "usage-probe", Provider: "codex", Attributes: map[string]string{"plan_type": "plus"},
		Metadata: map[string]any{"access_token": "fixture", "account_id": "account"}}
	cfg := &config.Config{}
	cfg.Codex.LunaReserve.Enabled = true
	for _, status := range []int{200, 302, 403, 500} {
		calls := 0
		ctx := context.WithValue(t.Context(), "cliproxy.roundtripper", roundTripFunc(func(req *http.Request) (*http.Response, error) {
			calls++
			if req.URL.String() != "https://chatgpt.com/backend-api/wham/usage" || req.Method != "GET" ||
				req.Header.Get("Authorization") != "Bearer fixture" || req.Header.Get("Chatgpt-Account-Id") != "account" ||
				req.Header.Get("x-openai-codex-luna-reserve") != "1" {
				t.Fatal("unexpected Reserve probe")
			}
			return &http.Response{StatusCode: status, Header: http.Header{"Location": {"https://example.invalid"}}, Body: io.NopCloser(strings.NewReader("{}"))}, nil
		}))
		body, err := NewCodexAutoExecutor(cfg).CodexLunaReserveUsage(ctx, a)
		if calls != 1 || (err == nil) != (status == 200) || (err == nil && string(body) != "{}") {
			t.Fatalf("status %d calls %d err %v", status, calls, err)
		}
		if status != 200 {
			var typed interface{ StatusCode() int }
			if !errors.As(err, &typed) || typed.StatusCode() != status || len(body) != 0 || strings.Contains(err.Error(), "example.invalid") {
				t.Fatalf("missing safe status for %d", status)
			}
		}
	}
}

func TestLunaReserveBoundedProbeErrors(t *testing.T) {
	a := &cliproxyauth.Auth{ID: "probe", Provider: "codex", Attributes: map[string]string{"plan_type": "pro"},
		Metadata: map[string]any{"access_token": "fixture", "account_id": "account"}}
	cfg := &config.Config{}
	cfg.Codex.LunaReserve.Enabled = true
	e := NewCodexAutoExecutor(cfg)
	for _, tc := range []struct {
		name    string
		body    io.Reader
		err     error
		timeout bool
	}{
		{"dial", nil, errors.New("private-proxy"), false},
		{"deadline", nil, context.DeadlineExceeded, true},
		{"body deadline", iotest.ErrReader(context.DeadlineExceeded), nil, true},
		{"body failure", iotest.ErrReader(errors.New("private-body")), nil, false},
		{"oversize", strings.NewReader(strings.Repeat("x", 1<<20+1)), nil, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.WithValue(t.Context(), "cliproxy.roundtripper", roundTripFunc(func(r *http.Request) (*http.Response, error) {
				if tc.err != nil {
					return nil, tc.err
				}
				return &http.Response{Request: r, StatusCode: 200, Body: io.NopCloser(tc.body)}, nil
			}))
			body, err := e.CodexLunaReserveUsage(ctx, a)
			if len(body) != 0 || err == nil || strings.Contains(err.Error(), "private-") || errors.Is(err, context.DeadlineExceeded) != tc.timeout {
				t.Fatal("probe error was misclassified or carried response details")
			}
			if tc.name == "oversize" {
				typed, ok := errors.AsType[*cliproxyauth.Error](err)
				if !ok || typed.Code != "luna_reserve_oversize" {
					t.Fatal("missing oversize classification")
				}
			}
		})
	}
}

func TestLunaReserveExcludesAccountLimits(t *testing.T) {
	for _, code := range []string{"insufficient_quota", "credit_balance_exhausted", "subscription_sharing_usage_limit_exceeded"} {
		body := []byte(`{"error":{"type":"usage_limit_reached","code":"` + code + `"}}`)
		classified := ClassifyCodexUpstreamError(400, body, time.Now())
		if classified.HTTPStatus != 429 || classified.ModelFallbackReason != "" || !newCodexStatusErr(429, body).IsCredentialScoped() {
			t.Fatalf("account restriction classified as ordinary quota: %s", code)
		}
	}
}

// Exercise the real manager, OAuth executor, response translation and usage
// reporter. The transport has no network fallback.
func TestLunaReserveWireAndUsage(t *testing.T) {
	recorder := &codexAbnormalReasoningRetryUsageRecorder{}
	usage.RegisterNamedPlugin("codex-reserve-test", recorder)
	t.Cleanup(func() { usage.RegisterNamedPlugin("codex-reserve-test", noopUsagePlugin{}) })
	cfg := &config.Config{}
	cfg.Codex.LunaReserve = config.CodexLunaReserveConfig{Enabled: true, AutoFallback: true}
	cfg.Codex.RateLimitContinuity.Enabled = true
	cfg.Routing.SessionAffinity = true
	selector := cliproxyauth.NewSessionAffinitySelector(&cliproxyauth.FillFirstSelector{})
	t.Cleanup(selector.Stop)
	m := cliproxyauth.NewManager(nil, selector, nil)
	m.SetConfig(cfg)
	m.SetRetryConfig(0, 0, 0)
	m.RegisterExecutor(NewCodexAutoExecutor(cfg))
	a := &cliproxyauth.Auth{ID: "reserve-wire", Provider: "codex", Status: cliproxyauth.StatusActive,
		Attributes: map[string]string{"plan_type": "plus"},
		Metadata:   map[string]any{"access_token": "fixture", "account_id": "account", "user_id": "user"}}
	reg := registry.GetGlobalRegistry()
	reg.RegisterClient(a.ID, "codex", []*registry.ModelInfo{{ID: "gpt-5.5"}, {ID: "gpt-reserve"}})
	t.Cleanup(func() { reg.UnregisterClient(a.ID) })
	if _, err := m.Register(t.Context(), a); err != nil {
		t.Fatal(err)
	}
	var calls []string
	ctx := context.WithValue(t.Context(), "cliproxy.roundtripper", roundTripFunc(func(r *http.Request) (*http.Response, error) {
		if r.URL.Host != "chatgpt.com" || r.Header.Get("Authorization") != "Bearer fixture" {
			t.Fatal("wrong OAuth destination or credential")
		}
		reply := func(status int, data string) (*http.Response, error) {
			header := http.Header{"Content-Type": {"application/json"}}
			if strings.HasPrefix(data, "data:") {
				header.Set("Content-Type", "text/event-stream")
			}
			return &http.Response{StatusCode: status, Request: r, Header: header, Body: io.NopCloser(strings.NewReader(data))}, nil
		}
		switch r.URL.Path {
		case "/backend-api/wham/usage":
			calls = append(calls, "usage")
			if r.Header.Get("x-openai-codex-luna-reserve") != "1" {
				t.Fatal("missing capability header")
			}
			return reply(200, `{"account_id":"account","user_id":"user","plan_type":"plus","rate_limit":{"allowed":false,"limit_reached":true},"rate_limit_upsell":{"banner_type":"luna_reserve"},"additional_rate_limits":[{"limit_name":"gpt-reserve","metered_feature":"base_model_inference","normal_model_slug":"gpt-5.6-luna","rate_limit":{"allowed":true,"limit_reached":false}}]}`)
		case "/backend-api/codex/responses":
			body, err := io.ReadAll(r.Body)
			if err != nil {
				t.Fatal(err)
			}
			if r.Header.Get("Content-Encoding") == "zstd" {
				decoder, err := zstd.NewReader(nil)
				if err != nil {
					t.Fatal(err)
				}
				defer decoder.Close()
				body, err = decoder.DecodeAll(body, nil)
				if err != nil {
					t.Fatal(err)
				}
			}
			model := ojson.GetBytes(body, "model").String()
			calls = append(calls, model)
			if r.Header.Get("x-openai-codex-luna-reserve") != "" {
				t.Fatal("quota capability leaked to inference")
			}
			switch model {
			case "gpt-5.5":
				return reply(429, `{"error":{"type":"usage_limit_reached","resets_in_seconds":60}}`)
			case "gpt-reserve":
				return reply(200, codexCompletedSSEWithTextAndUsage("gpt-5.6-luna", "ready", 1, 3, 2, 5))
			}
		}
		t.Fatalf("unexpected upstream operation %s, models %q, encoding %s", r.URL.Path, calls, r.Header.Get("Content-Encoding"))
		return nil, nil
	}))
	req := cliproxyexecutor.Request{Model: "gpt-5.5", Payload: []byte(`{"model":"gpt-5.5","input":"hello"}`)}
	opts := cliproxyexecutor.Options{SourceFormat: sdktranslator.FromString("openai-response"), Headers: http.Header{"X-Session-Id": {"wire-session"}}}
	resp, err := m.Execute(ctx, []string{"codex"}, req, opts)
	if err != nil || !strings.Contains(string(resp.Payload), "ready") || strings.Join(calls, ",") != "gpt-5.5,usage,gpt-reserve" {
		t.Fatalf("fallback failed: %v calls=%v", err, calls)
	}
	records := recorder.waitForRecords(t, func(record usage.Record) bool { return record.AuthID == a.ID }, 2)
	var source, target bool
	for _, r := range records {
		if r.Failed && r.Model == "gpt-5.5" {
			source = true
		}
		if !r.Failed && r.Model == "gpt-reserve" && r.Alias == "gpt-5.5" && r.UpstreamModel == "gpt-5.6-luna" && r.Detail.TotalTokens == 5 {
			target = true
		}
	}
	if len(records) != 2 || !source || !target {
		for _, r := range records {
			t.Logf("model=%q alias=%q upstream=%q failed=%t tokens=%d", r.Model, r.Alias, r.UpstreamModel, r.Failed, r.Detail.TotalTokens)
		}
		t.Fatal("incorrect inference attribution")
	}
}
