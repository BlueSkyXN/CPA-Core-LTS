package main

import (
	"encoding/json"
	"net/http"
	"strings"
	"testing"

	"github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginabi"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginapi"
)

func TestLegacyQuotaAndDelayedUsage(t *testing.T) {
	for _, tc := range []struct {
		name, usage string
		status      int
		wantCount   bool
	}{
		{"legacy count only", `{"totals":{"request_count":0}}`, 200, true},
		{"usage rate limited", `{}`, 429, false}, {"incomplete report", `{}`, 200, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			call := func(method string, payload any) (json.RawMessage, error) {
				r := payload.(map[string]any)
				if method != pluginabi.MethodHostHTTPDo || r["host_callback_id"] != "fixture" || r["disable_redirects"] != true || r["headers"].(http.Header).Get("Authorization") != "Bearer fixture" {
					t.Fatal("invalid host request")
				}
				body, status := tc.usage, tc.status
				switch r["url"] {
				case cloudOrigin + "/api/balance":
					body = `{"included":{"session":{"remaining_percent":0,"resets_at":"2030-01-01T05:00:00Z"},"weekly":{"remaining_percent":75,"resets_at":"2030-01-07T00:00:00Z"}},"purchased":{"balance_usd":0}}`
					status = 200
				case cloudOrigin + "/api/usage?range=7d":
				default:
					t.Fatal("unexpected endpoint")
				}
				return json.Marshal(pluginapi.HTTPResponse{StatusCode: status, Body: []byte(body)})
			}
			result, err := cloudQuota(call, "fixture", "fixture")
			if err != nil || len(result.Groups) != 1 || len(result.Groups[0].Buckets) != 2 {
				t.Fatalf("invalid quota: %v", err)
			}
			b := result.Groups[0].Buckets
			if b[0].RemainingFraction != 0 || b[1].RemainingFraction != .75 || b[1].ResetTime != "2030-01-07T00:00:00Z" {
				t.Fatalf("unexpected windows: %+v", b)
			}
			expected := 1
			if tc.wantCount {
				expected++
			}
			if len(result.Summary) != expected || result.Summary[0].Key != "ollama_purchased_balance" || (tc.wantCount && result.Summary[1].Key != "ollama_requests_7d") {
				t.Fatalf("unexpected metrics: %+v", result.Summary)
			}
		})
	}
}

func TestQuotaRejectsOtherProvidersAndRedactsFailures(t *testing.T) {
	failOnCall := func(string, any) (json.RawMessage, error) { t.Fatal("unexpected upstream request"); return nil, nil }
	if _, err := dispatch(pluginabi.MethodQuotaFetch, []byte(`{"provider":"another"}`), failOnCall); err == nil {
		t.Fatal("accepted an unrelated credential")
	}
	result, err := parseAccount(pluginapi.AuthParseRequest{RawJSON: []byte(`{"type":"another","api_key":{}}`)})
	if err != nil || result.Handled {
		t.Fatal("claimed an unrelated file")
	}
	if _, err := parseAccount(pluginapi.AuthParseRequest{RawJSON: []byte(`{"type":"ollama-cloud","api_key":"two keys"}`)}); err == nil {
		t.Fatal("accepted an invalid key")
	}
	fail := func(string, any) (json.RawMessage, error) {
		return json.Marshal(pluginapi.HTTPResponse{StatusCode: 429, Headers: http.Header{"Retry-After": {"15"}}, Body: []byte("private upstream detail")})
	}
	_, err = cloudQuota(fail, "fixture", "fixture")
	if err == nil || !strings.Contains(err.Error(), "15 seconds") || strings.Contains(err.Error(), "private") {
		t.Fatalf("unexpected quota error: %v", err)
	}
}
