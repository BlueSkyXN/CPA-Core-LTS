package util

import (
	"bytes"
	"encoding/json"
	"fmt"
	"strings"

	"github.com/MoeForge/moego/ojson"
)

// ResponsesControls describes input controls whose meaning cannot be represented
// by Chat Completions messages. It does not run tools or own conversation state.
type ResponsesControls struct {
	HasConfigurationUpdate bool
	HasCompactionTrigger   bool
	HasAsyncTools          bool
	// ConfigurationEffort is the last explicit update in the supplied input,
	// never an inference about state retained behind previous_response_id.
	ConfigurationEffort string
}

// InspectResponsesControls reads controls without rewriting the request. In
// particular, request-level reasoning.effort and input order remain unchanged.
// Unknown model-defined effort values are left to the selected upstream.
func InspectResponsesControls(body []byte) (ResponsesControls, error) {
	var controls ResponsesControls
	var request struct {
		Input responsesControlInput `json:"input"`
		Tools []struct {
			Type  string          `json:"type"`
			Async json.RawMessage `json:"async"`
		} `json:"tools"`
	}
	if err := json.Unmarshal(body, &request); err != nil {
		return controls, fmt.Errorf("invalid Responses control JSON")
	}
	for _, tool := range request.Tools {
		if (tool.Type == "function" || tool.Type == "custom") && bytes.Equal(bytes.TrimSpace(tool.Async), []byte("true")) {
			controls.HasAsyncTools = true
		}
	}
	inputControls := request.Input.controls
	inputControls.HasAsyncTools = controls.HasAsyncTools
	return inputControls, request.Input.err
}

// UnmarshalJSON 只在解码期间遍历输入。普通消息可能含多 MiB 的图片，
// 无需为整个 input、每条消息和每个字段分别保留 RawMessage 副本。
type responsesControlInput struct {
	controls ResponsesControls
	err      error
}

func (input *responsesControlInput) UnmarshalJSON(raw []byte) error {
	value := ParseGJSONBytesNoCopy(raw)
	*input = responsesControlInput{}
	if value.IsArray() {
		input.controls, input.err = InspectResponsesInputControls(value.Array())
	}
	return nil
}

// InspectResponsesInputControls 在已解析的输入上复用相邻更新和压缩边界校验。
func InspectResponsesInputControls(items []ojson.Result) (ResponsesControls, error) {
	var controls ResponsesControls
	previousUpdate := false
	for index, value := range items {
		kind := value.Get("type").String()
		switch kind {
		case "configuration_update":
			controls.HasConfigurationUpdate = true
			if previousUpdate {
				return controls, fmt.Errorf("input[%d]: adjacent configuration_update items are not supported", index)
			}
			reasoning := value.Get("reasoning")
			if reasoning.Exists() {
				effort := reasoning.Get("effort")
				if reasoning.Get("experimental.persistent.deadline").String() == "24h" && (!effort.Exists() || effort.Type == ojson.Null) {
					// SDK Persistent 覆盖上一轮 effort。由 Codex 出口校验模型和 clock 工具。
					controls.ConfigurationEffort = ""
				} else if effort.Type != ojson.String || strings.TrimSpace(effort.String()) == "" {
					return controls, fmt.Errorf("input[%d]: configuration_update requires a non-empty reasoning.effort string", index)
				} else {
					controls.ConfigurationEffort = strings.ToLower(strings.TrimSpace(effort.String()))
				}
			} else if len(value.Map()) <= 1 {
				return controls, fmt.Errorf("input[%d]: configuration_update requires a non-empty reasoning.effort string", index)
			}
		case "compaction_trigger":
			controls.HasCompactionTrigger = true
			controls.ConfigurationEffort = ""
		case "compaction", "compaction_summary", "context_compaction":
			// The control preceding this compacted history is not evidence of
			// the current window's effort. The caller must provide a fresh one.
			controls.ConfigurationEffort = ""
		}
		previousUpdate = kind == "configuration_update"
	}
	return controls, nil
}

// ValidateResponsesControls validates the public Responses contract before
// routing. Backend-specific restrictions belong to the selected translator.
func ValidateResponsesControls(body []byte, compact bool) error {
	controls, err := InspectResponsesControls(body)
	if err != nil || !controls.HasConfigurationUpdate {
		return err
	}
	if compact {
		return fmt.Errorf("configuration_update history is not supported by the standalone responses/compact endpoint")
	}
	var options struct {
		Truncation        string `json:"truncation"`
		ContextManagement []struct {
			Type string `json:"type"`
		} `json:"context_management"`
	}
	if err := json.Unmarshal(body, &options); err != nil {
		return fmt.Errorf("invalid Responses compaction options")
	}
	if options.Truncation == "auto" {
		return fmt.Errorf("configuration_update cannot be combined with automatic truncation")
	}
	return nil
}

// 公开 Responses 支持配置更新与自动压缩；Codex 转换会删除 context_management，
// 因而只在该出口拒绝组合，避免入口误拦原厂 API key 请求。
func ValidateCodexResponsesControls(body []byte) error {
	controls, err := InspectResponsesControls(body)
	if err != nil || !controls.HasConfigurationUpdate {
		return err
	}
	var options struct {
		ContextManagement []struct {
			Type string `json:"type"`
		} `json:"context_management"`
	}
	if err := json.Unmarshal(body, &options); err != nil {
		return err
	}
	for _, item := range options.ContextManagement {
		if item.Type == "compaction" {
			return fmt.Errorf("Codex backend cannot combine configuration_update with automatic compaction; use explicit compaction_trigger items")
		}
	}
	return nil
}

// RequireChatRepresentableResponses fails instead of silently losing controls
// when an executor's upstream is Chat Completions, not native Responses.
func RequireChatRepresentableResponses(body []byte) error {
	controls, err := InspectResponsesControls(body)
	if err != nil {
		return err
	}
	if controls.HasConfigurationUpdate || controls.HasCompactionTrigger || controls.HasAsyncTools {
		return fmt.Errorf("this provider uses Chat Completions; configuration_update, compaction_trigger and async tools require a native Responses provider")
	}
	return nil
}
