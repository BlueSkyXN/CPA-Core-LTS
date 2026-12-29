package handlers

import (
	"github.com/router-for-me/CLIProxyAPI/v8/internal/runtime/executor/helps"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/usage"
)

func parsePluginExecutorResponseUsage(protocol string, payload []byte) usage.Detail {
	return helps.ParsePluginExecutorResponseUsage(protocol, payload)
}

type pluginExecutorStreamUsage struct {
	helps.StreamUsageBuffer
	frames helps.ResponsesSSEBuffer
}

// 统计拦截器改写前的原始事件。分块本身没有字段或事件边界语义。
func (u *pluginExecutorStreamUsage) observe(protocol string, chunk []byte) {
	if protocol != "openai-response" {
		helps.ObservePluginExecutorStreamUsage(protocol, chunk, &u.StreamUsageBuffer)
		return
	}
	frames, _ := u.frames.Feed(chunk)
	for _, frame := range frames {
		helps.ObserveResponsesFrameUsage(frame, &u.StreamUsageBuffer)
	}
}

func (u *pluginExecutorStreamUsage) finish() {
	if tail := u.frames.Finish(); len(tail) > 0 {
		helps.ObserveResponsesFrameUsage(tail, &u.StreamUsageBuffer)
	}
}

func observePluginExecutorStreamTTFT(protocol string, reporter *helps.UsageReporter, payload []byte) {
	helps.ObservePluginExecutorStreamTTFT(protocol, reporter, payload)
}
