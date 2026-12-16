package executor

import (
	"bytes"
	"context"
	"net/http"
	"strings"

	"github.com/MoeForge/moego/ojson"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/runtime/executor/helps"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/thinking"
	auth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	x "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
	tr "github.com/router-for-me/CLIProxyAPI/v8/sdk/translator"
)

type summaryExecutor interface {
	Identifier() string
	Execute(context.Context, *auth.Auth, x.Request, x.Options) (x.Response, error)
}

type summaryTurnKey struct{}

func isSummaryTurn(ctx context.Context) bool {
	return ctx != nil && ctx.Value(summaryTurnKey{}) == true
}

func requestsCompaction(req x.Request, opts x.Options) bool {
	return opts.Alt == "responses/compact" || helps.HasResponsesCompactionTriggerRequest(req, opts)
}

func invalidSummary() error {
	return statusErr{code: http.StatusBadGateway, msg: "upstream returned an incomplete or invalid compaction summary", requestStop: true}
}

func unsafeSummaryTools() error {
	return statusErr{code: http.StatusBadRequest, msg: "tool execution is not allowed during compaction", requestStop: true}
}

// The inner, non-streaming execution owns the only usage reporter. A plugin can
// still take over before any provider call, or seal the validated text.
func executeStandardCompaction(ctx context.Context, cfg *config.Config, ex summaryExecutor, a *auth.Auth, req x.Request, opts x.Options) (x.Response, error) {
	spec := helps.ResolveCompactionPromptSpec(cfg)
	model := thinking.ParseSuffix(req.Model).ModelName
	provider := ex.Identifier()
	source := helps.ResponsesCompactionSourcePayload(req, opts)
	decision := spec.EvaluatePluginCompaction(ctx, provider, req, opts, model, source)
	if err := helps.PluginCompactionRejectionError(decision); err != nil {
		return x.Response{}, err
	}
	if helps.PluginCompactionHasTakeover(decision) {
		return helps.BuildPluginCompactionResponse(ctx, nil, a, provider, req, opts, model, decision)
	}
	if !decision.Handled || len(bytes.TrimSpace(decision.SummaryBody)) == 0 {
		if err := validateCodexLocalCompactionSource(ctx, source); err != nil {
			return x.Response{}, err
		}
	}
	payload, err := spec.PrepareRoutedSummary(source, model, decision)
	if err != nil {
		return x.Response{}, statusErr{code: http.StatusBadRequest, msg: err.Error()}
	}
	inner := req
	inner.Payload = payload
	inner.Format = tr.FormatOpenAIResponse
	o := opts
	o.Alt, o.Stream, o.OriginalRequest, o.CompactionHooks = "", false, nil, nil
	o.SourceFormat, o.ResponseFormat = tr.FormatOpenAIResponse, tr.FormatOpenAIResponse
	if ctx == nil {
		ctx = context.Background()
	}
	ctx = helps.WithSummaryExecution(ctx)
	summary, err := ex.Execute(context.WithValue(ctx, summaryTurnKey{}, true), a, inner, o)
	if err != nil {
		return x.Response{}, err
	}
	if summary.Incomplete {
		return x.Response{}, invalidSummary()
	}
	sealed, err := helps.BuildResponsesCompactionResponseFromSummaryWithHooks(ctx, provider, req.Model, model, opts, decision, summary.Payload)
	if err != nil {
		return x.Response{}, invalidSummary()
	}
	return x.Response{Payload: sealed, Headers: helps.MergeCompactionHeaders(summary.Headers, decision.Headers), Metadata: summary.Metadata}, nil
}

func streamStandardCompaction(ctx context.Context, cfg *config.Config, ex summaryExecutor, a *auth.Auth, req x.Request, opts x.Options) (*x.StreamResult, error) {
	if opts.Alt == "responses/compact" {
		return nil, statusErr{code: http.StatusBadRequest, msg: "streaming not supported for /responses/compact"}
	}
	sealed, err := executeStandardCompaction(ctx, cfg, ex, a, req, opts)
	if err != nil {
		return nil, err
	}
	return helps.LocalCompactionStream(ctx, thinking.ParseSuffix(req.Model).ModelName, sealed)
}

func validateResponsesSummary(body []byte) error {
	if helps.ValidateResponsesCompactionSummaryStatus(body) != nil || helps.ValidateSummaryOutput(body) != nil {
		return invalidSummary()
	}
	text, err := helps.ExtractAntigravitySummaryText(body)
	if err != nil || strings.TrimSpace(text) == "" {
		return invalidSummary()
	}
	return nil
}

func validateChatSummary(body []byte) error {
	if !ojson.ValidBytes(body) {
		return invalidSummary()
	}
	choices := ojson.GetBytesNoCopy(body, "choices").Array()
	if len(choices) != 1 || choices[0].Get("finish_reason").Str != "stop" {
		return invalidSummary()
	}
	m := choices[0].Get("message")
	if strings.TrimSpace(m.Get("content").Str) == "" || m.Get("tool_calls.0").Exists() || m.Get("function_call").IsObject() || m.Get("refusal").Str != "" {
		return invalidSummary()
	}
	return nil
}

func chatSummaryToolsSafe(doc *ojson.Doc, responses bool) bool {
	if doc.Get("tool_choice").Str != "none" || doc.Get("functions").Exists() || doc.Get("web_search_options").Exists() {
		return false
	}
	tools := doc.Get("tools")
	if tools.Exists() && !tools.IsArray() {
		return false
	}
	for _, tool := range tools.Array() {
		switch tool.Get("type").Str {
		case "function":
		case "custom", "namespace":
			if !responses {
				return false
			}
		default:
			return false
		}
	}
	return true
}
