package management

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/gin-gonic/gin"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	coreauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
)

func TestLiveRequestsQuery(t *testing.T) {
	manager := coreauth.NewManager(nil, nil, nil)
	defer manager.CloseFlowControl()
	h := &Handler{authManager: manager}
	query := func(req *http.Request, want int) *httptest.ResponseRecorder {
		t.Helper()
		w := httptest.NewRecorder()
		c, _ := gin.CreateTestContext(w)
		c.Request = req
		h.GetLiveRequests(c)
		if w.Code != want || w.Header().Get("Cache-Control") != "no-store" {
			t.Fatalf("status=%d, want %d and no-store", w.Code, want)
		}
		return w
	}
	for suffix, want := range map[string]int{"": 100, "?limit=1": 1, "?limit=200": 200} {
		req := httptest.NewRequest(http.MethodGet, "/live-requests"+suffix, nil)
		if got, valid := liveRequestsLimit(req); !valid || got != want {
			t.Fatalf("limit=%d, want %d", got, want)
		}
		w := query(req, http.StatusOK)
		var result coreauth.LiveRequestsSnapshot
		if err := json.Unmarshal(w.Body.Bytes(), &result); err != nil || result.SchemaVersion != 1 || result.Total != 0 || result.Requests == nil || result.Accounts == nil || result.Partial {
			t.Fatal("invalid empty snapshot")
		}
	}
	for _, suffix := range []string{"limit=0", "limit=201", "limit=9999999999999999999999", "limit=-1", "limit=%2B1", "limit=1.0", "limit=1e2", "limit=", "limit", "limit=1&limit=2", "limit=2&unknown=x", "limit=%zz", "limit=1;bad", "query=private-fixture"} {
		req := httptest.NewRequest(http.MethodGet, "/live-requests?"+suffix, nil)
		w := query(req, http.StatusBadRequest)
		if w.Body.String() != `{"error":"invalid_live_requests_query"}` {
			t.Fatal("invalid request must not echo query parameters")
		}
	}
	req := httptest.NewRequest(http.MethodGet, "/live-requests", strings.NewReader("fixture-data"))
	query(req, http.StatusBadRequest)
	req.ContentLength = -1
	req.TransferEncoding = []string{"chunked"}
	query(req, http.StatusBadRequest)
}

func TestLiveRequestsLocalManagerRequired(t *testing.T) {
	manager := coreauth.NewManager(nil, nil, nil)
	defer manager.CloseFlowControl()
	home := &config.Config{Home: config.HomeConfig{Enabled: true}}
	check := func(h *Handler, want int) {
		t.Helper()
		w := httptest.NewRecorder()
		c, _ := gin.CreateTestContext(w)
		c.Request = httptest.NewRequest(http.MethodGet, "/live-requests", nil)
		h.GetLiveRequests(c)
		if w.Code != want || w.Header().Get("Cache-Control") != "no-store" || strings.Contains(w.Body.String(), `"requests"`) {
			t.Fatalf("expected no snapshot and status %d, got %d", want, w.Code)
		}
	}
	check(&Handler{}, http.StatusServiceUnavailable)
	check(&Handler{cfg: home, authManager: manager}, http.StatusNotFound)
	manager.SetConfig(home)
	check(&Handler{cfg: &config.Config{}, authManager: manager}, http.StatusNotFound)
}
