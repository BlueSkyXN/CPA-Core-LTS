package executor

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"unicode"

	"github.com/MoeForge/moego/ojson"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/runtime/executor/helps"
	translatorcommon "github.com/router-for-me/CLIProxyAPI/v8/internal/translator/common"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/util"
	sdktranslator "github.com/router-for-me/CLIProxyAPI/v8/sdk/translator"
)

const (
	oaiBrowserCompleteQuotedPrefix    = `::browser-complete{title="`
	oaiBrowserCompleteMaxTextBytes    = 512
	oaiBrowserCompleteMaxEvents       = oaiBrowserCompleteMaxTextBytes + 32
	oaiBrowserCompleteMaxBufferedSize = 128 << 10
)

// Chat Completions has no message phase. Only restore the Codex browser
// directive after a corresponding tool result, never for quoted examples.
// The original request is already held by the executor; inspect its potentially
// large history only when an entire assistant message matches the directive.
type oaiBrowserCompleteStream struct {
	original  []byte
	matchedID string
	pending   *oaiBrowserCompletePending
}

type oaiBrowserCompletePending struct {
	itemID string
	events [][]byte
	bytes  int
	text   strings.Builder
}

func newOAIBrowserCompleteStream(headers http.Header, responseFormat sdktranslator.Format, originalPayload []byte) *oaiBrowserCompleteStream {
	if responseFormat != sdktranslator.FormatOpenAIResponse || !helps.IsCodexUserAgent(headers) {
		return nil
	}
	return &oaiBrowserCompleteStream{original: originalPayload}
}

// For SSE, only project an item already identified by both its added and
// done events. Do not retroactively change the phase of a flushed candidate.
func (s *oaiBrowserCompleteStream) adaptOutput(payload []byte, path string) []byte {
	if s == nil || !bytes.Contains(payload, []byte("::browser-complete")) {
		return payload
	}
	for i, item := range ojson.GetBytesNoCopy(payload, path).Array() {
		if !oaiBrowserCompleteCompletedMarker(item) {
			continue
		}
		if path == "output" {
			if !oaiBrowserCompleteTurnHasCUA(s.original) {
				return payload
			}
		} else if s.matchedID == "" || item.Get("id").String() != s.matchedID {
			continue
		}
		updated, err := ojson.SetBytes(payload, fmt.Sprintf("%s.%d.phase", path, i), "commentary")
		if err == nil {
			return updated
		}
		break
	}
	return payload
}

// Process adapts one built-in translator Responses SSE event; normal chunks pass through without slice allocation.
func (s *oaiBrowserCompleteStream) Process(chunk []byte, emit func([]byte) bool) bool {
	if s == nil {
		return emit(chunk)
	}
	// The built-in translator emits exactly one event per chunk. Once a
	// candidate diverges, do not parse the rest of the normal text deltas.
	if s.pending == nil {
		if s.matchedID != "" {
			if !bytes.HasPrefix(chunk, []byte("event: response.completed\n")) {
				return emit(chunk)
			}
		} else if !bytes.HasPrefix(chunk, []byte("event: response.output_item.added\n")) {
			return emit(chunk)
		}
	}
	data, root, ok := oaiBrowserCompleteFrame(chunk)
	if !ok {
		return s.pass(chunk, emit)
	}
	typ := root.Get("type").String()
	switch typ {
	case "response.output_item.added":
		item := root.Get("item")
		id := strings.TrimSpace(item.Get("id").String())
		if item.Get("type").String() != "message" || item.Get("role").String() != "assistant" || id == "" || item.Get("phase").Exists() || len(chunk) > oaiBrowserCompleteMaxBufferedSize {
			return s.pass(chunk, emit)
		}
		if !s.Flush(emit) {
			return false
		}
		s.pending = &oaiBrowserCompletePending{itemID: id, events: [][]byte{chunk}, bytes: len(chunk)}
		return true
	case "response.content_part.added", "response.output_text.delta", "response.output_text.done", "response.content_part.done":
		if s.pending == nil || !s.pending.matches(root) {
			return s.pass(chunk, emit)
		}
		if typ == "response.output_text.delta" {
			delta := root.Get("delta").String()
			if s.pending.text.Len()+len(delta) > oaiBrowserCompleteMaxTextBytes {
				return s.pass(chunk, emit)
			}
			s.pending.text.WriteString(delta)
			if !oaiBrowserCompletePlausible(s.pending.text.String()) {
				return s.pass(chunk, emit)
			}
		}
		if !s.pending.append(chunk) {
			return s.pass(chunk, emit)
		}
		return true
	case "response.output_item.done":
		item := root.Get("item")
		if s.pending == nil || !s.pending.matches(root) || !s.pending.accepts(item) || !oaiBrowserCompleteTurnHasCUA(s.original) {
			return s.pass(chunk, emit)
		}
		s.matchedID = s.pending.itemID
		s.pending.events[0] = oaiBrowserCompleteWithItemPhase(s.pending.events[0])
		return s.Flush(emit) && emit(oaiBrowserCompleteWithItemPhase(chunk))
	case "response.completed":
		if updated := s.adaptOutput(data, "response.output"); !bytes.Equal(updated, data) {
			chunk = translatorcommon.SSEEventData(typ, updated)
		}
		return s.pass(chunk, emit)
	default:
		return s.pass(chunk, emit)
	}
}

