package auth

import (
	"time"

	"github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/diagnostics"
)

// SnapshotCacheInventory 只读当前实例。翻页时重新采样，不维护游标或延长记录寿命。
func (m *Manager) SnapshotCacheInventory(kind string, offset, limit int) diagnostics.InventoryPage {
	out := diagnostics.InventoryPage{Version: 1, Kind: kind, Status: "unsupported", At: time.Now(),
		Rows: []diagnostics.InventoryRow{}, Offset: offset, Limit: limit}
	if m == nil || offset < 0 || limit < 1 || limit > 100 {
		return out
	}
	out.InstanceID = m.CacheDiagnosticsOverview().InstanceID
	m.mu.RLock()
	selector, _ := m.selector.(*SessionAffinitySelector)
	scheduler := m.pluginScheduler
	codex, _ := m.executors["codex"].(diagnostics.AffinityInventory)
	m.mu.RUnlock()

	if kind == "oauth_binding" || kind == "oauth_trajectory" {
		if codex != nil {
			rows, total, at := codex.SnapshotAffinityPage(kind, offset, limit)
			if !at.IsZero() {
				out.Rows = append(out.Rows, rows...)
				out.Total, out.At, out.Status = total, at, "available"
			}
		}
		return out
	}
	if selector == nil || isPluginSchedulerActive(scheduler) {
		return out
	}

	// 只复制本页需要的身份，释放索引锁后再解析公开的凭据索引。
	ids := make([]string, 0, limit)
	switch kind {
	case "session_binding":
		c := selector.cache
		if c == nil {
			return out
		}
		c.mu.RLock()
		out.At, out.Total = c.now(), len(c.groups)
		if c.evictionOrder != nil {
			for cur := c.evictionOrder.Back(); cur != nil && len(ids) < limit; cur = cur.Prev() {
				if offset > 0 {
					offset--
					continue
				}
				key := cur.Value.(string)
				entry := c.groups[key]
				binding := entry.binding
				row := diagnostics.InventoryRow{Provider: binding.provider, ExpiresAt: entry.expiresAt, Expired: !out.At.Before(entry.expiresAt)}
				if binding.sessionID != "" {
					row.ObjectHash = diagnostics.Hash(binding.sessionID)
					row.Model = sessionAffinityCacheKeyModel(key)
				} else {
					row.ObjectHash = diagnostics.Hash(key)
				}
				if binding.callerScope != "" {
					row.NamespaceHash = diagnostics.Hash(binding.callerScope)
				}
				out.Rows = append(out.Rows, row)
				ids = append(ids, entry.authID)
			}
		}
		c.mu.RUnlock()
	case "lcp":
		if selector.matcher == nil {
			return out
		}
		rows, total, at := selector.matcher.SnapshotPrefixes(offset, limit)
		out.At, out.Total = at, total
		for _, item := range rows {
			out.Rows = append(out.Rows, diagnostics.InventoryRow{Provider: item.Provider, Model: item.Model, ObjectHash: item.SessionHash, NamespaceHash: item.NamespaceHash, PrefixLength: item.PrefixLength, ExpiresAt: item.ExpiresAt, Expired: item.Expired})
			ids = append(ids, item.AuthID)
		}
	default:
		return out
	}
	m.mu.RLock()
	for i, id := range ids {
		if a := m.auths[id]; a != nil {
			out.Rows[i].AuthIndex = a.Index
		}
	}
	m.mu.RUnlock()
	out.Status = "available"
	return out
}
