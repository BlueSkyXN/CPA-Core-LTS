package executor

import (
	"bytes"
	"context"
	"io"
	"net/http"

	"github.com/MoeForge/moego/json"
	"github.com/MoeForge/moego/ojson"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/runtime/executor/helps"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/translator/common"
	core "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/usage"
	tr "github.com/router-for-me/CLIProxyAPI/v8/sdk/translator"
)

// Messages 的普通 tool_use 不在 server_tool_use 中。按调用 ID 统计，保留上游显式计数。
type ollamaToolCalls map[string]struct{}

func (calls ollamaToolCalls) observe(block ojson.Result) {
	if block.Get("type").Str == "tool_use" && block.Get("id").Str != "" {
		calls[block.Get("id").String()] = struct{}{}
	}
}

func (calls ollamaToolCalls) merge(detail *usage.Detail) {
	if len(calls) == 0 {
		return
	}
	if detail.ToolUsageDetails == nil {
		detail.ToolUsageDetails = &usage.ToolUsageDetails{}
	}
	if detail.ToolUsageDetails.ToolCallsRequested == nil {
		detail.ToolUsageDetails.ToolCallsRequested = usage.Int64Ptr(int64(len(calls)))
	}
}

func ollamaBadResponse(msg string) statusErr {
	return statusErr{code: http.StatusBadGateway, msg: msg, requestScoped: true, requestStop: true}
}

// 200 响应中的错误可能同时携带完整输出或工具参数，只取错误状态。
func ollamaResponseError(payload []byte, event string) error {
	if upstream, failed := openAICompatStreamDataError(payload, event); failed {
		upstream.msg = "Ollama Cloud returned an error in the response body"
		upstream.requestStop = true
		return upstream
	}
	return nil
}

func (w compatRequest) ollamaResponse(ctx context.Context, model string, body []byte, headers http.Header, reporter *helps.UsageReporter) (resp core.Response, err error) {
	detail := helps.ParsePluginExecutorResponseUsage(w.format.String(), body)
	defer func() {
		if err != nil {
			reporter.PublishFailureWithDetail(ctx, detail, err)
		} else {
			reporter.Publish(ctx, detail)
		}
	}()
	if !json.Valid(body) {
		return resp, ollamaBadResponse("invalid JSON from Ollama Cloud")
	}
	if err := ollamaResponseError(body, ""); err != nil {
		return resp, err
	}
	root := ojson.ParseBytes(body)
	if w.format == tr.FormatClaude {
		if root.Get("type").Str != "message" || !root.Get("content").IsArray() {
			return resp, ollamaBadResponse("invalid Ollama Cloud Messages response")
		}
		calls := ollamaToolCalls{}
		for _, block := range root.Get("content").Array() {
			calls.observe(block)
		}
		calls.merge(&detail)
	} else {
		status := root.Get("status").Str
		if !root.Get("output").IsArray() || (status != "" && status != "completed" && status != "incomplete") {
			return resp, ollamaBadResponse("invalid Ollama Cloud Responses result")
		}
		if w.patch.Active() {
			body, err = w.patch.Bridge.TransformNonStream(body)
			if err != nil {
				return resp, ollamaBadResponse(helps.ApplyPatchUpstreamErrorMessage)
			}
		}
	}
	var param any
	out := tr.TranslateNonStream(ctx, w.format, w.format, model, w.original, w.body, body, &param)
	if len(out) == 0 {
		return resp, ollamaBadResponse("empty Ollama Cloud response")
	}
	if w.format == tr.FormatOpenAIResponse {
		out = helps.EnsureResponsesUsageDetails(out)
	}
	return core.Response{Payload: out, Headers: headers.Clone()}, nil
}

func (e *OpenAICompatExecutor) ollamaStream(ctx context.Context, model string, w compatRequest, res *http.Response, reporter *helps.UsageReporter) *core.StreamResult {
	out := make(chan core.StreamChunk)
	go func() {
		defer close(out)
		defer res.Body.Close()
		var observed helps.StreamUsageBuffer
		observed.SetRequestPayload(w.body)
		calls := ollamaToolCalls{}
		var param any
		send := func(frame []byte) error {
			chunks := tr.TranslateStream(ctx, w.format, w.format, model, w.original, w.body, frame, &param)
			for _, chunk := range chunks {
				if len(chunk) == 0 {
					continue
				}
				select {
				case out <- core.StreamChunk{Payload: chunk}:
				case <-ctx.Done():
					return ctx.Err()
				}
			}
			return nil
		}
		err := e.readOllamaStream(ctx, res.Body, func(frame []byte) (bool, error) {
			return w.ollamaFrame(frame, reporter, &observed, calls, send)
		})
		if len(calls) > 0 {
			detail, _ := observed.Detail()
			calls.merge(&detail)
			observed.Observe(detail, true)
		}
		if err != nil {
			helps.RecordAPIResponseError(ctx, e.cfg, err)
			observed.PublishFailure(ctx, reporter, err)
			select {
			case out <- core.StreamChunk{Err: err}:
			case <-ctx.Done():
			}
			return
		}
		if !observed.Publish(ctx, reporter) {
			reporter.EnsurePublished(ctx)
		}
	}()
	return &core.StreamResult{Headers: res.Header.Clone(), Chunks: out}
}

