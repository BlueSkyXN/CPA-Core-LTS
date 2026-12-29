package executor

import (
	"context"
	"net/http"
	"strconv"
	"strings"

	"github.com/MoeForge/moego/ojson"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/runtime/executor/helps"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/signature"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/util"
	coreauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	core "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
	tr "github.com/router-for-me/CLIProxyAPI/v8/sdk/translator"
)

// 每次请求在发出前选择一次协议。消费响应时使用同一个选择，不对已发送的请求跨协议重试。
type compatRequest struct {
	format         tr.Format
	endpoint       string
	original, body []byte
	native         bool
	patch          *helps.ApplyPatchResponsesState
}

func (e *OpenAICompatExecutor) checkResponsesControls(auth *coreauth.Auth, payload []byte, opts core.Options) error {
	if opts.Alt == "responses/compact" || (opts.SourceFormat != tr.FormatOpenAIResponse && opts.SourceFormat != tr.FormatCodex) {
		return nil
	}
	if helps.IsOllamaCloud(e.Identifier(), auth) && opts.SourceFormat == tr.FormatOpenAIResponse {
		controls, err := util.InspectResponsesControls(payload)
		if err != nil {
			return statusErr{code: http.StatusBadRequest, msg: err.Error(), requestScoped: true, requestStop: true}
		}
		if controls.HasAsyncTools || controls.HasConfigurationUpdate || controls.HasCompactionTrigger {
			return statusErr{code: http.StatusBadRequest, msg: "Ollama Cloud requires synchronous tools and request-level settings without input controls", requestScoped: true, requestStop: true}
		}
		return nil
	}
	if err := util.RequireChatRepresentableResponses(payload); err != nil {
		return statusErr{code: http.StatusBadRequest, msg: err.Error()}
	}
	return nil
}

func (e *OpenAICompatExecutor) prepareCompatRequest(ctx context.Context, auth *coreauth.Auth, req core.Request, opts core.Options, baseModel, baseURL string, compat *config.OpenAICompatibility, stream bool) (compatRequest, error) {
	from := opts.SourceFormat
	w := compatRequest{format: tr.FormatOpenAI, endpoint: "/chat/completions", original: helps.ApplyPatchOriginalRequest(req, opts)}
	if opts.Alt == "responses/compact" && !stream {
		w.format, w.endpoint = tr.FormatOpenAIResponse, "/responses/compact"
	} else if helps.IsOllamaCloud(e.Identifier(), auth) && !isSummaryTurn(ctx) {
		if from == tr.FormatOpenAIResponse {
			if err := ollamaCheckHistory(ctx, req.Payload); err != nil {
				return w, err
			}
		}
		if core.ResponseFormatOrSource(opts) == from {
			switch from {
			case tr.FormatOpenAIResponse:
				if !ollamaRequiresChat(req.Payload) {
					portable, err := helps.PrepareCodexMultiAgentV2PortableInput(ctx, opts.Headers, req.Payload, e.cfg)
					if err != nil {
						return w, err
					}
					req.Payload = portable
					w.format, w.endpoint, w.native = from, "/responses", true
				}
			case tr.FormatClaude:
				w.format, w.endpoint, w.native = from, "/messages", true
			}
		}
	}
	targetModel := resolveResponsesSignatureTargetModel(baseModel, req, opts)
	baseline, translated, changed, err := helps.TranslateRequestPairWithAPIKeyModelCompatibilityAndUpdateIntent(e.translationContext(ctx, auth), opts.Headers, e.cfg, from, w.format, targetModel, w.original, req.Payload, stream || opts.Stream, helps.APIKeyModelIsCompat(req))
	if err != nil {
		return w, err
	}
	baseline = helps.SetStringIfDifferent(baseline, "model", baseModel)
	doc := ojson.NewDoc(translated)
	helps.SetStringIfDifferentDoc(doc, "model", baseModel)
	to := w.format.String()
	if err = helps.ApplyOpenAICompatThinkingDoc(ctx, e.cfg, auth, doc, req, opts, from.String(), to, e.Identifier(), changed); err != nil {
		return w, err
	}
	requested := helps.PayloadRequestedModel(opts, req.Model)
	if !w.native {
		if helps.ShouldNormalizeOpenAIToolResultsForModel(compat, baseModel, requested) {
			helps.NormalizeOpenAIToolResultsTextOnlyDoc(doc)
		}
		if opts.Alt != "responses/compact" {
			helps.NormalizeOpenAIMaxTokensDoc(doc, helps.ShouldUseMaxCompletionTokensForModel(compat, baseModel, requested))
			if err = e.applyPromptCacheKeyWithCompatDoc(ctx, auth, compat, from, baseModel, req, opts, doc); err != nil {
				return w, err
			}
		} else if !stream {
			_ = doc.Delete("stream")
			sanitizeOpenAIResponsesReasoningEncryptedContentWithCompatModelAndBaseURLDoc(ctx, "openai compat executor", doc, true, targetModel, baseURL)
		}
		if stream {
			helps.SetBoolIfDifferentDoc(doc, "stream_options.include_usage", true)
		}
	}
	if isSummaryTurn(ctx) {
		_ = doc.Set("tool_choice", "none")
	}
	policyPayload := doc.Bytes()
	helps.ApplyPayloadConfigWithRequestDoc(e.cfg, baseModel, to, from.String(), "", doc, baseline, requested, helps.PayloadRequestPath(opts), opts.Headers, auth.AuthKind())
	if isSummaryTurn(ctx) && !chatSummaryToolsSafe(doc, false) {
		return w, unsafeSummaryTools()
	}
	w.body = helps.ProtectConfiguredEffort(e.cfg, policyPayload, doc.Bytes(), to, e.Identifier(), req, opts)
	if w.native {
		if err = w.prepareOllamaBody(ctx, stream); err != nil {
			return w, err
		}
	}
	return w, nil
}

