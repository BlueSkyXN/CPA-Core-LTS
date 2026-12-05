package pluginapi

import (
	"context"
	"encoding/json"
)

// CopilotContinuationRequest contains only opaque turn references and their caller namespace.
type CopilotContinuationRequest struct {
	Model             string
	CallerScope       string
	WorkspaceIdentity string
	SessionID         string
	History           string
	ToolIDs           []string
	PreviousResponse  string
	ItemIDs           []string
}

type CopilotContinuationResponse struct{ AuthID string }

type CopilotContinuationResolver interface {
	CopilotContinuationOwner(context.Context, CopilotContinuationRequest) (CopilotContinuationResponse, error)
}

// CopilotExecutionContext is supplied by the host for an account-bound shared-engine call.
// A Home dispatch carries its selected origin and official directory projection.
type CopilotExecutionContext struct {
	PhasePolicy bool            `json:"phase_policy,omitempty"`
	Home        bool            `json:"home,omitempty"`
	BaseURL     string          `json:"base_url,omitempty"`
	Catalog     json.RawMessage `json:"catalog,omitempty"`
	SessionID   string          `json:"session_id,omitempty"`
}

type CopilotPhaseRequest struct {
	HostCallbackID string   `json:"host_callback_id"`
	Model          string   `json:"model"`
	SourceProtocol string   `json:"source_protocol"`
	Protocol       string   `json:"protocol"`
	Fields         []string `json:"fields,omitempty"`
	Payload        []byte   `json:"payload,omitempty"`
	Original       []byte   `json:"original,omitempty"`
}

type CopilotPhaseResponse struct {
	MayWrite bool   `json:"may_write,omitempty"`
	Payload  []byte `json:"payload,omitempty"`
}