// 按空行分帧。收到协议终帧立即结束，不能等待连接关闭或把裸 EOF 当成功。
func (e *OpenAICompatExecutor) readOllamaStream(ctx context.Context, r io.Reader, handle func([]byte) (bool, error)) error {
	var buffer helps.ResponsesSSEBuffer
	buf := make([]byte, 32*1024)
	for {
		n, err := r.Read(buf)
		if n > 0 {
			helps.AppendAPIResponseChunk(ctx, e.cfg, buf[:n])
			frames, frameErr := buffer.Feed(buf[:n])
			for _, frame := range frames {
				if terminal, handleErr := handle(frame); terminal || handleErr != nil {
					return handleErr
				}
			}
			if frameErr != nil {
				return ollamaBadResponse("invalid Ollama Cloud SSE frame")
			}
		}
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if err == nil {
			continue
		}
		if err != io.EOF {
			return err
		}
		if last := buffer.Finish(); len(last) > 0 {
			if terminal, handleErr := handle(append(last, '\n', '\n')); terminal || handleErr != nil {
				return handleErr
			}
		}
		return statusErr{code: http.StatusBadGateway, msg: "Ollama Cloud stream closed before its terminal event", cause: io.ErrUnexpectedEOF, streamTruncated: true}
	}
}

func (w compatRequest) ollamaFrame(frame []byte, reporter *helps.UsageReporter, observed *helps.StreamUsageBuffer, calls ollamaToolCalls, send func([]byte) error) (bool, error) {
	var name string
	for line := range bytes.SplitSeq(frame, []byte{'\n'}) {
		if event, ok := helps.ResponsesSSEEventField(line); ok {
			name = event
		}
	}
	payload, ok := helps.ResponsesSSEData(frame)
	if !ok || len(payload) == 0 {
		if helps.ResponsesSSEErrorEvent(name) {
			return false, ollamaBadResponse("Ollama Cloud returned an empty error event")
		}
		return false, nil
	}
	if !json.Valid(payload) || payload[0] != '{' {
		return false, ollamaBadResponse("invalid Ollama Cloud SSE data")
	}
	root := ojson.ParseBytes(payload)
	kind := root.Get("type").Str
	reporter.ObserveResponseModel(payload)
	helps.ObservePluginExecutorStreamTTFT(w.format.String(), reporter, payload)
	if w.format == tr.FormatClaude {
		observed.ObserveClaudeStream(payload)
		if kind == "content_block_start" {
			calls.observe(root.Get("content_block"))
		}
	} else {
		observed.ObserveResponsesStream(payload)
	}
	if err := ollamaResponseError(payload, name); err != nil {
		return false, err
	}
	// Responses 交付层也认可这一种混合成功帧。保留原始事件头和正文类型。
	status := root.Get("response.status").Str
	mixedDone := w.format == tr.FormatOpenAIResponse && name == "response.completed" && kind == "response.done" && status == "completed"
	if kind == "" || (name != "" && name != kind && name != "message" && !mixedDone) {
		return false, ollamaBadResponse("inconsistent Ollama Cloud SSE event type")
	}
	if w.format == tr.FormatClaude {
		return kind == "message_stop", send(frame)
	}
	terminal := kind == "response.completed" || kind == "response.incomplete" || kind == "response.done"
	if status == "failed" || status == "cancelled" || kind == "response.cancelled" ||
		(terminal && !root.Get("response").IsObject()) ||
		(kind == "response.done" && status != "completed") ||
		(kind == "response.completed" && status != "" && status != "completed") ||
		(kind == "response.incomplete" && status != "" && status != "incomplete") {
		return false, ollamaBadResponse("invalid Ollama Cloud response status")
	}
	if !w.patch.Active() {
		return terminal, send(helps.EnsureResponsesSSEUsageDetails(frame))
	}
	events, err := w.patch.Transform(payload)
	if err != nil || (terminal && w.patch.Finish() != nil) {
		return false, ollamaBadResponse(helps.ApplyPatchUpstreamErrorMessage)
	}
	for i, ev := range events {
		data := frame
		// 工具转换可以在原事件之前补发多帧，只有最后一帧继承上游的 id 等字段。
		if i+1 < len(events) {
			data = ollamaPatchFrame(nil, kind, ev)
		} else if !bytes.Equal(ev, payload) {
			data = ollamaPatchFrame(frame, kind, ev)
		}
		if err := send(helps.EnsureResponsesSSEUsageDetails(data)); err != nil {
			return false, err
		}
	}
	return terminal, nil
}

func ollamaPatchFrame(source []byte, sourceKind string, event []byte) []byte {
	// 多个 data 字段合成的 JSON 可能保留物理换行。只折叠字符串外的换行，
	// 让改写后的完整 JSON 落在同一条 data 行，补丁字符串中的转义换行保持不变。
	if bytes.IndexByte(event, '\n') >= 0 {
		event = bytes.ReplaceAll(event, []byte{'\n'}, []byte{' '})
	}
	kind := ojson.GetBytesNoCopy(event, "type").Str
	if len(source) == 0 {
		return common.SSEEventData(kind, event)
	}
	out := make([]byte, 0, len(event)+64)
	for line := range bytes.SplitSeq(source, []byte{'\n'}) {
		field, _, _ := bytes.Cut(line, []byte{':'})
		if len(line) == 0 || bytes.Equal(field, []byte("data")) || (kind != sourceKind && bytes.Equal(field, []byte("event"))) {
			continue
		}
		out = append(out, line...)
		out = append(out, '\n')
	}
	if kind != sourceKind {
		return common.AppendSSEEventBytes(out, kind, event, 2)
	}
	out = append(out, "data: "...)
	out = append(out, event...)
	return append(out, '\n', '\n')
}