// 只有本地工具需要 Chat 转换器提供声明、历史和返回值的整套映射时才回退。
// 原生 function、namespace 和 apply_patch 继续使用 Responses。
func ollamaRequiresChat(body []byte) bool {
	root := util.ParseGJSONBytesNoCopy(body)
	for _, item := range root.Get("input").Array() {
		switch item.Get("type").String() {
		case "additional_tools", "shell_call", "shell_call_output":
			return true
		case "tool_search_call", "tool_search_output":
			if util.IsResponsesClientToolSearchItem(item) {
				return true
			}
		case "custom_tool_call":
			if strings.TrimSpace(item.Get("name").String()) != "apply_patch" {
				return true
			}
		}
	}
	if root.Get("additional_tools").IsArray() {
		return true
	}
	for _, tool := range root.Get("tools").Array() {
		if util.IsResponsesClientToolSearchDeclaration(tool) || tool.Get("type").String() == "shell" {
			return true
		}
	}
	for _, d := range util.CollectResponsesToolWinners(root) {
		if d.Tool.Get("type").String() == "custom" && strings.TrimSpace(d.Tool.Get("name").String()) != "apply_patch" {
			return true
		}
	}
	return false
}

// WebSocket 层可在本地补齐历史。仍带父响应 ID 的请求不能靠删除 ID 冒充完整对话。
func ollamaCheckHistory(ctx context.Context, body []byte) error {
	root := util.ParseGJSONBytesNoCopy(body)
	if strings.TrimSpace(root.Get("previous_response_id").String()) == "" && root.Get("conversation").Type == ojson.Null && root.Get("type").String() != "response.append" {
		return nil
	}
	if core.DownstreamWebsocket(ctx) {
		return &core.UpstreamWebsocketTurnError{FullContextRequired: true, EventID: root.Get("event_id").String()}
	}
	return statusErr{code: http.StatusBadRequest, msg: "Ollama Cloud requires full input without previous_response_id or conversation", requestScoped: true, requestStop: true}
}

func (w *compatRequest) prepareOllamaBody(ctx context.Context, stream bool) error {
	doc := ojson.NewDoc(w.body)
	helps.SetBoolIfDifferentDoc(doc, "stream", stream)
	switch w.format {
	case tr.FormatClaude:
		signature.RestoreCodexCommentaryMarkersDoc(doc)
	case tr.FormatOpenAIResponse:
		if err := ollamaCheckHistory(ctx, doc.Bytes()); err != nil {
			return err
		}
		// 客户端工作区信息和其他服务签发的推理密文不能用于 Ollama 的无状态续接。
		_ = doc.Delete("client_metadata")
		items := doc.Get("input").Array()
		for i := len(items) - 1; i >= 0; i-- {
			item := items[i]
			if item.Get("type").Str != "reasoning" || !item.Get("encrypted_content").Exists() {
				continue
			}
			path := "input." + strconv.Itoa(i)
			if openaiResponsesReasoningSummaryIsEmpty(item.Get("summary")) && openaiResponsesReasoningSummaryIsEmpty(item.Get("content")) {
				_ = doc.Delete(path)
			} else {
				_ = doc.Delete(path + ".encrypted_content")
			}
		}
		// 在改写声明之前记录客户端的真实工具类型，普通同名函数不得被还原成自定义工具。
		w.patch = helps.NewApplyPatchResponsesState(w.format, w.original, w.original)
		if err := helps.NormalizeApplyPatchResponsesRequestDoc(doc); err != nil {
			return statusErr{code: http.StatusBadRequest, msg: err.Error(), requestScoped: true, requestStop: true}
		}
	}
	w.body = doc.Bytes()
	return nil
}
