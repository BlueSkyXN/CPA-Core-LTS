package executor

import (
	"context"
	"net/http"

	"github.com/router-for-me/CLIProxyAPI/v8/internal/runtime/executor/helps"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/thinking"
	cliproxyauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	cliproxyexecutor "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
	sdktranslator "github.com/router-for-me/CLIProxyAPI/v8/sdk/translator"
)

// executeDevinResponsesCompaction handles Codex remote compaction v2 for the
// native Devin route. Devin has no native compaction endpoint, so the summary
// is generated with the same model through the normal Execute path and sealed
// into a CPA compaction capsule, mirroring the Kimi/Meta/OpenAI-compat routes.
func (e *DevinExecutor) executeDevinResponsesCompaction(ctx context.Context, auth *cliproxyauth.Auth, req cliproxyexecutor.Request, opts cliproxyexecutor.Options) (cliproxyexecutor.Response, error) {
	baseModel := thinking.ParseSuffix(req.Model).ModelName
	decision := helps.ResolveCompactionPromptSpec(e.cfg).EvaluatePluginCompaction(ctx, "devin", req, opts, baseModel, helps.ResponsesCompactionSourcePayload(req, opts))
	return e.executeDevinResponsesCompactionWithDecision(ctx, auth, req, opts, decision)
}

func (e *DevinExecutor) executeDevinResponsesCompactionWithDecision(ctx context.Context, auth *cliproxyauth.Auth, req cliproxyexecutor.Request, opts cliproxyexecutor.Options, decision cliproxyexecutor.CompactionHookResponse) (cliproxyexecutor.Response, error) {
	var resp cliproxyexecutor.Response
	baseModel := thinking.ParseSuffix(req.Model).ModelName
	if errReject := helps.PluginCompactionRejectionError(decision); errReject != nil {
		return resp, errReject
	}
	if helps.PluginCompactionHasTakeover(decision) {
		return helps.BuildPluginCompactionResponse(ctx, nil, auth, "devin", req, opts, baseModel, decision)
	}
	if !decision.Handled || len(decision.SummaryBody) == 0 {
		if err := validateCodexLocalCompactionSource(ctx, helps.ResponsesCompactionSourcePayload(req, opts)); err != nil {
			return resp, err
		}
	}
	summaryPayload, errPrep := helps.ResolveCompactionPromptSpec(e.cfg).PreparePluginOrDefaultCompactionSummaryPayload(helps.ResponsesCompactionSourcePayload(req, opts), baseModel, decision, false)
	if errPrep != nil {
		return resp, statusErr{code: http.StatusBadRequest, msg: errPrep.Error()}
	}
	summaryReq := cliproxyexecutor.Request{
		Model:    req.Model,
		Payload:  summaryPayload,
		Metadata: req.Metadata,
	}
	summaryOpts := opts
	summaryOpts.Alt = ""
	summaryOpts.Stream = false
	summaryOpts.OriginalRequest = nil
	summaryOpts.SourceFormat = sdktranslator.FormatOpenAIResponse
	summaryOpts.ResponseFormat = sdktranslator.FormatOpenAIResponse
	summaryOpts.CompactionHooks = nil

	ctx = helps.WithSummaryExecution(ctx)
	summaryResp, errSummary := e.Execute(context.WithValue(ctx, summaryTurnKey{}, true), auth, summaryReq, summaryOpts)
	if errSummary != nil {
		return resp, errSummary
	}
	respPayload, errBuild := helps.BuildResponsesCompactionResponseFromSummaryWithHooks(ctx, "devin", req.Model, baseModel, opts, decision, summaryResp.Payload)
	if errBuild != nil {
		return resp, statusErr{code: http.StatusBadGateway, msg: errBuild.Error()}
	}
	return cliproxyexecutor.Response{
		Payload: respPayload,
		Headers: helps.MergeCompactionHeaders(summaryResp.Headers, decision.Headers),
	}, nil
}

// executeDevinResponsesCompactionStream emits the sealed compaction response
// as the Responses SSE event sequence Codex expects for remote compaction v2.
func (e *DevinExecutor) executeDevinResponsesCompactionStream(ctx context.Context, auth *cliproxyauth.Auth, req cliproxyexecutor.Request, opts cliproxyexecutor.Options) (*cliproxyexecutor.StreamResult, error) {
	baseModel := thinking.ParseSuffix(req.Model).ModelName
	summaryResp, errSummary := e.executeDevinResponsesCompaction(ctx, auth, req, opts)
	if errSummary != nil {
		return nil, errSummary
	}
	stream, errChunks := helps.LocalCompactionStream(ctx, baseModel, summaryResp)
	if errChunks != nil {
		return nil, statusErr{code: http.StatusBadGateway, msg: errChunks.Error()}
	}
	return stream, nil
}
