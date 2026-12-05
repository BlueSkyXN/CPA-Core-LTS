package main

import (
	"bytes"

	"github.com/MoeForge/moego/ojson"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/usage"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginapi"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/translator"
)

func engineAgentUsage(d usage.Detail) pluginapi.AgentUsageV1 {
	if d.TotalTokens == 0 && d.InputTokens == 0 && d.OutputTokens == 0 && d.ReasoningTokens == 0 && d.CacheReadTokens == 0 && d.CacheCreationTokens == 0 {
		return pluginapi.AgentUsageV1{}
	}
	return pluginapi.AgentUsageV1{InputTokens: &d.InputTokens, OutputTokens: &d.OutputTokens, TotalTokens: &d.TotalTokens, ReasoningTokens: &d.ReasoningTokens, CacheReadTokens: &d.CacheReadTokens, CacheCreationTokens: &d.CacheCreationTokens}
}

func engineFinal(root ojson.Result) bool {
	switch root.Get("type").String() {
	case "response.completed", "response.incomplete":
		return true
	}
	return root.Get("choices.0.finish_reason").String() != ""
}

func engineTerminal(frame []byte) bool {
	for line := range bytes.SplitSeq(frame, []byte("\n")) {
		data := bytes.TrimSpace(bytes.TrimPrefix(line, []byte("data:")))
		if engineFinal(ojson.ParseBytes(data)) {
			return true
		}
	}
	return false
}

func engineUsageJSON(raw []byte, format translator.Format, d usage.Detail) []byte {
	doc := ojson.NewDoc(raw)
	if format == translator.FormatOpenAIResponse {
		path := "usage."
		if doc.Get("response").IsObject() {
			path = "response.usage."
		}
		for key, value := range map[string]int64{"input_tokens": d.InputTokens, "output_tokens": d.OutputTokens, "total_tokens": d.TotalTokens, "input_tokens_details.cached_tokens": d.CacheReadTokens, "input_tokens_details.cache_write_tokens": d.CacheCreationTokens, "output_tokens_details.reasoning_tokens": d.ReasoningTokens} {
			_ = doc.Set(path+key, value)
		}
	} else {
		for key, value := range map[string]int64{"prompt_tokens": d.InputTokens, "completion_tokens": d.OutputTokens, "total_tokens": d.TotalTokens, "prompt_tokens_details.cached_tokens": d.CacheReadTokens, "prompt_tokens_details.cache_creation_tokens": d.CacheCreationTokens, "completion_tokens_details.reasoning_tokens": d.ReasoningTokens} {
			_ = doc.Set("usage."+key, value)
		}
	}
	return doc.Bytes()
}

func engineUsageFrame(frame []byte, format translator.Format, d usage.Detail) []byte {
	lines := bytes.Split(frame, []byte("\n"))
	for idx, line := range lines {
		prefix := []byte{}
		data := bytes.TrimSpace(line)
		if bytes.HasPrefix(data, []byte("data:")) {
			prefix = []byte("data: ")
			data = bytes.TrimSpace(data[5:])
		}
		event := ojson.ParseBytes(data)
		if engineFinal(event) || event.Get("usage").IsObject() {
			lines[idx] = append(prefix, engineUsageJSON(data, format, d)...)
		}
	}
	return bytes.Join(lines, []byte("\n"))
}
