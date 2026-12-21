package executor

import (
	"github.com/MoeForge/moego/ojson"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/runtime/executor/helps"
	x "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginapi"
)

// CopilotPhasePolicy applies the host's bound request policy to a single planner or inference phase.
type CopilotPhasePolicy func(pluginapi.CopilotPhaseRequest) (pluginapi.CopilotPhaseResponse, error)

func (e *CopilotExecutor) applyPhase(model, protocol string, doc *ojson.Doc, original []byte, requested string, opts x.Options, source []string, grok ...*helps.CopilotGrokResponses) error {
	var grokState *helps.CopilotGrokResponses
	if len(grok) > 0 {
		grokState = grok[0]
	}
	if e.phasePolicy == nil {
		helps.ApplyCopilotPayloadConfigDoc(e.cfg, e.Identifier(), model, protocol, opts.SourceFormat.String(), "", doc, original, requested, helps.PayloadRequestPath(opts), opts.Headers, grokState, source...)
		return nil
	}
	result, err := e.phasePolicy(pluginapi.CopilotPhaseRequest{
		Model: model, SourceProtocol: opts.SourceFormat.String(), Protocol: protocol,
		Payload: doc.Bytes(), Original: original, GrokToolNames: grokState.CanonicalToolNames(),
	})
	if err != nil {
		return err
	}
	if result.Payload != nil {
		*doc = *ojson.NewDoc(result.Payload)
	}
	return nil
}

func (e *CopilotExecutor) phaseMayWrite(model, requested, to string, opts x.Options, source []string, fields ...string) bool {
	if e.phasePolicy == nil {
		return helps.CopilotPayloadMayWrite(e.cfg, model, requested, opts.SourceFormat.String(), to, opts.Headers, source, fields...)
	}
	result, err := e.phasePolicy(pluginapi.CopilotPhaseRequest{Model: model, SourceProtocol: opts.SourceFormat.String(), Protocol: to, Fields: fields})
	// An unconfirmed replay boundary disables replay. The following apply must succeed before transmission.
	return err != nil || result.MayWrite
}
