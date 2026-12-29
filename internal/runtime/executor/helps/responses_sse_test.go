package helps

import (
	"bytes"
	"strings"
	"testing"
)

func TestResponsesSSEBufferPreservesEventBoundaries(t *testing.T) {
	const control = "id: entry data: {\"usage\":{\"total_tokens\":22}}\n\n"
	const completion = "event: response.completed\ndata: {\"type\":\"response.completed\",\n: keep\nid: 7\ndata: \"response\":{\"id\":\"结果\"}}\n\n"
	for name, sep := range map[string]string{"lf": "\n", "cr": "\r", "crlf": "\r\n"} {
		t.Run(name, func(t *testing.T) {
			stream := []byte("\ufeff" + strings.ReplaceAll(control+completion, "\n", sep))
			var b ResponsesSSEBuffer
			var events [][]byte
			for _, c := range stream {
				buf := []byte{c}
				frames, err := b.Feed(buf)
				if err != nil {
					t.Fatal(err)
				}
				buf[0] = '!'
				events = append(events, frames...)
				if more, err := b.Feed(nil); err != nil || len(more) != 0 {
					t.Fatal("empty input changed framing")
				}
			}
			if len(events) != 2 || string(events[0]) != control || string(events[1]) != completion || b.HasPending() || len(b.Finish()) != 0 {
				t.Fatalf("unexpected events %q", events)
			}
			if _, ok := ResponsesSSEData(events[0]); ok {
				t.Fatal("control field promoted to data")
			}
			if data, ok := ResponsesSSEData(events[1]); !ok || string(data) != "{\"type\":\"response.completed\",\n\"response\":{\"id\":\"结果\"}}" {
				t.Fatalf("multiline payload = %q", data)
			}
		})
	}
}

func TestResponsesSSEDataUsesPhysicalFields(t *testing.T) {
	frame := []byte(" data: ignored\ndata: {\ndata\n: comment\ndata: }\n\n")
	if got, ok := ResponsesSSEData(frame); !ok || !bytes.Equal(got, []byte("{\n\n}")) {
		t.Fatalf("data with an empty field = %q", got)
	}
	var b ResponsesSSEBuffer
	for _, part := range []string{"event: response.completed\n", `data: {"type":"response.completed"}`, "\nevent: response.failed\n"} {
		if frames, err := b.Feed([]byte(part)); err != nil || len(frames) != 0 {
			t.Fatalf("emitted before blank line: %q, %v", frames, err)
		}
	}
	if frames, err := b.Feed([]byte("\n")); err != nil || len(frames) != 1 {
		t.Fatalf("missing event at blank line: %q, %v", frames, err)
	}
}

func TestResponsesSSEOnlyInitialBOMIsIgnored(t *testing.T) {
	const sample = `data: {"type":"response.completed","response":{"id":"example"}}` + "\n\n"
	const real = `data: {"type":"response.completed","response":{"id":"actual"}}` + "\n\n"
	for _, prefix := range []string{"\ufeff\ufeff", ": keep\n\n\ufeff", " ", "\t", "x-debug: "} {
		var b ResponsesSSEBuffer
		var data []string
		for _, part := range []string{prefix, sample, real} {
			events, err := b.Feed([]byte(part))
			if err != nil {
				t.Fatal(err)
			}
			for _, event := range events {
				if payload, ok := ResponsesSSEData(event); ok {
					data = append(data, string(payload))
				}
			}
		}
		if len(data) != 1 || !strings.Contains(data[0], `"id":"actual"`) {
			t.Fatalf("prefix %q yielded %q", prefix, data)
		}
	}
}