// Flush forwards unresolved candidate events unchanged and in order.
func (s *oaiBrowserCompleteStream) Flush(emit func([]byte) bool) bool {
	if s == nil || s.pending == nil {
		return true
	}
	events := s.pending.events
	s.pending = nil
	for _, event := range events {
		if !emit(event) {
			return false
		}
	}
	return true
}

func (s *oaiBrowserCompleteStream) pass(chunk []byte, emit func([]byte) bool) bool {
	return s.Flush(emit) && emit(chunk)
}

func (p *oaiBrowserCompletePending) matches(root ojson.Result) bool {
	id := strings.TrimSpace(root.Get("item_id").String())
	if id == "" {
		id = strings.TrimSpace(root.Get("item.id").String())
	}
	return id != "" && id == p.itemID
}

func (p *oaiBrowserCompletePending) append(chunk []byte) bool {
	if len(p.events) >= oaiBrowserCompleteMaxEvents || p.bytes+len(chunk) > oaiBrowserCompleteMaxBufferedSize {
		return false
	}
	p.events = append(p.events, chunk)
	p.bytes += len(chunk)
	return true
}

func (p *oaiBrowserCompletePending) accepts(item ojson.Result) bool {
	return oaiBrowserCompleteCompletedMarker(item) && item.Get("content.0.text").String() == p.text.String()
}

func oaiBrowserCompleteMessageText(item ojson.Result) (string, bool) {
	content := item.Get("content")
	if !content.IsArray() {
		return "", false
	}
	parts := content.Array()
	if len(parts) != 1 || parts[0].Get("type").String() != "output_text" {
		return "", false
	}
	return parts[0].Get("text").String(), true
}

func oaiBrowserCompleteCompletedMarker(item ojson.Result) bool {
	if item.Get("type").String() != "message" || item.Get("role").String() != "assistant" || item.Get("status").String() != "completed" || item.Get("phase").Exists() {
		return false
	}
	text, ok := oaiBrowserCompleteMessageText(item)
	if !ok {
		return false
	}
	return oaiBrowserCompleteMarker(text)
}

func oaiBrowserCompleteWithItemPhase(chunk []byte) []byte {
	data, root, ok := oaiBrowserCompleteFrame(chunk)
	if !ok || root.Get("item.phase").Exists() {
		return chunk
	}
	updated, err := ojson.SetBytes(data, "item.phase", "commentary")
	if err != nil {
		return chunk
	}
	return translatorcommon.SSEEventData(root.Get("type").String(), updated)
}

func oaiBrowserCompleteFrame(chunk []byte) ([]byte, ojson.Result, bool) {
	if !bytes.HasPrefix(chunk, []byte("event: ")) {
		return nil, ojson.Result{}, false
	}
	_, rest, ok := bytes.Cut(chunk, []byte("\ndata: "))
	if !ok {
		return nil, ojson.Result{}, false
	}
	data, tail, ok := bytes.Cut(rest, []byte("\n\n"))
	if !ok || len(bytes.TrimSpace(tail)) != 0 || len(data) == 0 || !json.Valid(data) {
		return nil, ojson.Result{}, false
	}
	return data, util.ParseGJSONBytesNoCopy(data), true
}

