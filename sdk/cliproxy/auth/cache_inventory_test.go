package auth

import (
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/diagnostics"
)

func TestCacheInventoryIsBoundedReadOnlyAndRedacted(t *testing.T) {
	s := NewSessionAffinitySelector(nil)
	defer s.Stop()
	mgr := NewManager(nil, s, nil)
	a, err := mgr.Register(t.Context(), &Auth{ID: "private-auth", Provider: "fixture", Index: "fixture-index"})
	if err != nil {
		t.Fatal(err)
	}
	for _, sid := range []string{"private-first", "private-second"} {
		s.cache.setSessionAliases(a.ID, "fixture", sid, sessionAffinityCacheKey("fixture", sid, "model", "private-caller"))
	}
	first := mgr.SnapshotCacheInventory("session_binding", 0, 1)
	second := mgr.SnapshotCacheInventory("session_binding", 1, 1)
	if first.Status != "available" || first.Total != 2 || len(first.Rows) != 1 || len(second.Rows) != 1 ||
		first.Rows[0].ObjectHash != diagnostics.Hash("private-second") || second.Rows[0].ObjectHash != diagnostics.Hash("private-first") ||
		first.Rows[0].Model != "model" || first.Rows[0].AuthIndex != a.Index || first.InstanceID == "" {
		t.Fatal("bad session page")
	}
	s.cache.mu.Lock()
	for k, entry := range s.cache.groups {
		entry.expiresAt = time.Now().Add(-time.Minute)
		s.cache.groups[k] = entry
	}
	s.cache.mu.Unlock()
	expired := mgr.SnapshotCacheInventory("session_binding", 0, 1)
	again := mgr.SnapshotCacheInventory("session_binding", 0, 1)
	if expired.Total != 2 || again.Total != 2 || !expired.Rows[0].Expired || expired.Rows[0] != again.Rows[0] {
		t.Fatal("snapshot changed TTL, expiry or ordering")
	}
	s.matcher.BindFingerprintsWithSessionID("lcp:v1::fixture::model::private-caller", []string{"private-fp", "private-second-fp"}, nil, "", 1, a.ID, "private-session")
	gen := s.matcher.CurrentGeneration()
	prefix := mgr.SnapshotCacheInventory("lcp", 0, 1)
	if prefix.Total != 1 || len(prefix.Rows) != 1 || prefix.Rows[0].PrefixLength != 2 || prefix.Rows[0].Provider != "fixture" || prefix.Rows[0].Model != "model" ||
		prefix.Rows[0].ObjectHash != diagnostics.Hash("private-session") || gen != s.matcher.CurrentGeneration() {
		t.Fatal("bad LCP page")
	}
	raw, _ := json.Marshal([]diagnostics.InventoryPage{first, second, prefix})
	if strings.Contains(string(raw), "private-") {
		t.Fatal("raw cache identity exposed")
	}
	mgr.SetPluginScheduler(&fakePluginScheduler{})
	if mgr.SnapshotCacheInventory("lcp", 0, 1).Status != "unsupported" {
		t.Fatal("reported inactive selector as live")
	}
}
