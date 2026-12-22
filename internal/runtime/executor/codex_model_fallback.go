package executor

import (
	"context"
	"errors"
	"fmt"
	"github.com/MoeForge/moego/ojson"
	"strings"

	internalcache "github.com/router-for-me/CLIProxyAPI/v8/internal/cache"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/runtime/executor/helps"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/thinking"
	cliproxyexecutor "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
	sdktranslator "github.com/router-for-me/CLIProxyAPI/v8/sdk/translator"
)

type codexModelFallbackContinuityError struct {
	sourceModel string
	targetModel string
	reason      string
	cause       error
}

func (e *codexModelFallbackContinuityError) Error() string {
	if e == nil {
		return "codex model fallback blocked"
	}
	return fmt.Sprintf("codex model fallback from %s to %s blocked: %s", e.sourceModel, e.targetModel, e.reason)
}

func (e *codexModelFallbackContinuityError) Unwrap() error {
	if e == nil {
		return nil
	}
	return e.cause
}

func (e *codexModelFallbackContinuityError) ModelFallbackBlocked() bool { return true }

type codexReasoningReplayScopeError struct {
	cause error
	scope codexReasoningReplayScope
}

func (e *codexReasoningReplayScopeError) Error() string {
	if e == nil || e.cause == nil {
		return ""
	}
	return e.cause.Error()
}

func (e *codexReasoningReplayScopeError) Unwrap() error {
	if e == nil {
		return nil
	}
	return e.cause
}

func (e *codexReasoningReplayScopeError) CodexReasoningReplayScope() (modelName, sessionKey string) {
	if e == nil {
		return "", ""
	}
	return e.scope.modelName, e.scope.sessionKey
}

func withCodexReasoningReplayScope(err error, scope codexReasoningReplayScope) error {
	if err == nil || !scope.valid() {
		return err
	}
	var existing interface {
		CodexReasoningReplayScope() (modelName, sessionKey string)
	}
	if errors.As(err, &existing) && existing != nil {
		return err
	}
	return &codexReasoningReplayScopeError{cause: err, scope: scope}
}

func isCodexModelFallbackBlockedError(err error) bool {
	if err == nil {
		return false
	}
	var blocked interface{ ModelFallbackBlocked() bool }
	return errors.As(err, &blocked) && blocked != nil && blocked.ModelFallbackBlocked()
}

func codexModelFallbackMetadata(opts cliproxyexecutor.Options) (sourceModel, reasoningContinuity string, ok bool) {
	sourceModel = metadataString(opts.Metadata, cliproxyexecutor.CodexModelFallbackSourceModelMetadataKey)
	if sourceModel == "" {
		return "", "", false
	}
	reasoningContinuity = strings.ToLower(metadataString(opts.Metadata, cliproxyexecutor.CodexModelFallbackReasoningContinuityMetadataKey))
	if reasoningContinuity != config.CodexModelFallbackReasoningContinuityContextReset {
		reasoningContinuity = config.CodexModelFallbackReasoningContinuitySameModelOnly
	}
	return sourceModel, reasoningContinuity, true
}

