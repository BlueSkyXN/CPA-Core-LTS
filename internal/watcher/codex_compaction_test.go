package watcher

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
)

func TestReloadCodexCompactionKeepsLastGood(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "config.yaml")
	calls := 0
	w := &Watcher{configPath: path, authDir: dir, reloadCallback: func(*config.Config) { calls++ }}
	w.SetConfig(&config.Config{Port: 8899, AuthDir: dir})
	for _, profile := range []string{"legacy", "unknown"} {
		if err := os.WriteFile(path, []byte("port: 8899\nauth-dir: "+dir+"\nclient: {codex: {compaction: {prompt-profile: "+profile+"}}}\n"), 0600); err != nil {
			t.Fatal(err)
		}
		w.reloadConfigIfChanged()
		if calls != 1 || w.config.Client.Codex.Compaction.PromptProfile != "legacy" {
			t.Fatal("unexpected reload state")
		}
	}
}
