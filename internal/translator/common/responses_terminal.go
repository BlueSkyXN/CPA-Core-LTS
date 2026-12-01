package common

import (
	"maps"
	"slices"

	"github.com/MoeForge/moego/ojson"
)

// WrapResponsesTerminalEvent adapts a flat Responses object to the terminal
// event shape consumed by the existing Responses response translators.
func WrapResponsesTerminalEvent(body []byte) []byte {
	status := ojson.GetBytesNoCopy(body, "status").String()
	if status != "completed" && status != "incomplete" {
		return nil
	}
	doc := ojson.NewDocString(`{}`)
	_ = doc.Set("type", "response."+status)
	_ = doc.SetRawBytes("response", body)
	return doc.Bytes()
}

// ResponsesOutputItems retains complete output_item.done values for a terminal event with omitted output.
type ResponsesOutputItems struct {
	indexed   map[int64][]byte
	unindexed [][]byte
}

func (items *ResponsesOutputItems) RecordDone(event ojson.Result) {
	item := event.Get("item")
	if !item.IsObject() || item.Get("type").String() == "" {
		return
	}
	if index := event.Get("output_index"); index.Exists() {
		if items.indexed == nil {
			items.indexed = make(map[int64][]byte)
		}
		items.indexed[index.Int()] = []byte(item.Raw)
	} else {
		items.unindexed = append(items.unindexed, []byte(item.Raw))
	}
}

// RestoreTerminal keeps authoritative terminal output and fills an empty array in wire order.
func (items *ResponsesOutputItems) RestoreTerminal(payload []byte) []byte {
	if len(items.indexed) == 0 && len(items.unindexed) == 0 {
		return payload
	}
	output := ojson.GetBytesNoCopy(payload, "response.output")
	if output.Exists() && (!output.IsArray() || len(output.Array()) != 0) {
		return payload
	}
	ordered := make([][]byte, 0, len(items.indexed)+len(items.unindexed))
	for _, index := range slices.Sorted(maps.Keys(items.indexed)) {
		ordered = append(ordered, items.indexed[index])
	}
	return SetRawArrayItems(payload, "response.output", append(ordered, items.unindexed...))
}
