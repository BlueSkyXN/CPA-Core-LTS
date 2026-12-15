package helps

import (
	"bytes"
	"context"
	"encoding/json"
	"testing"

	"github.com/MoeForge/moego/ojson"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	x "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
)

func TestCodexCompactionPromptMatchesCodexTemplates(t *testing.T) {
	// Pin both templates independently to Codex 9d8d6f85c1.
	if ResolveCompactionPromptSpec(nil) != (CompactionPromptSpec{`You are performing a CONTEXT CHECKPOINT COMPACTION. Create a handoff summary for another LLM that will resume the task.

Include:
- Current progress and key decisions made
- Important context, constraints, or user preferences
- What remains to be done (clear next steps)
- Any critical data, examples, or references needed to continue

Be concise, structured, and focused on helping the next LLM seamlessly continue the work.`, `Another language model started to solve this problem and produced a summary of its thinking process. You also have access to the state of the tools that were used by that language model. Use this to build on the work that has already been done and avoid duplicating work. Here is the summary produced by the other language model, use the information in this summary to assist with your own analysis:`}) {
		t.Fatal("Codex handoff template changed")
	}
}

func TestCompactionPromptProfileLegacyAndCustomOverride(t *testing.T) {
	for _, tc := range []struct {
		c              config.CodexCompactionConfig
		prompt, prefix string
	}{
		{config.CodexCompactionConfig{PromptProfile: "codex"}, DefaultCompactionSummaryPrompt, DefaultCompactionSummaryPrefix},
		{config.CodexCompactionConfig{PromptProfile: "legacy"}, legacyCompactionSummaryPrompt, legacyCompactionSummaryPrefix},
		{config.CodexCompactionConfig{SummaryPrompt: "手动\n\"\\\x01", SummaryPrefix: "上下文\n\"\\\t"}, "手动\n\"\\\x01", "上下文\n\"\\\t"},
	} {
		cfg := &config.Config{}
		cfg.Client.Codex.Compaction = tc.c
		spec := ResolveCompactionPromptSpec(cfg)
		raw := []byte(`{"input":[{"role":"user","content":"hello"},{"type":"compaction_trigger"}]}`)
		body, err := spec.PreparePluginOrDefaultCompactionSummaryPayload(raw, "m", x.CompactionHookResponse{}, true)
		if err != nil || !json.Valid(body) || ojson.GetBytes(body, "input.1.content.0.text").String() != tc.prompt {
			t.Fatalf("summary: %s %v", body, err)
		}
		other, err := spec.PreparePluginOrDefaultCompactionSummaryPayload(raw, "m", x.CompactionHookResponse{Handled: true, SummaryPrompt: "per turn"}, false)
		if err != nil || ojson.GetBytes(other, "input.1.content.0.text").String() != "per turn" {
			t.Fatal("lost plugin override")
		}
		verifyLegacyReplay(t, spec, tc.prefix)
	}
}

func TestExpandCompactionCapsulesKeepsDeveloperRoleAndUnsealsLegacyCapsule(t *testing.T) {
	verifyLegacyReplay(t, ResolveCompactionPromptSpec(nil), DefaultCompactionSummaryPrefix)
}
func verifyLegacyReplay(t *testing.T, spec CompactionPromptSpec, prefix string) {
	t.Helper()
	// Minted by the unmodified v1-lts-0.2.13 helper with synthetic content.
	raw := []byte(`{"input":[{"type":"compaction","encrypted_content":"cpa-ag-compact-v1:23Ee55DWQ0IxsAIAn-oxOHs3n0riKh4JEBu2RxIb7oSEdABsf7umEGs60JA9TBDKuGxbbT3XCHnj2ZFNbv9TSiXufcIOuXxQihNCvy-IknBCui7UfU9d1OrMHa01v7g65g"}]}`)
	initial := bytes.Clone(raw)
	req := x.Request{Payload: raw}
	opts := x.Options{OriginalRequest: raw}
	if err := spec.ExpandResponsesCompactionCapsulesWithContext(context.Background(), &req, &opts, "test"); err != nil {
		t.Fatal(err)
	}
	if !json.Valid(req.Payload) || !bytes.Equal(raw, initial) || !bytes.Equal(req.Payload, opts.OriginalRequest) || ojson.GetBytes(req.Payload, "input.0.role").String() != "developer" || ojson.GetBytes(req.Payload, "input.0.content.0.text").String() != prefix+"\nold checkpoint" {
		t.Fatalf("invalid replay %s", req.Payload)
	}
}
