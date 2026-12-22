package auth

import (
	"context"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unicode"

	"github.com/google/uuid"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/liveactivity"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/util"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/diagnostics"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
)

// LiveRequestsSnapshot describes standalone Manager operations at one sampling
// point. Counts cover the whole instance even when the lists are truncated.
type LiveRequestsSnapshot struct {
	SchemaVersion  int           `json:"schema_version"`
	SampledAt      time.Time     `json:"sampled_at"`
	Total          int           `json:"total"`
	Queued         int           `json:"queued"`
	Streaming      int           `json:"streaming"`
	Retrying       int           `json:"retrying"`
	ActiveAccounts int           `json:"active_accounts"`
	Partial        bool          `json:"partial"`
	Requests       []LiveRequest `json:"requests"`
	Accounts       []LiveAccount `json:"accounts"`
}

// LiveRequest describes a Manager call, including any sequential retries.
// Bytes are payload bytes forwarded by the Manager, before downstream framing.
type LiveRequest struct {
	ID             string    `json:"id"`
	Model          string    `json:"model"`
	Operation      string    `json:"operation"`
	Stage          string    `json:"stage"`
	StartedAt      time.Time `json:"started_at"`
	ElapsedMS      int64     `json:"elapsed_ms"`
	Attempts       int       `json:"attempts"`
	Bytes          int64     `json:"bytes"`
	AccountChanged bool      `json:"account_changed"`
	ModelChanged   bool      `json:"model_changed"`
	ModelFallback  bool      `json:"model_fallback"`
	Provider       string    `json:"provider,omitempty"`
	AccountRef     string    `json:"account_ref,omitempty"`
	AuthIndex      string    `json:"auth_index,omitempty"`
	UpstreamModel  string    `json:"upstream_model,omitempty"`
	FirstByteMS    *int64    `json:"first_byte_ms,omitempty"`
	TTFTMS         *int64    `json:"ttft_ms,omitempty"`
	TTFAMS         *int64    `json:"ttfa_ms,omitempty"`
	LastActivityMS *int64    `json:"last_activity_ms,omitempty"`
	DiagnosticsID  string    `json:"diagnostics_id,omitempty"`
}

// LiveAccount groups active dispatches by the same opaque credential identity
// used by Flow V3. Waiting for admission does not consume an account slot.
type LiveAccount struct {
	AccountRef string `json:"account_ref"`
	Provider   string `json:"provider,omitempty"`
	AuthIndex  string `json:"auth_index,omitempty"`
	Active     int    `json:"active"`
}

type liveAttempt struct {
	number  int
	account LiveAccount
	target  string
	timing  *liveactivity.Attempt
}

// The request owns its observations. In particular a chunk never takes the
// tracker-wide lock, retains a buffer, or causes a new read of the stream.
type liveState struct {
	mu                      sync.Mutex
	row                     LiveRequest
	first, last             time.Time
	queued                  atomic.Int32
	retrying                bool
	active                  []liveAttempt
	lastAccount, lastTarget string
	isSecret                func(string) bool
}

func (t *inFlightTracker) liveSecrets() func(string) bool {
	if test, ok := t.secrets.Load().(func(string) bool); ok {
		return test
	}
	return func(string) bool { return false }
}

func liveScope(ctx context.Context) *inFlightScope {
	if ctx == nil {
		return nil
	}
	s, _ := ctx.Value(inFlightScopeContextKey{}).(*inFlightScope)
	return s
}

// Restrict the live surface to short identifiers. A reasoning suffix may be
// arbitrary caller input. Never keep it, a path, or the backing request bytes.
func liveName(name string) string {
	if !safeRouteName(name) {
		return ""
	}
	for _, r := range name {
		if !unicode.IsLetter(r) && !unicode.IsDigit(r) && !strings.ContainsRune("._/:@+-", r) {
			return ""
		}
	}
	return strings.Clone(name)
}

type legacyLiveKey struct{}
type liveStart struct {
	id string
	at time.Time
}

func (t *inFlightTracker) newLiveScope(ctx context.Context, req executor.Request, opts executor.Options, operation string) *inFlightScope {
	s := &inFlightScope{tracker: t}
	s.live.isSecret = t.liveSecrets()
	row := &s.live.row
	row.Operation = operation
	row.Model = liveName(flowModel(requestedModelAliasFromOptions(opts, req.Model)))
	if s.live.isSecret(row.Model) {
		row.Model = ""
	}
	if ctx != nil && liveScope(ctx) == nil {
		if original, ok := ctx.Value(legacyLiveKey{}).(liveStart); ok {
			row.ID, row.StartedAt = original.id, original.at
		}
	}
	if row.ID == "" {
		row.ID, row.StartedAt = uuid.NewString(), time.Now()
	}
	return s
}

