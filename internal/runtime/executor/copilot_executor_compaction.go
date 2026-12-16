package executor

import (
	"context"
	"net/http"
	"time"

	"github.com/MoeForge/moego/ojson"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/auth/copilot"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/runtime/executor/helps"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/thinking"
	auth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	x "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
	tr "github.com/router-for-me/CLIProxyAPI/v8/sdk/translator"
)

func (e *CopilotExecutor) expandCompaction(ctx context.Context, a *auth.Auth, req *x.Request, opts *x.Options) error {
	if err := helps.RejectSyntheticCompactionPreviousResponseID(ctx, req.Payload); err != nil && !requestsCompaction(*req, *opts) {
		return err
	}
	if !helps.HasResponsesCompactionItem(req.Payload) && !helps.HasResponsesCompactionItem(opts.OriginalRequest) {
		return nil
	}
	spec := helps.ResolveCompactionPromptSpec(e.cfg)
	if a != nil && copilot.ModelTier(thinking.ParseSuffix(req.Model).ModelName) == "" && e.resolveRoute(a, *req, time.Now()).route.Format == tr.FormatOpenAIResponse {
		return compactionExpandError(spec.ExpandRecognizedResponsesCompactionCapsulesWithContext(ctx, req, opts, e.Identifier()))
	}
	return compactionExpandError(spec.ExpandResponsesCompactionCapsulesWithContext(ctx, req, opts, e.Identifier()))
}

func prepareCopilotSummaryTools(doc *ojson.Doc, route copilot.Route) {
	if route.Format == tr.FormatClaude {
		finalizeClaudeCompactionSummaryBodyDoc(doc)
		if limit := int64(route.NonStreamingOutput); limit > 0 && (doc.Get("max_tokens").Int() > limit || !doc.Get("max_tokens").Exists()) {
			_ = doc.Set("max_tokens", limit)
		}
		return
	}
	_ = doc.Set("tool_choice", "none")
}

func copilotSummaryToolsSafe(doc *ojson.Doc, route copilot.Route) bool {
	if route.Format == tr.FormatClaude {
		return claudeSummaryToolsSafe(doc)
	}
	return chatSummaryToolsSafe(doc, route.Format == tr.FormatOpenAIResponse)
}

func validateCopilotSummary(format tr.Format, body []byte) error {
	switch format {
	case tr.FormatClaude:
		return validateClaudeCompactionCompletion(body)
	case tr.FormatOpenAI:
		return validateChatSummary(body)
	case tr.FormatOpenAIResponse:
		return validateResponsesSummary(body)
	default:
		return statusErr{code: http.StatusBadRequest, msg: "no summary route for this protocol"}
	}
}
