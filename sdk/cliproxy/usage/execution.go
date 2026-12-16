package usage

import "strings"

// Execution describes one existing Usage record. Missing counters mean that
// the transport was not observed. A retry may create a separate record.
type Execution struct {
	RequestKind       string  `json:"request_kind"`
	ClientTransport   string  `json:"client_transport,omitempty"`
	CompactionMode    string  `json:"compaction_mode,omitempty"`
	SummaryModel      string  `json:"summary_model,omitempty"`
	PlanningRequests  *uint32 `json:"planning_requests,omitempty"`
	InferenceRequests *uint32 `json:"inference_requests,omitempty"`
}

func (e *Execution) Clone() *Execution {
	if e == nil {
		return nil
	}
	out := *e
	if e.PlanningRequests != nil {
		v := *e.PlanningRequests
		out.PlanningRequests = &v
	}
	if e.InferenceRequests != nil {
		v := *e.InferenceRequests
		out.InferenceRequests = &v
	}
	return &out
}

func (e *Execution) Valid() bool {
	if e == nil {
		return true
	}
	switch e.ClientTransport {
	case "", "http", "sse", "websocket":
	default:
		return false
	}
	switch e.CompactionMode {
	case "", "native", "cpa":
	default:
		return false
	}
	if e.RequestKind != "compaction" && (e.RequestKind != "inference" || e.CompactionMode != "") {
		return false
	}
	return e.SummaryModel == "" || (e.CompactionMode == "cpa" && len(e.SummaryModel) <= 256 && strings.TrimSpace(e.SummaryModel) != "" && !strings.ContainsAny(e.SummaryModel, "\r\n\x00"))
}
