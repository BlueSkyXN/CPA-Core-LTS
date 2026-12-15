package helps

import (
	"strconv"
	"strings"

	"github.com/MoeForge/moego/ojson"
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

// LegacyCompactionPromptSpec keeps third-party plugin defaults unchanged.
func LegacyCompactionPromptSpec() CompactionPromptSpec {
	return CompactionPromptSpec{legacyCompactionSummaryPrompt, legacyCompactionSummaryPrefix}
}

func ResolveCompactionPromptSpec(cfg *config.Config) CompactionPromptSpec {
	spec := CompactionPromptSpec{DefaultCompactionSummaryPrompt, DefaultCompactionSummaryPrefix}
	if cfg == nil {
		return spec
	}
	c := cfg.Client.Codex.Compaction
	if c.PromptProfile == "legacy" {
		spec = LegacyCompactionPromptSpec()
	}
	if strings.TrimSpace(c.SummaryPrompt) != "" {
		spec.Prompt = c.SummaryPrompt
	}
	if strings.TrimSpace(c.SummaryPrefix) != "" {
		spec.Prefix = c.SummaryPrefix
	}
	return spec
}

// Some translators do not enforce allowed_tools before disabling calls.
func restrictPublicSummaryTools(doc *ojson.Doc) {
	choice := doc.Get("tool_choice")
	var allowed map[string]bool
	if choice.Get("type").Str == "allowed_tools" && choice.Get("mode").Str != "none" {
		allowed = make(map[string]bool)
		entries := choice.Get("tools")
		if !entries.IsArray() {
			entries = choice.Get("allowed_tools.tools")
		}
		for _, entry := range entries.Array() {
			if name := entry.Get("name").Str; name != "" {
				allowed[name] = true
			}
		}
	}
	filter := func(path string) {
		tools := doc.Get(path)
		if !tools.IsArray() {
			return
		}
		var keep []string
		for _, tool := range tools.Array() {
			switch tool.Get("type").Str {
			case "function", "custom":
				if allowed != nil && !allowed[tool.Get("name").Str] {
					continue
				}
			case "namespace":
				// Translation resolves the namespace and its member identities.
			default:
				continue
			}
			keep = append(keep, tool.Raw)
		}
		if len(keep) == 0 {
			_ = doc.Delete(path)
		} else if len(keep) != len(tools.Array()) {
			_ = doc.SetRaw(path, "["+strings.Join(keep, ",")+"]")
		}
	}
	filter("tools")
	for i, item := range doc.Get("input").Array() {
		if item.Get("type").Str == "additional_tools" {
			filter("input." + strconv.Itoa(i) + ".tools")
		}
	}
}
