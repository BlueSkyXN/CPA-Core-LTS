package management

import (
	"encoding/json"
	"net/http"
	"os"
	"strings"
	"testing"
)

func TestV8YAMLWriteDiagnostics(t *testing.T) {
	const original = "config-version: 8\nserver: {port: 8317}\n"
	router, file := newRevisionTestRouter(t, original)
	const endpoint = "/v8/config.yaml"
	revision := revisionRequest(router, http.MethodGet, endpoint, "", "").Header().Get("ETag")
	for _, tc := range []struct {
		name, body, code, field, expected string
		status, line, column, previous    int
	}{
		{"unknown nested section", "# note\nconfig-version: 8\n\nupstream:\n  codex:\n    outbound: {transport: auto}\n    future-reserve:\n      enabled: true\n",
			"unsupported_config_field", "upstream.codex.future-reserve", "", 400, 7, 5, 0},
		{"unknown leaf", "config-version: 8\nupstream:\n  codex:\n    luna-reserve:\n      future-setting: privateValue\n",
			"unsupported_config_field", "upstream.codex.luna-reserve.future-setting", "", 400, 5, 7, 0},
		{"unknown root", "# comment\nfuture-option: privateValue\n", "unsupported_config_field", "future-option", "", 400, 2, 1, 0},
		{"boolean", "config-version: 8\r\n# note\r\nupstream:\r\n  codex:\r\n    luna-reserve:\r\n      enabled: privateValue\r\n",
			"invalid_config_type", "upstream.codex.luna-reserve.enabled", "boolean", 422, 6, 7, 0},
		{"mapping", "config-version: 8\nupstream:\n  codex: privateValue\n", "invalid_config_type", "upstream.codex", "mapping", 422, 3, 3, 0},
		{"integer", "config-version: 8\nserver:\n  port: privateValue\n", "invalid_config_type", "server.port", "integer", 422, 3, 3, 0},
		{"enum", "client:\n  codex:\n    compaction:\n      prompt-profile: privateValue\n", "invalid_config_value", "client.codex.compaction.prompt-profile", "codex, legacy", 422, 4, 7, 0},
		{"mapped enum", "upstream:\n  codex:\n    outbound:\n      transport: privateValue\n", "invalid_config_value", "upstream.codex.outbound.transport", "follow, websocket, auto", 422, 4, 7, 0},
		{"range", "server:\n  kv-store:\n    ttl-refresh-threshold: 1.1\n", "invalid_config_value", "server.kv-store.ttl-refresh-threshold", "[0, 1)", 422, 3, 5, 0},
		{"dynamic keys stay private", "plugins:\n  configs:\n    sample:\n      private-key: privateValue\nupstream:\n  codex:\n    future-option: true\n",
			"unsupported_config_field", "upstream.codex.future-option", "", 400, 7, 5, 0},
		{"opaque field name", "upstream:\n  codex:\n    'privateValue@example.org': 1\n", "unsupported_config_field", "", "", 400, 0, 0, 0},
		{"duplicate", "server:\n  port: 8317\n  port: 8318\n", "duplicate_config_key", "server.port", "", 400, 3, 3, 2},
		{"broken YAML", "server:\n  port: [privateValue\n", "invalid_yaml", "", "", 400, 0, 0, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			response := revisionRequest(router, http.MethodPut, endpoint, tc.body, revision)
			var got struct {
				Error, Code, Field, Expected, Message string
				Line, Column                          int
				Previous                              int `json:"previous_line"`
			}
			if err := json.Unmarshal(response.Body.Bytes(), &got); err != nil {
				t.Fatal(err)
			}
			if response.Code != tc.status || got.Code != tc.code || got.Field != tc.field || got.Expected != tc.expected ||
				got.Line != tc.line || got.Column != tc.column || got.Previous != tc.previous || got.Message == "" ||
				(got.Error != "invalid_config" && got.Error != "invalid_body") {
				t.Errorf("status %d, diagnostic %+v", response.Code, got)
			}
			if strings.Contains(response.Body.String(), "private") || strings.Contains(response.Body.String(), "legacyConfig") {
				t.Error("diagnostic exposed a value or an internal decoder type")
			}
			if disk, err := os.ReadFile(file); err != nil || string(disk) != original {
				t.Fatal("rejected edit changed the stored file", err)
			}
		})
	}
}
