package diagnostics

import (
	"math"
	"strings"

	"github.com/MoeForge/moego/ojson"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/usage"
)

// 只认实际模型端点。插件还会通过同一 HTTP 回调发起辅助请求。
func inferenceProtocol(path string) string {
	path = strings.TrimRight(path, "/")
	switch {
	case strings.HasSuffix(path, "/messages"):
		return "messages"
	case strings.HasSuffix(path, "/chat/completions"):
		return "chat_completions"
	case strings.HasSuffix(path, "/responses"), strings.HasSuffix(path, "/responses/compact"):
		return "responses"
	case strings.HasSuffix(path, ":generateContent"), strings.HasSuffix(path, ":streamGenerateContent"):
		return "generate_content"
	case strings.HasSuffix(path, "/interactions"):
		return "interactions"
	case path == "/algo/api/v2/service/pro/sse/agent_chat_generation":
		return "qoder_cosy"
	default:
		return ""
	}
}

func (a *Attempt) isMessages() bool {
	return a.Protocol == "messages" || a.Protocol == "" && a.Provider == "claude"
}

// 调用者持有 a.mu。只合并同一次发送内的增量帧，保留上游明确的零值。
// Messages 的 input_tokens 不含缓存读写，其他协议使用已经包含缓存的总输入。
func (a *AttemptRef) pluginInputTokens(node, gemini ojson.Result, obs *usage.CacheObservation, messages bool) *int64 {
	raw := node.Get("input_tokens")
	if gemini.IsObject() {
		raw = gemini.Get("promptTokenCount")
		if !raw.Exists() {
			raw = gemini.Get("prompt_token_count")
		}
	} else if !messages && !raw.Exists() {
		raw = node.Get("prompt_tokens")
	}
	if raw.Exists() {
		a.pluginInput = numberPointer(raw)
	}
	if a.pluginInput == nil || !messages {
		return a.pluginInput
	}
	total := *a.pluginInput
	if merged := usage.MergeCacheObservations(a.state.cacheObservation, obs); merged != nil {
		for _, field := range []usage.CacheTokenObservation{merged.Read, merged.Write} {
			if field.State == "invalid" {
				return nil
			}
			if field.Value != nil {
				if *field.Value > math.MaxInt64-total {
					return nil
				}
				total += *field.Value
			}
		}
	}
	return &total
}
