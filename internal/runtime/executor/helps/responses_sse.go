package helps

import (
	"bytes"
	"errors"

	"github.com/MoeForge/moego/json"
)

// frameResponsesLine 仅用于内置执行器已经划好边界的字段。完整 data 表示一条事件。
func frameResponsesLine(line []byte) []byte {
	if len(line) == 0 || bytes.HasSuffix(line, []byte("\n\n")) || bytes.HasSuffix(line, []byte("\r\n\r\n")) {
		return line
	}
	suffix := "\n"
	if bytes.HasPrefix(line, []byte("data:")) {
		if !bytes.HasSuffix(line, []byte("\n")) {
			suffix = "\n\n"
		}
	} else if bytes.HasSuffix(line, []byte("\n")) {
		return line
	}
	return append(line[:len(line):len(line)], suffix...)
}

// ResponsesSSEBuffer 只按 SSE 的空行组帧。一次读取可以包含任意数量的字段或事件片段。
// 复用 RelaySSEBuffer 的增量扫描，但不根据第一个字段名推断是否为 SSE。
type ResponsesSSEBuffer struct {
	// Websocket 允许明确的 WebSocket 消息独立携带 JSON，HTTP 分片没有这种语义。
	Websocket  bool
	relay      RelaySSEBuffer
	previousCR bool
	started    bool
}

// HasPending 表示还有未到达空行的事件片段。
func (b *ResponsesSSEBuffer) HasPending() bool { return len(b.relay.pending) > 0 }

// Feed 统一 LF、CRLF 和 CR。收到 CR 即可处理，下一块开头配对的 LF 不重复计算。
func (b *ResponsesSSEBuffer) Feed(chunk []byte) ([][]byte, error) {
	if len(chunk) == 0 {
		return nil, nil
	}
	if b.previousCR {
		chunk = bytes.TrimPrefix(chunk, []byte{'\n'})
		b.previousCR = false
	}
	if len(chunk) == 0 {
		return nil, nil
	}
	if bytes.IndexByte(chunk, '\r') >= 0 {
		b.previousCR = chunk[len(chunk)-1] == '\r'
		chunk = bytes.ReplaceAll(chunk, []byte("\r\n"), []byte("\n"))
		chunk = bytes.ReplaceAll(chunk, []byte("\r"), []byte("\n"))
	}
	if b.Websocket && !b.HasPending() {
		raw := bytes.TrimSpace(chunk)
		if data, ok := bytes.CutPrefix(raw, []byte("data:")); ok {
			raw = bytes.TrimSpace(data)
		}
		if len(raw) > 0 && raw[0] == '{' && json.Valid(raw) {
			b.started = true
			return [][]byte{chunk}, nil
		}
	}
	b.relay.sse = true
	var frames [][]byte
	for len(chunk) > 0 {
		n := min(len(chunk), StreamScannerBuffer-len(b.relay.pending))
		if n == 0 {
			b.relay.Finish()
			return frames, errors.New("Responses SSE event exceeds the stream buffer limit")
		}
		next := b.relay.Feed(chunk[:n])
		if len(next) > 0 && !b.started {
			next[0] = b.firstFrame(next[0])
		}
		frames = append(frames, next...)
		chunk = chunk[n:]
	}
	return frames, nil
}

// 在完整帧上检查流首，BOM 的三个字节也可能分属三次读取。
func (b *ResponsesSSEBuffer) firstFrame(frame []byte) []byte {
	b.started = true
	return normalizeSSEStart(frame)
}

// 只解码流首的一个 BOM。若实际字段名也以 U+FEFF 开头，转发该未知字段时
// 必须保留它前面的标记，否则下一层会再去掉一个字符并误认成 data 或 event。
func normalizeSSEStart(first []byte) []byte {
	const bom = "\ufeff"
	if rest, ok := bytes.CutPrefix(first, []byte(bom)); ok && !bytes.HasPrefix(rest, []byte(bom)) {
		return rest
	}
	return first
}

// ResponsesSSEEventField 只匹配大小写和位置均准确的 event 字段。无冒号时清空事件名。
func ResponsesSSEEventField(line []byte) (string, bool) {
	line = bytes.TrimSuffix(line, []byte{'\r'})
	if value, ok := bytes.CutPrefix(line, []byte("event:")); ok {
		// SSE 只移除冒号后的一个 ASCII 空格，其余空白属于事件名。
		return string(bytes.TrimPrefix(value, []byte{' '})), true
	}
	return "", bytes.Equal(line, []byte("event"))
}

// ResponsesSSEErrorEvent 供 Codex 终帧统计和 HTTP 交付共同判断显式错误头。
func ResponsesSSEErrorEvent(eventType string) bool {
	switch eventType {
	case "response.failed", "response.error", "error":
		return true
	default:
		return false
	}
}

// Finish 在上游确实关闭后保留无尾部空行的最后一条消息，不补字段间换行。
func (b *ResponsesSSEBuffer) Finish() []byte {
	b.previousCR = false
	if tail := b.relay.Finish(); len(tail) > 0 {
		if !b.started {
			return b.firstFrame(tail[0])
		}
		return tail[0]
	}
	return nil
}

// ResponsesSSEData 只接受行首的 data 字段。多行数据先组合成一个 JSON 值再解析。
func ResponsesSSEData(frame []byte) ([]byte, bool) {
	var payload []byte
	found := false
	for line := range bytes.SplitSeq(frame, []byte{'\n'}) {
		line = bytes.TrimSuffix(line, []byte{'\r'})
		value, ok := bytes.CutPrefix(line, []byte("data:"))
		if !ok {
			if !bytes.Equal(line, []byte("data")) {
				continue
			}
			value = nil
		}
		value = bytes.TrimPrefix(value, []byte{' '})
		if !found {
			// 单行直接借用帧内容，出现第二行时再分配，避免改写原帧。
			payload = value[:len(value):len(value)]
			found = true
			continue
		}
		payload = append(payload, '\n')
		payload = append(payload, value...)
	}
	return bytes.TrimSpace(payload), found
}

// ObserveResponsesFrameUsage 供直接执行和按账号执行的插件共用，控制行及无效数据不参与统计。
func ObserveResponsesFrameUsage(frame []byte, buffer *StreamUsageBuffer) {
	payload, found := ResponsesSSEData(frame)
	if !found {
		// 空行结束的事件没有 data 时不产生消息。独立 JSON 仅由明确的消息边界或 EOF 交付。
		if bytes.HasSuffix(frame, []byte("\n\n")) {
			return
		}
		payload = bytes.TrimSpace(frame)
	}
	if len(payload) == 0 || payload[0] != '{' || !json.Valid(payload) {
		return
	}
	// 合法 JSON 中物理换行只可能是字符串之外的空白，原始事件本身保持不变。
	if bytes.IndexByte(payload, '\n') >= 0 {
		payload = bytes.ReplaceAll(payload, []byte{'\n'}, []byte{' '})
	}
	ObservePluginExecutorStreamUsage("openai-response", payload, buffer)
}
