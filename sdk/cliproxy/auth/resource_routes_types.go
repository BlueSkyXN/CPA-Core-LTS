package auth

import "time"

// ResourceRouteQuery requests a model inventory or a single model's accounts.
// View "accounts" lists all local credentials, including unregistered ones.
// KeyRef must be a validated native CallerScope. Empty selects global health.
type ResourceRouteQuery struct {
	View, KeyRef, Model, Protocol string
	Offset, Limit                 int
	// SourceHash, when supplied, binds this inspection to the caller's config snapshot.
	SourceHash string `json:"-"`
	// AcceptsModel is the entry handler's pure protocol predicate.
	AcceptsModel func(model string) bool `json:"-"`
	// ResolveProviders applies the entry handler's exact and base route precedence.
	ResolveProviders func(model, base string) []string `json:"-"`
	// SchedulerActive is a local host observation. Nil leaves custom schedulers unresolved.
	SchedulerActive *bool `json:"-"`
}

// ResourceRouteReport is a local, advisory view. Total counts models for a
// model inventory query and distinct accounts for both account views.
type ResourceRouteReport struct {
	SampledAt   time.Time              `json:"sampled_at"`
	KeyRef      string                 `json:"key_ref"`
	Protocol    string                 `json:"protocol"`
	Model       string                 `json:"model"`
	Offset      int                    `json:"offset"`
	Limit       int                    `json:"limit"`
	Total       int                    `json:"total"`
	Partial     bool                   `json:"partial"`
	Warnings    []string               `json:"warnings"`
	Models      []ResourceModelSummary `json:"models"`
	Accounts    []ResourceRouteAccount `json:"accounts"`
	RequestFlow *ResourceRouteFlow     `json:"request_flow,omitempty"`
}

// ResourceModelSummary counts each registered Auth once, even for model pools.
// ReauthRequired is independent of eligibility.
type ResourceModelSummary struct {
	Model          string    `json:"model"`
	Registered     int       `json:"registered"`
	Authorized     int       `json:"authorized"`
	Eligible       int       `json:"eligible"`
	Cooling        int       `json:"cooling"`
	Disabled       int       `json:"disabled"`
	ReauthRequired int       `json:"reauth_required"`
	Unknown        int       `json:"unknown"`
	NextRetryAt    time.Time `json:"next_retry_at,omitzero"`
}

// ResourceRouteAccount identifies a credential by its opaque Flow reference.
// The three model counts are computed only for View "accounts".
type ResourceRouteAccount struct {
	RegisteredModels int                   `json:"registered_models"`
	AuthorizedModels int                   `json:"authorized_models"`
	EligibleModels   int                   `json:"eligible_models"`
	Ref              string                `json:"ref"`
	AuthIndex        string                `json:"auth_index,omitempty"`
	Provider         string                `json:"provider"`
	AuthKind         string                `json:"auth_kind"`
	Authorized       bool                  `json:"authorized"`
	Eligible         bool                  `json:"eligible"`
	ReauthRequired   bool                  `json:"reauth_required"`
	Reason           string                `json:"reason"`
	NextRetryAt      time.Time             `json:"next_retry_at,omitzero"`
	Targets          []ResourceRouteTarget `json:"targets"`
}

// ResourceRouteTarget describes one execution target before any plugin rewrite.
type ResourceRouteTarget struct {
	Model      string             `json:"model"`
	Authorized bool               `json:"authorized"`
	Eligible   bool               `json:"eligible"`
	Reason     string             `json:"reason"`
	Flow       *ResourceRouteFlow `json:"flow,omitempty"`
}

// ResourceRouteFlow excludes rule members, bucket dimensions and caller metadata.
type ResourceRouteFlow struct {
	Enabled  bool     `json:"enabled"`
	Complete bool     `json:"complete"`
	CanStart bool     `json:"can_start"`
	Matches  []string `json:"matches"`
	Blocking []string `json:"blocking"`
}
