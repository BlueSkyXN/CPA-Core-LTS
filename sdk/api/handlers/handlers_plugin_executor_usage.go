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
	inFrame        bool // 当前事件已收到带换行的非空字段
}

// 在拦截器改写响应之前按原始数据行统计。插件既可发送分片 SSE，也可逐块发送完整 JSON。
func (u *pluginExecutorStreamUsage) observe(protocol string, chunk []byte) {
	if protocol != "openai-response" {
		helps.ObservePluginExecutorStreamUsage(protocol, chunk, &u.StreamUsageBuffer)
		return
	}
	chunk = normalizeSSELineEndings(chunk, &u.prevEndsWithCR)
	if len(u.pending) > 0 {
		prev, next := bytes.TrimSpace(u.pending), bytes.TrimLeft(chunk, " \t")
		data, dataLine := bytes.CutPrefix(prev, []byte("data:"))
		// 旧插件可独立发送无换行的 event、id、注释和 data。正常分行的事件中，
		// 不能把控制字段值内的 JSON 示例当作用量。
		header := bytes.HasPrefix(prev, []byte("event:")) ||
			(!u.inFrame && (bytes.HasPrefix(prev, []byte("id:")) || bytes.HasPrefix(prev, []byte("retry:"))))
		switch {
		case dataLine && len(data) == 0 && startsSSEField(chunk):
			u.pending = nil
		case dataLine && (!u.inFrame || !u.frames.HasPending()) && bytes.HasPrefix(next, []byte("data:")) && !helps.SSEDataEndsInsideJSONString(data):
			u.observeResponseLine(u.pending)
			u.inFrame = false
			u.pending = nil
		case header && len(next) > 0 && (next[0] == '{' || bytes.HasPrefix(next, []byte("data:")) || bytes.HasPrefix([]byte("data:"), next)):
			u.pending = nil
		}
	}
	for len(chunk) > 0 {
		line, rest, ended := bytes.Cut(chunk, []byte{'\n'})
		chunk = rest
		if u.discardLine || len(line) > helps.StreamScannerBuffer-len(u.pending) {
			u.pending = nil
			u.frames.Reset()
			u.inFrame = false
			u.discardLine = !ended
			continue
		}
		if len(u.pending) > 0 {
			line = append(u.pending, line...)
		}
		if !ended {
			payload := helps.ExtractStreamJSONPayload(line)
			// 多行事件的内层对象也可能独立构成 JSON。等到实际换行再交给组帧器，
			// 否则下一块开头的换行会被当作空行，清掉尚未完成的外层对象。
			if u.frames.HasPending() || len(payload) == 0 || payload[len(payload)-1] != '}' || !json.Valid(payload) {
				if len(u.pending) == 0 {
					line = bytes.Clone(line)
				}
				u.pending = line
				return
			}
		}
		u.inFrame = ended && len(line) > 0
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
