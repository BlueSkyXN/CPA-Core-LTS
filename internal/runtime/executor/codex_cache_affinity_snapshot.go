package executor

import (
	"sort"
	"time"

	"github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/diagnostics"
)

func (e *CodexAutoExecutor) SnapshotAffinityPage(kind string, offset, limit int) ([]diagnostics.InventoryRow, int, time.Time) {
	if e == nil {
		return nil, 0, time.Time{}
	}
	return e.httpExec.SnapshotAffinityPage(kind, offset, limit)
}

// 仅复制索引里的标量，排序和脱敏在锁外进行。查询不会创建索引或淘汰对象。
func (e *CodexExecutor) SnapshotAffinityPage(kind string, offset, limit int) ([]diagnostics.InventoryRow, int, time.Time) {
	if e == nil || e.affinity == nil || offset < 0 || limit < 1 || limit > 100 || (kind != "oauth_binding" && kind != "oauth_trajectory") {
		return nil, 0, time.Time{}
	}
	type item struct {
		key, group string
		length     int
		touched    time.Time
	}
	s := e.affinity
	s.mu.Lock()
	now := s.now()
	var items []item
	if kind == "oauth_binding" {
		items = make([]item, 0, len(s.bindings))
		for key, b := range s.bindings {
			items = append(items, item{key, b.group, 0, b.touched})
		}
	} else {
		items = make([]item, 0, len(s.trajectories))
		for key, t := range s.trajectories {
			items = append(items, item{key, t.group, len(t.snapshot.items), t.touched})
		}
	}
	s.mu.Unlock()
	sort.Slice(items, func(i, j int) bool {
		if items[i].touched.Equal(items[j].touched) {
			return items[i].key < items[j].key
		}
		return items[i].touched.After(items[j].touched)
	})
	offset = min(offset, len(items))
	rows := make([]diagnostics.InventoryRow, 0, limit)
	for _, v := range items[offset:min(offset+limit, len(items))] {
		expires := v.touched.Add(codexAffinityTTL)
		rows = append(rows, diagnostics.InventoryRow{Provider: "codex", ObjectHash: diagnostics.Hash(v.key), GroupHash: diagnostics.Hash(v.group),
			PrefixLength: v.length, LastActivity: v.touched, ExpiresAt: expires, Expired: now.After(expires)})
	}
	return rows, len(items), now
}

func (e *CodexAutoExecutor) SnapshotCacheAffinity(scope, identity string, limit int) diagnostics.AffinitySnapshot {
	if e == nil {
		return diagnostics.AffinitySnapshot{Status: "unsupported"}
	}
	return e.httpExec.SnapshotCacheAffinity(scope, identity, limit)
}

func (e *CodexExecutor) SnapshotCacheAffinity(scope, identity string, limit int) diagnostics.AffinitySnapshot {
	out := diagnostics.AffinitySnapshot{Status: "unavailable", At: time.Now(), ScopeHash: scope, IdentityHash: identity, Rows: []diagnostics.AffinityRow{}}
	// 不调用 affinityStore()，查询不创建索引，也不触发 expire()。
	if e == nil || e.affinity == nil || scope == "" || identity == "" {
		return out
	}
	if limit <= 0 || limit > 64 {
		limit = 64
	}
	s := e.affinity
	s.mu.Lock()
	out.At, out.Status = s.now(), "empty"
	appendRow := func(kind, object, group string, length int, touched time.Time) {
		if len(out.Rows) >= limit {
			out.Truncated = true
			return
		}
		expires := touched.Add(codexAffinityTTL)
		out.Rows = append(out.Rows, diagnostics.AffinityRow{Kind: kind, ObjectHash: diagnostics.Hash(object), GroupHash: diagnostics.Hash(group), PrefixLength: length, PrefixUnit: "strict_input_items", LastActivity: touched, ExpiresAt: expires, Expired: out.At.After(expires)})
	}
	if binding, ok := s.bindings[identity]; identity != "" && ok {
		appendRow("oauth_binding", identity, binding.group, 0, binding.touched)
	}
	for key, trajectory := range s.trajectories {
		if trajectory.scope == scope && trajectory.identity == identity {
			appendRow("oauth_trajectory", key, trajectory.group, len(trajectory.snapshot.items), trajectory.touched)
		}
	}
	s.mu.Unlock()
	if len(out.Rows) > 0 {
		out.Status = "available"
	}
	sort.Slice(out.Rows, func(i, j int) bool { return out.Rows[i].ObjectHash < out.Rows[j].ObjectHash })
	return out
}
