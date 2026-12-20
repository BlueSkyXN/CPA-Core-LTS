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
	Home              bool   `json:"home,omitempty"`
	HostCallbackID    string `json:"host_callback_id,omitempty"`
}

type CopilotContinuationResponse struct{ AuthID string }

type CopilotContinuationResolver interface {
	CopilotContinuationOwner(context.Context, CopilotContinuationRequest) (CopilotContinuationResponse, error)
}

// CopilotExecutionContext is supplied by the host for an account-bound shared-engine call.
// A Home dispatch carries its selected origin and official directory projection.
type CopilotExecutionContext struct {
	PhasePolicy       bool            `json:"phase_policy,omitempty"`
	Home              bool            `json:"home,omitempty"`
	BaseURL           string          `json:"base_url,omitempty"`
	Catalog           json.RawMessage `json:"catalog,omitempty"`
	SessionID         string          `json:"session_id,omitempty"`
	RegistrationEpoch uint64          `json:"registration_epoch,omitempty"`
	CredentialVersion uint64          `json:"credential_version,omitempty"`
}

const (
	CopilotKVOpGet = "get"
	CopilotKVOpSet = "set"
	CopilotKVOpCAS = "cas"
)

// CopilotKVRequest proxies scoped Copilot Fusion Home KV operations from the
// Copilot plugin back to the host's Home KV client.
type CopilotKVRequest struct {
	HostCallbackID string `json:"host_callback_id"`
	Op             string `json:"op"`
	Key            string `json:"key"`
	Value          []byte `json:"value,omitempty"`
	NX             bool   `json:"nx,omitempty"`
	PXMs           int64  `json:"px_ms,omitempty"`
	Expected       []byte `json:"expected,omitempty"`
	ExpectedExists bool   `json:"expected_exists,omitempty"`
	TTLMs          int64  `json:"ttl_ms,omitempty"`
}

// CopilotKVResponse carries the result of a host-proxied Copilot Fusion Home KV call.
type CopilotKVResponse struct {
	Value       []byte `json:"value,omitempty"`
	Found       bool   `json:"found,omitempty"`
	OK          bool   `json:"ok,omitempty"`
	Active      bool   `json:"active,omitempty"`
	Unavailable bool   `json:"unavailable,omitempty"`
}

type CopilotPhaseRequest struct {
	HostCallbackID string   `json:"host_callback_id"`
	Model          string   `json:"model"`
	SourceProtocol string   `json:"source_protocol"`
	Protocol       string   `json:"protocol"`
	Fields         []string `json:"fields,omitempty"`
	Payload        []byte   `json:"payload,omitempty"`
	Original       []byte   `json:"original,omitempty"`
	// GrokToolNames optionally maps flattened wire names to their original names
	// for this phase only. Omitted by older plugins and when no tool is renamed.
	GrokToolNames map[string]string `json:"grok_tool_names,omitempty"`
}

type CopilotPhaseResponse struct {
	MayWrite bool   `json:"may_write,omitempty"`
	Payload  []byte `json:"payload,omitempty"`
}
