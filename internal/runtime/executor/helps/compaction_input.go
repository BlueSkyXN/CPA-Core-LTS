package helps

import (
	"bytes"
	"context"
	"net/http"
	"strings"

	"github.com/MoeForge/moego/ojson"
	x "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
)

type compactionInputError string

func (e compactionInputError) Error() string       { return string(e) }
func (compactionInputError) StatusCode() int       { return http.StatusBadRequest }
func (compactionInputError) IsRequestScoped() bool { return true }
func (compactionInputError) IsRequestStop() bool   { return true }

func missingCompactionParent(ctx context.Context, payload []byte, message string) error {
	if x.DownstreamWebsocket(ctx) {
		return &x.UpstreamWebsocketTurnError{
			FullContextRequired: true,
			EventID:             strings.Clone(strings.TrimSpace(ojson.GetBytesNoCopy(payload, "event_id").String())),
		}
	}
	return compactionInputError(message)
}

// ValidateLocalCompactionSource runs after replay expansion, foreign-state
// filtering and plugin takeover, before the default prompt can mask empty input.
func ValidateLocalCompactionSource(ctx context.Context, payload []byte, decision x.CompactionHookResponse) error {
	if decision.Handled && len(bytes.TrimSpace(decision.SummaryBody)) > 0 {
		// The plugin supplied its own transcript. The caller's incremental
		// input is no longer the source of the summary.
		payload = decision.SummaryBody
	}
	if strings.TrimSpace(ojson.GetBytesNoCopy(payload, "previous_response_id").String()) != "" ||
		strings.TrimSpace(ojson.GetBytesNoCopy(payload, "type").String()) == "response.append" {
		return missingCompactionParent(ctx, payload, "local summary compaction requires full conversation input without previous_response_id")
	}
	if !HasResponsesCompactionConversationInput(payload) {
		return compactionInputError("local summary compaction requires non-empty conversation input")
	}
	return nil
}

// RejectSyntheticCompactionPreviousResponseID runs after session-local replay.
// A remaining CPA response ID has no upstream parent and cannot identify a
// transcript on another connection or provider.
func RejectSyntheticCompactionPreviousResponseID(ctx context.Context, payload []byte) error {
	if !bytes.Contains(payload, []byte(antigravityCompactionResponseIDPrefix)) && !bytes.Contains(payload, []byte(`\u`)) {
		return nil
	}
	if !RecognizedResponsesCompactionResponseID(ojson.GetBytesNoCopy(payload, "previous_response_id").Str) {
		return nil
	}
	return missingCompactionParent(ctx, payload, "previous_response_id references a local compaction response; resend full conversation input without previous_response_id")
}
