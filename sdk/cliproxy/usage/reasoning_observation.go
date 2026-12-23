package usage

import "strings"

// ReasoningObservation describes evidence for the existing effort and token
// fields. An omitted dimension is unknown, including on historical records.
type ReasoningObservation struct {
	Version int    `json:"version"`
	Effort  string `json:"effort,omitempty"`
	Tokens  string `json:"tokens,omitempty"`
}

func (o *ReasoningObservation) Clone() *ReasoningObservation {
	if o == nil {
		return nil
	}
	v := *o
	return &v
}

// DefaultEffort requires a recognized final request with no level selected.
func (o *ReasoningObservation) DefaultEffort() bool {
	return o != nil && o.Version == 1 && o.Effort == "absent"
}

// Valid checks consistency without using a zero counter as proof of presence.
func (o *ReasoningObservation) Valid(effort string, tokens int64) bool {
	if o == nil {
		return true
	}
	if o.Version != 1 || (o.Effort == "" && o.Tokens == "") {
		return false
	}
	switch o.Effort {
	case "":
	case "absent":
		if strings.TrimSpace(effort) != "" {
			return false
		}
	case "present":
		if strings.TrimSpace(effort) == "" {
			return false
		}
	default:
		return false
	}
	switch o.Tokens {
	case "", "present":
		return tokens >= 0
	case "absent", "invalid":
		return tokens == 0
	default:
		return false
	}
}
