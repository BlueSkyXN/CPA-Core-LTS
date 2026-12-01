package interactions_test

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/MoeForge/moego/regexp"
)

func TestInteractionsTranslatorsDoNotImportGeminiTranslators(t *testing.T) {
	repoRoot := filepath.Clean(filepath.Join("..", "..", ".."))
	scanDirs := []string{
		"internal/translator/openai/interactions",
		"internal/translator/claude/interactions",
		"internal/translator/codex/interactions",
		"internal/translator/antigravity/interactions",
	}
	forbidden := regexp.MustCompile(`"github\.com/router-for-me/CLIProxyAPI/v8/internal/translator/[^"]*/gemini[^"]*"`)
	// Upstream keeps the Antigravity wire-format helpers (system instruction role,
	// function response results, request normalization) in the antigravity/gemini
	// package and reuses them from the Antigravity Interactions translator. That one
	// shared package is not a Gemini *translator* dependency; every other gemini
	// import stays forbidden. (Upstream's own copy of this test still matches the
	// retired /v7/ module path, so it never sees these imports.)
	allowed := map[string]string{
		"internal/translator/antigravity/interactions": `"github.com/router-for-me/CLIProxyAPI/v8/internal/translator/antigravity/gemini"`,
	}
	var violations []string
	for _, scanDir := range scanDirs {
		root := filepath.Join(repoRoot, scanDir)
		errWalk := filepath.WalkDir(root, func(path string, entry os.DirEntry, err error) error {
			if err != nil {
				return err
			}
			if entry.IsDir() || !strings.HasSuffix(path, ".go") {
				return nil
			}
			data, errRead := os.ReadFile(path)
			if errRead != nil {
				return errRead
			}
			if allowed[scanDir] != "" {
				data = []byte(strings.ReplaceAll(string(data), allowed[scanDir], ""))
			}
			if forbidden.Match(data) {
				rel, errRel := filepath.Rel(repoRoot, path)
				if errRel != nil {
					rel = path
				}
				violations = append(violations, rel)
			}
			return nil
		})
		if errWalk != nil {
			t.Fatalf("scan %s: %v", scanDir, errWalk)
		}
	}
	if len(violations) > 0 {
		t.Fatalf("non-Gemini Interactions translators import Gemini translators: %s", strings.Join(violations, ", "))
	}
}
