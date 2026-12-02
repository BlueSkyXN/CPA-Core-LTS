package helps

import (
	"bytes"
	"context"
	"strings"

	"github.com/MoeForge/moego/ojson"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/translator"
)

// The Copilot Responses route can carry entire output items for the first time
// in its terminal frame. Deliver them to the client translator before it closes.
func copilotResponsesStream(convert translator.ResponseStreamTransform) translator.ResponseStreamTransform {
	type streamState struct {
		output ResponsesStreamOutputTracker
		client any
	}
	return func(ctx context.Context, model string, original, request, frame []byte, state *any) [][]byte {
		if *state == nil {
			*state = &streamState{output: ResponsesStreamOutputTracker{copilot: &copilotStreamFragments{}}}
		}
		s := (*state).(*streamState)
		data, _ := bytes.CutPrefix(frame, []byte("data:"))
		data = bytes.TrimSpace(data)
		event := ojson.ParseBytes(data)
		kind := event.Get("type").String()
		var missing [][]byte
		switch kind {
		case "response.completed", "response.incomplete":
			missing, _ = s.output.SynthesizeMissingOutputEvents(data)
		default:
			missing = s.output.copilot.observe(kind, event)
			s.output.Observe(kind, data)
		}
		if len(missing) == 0 {
			return convert(ctx, model, original, request, frame, &s.client)
		}
		var out [][]byte
		for _, event := range missing {
			out = append(out, convert(ctx, model, original, request, append([]byte("data: "), event...), &s.client)...)
		}
		return append(out, convert(ctx, model, original, request, frame, &s.client)...)
	}
}

// Store prefixes only until the upstream closes the item. A final snapshot can
// extend a precisely matching prefix, but cannot retract text sent to a client.
type copilotStreamItem struct {
	id    string
	index int64
	parts map[int64]*strings.Builder
}

type copilotStreamFragments struct {
	byID    map[string]*copilotStreamItem
	byIndex map[int64]*copilotStreamItem
}

const copilotToolArguments int64 = -1

func (f *copilotStreamFragments) item(id string, index int64, create bool) *copilotStreamItem {
	state := f.byID[id]
	if state == nil && index >= 0 {
		candidate := f.byIndex[index]
		if candidate != nil && (id == "" || candidate.id == "" || candidate.id == id) {
			state = candidate
		}
	}
	if state == nil {
		if !create || (id == "" && index < 0) {
			return nil
		}
		state = &copilotStreamItem{index: -1, parts: make(map[int64]*strings.Builder)}
	}
	if create {
		if id != "" && state.id == "" {
			if f.byID == nil {
				f.byID = make(map[string]*copilotStreamItem)
			}
			state.id = strings.Clone(id)
			f.byID[state.id] = state
		}
		if index >= 0 {
			if f.byIndex == nil {
				f.byIndex = make(map[int64]*copilotStreamItem)
			}
			if state.index != index && f.byIndex[state.index] == state {
				delete(f.byIndex, state.index)
			}
			state.index = index
			f.byIndex[index] = state
		}
	}
	return state
}

func (f *copilotStreamFragments) observe(kind string, event ojson.Result) [][]byte {
	idx := int64(-1)
	if v := event.Get("output_index"); v.Type == ojson.Number {
		idx = v.Int()
	}
	item := event.Get("item")
	id := event.Get("item_id").String()
	part := event.Get("content_index").Int()
	switch kind {
	case "response.output_item.added":
		switch item.Get("type").String() {
		case "message", "function_call", "custom_tool_call":
			f.item(responseOutputIdentity(item), idx, true)
		}
		return nil
	case "response.output_item.done":
		return f.completeItem(item, idx)
	case "response.function_call_arguments.done", "response.custom_tool_call_input.done":
		state := f.item(id, idx, false)
		if state == nil {
			return nil
		}
		field, deltaKind := "arguments", "response.function_call_arguments.delta"
		if kind == "response.custom_tool_call_input.done" {
			field, deltaKind = "input", "response.custom_tool_call_input.delta"
		}
		return state.suffix(deltaKind, id, idx, copilotToolArguments, event.Get(field).String())
	case "response.function_call_arguments.delta", "response.custom_tool_call_input.delta":
		part = copilotToolArguments
	case "response.output_text.delta", "response.refusal.delta":
	default:
		return nil
	}
	delta := event.Get("delta").String()
	if delta == "" {
		return nil
	}
	state := f.item(id, idx, true)
	if state == nil {
		return nil
	}
	builder := state.parts[part]
	if builder == nil {
		builder = &strings.Builder{}
		state.parts[part] = builder
	}
	builder.WriteString(delta)
	return nil
}

func (f *copilotStreamFragments) completeItem(item ojson.Result, index int64) [][]byte {
	id := responseOutputIdentity(item)
	state := f.item(id, index, false)
	if state == nil {
		return nil
	}
	delete(f.byID, state.id)
	if f.byIndex[state.index] == state {
		delete(f.byIndex, state.index)
	}
	switch item.Get("type").String() {
	case "function_call":
		return state.suffix("response.function_call_arguments.delta", id, index, copilotToolArguments, item.Get("arguments").String())
	case "custom_tool_call":
		return state.suffix("response.custom_tool_call_input.delta", id, index, copilotToolArguments, item.Get("input").String())
	case "message":
		if len(state.parts) == 0 {
			return nil
		}
		var out [][]byte
		for i, part := range item.Get("content").Array() {
			field, kind := "text", "response.output_text.delta"
			switch part.Get("type").String() {
			case "refusal":
				field, kind = "refusal", "response.refusal.delta"
			case "output_text":
			default:
				continue
			}
			if state.parts[int64(i)] == nil {
				state.parts[int64(i)] = &strings.Builder{}
			}
			out = append(out, state.suffix(kind, id, index, int64(i), part.Get(field).String())...)
		}
		return out
	}
	return nil
}

func (s *copilotStreamItem) suffix(kind, id string, index, part int64, full string) [][]byte {
	prefix := s.parts[part]
	if prefix == nil {
		return nil
	}
	tail, matches := strings.CutPrefix(full, prefix.String())
	if !matches || tail == "" {
		return nil
	}
	prefix.WriteString(tail)
	doc := ojson.NewDocString(`{}`)
	_ = doc.Set("type", kind)
	_ = doc.Set("delta", tail)
	if id != "" {
		_ = doc.Set("item_id", id)
	}
	if index >= 0 {
		_ = doc.Set("output_index", index)
	}
	if part >= 0 {
		_ = doc.Set("content_index", part)
	}
	return [][]byte{doc.Bytes()}
}