func (s *inFlightScope) attachLiveDiagnostics(ctx context.Context) {
	if s == nil {
		return
	}
	d := diagnostics.FromContext(ctx).ID()
	if routeHex(d, 64) {
		s.live.mu.Lock()
		s.live.row.DiagnosticsID = d
		s.live.mu.Unlock()
	}
}

// V1 and V2 may queue before the existing v8 in-flight lifetime starts. Keep
// this waiting interval out of v8 counters, and carry only ID/time across it.
func (m *Manager) beginLegacyLiveQueue(ctx context.Context, req executor.Request, opts executor.Options, operation string) (context.Context, func()) {
	if m == nil || m.inFlightTracker == nil || m.HomeEnabled() {
		return ctx, func() {}
	}
	t := m.inFlightTracker
	s := t.newLiveScope(ctx, req, opts, operation)
	start := liveStart{id: s.live.row.ID, at: s.live.row.StartedAt}
	t.mu.Lock()
	if t.pending == nil {
		t.pending = make(map[*inFlightScope]struct{})
	}
	t.pending[s] = struct{}{}
	t.mu.Unlock()
	return liveactivity.ObserveQueue(context.WithValue(ctx, legacyLiveKey{}, start), &s.live.queued), func() {
		t.mu.Lock()
		delete(t.pending, s)
		t.mu.Unlock()
	}
}

func observeLiveQueue(ctx context.Context) context.Context {
	if s := liveScope(ctx); s != nil {
		return liveactivity.ObserveQueue(ctx, &s.live.queued)
	}
	return ctx
}

func markLiveRetry(ctx context.Context) {
	if s := liveScope(ctx); s != nil {
		s.live.mu.Lock()
		s.live.retrying = true
		s.live.mu.Unlock()
	}
}

// Count dispatches at the executor boundary, never at selection or enqueue.
// A late completion must not retire a more recent dispatch on the same call.
func beginLiveAttempt(ctx context.Context, auth *Auth, target string, opts executor.Options) (context.Context, func(bool)) {
	s := liveScope(ctx)
	if s == nil {
		return ctx, func(bool) {}
	}
	var account LiveAccount
	if auth != nil {
		account.AccountRef = FlowAccountReference(auth)
		account.Provider = liveName(FlowAccountProvider(auth))
		if routeHex(auth.Index, 16) {
			account.AuthIndex = strings.ToLower(auth.Index)
		}
	}
	target = liveName(flowModel(target))
	l := &s.live
	for _, name := range []*string{&target, &account.Provider, &account.AuthIndex} {
		if *name != "" && l.isSecret(*name) {
			*name = ""
		}
	}
	l.mu.Lock()
	r := &l.row
	if auth != nil {
		// Also cover runtime-only credentials absent from the config snapshot.
		for _, secret := range []string{auth.ID, auth.Attributes[AttributeAPIKey]} {
			if strings.EqualFold(r.Model, secret) {
				r.Model = ""
			}
			if strings.EqualFold(target, secret) {
				target = ""
			}
			if strings.EqualFold(account.Provider, secret) {
				account.Provider = ""
			}
			if strings.EqualFold(account.AuthIndex, secret) {
				account.AuthIndex = ""
			}
		}
	}
	if l.lastAccount != "" && account.AccountRef != "" && account.AccountRef != l.lastAccount {
		r.AccountChanged = true
	}
	if l.lastTarget != "" && target != "" && target != l.lastTarget {
		r.ModelChanged = true
	}
	l.lastAccount, l.lastTarget = account.AccountRef, target
	r.Attempts++
	r.ModelFallback = r.ModelFallback || codexModelFallbackTargetWave(opts)
	r.AccountRef, r.AuthIndex, r.Provider, r.UpstreamModel = "", "", "", ""
	r.TTFTMS, r.TTFAMS = nil, nil
	number := r.Attempts
	timing := &liveactivity.Attempt{}
	l.active = append(l.active, liveAttempt{number: number, account: account, target: target, timing: timing})
	l.retrying = false
	l.mu.Unlock()
	return timing.WithContext(ctx), func(failed bool) {
		l.mu.Lock()
		defer l.mu.Unlock()
		for j, a := range l.active {
			if a.number == number {
				l.active = slices.Delete(l.active, j, j+1)
				if !failed {
					r.AccountRef, r.AuthIndex, r.Provider, r.UpstreamModel = a.account.AccountRef, a.account.AuthIndex, a.account.Provider, a.target
					r.TTFTMS, r.TTFAMS = a.timing.Milliseconds()
				}
				l.retrying = failed && len(l.active) == 0 && r.AccountRef == ""
				return
			}
		}
	}
}

func (s *inFlightScope) forwarded(n int) {
	if n <= 0 {
		return
	}
	l := &s.live
	l.mu.Lock()
	l.last = time.Now()
	if l.first.IsZero() {
		l.first = l.last
	}
	l.row.Bytes += int64(n)
	l.mu.Unlock()
}

