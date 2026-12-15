package helps

import (
	"strings"

	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
)

// Templates mirror codex-rs/prompts/templates/compact, without the trailing file newline.
const (
	DefaultCompactionSummaryPrompt = `You are performing a CONTEXT CHECKPOINT COMPACTION. Create a handoff summary for another LLM that will resume the task.

Include:
- Current progress and key decisions made
- Important context, constraints, or user preferences
- What remains to be done (clear next steps)
- Any critical data, examples, or references needed to continue

Be concise, structured, and focused on helping the next LLM seamlessly continue the work.`
	DefaultCompactionSummaryPrefix = `Another language model started to solve this problem and produced a summary of its thinking process. You also have access to the state of the tools that were used by that language model. Use this to build on the work that has already been done and avoid duplicating work. Here is the summary produced by the other language model, use the information in this summary to assist with your own analysis:`
	legacyCompactionSummaryPrompt  = "Please provide a concise and comprehensive summary of the preceding conversation and task progress so far, including user goals, key findings, actions taken, and current status, so that work can continue smoothly."
	legacyCompactionSummaryPrefix  = "Context summary from previous turns:"
)

// CompactionPromptSpec keeps the per-executor configuration independent of other instances.
type CompactionPromptSpec struct{ Prompt, Prefix string }

func ResolveCompactionPromptSpec(cfg *config.Config) CompactionPromptSpec {
	spec := CompactionPromptSpec{DefaultCompactionSummaryPrompt, DefaultCompactionSummaryPrefix}
	if cfg == nil {
		return spec
	}
	c := cfg.Client.Codex.Compaction
	if c.PromptProfile == "legacy" {
		spec = CompactionPromptSpec{legacyCompactionSummaryPrompt, legacyCompactionSummaryPrefix}
	}
	if strings.TrimSpace(c.SummaryPrompt) != "" {
		spec.Prompt = c.SummaryPrompt
	}
	if strings.TrimSpace(c.SummaryPrefix) != "" {
		spec.Prefix = c.SummaryPrefix
	}
	return spec
}
