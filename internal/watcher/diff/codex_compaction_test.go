package diff

import (
	"strings"
	"testing"

	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
)

func TestCodexCompactionDiffRedactsText(t *testing.T) {
	c := &config.Config{}
	c.Client.Codex.Compaction = config.CodexCompactionConfig{PromptProfile: "legacy", SummaryPrefix: "private-prefix", SummaryPrompt: "private-prompt"}
	got := strings.Join(BuildConfigChangeDetails(&config.Config{}, c), " ")
	if strings.Contains(got, "private-") || strings.Count(got, "client.codex.compaction.") != 3 {
		t.Fatal("unexpected compaction diff")
	}
}
