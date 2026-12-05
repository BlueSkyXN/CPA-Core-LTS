package auth

import (
	"testing"
	"time"

	"github.com/router-for-me/CLIProxyAPI/v8/internal/auth/copilot"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/registry"
)

func TestCopilotCatalogDoesNotDriveSharedCredentialRefresh(t *testing.T) {
	start := time.Date(2026, 8, 20, 18, 9, 0, 0, time.UTC)
	lead := 5 * time.Minute
	setRefreshLeadFactory(t, copilot.Provider, func() *time.Duration { return &lead })
	a := &Auth{ID: "account", Provider: copilot.Provider, LastRefreshedAt: start, Metadata: map[string]any{"expired": start.Add(24 * time.Hour).Format(time.RFC3339)}}
	m := &Manager{}
	for _, catalog := range []*copilot.Catalog{nil, copilot.NewCatalog(nil, start.Add(-24*time.Hour))} {
		a.CopilotCatalog = catalog
		next, scheduled := nextRefreshCheckAt(start, a, time.Second)
		want := start.Add(24*time.Hour - lead)
		if !scheduled || !next.Equal(want) || m.shouldRefresh(a, start) {
			t.Fatalf("catalog affected credential clock: next=%s scheduled=%v", next, scheduled)
		}
		if !m.shouldRefresh(a, want) {
			t.Fatal("token refresh was not scheduled")
		}
	}
}

func TestCopilotDecisionsSelectionRequiresCurrentRouteOwner(t *testing.T) {
	reg := registry.GetGlobalRegistry()
	a := &Auth{ID: t.Name(), Provider: copilot.Provider, Status: StatusActive}
	t.Cleanup(func() { reg.UnregisterClient(a.ID) })
	route := &registry.ModelInfo{ID: "judge", SourceModelID: "judge", SupportsDecisions: true, PluginCatalog: true}
	for _, owns := range []bool{false, true} {
		route.PluginOwnsExecution = owns
		reg.RegisterClient(a.ID, a.Provider, []*registry.ModelInfo{route})
		if got := a.allowsModelProtocol(route.ID, true); got != owns {
			t.Fatalf("Decisions eligibility=%t with plugin execution=%t and no live SDK credential", got, owns)
		}
	}
}