func (l *liveState) sample(now time.Time, accounts map[string]LiveAccount) LiveRequest {
	l.mu.Lock()
	defer l.mu.Unlock()
	r := l.row
	r.ElapsedMS = max(0, now.Sub(r.StartedAt).Milliseconds())
	r.StartedAt = r.StartedAt.UTC()
	switch {
	case len(l.active) > 0:
		r.Stage = "waiting"
		r.TTFTMS, r.TTFAMS = l.active[len(l.active)-1].timing.Milliseconds()
		for _, a := range l.active {
			r.Provider, r.AuthIndex, r.AccountRef, r.UpstreamModel = a.account.Provider, a.account.AuthIndex, a.account.AccountRef, a.target
			if r.AccountRef != "" {
				next := a.account
				next.Active = accounts[r.AccountRef].Active + 1
				accounts[r.AccountRef] = next
			}
		}
	case l.queued.Load() > 0:
		r.Stage = "queued"
	case l.retrying:
		r.Stage = "retrying"
	case r.Attempts > 0:
		r.Stage = "waiting"
	default:
		r.Stage = "selecting"
	}
	if !l.first.IsZero() {
		r.Stage = "streaming"
		first := min(r.ElapsedMS, max(0, l.first.Sub(l.row.StartedAt).Milliseconds()))
		age := max(0, now.Sub(l.last).Milliseconds())
		r.FirstByteMS, r.LastActivityMS = &first, &age
	}
	return r
}

func liveOrder(a, b LiveRequest) int {
	if cmp := a.StartedAt.Compare(b.StartedAt); cmp != 0 {
		return cmp
	}
	return strings.Compare(a.ID, b.ID)
}

// LiveRequestsSnapshot is a read-only, per-instance view. No observer,
// completed-request history, or background sampler is retained between reads.
func (m *Manager) LiveRequestsSnapshot(limit int) LiveRequestsSnapshot {
	if limit < 1 {
		limit = 100
	}
	limit = min(limit, 200)
	out := LiveRequestsSnapshot{SchemaVersion: 1, SampledAt: time.Now().UTC(), Requests: []LiveRequest{}, Accounts: []LiveAccount{}}
	if m == nil || m.inFlightTracker == nil || m.HomeEnabled() {
		return out
	}
	t := m.inFlightTracker
	t.mu.Lock()
	scopes := make([]*inFlightScope, 0, len(t.inflightScopes)+len(t.pending))
	for s := range t.inflightScopes {
		scopes = append(scopes, s)
	}
	for s := range t.pending {
		if s.live.queued.Load() > 0 {
			scopes = append(scopes, s)
		}
	}
	t.mu.Unlock()
	if len(scopes) == 0 {
		return out
	}
	now := time.Now()
	out.SampledAt = now.UTC()
	out.Total = len(scopes)
	accounts := make(map[string]LiveAccount)
	for _, s := range scopes {
		r := s.live.sample(now, accounts)
		switch r.Stage {
		case "queued":
			out.Queued++
		case "streaming":
			out.Streaming++
		case "retrying":
			out.Retrying++
		}
		pos, _ := slices.BinarySearchFunc(out.Requests, r, liveOrder)
		if pos >= limit {
			continue
		}
		if len(out.Requests) == limit {
			out.Requests = out.Requests[:limit-1]
		}
		out.Requests = slices.Insert(out.Requests, pos, r)
	}
	out.ActiveAccounts = len(accounts)
	for _, a := range accounts {
		out.Accounts = append(out.Accounts, a)
	}
	slices.SortFunc(out.Accounts, func(a, b LiveAccount) int {
		if a.Active != b.Active {
			return b.Active - a.Active
		}
		return strings.Compare(a.AccountRef, b.AccountRef)
	})
	out.Partial = out.Total > limit || len(out.Accounts) > 200
	out.Accounts = out.Accounts[:min(200, len(out.Accounts))]
	isSecret := t.liveSecrets()
	for j := range out.Requests {
		r := &out.Requests[j]
		// A Manager caller can supply arbitrary model text before selection.
		// Match only public names and avoid a registry scan on the dispatch path.
		if r.Model != "" && r.Model != "auto" && len(util.GetProviderName(r.Model)) == 0 {
			if r.UpstreamModel == r.Model {
				r.UpstreamModel = ""
			}
			r.Model = ""
		}
		for _, name := range []*string{&r.Model, &r.UpstreamModel, &r.Provider, &r.AuthIndex} {
			if *name != "" && isSecret(*name) {
				*name = ""
			}
		}
	}
	for j := range out.Accounts {
		a := &out.Accounts[j]
		if isSecret(a.Provider) {
			a.Provider = ""
		}
		if isSecret(a.AuthIndex) {
			a.AuthIndex = ""
		}
	}
	return out
}
