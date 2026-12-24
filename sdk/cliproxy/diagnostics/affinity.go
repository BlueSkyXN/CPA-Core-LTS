package diagnostics

import "time"

// AffinitySnapshot is metadata copied by the owning executor. The query keys
// come from an observed decision, never reconstructed from request contents.
type AffinitySnapshot struct {
	Status       string        `json:"status"`
	At           time.Time     `json:"at"`
	ScopeHash    string        `json:"scope_hash,omitempty"`
	IdentityHash string        `json:"identity_hash,omitempty"`
	Rows         []AffinityRow `json:"rows"`
	Truncated    bool          `json:"truncated"`
}
type AffinityRow struct {
	Kind         string    `json:"kind"`
	ObjectHash   string    `json:"object_hash"`
	GroupHash    string    `json:"group_hash"`
	PrefixLength int       `json:"prefix_length,omitempty"`
	PrefixUnit   string    `json:"prefix_unit,omitempty"`
	LastActivity time.Time `json:"last_activity"`
	ExpiresAt    time.Time `json:"expires_at"`
	Expired      bool      `json:"expired"`
}
type AffinitySnapshotter interface {
	SnapshotCacheAffinity(scope, identity string, limit int) AffinitySnapshot
}

// InventoryPage 是查询时刻的一页本地匹配记录，不包含上游 KV 或请求正文。
type InventoryPage struct {
	Version    int            `json:"version"`
	InstanceID string         `json:"instance_id"`
	Kind       string         `json:"kind"`
	Status     string         `json:"status"`
	At         time.Time      `json:"at"`
	Offset     int            `json:"offset"`
	Limit      int            `json:"limit"`
	Total      int            `json:"total"`
	Rows       []InventoryRow `json:"rows"`
}

type InventoryRow struct {
	ObjectHash    string    `json:"object_hash"`
	GroupHash     string    `json:"group_hash,omitempty"`
	NamespaceHash string    `json:"namespace_hash,omitempty"`
	AuthIndex     string    `json:"auth_index,omitempty"`
	Provider      string    `json:"provider,omitempty"`
	Model         string    `json:"model,omitempty"`
	PrefixLength  int       `json:"prefix_length,omitempty"`
	LastActivity  time.Time `json:"last_activity,omitzero"`
	ExpiresAt     time.Time `json:"expires_at"`
	Expired       bool      `json:"expired"`
}

type AffinityInventory interface {
	SnapshotAffinityPage(kind string, offset, limit int) (rows []InventoryRow, total int, at time.Time)
}