func oaiBrowserCompleteMarker(text string) bool {
	if len(text) > oaiBrowserCompleteMaxTextBytes {
		return false
	}
	text = strings.TrimSpace(text)
	if !strings.HasPrefix(text, oaiBrowserCompleteQuotedPrefix) || !strings.HasSuffix(text, `"}`) {
		return false
	}
	// Decode just the quoted title. This rejects trailing fields and invalid escapes.
	var title string
	raw := text[len(oaiBrowserCompleteQuotedPrefix)-1 : len(text)-1]
	return json.Unmarshal([]byte(raw), &title) == nil && strings.TrimSpace(title) != "" && !strings.ContainsAny(title, "\r\n")
}

func oaiBrowserCompletePlausible(text string) bool {
	if len(text) > oaiBrowserCompleteMaxTextBytes {
		return false
	}
	trimmed := strings.TrimLeftFunc(text, unicode.IsSpace)
	if len(trimmed) <= len(oaiBrowserCompleteQuotedPrefix) {
		return strings.HasPrefix(oaiBrowserCompleteQuotedPrefix, trimmed)
	}
	if !strings.HasPrefix(trimmed, oaiBrowserCompleteQuotedPrefix) {
		return false
	}
	rest := trimmed[len(oaiBrowserCompleteQuotedPrefix):]
	for i := 0; i < len(rest); i++ {
		if rest[i] == '\\' {
			i++
			continue
		}
		if rest[i] == '"' {
			tail := rest[i+1:]
			return tail == "" || (tail[0] == '}' && strings.TrimSpace(tail[1:]) == "")
		}
		if rest[i] < 0x20 {
			return false
		}
	}
	return true
}

func oaiBrowserCompleteTurnHasCUA(payload []byte) bool {
	if !bytes.Contains(payload, []byte("mcp__cua_repl")) {
		return false
	}
	input := util.ParseGJSONBytesNoCopy(payload).Get("input")
	if !input.IsArray() {
		return false
	}
	items := input.Array()
	// Ignore previous turns and previously closed browser activities. Other
	// tools can intervene between a CUA result and its completion message.
	turnStart := -1
	for i := len(items) - 1; i >= 0; i-- {
		item := items[i]
		if typ := item.Get("type").String(); typ != "" && typ != "message" {
			continue
		}
		if item.Get("role").String() == "user" {
			turnStart = i
			break
		}
	}
	if turnStart < 0 {
		return false
	}
	calls := make(map[string]struct{})
	hasOutput := false
	for _, item := range items[turnStart+1:] {
		if oaiBrowserCompleteAssistantBoundary(item) {
			clear(calls)
			hasOutput = false
			continue
		}
		switch item.Get("type").String() {
		case "function_call", "custom_tool_call":
			if oaiBrowserCompleteIsCUACall(item) {
				if id := translatorcommon.ExtractResponsesCallID(item); id != "" {
					calls[id] = struct{}{}
				}
			}
		case "function_call_output", "custom_tool_call_output":
			if id := translatorcommon.ExtractResponsesCallID(item); id != "" {
				if _, ok := calls[id]; ok {
					hasOutput = true
				}
			}
		}
	}
	return hasOutput
}

func oaiBrowserCompleteAssistantBoundary(item ojson.Result) bool {
	itemType := item.Get("type").String()
	if (itemType != "" && itemType != "message") || item.Get("role").String() != "assistant" {
		return false
	}
	if item.Get("phase").String() == "final_answer" {
		return true
	}
	if status := item.Get("status").String(); status != "" && status != "completed" {
		return false
	}
	text, ok := oaiBrowserCompleteMessageText(item)
	if !ok {
		return false
	}
	return oaiBrowserCompleteMarker(text)
}

func oaiBrowserCompleteIsCUACall(item ojson.Result) bool {
	name := strings.TrimSpace(item.Get("name").String())
	namespace := strings.TrimSpace(item.Get("namespace").String())
	return (namespace == "mcp__cua_repl" && name == "js") ||
		(namespace == "" && (name == "mcp__cua_repl__js" || name == "mcp__cua_repl.js"))
}
