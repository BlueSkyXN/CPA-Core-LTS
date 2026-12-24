package session

import (
	"crypto/sha256"
	"encoding/hex"
	"strings"
	"time"
)

// PrefixSnapshot contains metadata only; AuthID is for the owning manager to
// resolve to its public auth index before exposing a management response.
type PrefixSnapshot struct {
	AuthID        string
	Provider      string
	Model         string
	SessionHash   string
	NamespaceHash string
	PrefixLength  int
	ExpiresAt     time.Time
	Expired       bool
}

// SnapshotPrefixes 按现有 LRU 的逆序复制一页，不调用会更新排序或清理过期项的匹配方法。
func (m *MerklePrefixMatcher) SnapshotPrefixes(offset, limit int) ([]PrefixSnapshot, int, time.Time) {
	m.mu.Lock()
	defer m.mu.Unlock()
	now := m.now()
	if m.lru == nil || limit <= 0 || offset < 0 {
		return nil, 0, now
	}
	rows := make([]PrefixSnapshot, 0, min(limit, 100))
	for cursor := m.lru.Back(); cursor != nil && len(rows) < min(limit, 100); cursor = cursor.Prev() {
		if offset > 0 {
			offset--
			continue
		}
		g := cursor.Value.(*lcpGroup)
		row := PrefixSnapshot{AuthID: g.authID, SessionHash: snapshotHash(g.sessionID), NamespaceHash: snapshotHash(g.namespace),
			PrefixLength: len(g.fingerprints), ExpiresAt: g.expiresAt, Expired: !now.Before(g.expiresAt)}
		// 调用方作用域只能参与摘要，不随命名空间返回。
		if parts := strings.SplitN(g.namespace, "::", 4); len(parts) == 4 && parts[0] == "lcp:v1" {
			row.Provider, row.Model = parts[1], parts[2]
		}
		rows = append(rows, row)
	}
	return rows, m.lru.Len(), now
}

func (m *MerklePrefixMatcher) SnapshotSession(sessionHash, namespacePrefix string, limit int) ([]PrefixSnapshot, bool) {
	if m == nil || sessionHash == "" || limit <= 0 {
		return nil, false
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	now := m.now()
	out := make([]PrefixSnapshot, 0)
	truncated := false
	for ns, bucket := range m.groups {
		if namespacePrefix != "" && !strings.HasPrefix(ns, namespacePrefix) {
			continue
		}
		for _, group := range bucket.groups {
			if group == nil || snapshotHash(group.sessionID) != sessionHash {
				continue
			}
			if len(out) >= limit {
				truncated = true
				continue
			}
			out = append(out, PrefixSnapshot{AuthID: group.authID, SessionHash: sessionHash, NamespaceHash: snapshotHash(ns), PrefixLength: len(group.fingerprints), ExpiresAt: group.expiresAt, Expired: !now.Before(group.expiresAt)})
		}
	}
	return out, truncated
}
func snapshotHash(value string) string {
	sum := sha256.Sum256([]byte(value))
	return hex.EncodeToString(sum[:])
}
