package config

import (
	"encoding/json"
	"os"
	"strings"
	"testing"

	"gopkg.in/yaml.v3"
)

// 只去掉示例各行最外层的注释符，保留原位缩进、周围配置和示例内部的说明。
func uncommentConfigExample(t *testing.T, text, path string) string {
	t.Helper()
	parts := strings.Split(path, ".")
	indent := strings.Repeat("    ", len(parts)-1)
	prefix := indent + "# "
	marker := prefix + parts[len(parts)-1] + ":"
	lines := strings.Split(text, "\n")
	for i, line := range lines {
		if !strings.HasPrefix(line, marker) {
			continue
		}
		for j := i; j < len(lines) && (j == i || strings.HasPrefix(lines[j], prefix+" ")); j++ {
			lines[j] = indent + strings.TrimPrefix(lines[j], prefix)
		}
		return strings.Join(lines, "\n")
	}
	t.Fatalf("missing commented v8 example for %s", path)
	return ""
}

func TestConfigExampleV8BlocksUncommentInPlace(t *testing.T) {
	data, err := os.ReadFile("../../config.example.yaml")
	if err != nil {
		t.Fatal(err)
	}
	text := strings.ReplaceAll(string(data), "\r\n", "\n")
	all := text
	for _, path := range []string{
		"credentials", "quota-exceeded", "requests.payload",
		"oauth.auth-auto-refresh-workers", "oauth.model-alias", "oauth.excluded-models", "oauth.request-scoped-errors",
		"oauth.providers.antigravity.signature-cache-enabled", "oauth.providers.antigravity.signature-bypass-strict",
		"oauth.providers.antigravity.aicode-endpoint-mode", "oauth.providers.codex.header-defaults",
		"oauth.providers.devin", "observability.logs.request-log",
	} {
		t.Run(path, func(t *testing.T) {
			example := []byte(uncommentConfigExample(t, text, path))
			if errValidate := ValidateV8Config(example); errValidate != nil {
				t.Fatalf("validate uncommented v8 block: %v", errValidate)
			}
			var doc yaml.Node
			if errDecode := yaml.Unmarshal(example, &doc); errDecode != nil {
				t.Fatal(errDecode)
			}
			if yamlPath(doc.Content[0], path) == nil {
				t.Fatalf("example is not under %s", path)
			}
			// in-flight 的示例值与默认值相同，还要检查原始配置确实包含两个子段。
			if path == "credentials" && (yamlPath(doc.Content[0], "credentials.concurrency") == nil || yamlPath(doc.Content[0], "credentials.in-flight") == nil) {
				t.Fatal("missing credentials.concurrency or credentials.in-flight example")
			}
		})
		all = uncommentConfigExample(t, all, path)
	}
	if errValidate := ValidateV8Config([]byte(all)); errValidate != nil {
		t.Fatalf("validate combined v8 examples: %v", errValidate)
	}
	cfg, err := ParseConfigBytes([]byte(all))
	if err != nil {
		t.Fatalf("parse combined v8 examples: %v", err)
	}
	if cfg.CredentialConcurrency.LifecycleConfigRevision != 1 || cfg.CredentialInFlight.SnapshotInterval != "2s" {
		t.Fatal("credential lifecycle or snapshot example was not applied")
	}
	if cfg.AuthAutoRefreshWorkers != 16 || !cfg.RequestLog || !cfg.Devin.ModelLevelCooling || cfg.CodexHeaderDefaults.UserAgent == "" {
		t.Fatal("worker, request log, Devin or Codex example was not applied")
	}
	if cfg.AntigravitySignatureCacheEnabled == nil || !*cfg.AntigravitySignatureCacheEnabled ||
		cfg.AntigravitySignatureBypassStrict == nil || *cfg.AntigravitySignatureBypassStrict ||
		cfg.Antigravity.AICodeEndpointMode != AntigravityAICodeEndpointModeV1Internal || !cfg.QuotaExceeded.AntigravityCredits {
		t.Fatal("Antigravity example was not applied")
	}
	if len(cfg.OAuthExcludedModels["codex"]) == 0 || len(cfg.OAuthRequestScopedErrors["codex"]) == 0 {
		t.Fatal("OAuth exclusions or request error rules were not applied")
	}
	blueAlias := false
	for _, alias := range cfg.OAuthModelAlias["codex"] {
		if alias.Name == "gpt-5.6-sol" && alias.Alias == "gpt-5.6-sol-blue" && alias.Fork {
			blueAlias = true
		}
	}
	if !blueAlias {
		t.Fatal("missing Daybreak Blue OAuth alias")
	}
	blueRules := 0
	responseFormatFound := false
	for _, rule := range cfg.Payload.OverrideRaw {
		if _, ok := rule.Params["response_format"]; ok {
			responseFormatFound = true
		}
		for _, model := range rule.Models {
			if model.Name != "gpt-5.6-sol-blue" {
				continue
			}
			blueRules++
			if model.Protocol != "codex" || model.Scope != "requested" {
				t.Fatalf("Blue rule must match the requested Codex alias: %+v", model)
			}
			program, err := json.Marshal(rule.Params["access_programs"])
			if err != nil {
				t.Fatal(err)
			}
			if string(program) != `{"cyber":"daybreak_blue"}` {
				t.Fatalf("Blue access_programs = %s", program)
			}
		}
	}
	if blueRules != 1 {
		t.Fatalf("Blue payload rules = %d, want 1", blueRules)
	}
	if !responseFormatFound {
		t.Fatal("existing response_format override example was lost")
	}
}
