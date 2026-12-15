package config

import (
	"os"
	"path/filepath"
	"testing"
)

func TestCodexCompactionConfig(t *testing.T) {
	for _, tc := range []struct {
		raw, profile string
		invalid      bool
	}{
		{"config-version: 8\n", "", false},
		{"client: {codex: {compaction: {prompt-profile: legacy}}}", "legacy", false},
		{"client: {codex: {compaction: {prompt-profile: codex, summary-prompt: hello}}}", "codex", false},
		{"client: {codex: {compaction: {prompt-profile: bogus}}}", "", true},
	} {
		p := filepath.Join(t.TempDir(), "config.yaml")
		if err := os.WriteFile(p, []byte(tc.raw), 0600); err != nil {
			t.Fatal(err)
		}
		parsed, err := ParseConfigBytes([]byte(tc.raw))
		loaded, loadErr := LoadConfigOptional(p, false)
		schemaErr := ValidateV8Config([]byte(tc.raw))
		if (err != nil) != tc.invalid || (loadErr != nil) != tc.invalid || (schemaErr != nil) != tc.invalid {
			t.Fatalf("parse/load/schema: %v %v %v", err, loadErr, schemaErr)
		}
		if !tc.invalid && (parsed.Client.Codex.Compaction != loaded.Client.Codex.Compaction || parsed.Client.Codex.Compaction.PromptProfile != tc.profile) {
			t.Fatal("inconsistent compaction config")
		}
		if got, err := os.ReadFile(p); err != nil || string(got) != tc.raw {
			t.Fatalf("file changed: %s", got)
		}
	}
}
