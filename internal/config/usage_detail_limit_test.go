package config

import (
	"os"
	"path/filepath"
	"testing"
)

func TestUsageDetailLimitConfig(t *testing.T) {
	const nested = "config-version: 8\nobservability:\n  usage:\n    usage-detail-max-records: "
	for _, tc := range []struct {
		yaml    string
		value   int
		invalid bool
	}{{"config-version: 8\n", 0, false}, {nested + "0", 0, false}, {nested + "23", 23, false}, {"usage-detail-max-records: 17", 17, false}, {nested + "-1", 0, true}} {
		path := filepath.Join(t.TempDir(), "config.yaml")
		if err := os.WriteFile(path, []byte(tc.yaml), 0600); err != nil {
			t.Fatal(err)
		}
		for _, load := range []func() (*Config, error){func() (*Config, error) { return ParseConfigBytes([]byte(tc.yaml)) }, func() (*Config, error) { return LoadConfig(path) }} {
			cfg, err := load()
			if (err != nil) != tc.invalid || err == nil && cfg.UsageDetailMaxRecords != tc.value {
				t.Fatalf("%q: config value or error mismatch: %v", tc.yaml, err)
			}
		}
	}
}