func prepareCodexModelFallbackBody(ctx context.Context, from sdktranslator.Format, req cliproxyexecutor.Request, opts cliproxyexecutor.Options, body []byte) ([]byte, codexReasoningReplayScope, bool, error) {
	sourceModel, reasoningContinuity, ok := codexModelFallbackMetadata(opts)
	if !ok {
		return body, codexReasoningReplayScope{}, false, nil
	}
	sourceBase := strings.TrimSpace(thinking.ParseSuffix(sourceModel).ModelName)
	targetBase := strings.TrimSpace(thinking.ParseSuffix(req.Model).ModelName)
	if sourceBase == "" {
		sourceBase = strings.TrimSpace(sourceModel)
	}
	if targetBase == "" {
		targetBase = strings.TrimSpace(req.Model)
	}
	if strings.EqualFold(sourceBase, targetBase) {
		return body, codexReasoningReplayScope{}, false, nil
	}

	sourceReq := req
	sourceReq.Model = sourceModel
	sourceScope := codexReasoningReplayScopeFromRequest(ctx, from, sourceReq, opts, body)
	// body already carries the resolved target model at this point. Source
	// continuity must still be looked up under the model that produced it.
	sourceScope.modelName = sourceBase
	var sourceItems [][]byte
	if sourceScope.valid() {
		items, found, errReplay := internalcache.GetCodexReasoningReplayItemsRequired(ctx, sourceScope.modelName, sourceScope.sessionKey)
		if errReplay != nil {
			return body, codexReasoningReplayScope{}, true, &codexModelFallbackContinuityError{
				sourceModel: sourceBase,
				targetModel: targetBase,
				reason:      "source reasoning replay state is unavailable",
				cause:       errReplay,
			}
		}
		if found {
			sourceItems = items
		}
	}

	hasContinuity := codexInputHasReasoningItem(body) || len(sourceItems) > 0
	hasPreviousResponse := strings.TrimSpace(ojson.GetBytes(req.Payload, "previous_response_id").String()) != ""
	hasPinnedAuth := metadataString(opts.Metadata, cliproxyexecutor.PinnedAuthMetadataKey) != ""
	executionID := metadataString(opts.Metadata, cliproxyexecutor.ExecutionSessionMetadataKey)
	hasExecutionSession := executionID != "" && !internalcache.IsInitialCodexTurn(ctx, executionID)
	hasStatefulContinuity := hasContinuity || hasPreviousResponse || hasPinnedAuth || hasExecutionSession
	if reasoningContinuity != config.CodexModelFallbackReasoningContinuityContextReset && hasStatefulContinuity {
		return body, codexReasoningReplayScope{}, true, &codexModelFallbackContinuityError{
			sourceModel: sourceBase,
			targetModel: targetBase,
			reason:      "session and reasoning continuity are scoped to the source model",
		}
	}

	updated := body
	if reasoningContinuity == config.CodexModelFallbackReasoningContinuityContextReset {
		// The handler marker is intentionally required only when there is state
		// to reset. A stateless HTTP request remains a safe fallback candidate;
		// a previous_response_id/pin/session without a complete transcript is
		// not. In particular this rejects end-to-end websocket passthrough and
		// incremental websocket turns before any target request is dispatched.
		resetAllowed, _ := opts.Metadata[cliproxyexecutor.CodexModelFallbackContextResetReplayMetadataKey].(bool)
		if hasStatefulContinuity && !resetAllowed {
			return body, codexReasoningReplayScope{}, true, &codexModelFallbackContinuityError{
				sourceModel: sourceBase,
				targetModel: targetBase,
				reason:      "context reset requires a complete handler-owned websocket transcript",
			}
		}
		var errReset error
		updated, errReset = dropCodexReasoningInputItems(updated)
		if errReset == nil {
			updated, errReset = ojson.DeleteBytes(updated, "previous_response_id")
		}
		if errReset != nil || codexInputHasReasoningItem(updated) {
			return body, codexReasoningReplayScope{}, true, &codexModelFallbackContinuityError{
				sourceModel: sourceBase,
				targetModel: targetBase,
				reason:      "reasoning context reset could not be applied safely",
				cause:       errReset,
			}
		}
		toolItems := codexModelFallbackToolReplayItems(sourceItems)
		toolItems = filterCodexReasoningReplayItemsForInput(updated, toolItems)
		if len(toolItems) > 0 {
			if next, inserted := insertCodexReasoningReplayItems(updated, toolItems); inserted {
				updated = next
			}
		}
		helps.LogWithRequestID(ctx).WithFields(map[string]any{
			"source_model": sourceBase,
			"target_model": targetBase,
		}).Info("codex model fallback: reset model-private reasoning continuity")
	}

	targetScope := codexReasoningReplayScopeFromRequest(ctx, from, req, opts, updated)
	return updated, targetScope, true, nil
}

func codexInputHasReasoningItem(body []byte) bool {
	input := ojson.GetBytes(body, "input")
	if !input.IsArray() {
		return false
	}
	for _, item := range input.Array() {
		if strings.EqualFold(strings.TrimSpace(item.Get("type").String()), "reasoning") {
			return true
		}
	}
	return false
}

func dropCodexReasoningInputItems(body []byte) ([]byte, error) {
	input := ojson.GetBytes(body, "input")
	if !input.IsArray() {
		return body, nil
	}
	items := input.Array()
	kept := make([]string, 0, len(items))
	changed := false
	for _, item := range items {
		if strings.EqualFold(strings.TrimSpace(item.Get("type").String()), "reasoning") {
			changed = true
			continue
		}
		kept = append(kept, item.Raw)
	}
	if !changed {
		return body, nil
	}
	updated, err := ojson.SetRawBytes(body, "input", []byte("["+strings.Join(kept, ",")+"]"))
	if err != nil {
		return body, err
	}
	return updated, nil
}

func codexModelFallbackToolReplayItems(items [][]byte) [][]byte {
	if len(items) == 0 {
		return nil
	}
	out := make([][]byte, 0, len(items))
	for _, item := range items {
		switch strings.TrimSpace(ojson.GetBytes(item, "type").String()) {
		case "function_call", "custom_tool_call":
			out = append(out, append([]byte(nil), item...))
		}
	}
	return out
}
