package main

import (
	"bytes"
	"encoding/json"
	"net/http"

	"github.com/MoeForge/moego/ojson"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/runtime/executor/helps"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/translator/common"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/translator"
)

func validateRoutedJSON(format translator.Format, root ojson.Result) error {
	if root.Get("error").IsObject() || root.Get("status").String() == "failed" || root.Get("type").String() == "error" {
		return newPluginCallError("upstream_error", copilotRouteStreamFailed, http.StatusBadGateway, true)
	}
	if format == translator.FormatClaude {
		if root.Get("type").String() == "message" && root.Get("content").IsArray() {
			return nil
		}
	} else if status := root.Get("status").String(); (status == "completed" || status == "incomplete") && root.Get("output").IsArray() {
		return nil
	}
	return nativeInvalidResponse()
}

// The upstream can answer a streaming call with a complete native response.
// Feed the same events into the host's stream translators as for an SSE reply.
func emitRoutedJSON(format translator.Format, root ojson.Result, emit func([]byte) error) error {
	if format == translator.FormatClaude {
		sse, _ := common.ClaudeMessagesJSONToSSE([]byte(root.Raw))
		for frame := range bytes.SplitSeq(sse, []byte("\n\n")) {
			if payload := routedEventPayload(frame); len(payload) != 0 {
				if err := emit(common.SSEEventData(ojson.GetBytesNoCopy(payload, "type").String(), payload)); err != nil {
					return err
				}
			}
		}
		return nil
	}

	sequence := 0
	send := func(doc *ojson.Doc) error {
		_ = doc.Set("sequence_number", sequence)
		sequence++
		return emit(common.SSEEventData(doc.Get("type").String(), doc.Bytes()))
	}
	event := func(kind string, fields map[string]any) *ojson.Doc {
		fields["type"] = kind
		payload, _ := json.Marshal(fields)
		return ojson.NewDoc(payload)
	}
	opening := ojson.NewDocString(root.Raw)
	_ = opening.Set("status", "in_progress")
	_ = opening.SetRaw("output", "[]")
	_ = opening.Set("usage", nil)
	if err := send(event("response.created", map[string]any{"response": json.RawMessage(opening.Bytes())})); err != nil {
		return err
	}
	terminal := event("response."+root.Get("status").String(), map[string]any{"response": json.RawMessage(root.Raw)})
	var tracker helps.ResponsesStreamOutputTracker
	messages, _ := tracker.SynthesizeMissingOutputEvents(terminal.Bytes())
	for index, item := range root.Get("output").Array() {
		if item.Get("type").String() == "message" {
			for len(messages) > 0 && ojson.GetBytesNoCopy(messages[0], "output_index").Int() == int64(index) {
				if err := send(ojson.NewDoc(messages[0])); err != nil {
					return err
				}
				messages = messages[1:]
			}
			continue
		}
		start := ojson.NewDocString(item.Raw)
		var field, eventName string
		switch item.Get("type").String() {
		case "function_call":
			field, eventName = "arguments", "response.function_call_arguments"
		case "custom_tool_call":
			field, eventName = "input", "response.custom_tool_call_input"
		case "reasoning":
			_ = start.SetRaw("summary", "[]")
		}
		if field != "" {
			_ = start.Set(field, "")
		}
		if err := send(event("response.output_item.added", map[string]any{"output_index": index, "item": json.RawMessage(start.Bytes())})); err != nil {
			return err
		}
		if item.Get("type").String() == "reasoning" {
			for summaryIndex, part := range item.Get("summary").Array() {
				fields := map[string]any{"output_index": index, "item_id": item.Get("id").String(), "summary_index": summaryIndex}
				fields["part"] = map[string]string{"type": "summary_text", "text": ""}
				if err := send(event("response.reasoning_summary_part.added", fields)); err != nil {
					return err
				}
				delete(fields, "part")
				fields["delta"] = part.Get("text").String()
				if err := send(event("response.reasoning_summary_text.delta", fields)); err != nil {
					return err
				}
				delete(fields, "delta")
				fields["text"] = part.Get("text").String()
				if err := send(event("response.reasoning_summary_text.done", fields)); err != nil {
					return err
				}
				delete(fields, "text")
				fields["part"] = json.RawMessage(part.Raw)
				if err := send(event("response.reasoning_summary_part.done", fields)); err != nil {
					return err
				}
			}
		}
		if field != "" {
			value := item.Get(field).String()
			fields := map[string]any{"output_index": index, "item_id": item.Get("id").String(), "delta": value}
			if err := send(event(eventName+".delta", fields)); err != nil {
				return err
			}
			delete(fields, "delta")
			fields[field] = value
			if err := send(event(eventName+".done", fields)); err != nil {
				return err
			}
		}
		if err := send(event("response.output_item.done", map[string]any{"output_index": index, "item": json.RawMessage(item.Raw)})); err != nil {
			return err
		}
	}
	return send(terminal)
}
