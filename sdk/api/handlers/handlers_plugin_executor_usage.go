package handlers

import (
	"bytes"

	"github.com/MoeForge/moego/json"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/runtime/executor/helps"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/usage"
)

func parsePluginExecutorResponseUsage(protocol string, payload []byte) usage.Detail {
	return helps.ParsePluginExecutorResponseUsage(protocol, payload)
}

type pluginExecutorStreamUsage struct {
	helps.StreamUsageBuffer
	frames         helps.SSEJSONAssembler
	pending        []byte
	discardLine    bool
	prevEndsWithCR bool
}

// 在拦截器改写响应之前按原始数据行统计。插件既可发送分片 SSE，也可逐块发送完整 JSON。
func (u *pluginExecutorStreamUsage) observe(protocol string, chunk []byte) {
	if protocol != "openai-response" {
		helps.ObservePluginExecutorStreamUsage(protocol, chunk, &u.StreamUsageBuffer)
		return
	}
	chunk = normalizeSSELineEndings(chunk, &u.prevEndsWithCR)
	if bytes.Equal(bytes.TrimSpace(u.pending), []byte("data:")) && startsSSEField(chunk) {
		u.pending = nil
	}
	for len(chunk) > 0 {
		line, rest, ended := bytes.Cut(chunk, []byte{'\n'})
		chunk = rest
		if u.discardLine || len(line) > helps.StreamScannerBuffer-len(u.pending) {
			u.pending = nil
			u.frames.Reset()
			u.discardLine = !ended
			continue
		}
		if len(u.pending) > 0 {
			line = append(u.pending, line...)
		}
		if !ended {
			trimmed := bytes.TrimSpace(line)
			payload := helps.ExtractStreamJSONPayload(trimmed)
			complete := len(payload) > 0 && payload[len(payload)-1] == '}' && json.Valid(payload)
			if !complete && (u.frames.HasPending() || !bytes.HasPrefix(trimmed, []byte("event:"))) {
				if len(u.pending) == 0 {
					line = bytes.Clone(line)
				}
				u.pending = line
				return
			}
		}
		u.pending = nil
		u.observeResponseLine(line)
	}
}

func (u *pluginExecutorStreamUsage) observeResponseLine(line []byte) {
	for _, frame := range u.frames.PushFrames(line) {
		// 已校验的多行 JSON 中，行间换行是空白。仅在交给逐行用量解析器前折叠。
		if bytes.Contains(frame, []byte{'\n'}) {
			frame = bytes.ReplaceAll(frame, []byte{'\n'}, []byte{' '})
		}
		helps.ObservePluginExecutorStreamUsage("openai-response", frame, &u.StreamUsageBuffer)
	}
}

func observePluginExecutorStreamTTFT(protocol string, reporter *helps.UsageReporter, payload []byte) {
	helps.ObservePluginExecutorStreamTTFT(protocol, reporter, payload)
}
