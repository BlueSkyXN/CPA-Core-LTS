package executor

import (
	"strings"

	"github.com/MoeForge/moego/ojson"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/runtime/executor/helps"
)

// generateContent and Interactions use different tool-control schemas.
// Normalize before user payload rules, then validate the effective outbound request.
func disableGeminiSummaryTools(doc *ojson.Doc, interactions bool) {
	var keep []string
	for _, tool := range doc.Get("tools").Array() {
		if interactions {
			if tool.Get("type").Str == "function" {
				keep = append(keep, tool.Raw)
			}
			continue
		}
		for _, field := range []string{"functionDeclarations", "function_declarations"} {
			if f := tool.Get(field); f.IsArray() && len(f.Array()) > 0 {
				keep = append(keep, `{"functionDeclarations":`+f.Raw+"}")
			}
		}
	}
	if len(keep) > 0 {
		_ = doc.SetRaw("tools", "["+strings.Join(keep, ",")+"]")
	} else {
		_ = doc.Delete("tools")
	}
	_ = doc.Delete("tool_choice")
	_ = doc.Delete("tool_config")
	if interactions {
		_ = doc.Set("generation_config.tool_choice", "none")
	} else {
		_ = doc.SetRaw("toolConfig", `{"functionCallingConfig":{"mode":"NONE"}}`)
	}
}

func geminiSummaryToolsSafe(doc *ojson.Doc, interactions bool) bool {
	if !interactions {
		return helps.AntigravityCompactionToolsSafe(doc)
	}
	if doc.Get("generation_config.tool_choice").Str != "none" || doc.Get("generation_config.toolChoice").Exists() || doc.Get("generationConfig.tool_choice").Exists() {
		return false
	}
	for _, path := range []string{"tool_choice", "toolChoice", "generationConfig.toolChoice", "toolConfig", "tool_config", "additional_tools", "additionalTools"} {
		if doc.Get(path).Exists() {
			return false
		}
	}
	if tools := doc.Get("tools"); tools.Exists() {
		if !tools.IsArray() {
			return false
		}
		for _, tool := range tools.Array() {
			if tool.Get("type").Str != "function" || tool.Get("googleSearch").Exists() || tool.Get("google_search").Exists() {
				return false
			}
		}
	}
	return true
}

func validateGeminiSummary(body []byte, interactions bool) error {
	if !ojson.ValidBytes(body) {
		return invalidSummary()
	}
	root := ojson.ParseBytes(body)
	if err := root.Get("error"); err.Exists() && err.Type != ojson.Null {
		return invalidSummary()
	}
	if interactions {
		return validateInteractionsSummary(root)
	}
	if nested := root.Get("response"); nested.IsObject() {
		root = nested
	}
	candidates := root.Get("candidates").Array()
	if len(candidates) != 1 || candidates[0].Get("finishReason").Str != "STOP" || root.Get("promptFeedback.blockReason").Str != "" {
		return invalidSummary()
	}
	haveText := false
	for _, part := range candidates[0].Get("content.parts").Array() {
		if part.Get("functionCall").Exists() || part.Get("function_call").Exists() || part.Get("executableCode").Exists() || part.Get("inlineData").Exists() || part.Get("functionResponse").Exists() {
			return invalidSummary()
		}
		if !part.Get("thought").Bool() && strings.TrimSpace(part.Get("text").Str) != "" {
			haveText = true
		}
	}
	if !haveText {
		return invalidSummary()
	}
	return nil
}

// The Responses translator may synthesize "completed" and omit unrecognized
// steps. Reject a partial, tool or refusal result on the original wire first.
func validateInteractionsSummary(root ojson.Result) error {
	if !interactionSummaryComplete(root) {
		return invalidSummary()
	}
	if nested := root.Get("interaction"); nested.IsObject() {
		root = nested
	}
	if root.Get("status").Str != "completed" || !interactionSummaryComplete(root) {
		return invalidSummary()
	}
	haveText := false
	for _, path := range []string{"steps", "outputs", "output"} {
		for _, step := range root.Get(path).Array() {
			if !interactionSummaryComplete(step) {
				return invalidSummary()
			}
			switch step.Get("type").Str {
			case "thought":
				continue
			case "model_output":
				content := step.Get("content")
				if content.Type == ojson.String {
					haveText = haveText || strings.TrimSpace(content.Str) != ""
					continue
				}
				for _, part := range content.Array() {
					if kind := part.Get("type").Str; kind != "" && kind != "text" && kind != "output_text" {
						return invalidSummary()
					}
					haveText = haveText || strings.TrimSpace(part.Get("text").Str) != ""
				}
			case "text", "output_text":
				haveText = haveText || strings.TrimSpace(step.Get("text").Str) != ""
			default:
				return invalidSummary()
			}
		}
	}
	if !haveText {
		return invalidSummary()
	}
	return nil
}

func interactionSummaryComplete(item ojson.Result) bool {
	if status := item.Get("status"); status.Exists() && status.Str != "completed" {
		return false
	}
	if err := item.Get("error"); err.Exists() && err.Type != ojson.Null {
		return false
	}
	switch strings.ToLower(item.Get("finish_reason").Str) {
	case "", "stop", "end_turn", "completed":
		return true
	}
	return false
}

// Earlier Interactions responses use outputs instead of model_output steps.
// The Responses translator consumes steps. Adapt only validated summary turns.
func normalizeInteractionsSummary(data []byte) []byte {
	root := ojson.ParseBytes(data)
	if nested := root.Get("interaction"); nested.IsObject() {
		root = nested
	}
	if root.Get("steps").Exists() || !root.Get("outputs").IsArray() {
		return data
	}
	step := ojson.NewDocString(`{"type":"model_output"}`)
	_ = step.SetRaw("content", root.Get("outputs").Raw)
	doc := ojson.NewDoc(data)
	_ = doc.SetRaw("steps", "["+step.String()+"]")
	return doc.Bytes()
}
