package main

import (
	"bytes"

	"github.com/MoeForge/moego/ojson"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/usage"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginapi"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/translator"
)

func hasObservedCacheRead(d usage.Detail) bool {
	return d.CacheReadTokens > 0 || (d.CacheObservation != nil && d.CacheObservation.Read.State == "present")
}

func hasObservedCacheWrite(d usage.Detail) bool {
	return d.CacheCreationTokens > 0 || (d.CacheObservation != nil && d.CacheObservation.Write.State == "present")
}

func engineAgentUsage(d usage.Detail) pluginapi.AgentUsageV1 {
	hasRead := hasObservedCacheRead(d)
	hasWrite := hasObservedCacheWrite(d)
	if d.TotalTokens == 0 && d.InputTokens == 0 && d.OutputTokens == 0 && d.ReasoningTokens == 0 && !hasRead && !hasWrite {
		return pluginapi.AgentUsageV1{}
	}
	out := pluginapi.AgentUsageV1{
		InputTokens:     &d.InputTokens,
		OutputTokens:    &d.OutputTokens,
		TotalTokens:     &d.TotalTokens,
		ReasoningTokens: &d.ReasoningTokens,
	}
	if hasRead {
		v := d.CacheReadTokens
		out.CacheReadTokens = &v
	}
	if hasWrite {
		v := d.CacheCreationTokens
		out.CacheCreationTokens = &v
	}
	return out
}

func engineFinal(root ojson.Result) bool {
	switch root.Get("type").String() {
	case "response.completed", "response.incomplete", "message_delta":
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
	hasRead := hasObservedCacheRead(d)
	hasWrite := hasObservedCacheWrite(d)
	switch format {
	case translator.FormatOpenAIResponse:
		path := "usage."
		if doc.Get("response").IsObject() {
			path = "response.usage."
		}
		_ = doc.Set(path+"input_tokens", d.InputTokens)
		_ = doc.Set(path+"output_tokens", d.OutputTokens)
		_ = doc.Set(path+"total_tokens", d.TotalTokens)
		_ = doc.Set(path+"output_tokens_details.reasoning_tokens", d.ReasoningTokens)
		if hasRead {
			_ = doc.Set(path+"input_tokens_details.cached_tokens", d.CacheReadTokens)
		} else {
			_ = doc.Delete(path + "input_tokens_details.cached_tokens")
		}
		if hasWrite {
			_ = doc.Set(path+"input_tokens_details.cache_write_tokens", d.CacheCreationTokens)
		} else {
			_ = doc.Delete(path + "input_tokens_details.cache_write_tokens")
			_ = doc.Delete(path + "input_tokens_details.cache_creation_tokens")
		}
	case translator.FormatClaude:
		path := "usage."
		if doc.Get("message").IsObject() {
			path = "message.usage."
		}
		input := d.InputTokens
		if hasRead && input >= d.CacheReadTokens {
			input -= d.CacheReadTokens
		}
		if hasWrite && input >= d.CacheCreationTokens {
			input -= d.CacheCreationTokens
		}
		_ = doc.Set(path+"input_tokens", input)
		_ = doc.Set(path+"output_tokens", d.OutputTokens)
		if hasRead {
			_ = doc.Set(path+"cache_read_input_tokens", d.CacheReadTokens)
		} else {
			_ = doc.Delete(path + "cache_read_input_tokens")
		}
		if hasWrite {
			_ = doc.Set(path+"cache_creation_input_tokens", d.CacheCreationTokens)
		} else {
			_ = doc.Delete(path + "cache_creation_input_tokens")
		}
	default:
		_ = doc.Set("usage.prompt_tokens", d.InputTokens)
		_ = doc.Set("usage.completion_tokens", d.OutputTokens)
		_ = doc.Set("usage.total_tokens", d.TotalTokens)
		_ = doc.Set("usage.completion_tokens_details.reasoning_tokens", d.ReasoningTokens)
		if hasRead {
			_ = doc.Set("usage.prompt_tokens_details.cached_tokens", d.CacheReadTokens)
		} else {
			_ = doc.Delete("usage.prompt_tokens_details.cached_tokens")
		}
		if hasWrite {
			_ = doc.Set("usage.prompt_tokens_details.cache_creation_tokens", d.CacheCreationTokens)
		} else {
			_ = doc.Delete("usage.prompt_tokens_details.cache_creation_tokens")
			_ = doc.Delete("usage.prompt_tokens_details.cache_write_tokens")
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
