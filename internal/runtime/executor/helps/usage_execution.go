package helps

import (
	"context"
	"net/http"
	"strings"
	"sync"

	"github.com/MoeForge/moego/ojson"
	x "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/usage"
)

type inboundExecutionKey struct{}

// Capture before the executor converts a stream into a non-streaming summary.
// An opaque checkpoint in history alone is a normal continuation.
func WithInboundExecution(ctx context.Context, responses, stream bool, alt string, payload, original []byte) context.Context {
	if ctx == nil {
		ctx = context.Background()
	}
	e := usage.Execution{RequestKind: "inference"}
	if responses && (alt == "responses/compact" || HasResponsesCompactionTrigger(payload) || HasResponsesCompactionTrigger(original)) {
		e.RequestKind = "compaction"
	}
	if x.DownstreamWebsocket(ctx) {
		e.ClientTransport = "websocket"
	} else if c := ginContextFrom(ctx); c != nil && c.Request != nil {
		e.ClientTransport = "http"
		if stream {
			e.ClientTransport = "sse"
		}
	}
	return context.WithValue(ctx, inboundExecutionKey{}, e)
}

func executionFromContext(ctx context.Context) usage.Execution {
	if ctx == nil {
		return usage.Execution{}
	}
	e, _ := ctx.Value(inboundExecutionKey{}).(usage.Execution)
	return e
}

// WithSummaryExecution marks only the selected local summary branch, after
// plugin takeover. A virtual model name is not evidence of the wire model.
func WithSummaryExecution(ctx context.Context) context.Context {
	if ctx == nil {
		ctx = context.Background()
	}
	e := executionFromContext(ctx)
	e.RequestKind = "compaction"
	e.CompactionMode = "cpa"
	return context.WithValue(ctx, inboundExecutionKey{}, e)
}

type executionObservation struct {
	mu            sync.Mutex
	data          usage.Execution
	copilot       bool
	outboundModel string
}

func (r *UsageReporter) ObserveCopilotExecution() {
	if r == nil {
		return
	}
	r.execution.mu.Lock()
	defer r.execution.mu.Unlock()
	r.execution.copilot = true
}

// Count actual HTTP sends, including retries, on a restricted set of inference
// and planner endpoints. Never count catalog, login, token or telemetry traffic.
func (r *UsageReporter) ObserveExecutionHTTP(req *http.Request, model string) {
	if r == nil || req == nil || req.URL == nil || req.Method != http.MethodPost {
		return
	}
	path := strings.TrimRight(req.URL.Path, "/")
	o := &r.execution
	o.mu.Lock()
	defer o.mu.Unlock()
	if o.data.RequestKind == "" {
		return
	}
	plan := o.copilot && (strings.HasSuffix(path, "/auto") || strings.HasSuffix(path, "/model/fusion"))
	compact := strings.HasSuffix(path, "/responses/compact")
	if !plan && !compact && !strings.HasSuffix(path, "/responses") &&
		!strings.HasSuffix(path, "/chat/completions") && !strings.HasSuffix(path, "/messages") &&
		!strings.HasSuffix(path, ":generateContent") && !strings.HasSuffix(path, ":streamGenerateContent") &&
		!strings.HasSuffix(path, "/interactions") {
		return
	}
	if o.copilot && o.data.PlanningRequests == nil {
		o.data.PlanningRequests = new(uint32)
		o.data.InferenceRequests = new(uint32)
	}
	if plan {
		*o.data.PlanningRequests++
		return
	}
	if compact && o.data.RequestKind == "compaction" && o.data.CompactionMode == "" {
		o.data.CompactionMode = "native"
	}
	if model == "" && !o.copilot {
		model = o.outboundModel
		if i := strings.LastIndex(path, "/models/"); i >= 0 && strings.HasSuffix(path, ":generateContent") {
			model = strings.TrimSuffix(path[i+len("/models/"):], ":generateContent")
		}
	}
	o.inference(model)
}

func (o *executionObservation) inference(model string) {
	if o.data.InferenceRequests == nil {
		o.data.InferenceRequests = new(uint32)
	}
	*o.data.InferenceRequests++
	if o.data.CompactionMode == "cpa" {
		o.data.SummaryModel = strings.Clone(model)
		if !o.data.Valid() {
			o.data.SummaryModel = ""
		}
	}
}

func (r *UsageReporter) observeExecutionWebsocket(payload []byte) {
	if kind := ojson.GetBytesNoCopy(payload, "type").Str; kind != "response.create" && kind != "response.append" {
		return
	}
	o := &r.execution
	o.mu.Lock()
	defer o.mu.Unlock()
	if HasResponsesCompactionTrigger(payload) {
		o.data.RequestKind = "compaction"
		if o.data.CompactionMode == "" {
			o.data.CompactionMode = "native"
		}
	}
	o.inference(ojson.GetBytesNoCopy(payload, "model").Str)
}

func (r *UsageReporter) executionSnapshot(responseModel string) *usage.Execution {
	o := &r.execution
	o.mu.Lock()
	defer o.mu.Unlock()
	if o.data.RequestKind == "" {
		return nil
	}
	e := o.data.Clone()
	if e.RequestKind == "compaction" && e.CompactionMode == "" && e.InferenceRequests != nil && r.provider == "codex" && !strings.HasPrefix(r.executorType, "plugin:") {
		e.CompactionMode = "native"
	}
	if e.CompactionMode == "cpa" && e.SummaryModel == "" && responseModel != "" {
		e.SummaryModel = strings.Clone(responseModel)
		if !e.Valid() {
			e.SummaryModel = ""
		}
	}
	return e
}
