package openai

import (
	"github.com/MoeForge/moego/ojson"
	"strings"
)

// responsesWebsocketHasCompleteToolPairs is a final marker preflight. The
// repair path normally removes/inserts orphaned items, but cross-model replay
// must be stricter: an incomplete call/output pair cannot be safely recreated
// after model-private reasoning and source execution state are discarded.
func responsesWebsocketHasCompleteToolPairs(payload []byte) bool {
	input := ojson.GetBytes(payload, "input")
	if !input.IsArray() {
		return false
	}
	calls := make(map[string]struct{})
	outputs := make(map[string]struct{})
	for _, item := range input.Array() {
		callID := strings.TrimSpace(item.Get("call_id").String())
		switch strings.TrimSpace(item.Get("type").String()) {
		case "function_call", "custom_tool_call":
			if callID == "" {
				return false
			}
			calls[callID] = struct{}{}
		case "function_call_output", "custom_tool_call_output":
			if callID == "" {
				return false
			}
			outputs[callID] = struct{}{}
		}
	}
	for callID := range calls {
		if _, ok := outputs[callID]; !ok {
			return false
		}
	}
	for callID := range outputs {
		if _, ok := calls[callID]; !ok {
			return false
		}
	}
	return true
}

func responsesWebsocketCanAttestContextReset(payload []byte) bool {
	if strings.TrimSpace(ojson.GetBytes(payload, "previous_response_id").String()) != "" {
		return false
	}
	return responsesWebsocketHasCompleteToolPairs(payload)
}

// 首帧只接受自包含的新消息。历史回复、工具回放和服务端引用继续走原有连续性策略。
func responsesWebsocketStandaloneInput(payload []byte) bool {
	root := ojson.ParseBytes(payload)
	if root.Get("previous_response_id").Exists() || root.Get("conversation").Exists() || root.Get("reasoning.encrypted_content").Exists() {
		return false
	}
	input := root.Get("input")
	if !input.IsArray() || inputHasCodexLocalCompactionSummary(input) {
		return false
	}
	hasUser := false
	for _, item := range input.Array() {
		if typ := item.Get("type").String(); typ != "" && typ != "message" {
			return false
		}
		if item.Get("id").Exists() || item.Get("call_id").Exists() {
			return false
		}
		switch item.Get("role").String() {
		case "user":
			hasUser = true
		case "system", "developer":
		default:
			return false
		}
		content := item.Get("content")
		if content.Type == ojson.String {
			continue
		}
		if !content.IsArray() || len(content.Array()) == 0 {
			return false
		}
		for _, part := range content.Array() {
			if part.Get("type").String() != "input_text" || part.Get("text").Type != ojson.String {
				return false
			}
		}
	}
	return hasUser
}
