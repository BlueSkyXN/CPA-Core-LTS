package management

import (
	"net/http"
	"net/url"
	"strconv"
	"strings"

	"github.com/gin-gonic/gin"
)

// GetLiveRequests reads the current standalone Manager snapshot. The v8
// observability endpoint keeps its separate counts-only contract.
func (h *Handler) GetLiveRequests(c *gin.Context) {
	c.Header("Cache-Control", "no-store")
	h.mu.Lock()
	manager, home := h.authManager, h.cfg != nil && h.cfg.Home.Enabled
	h.mu.Unlock()
	if home || manager.HomeEnabled() {
		c.AbortWithStatus(http.StatusNotFound)
		return
	}
	if manager == nil {
		c.JSON(http.StatusServiceUnavailable, gin.H{"error": "live_requests_unavailable"})
		return
	}
	limit, ok := liveRequestsLimit(c.Request)
	if !ok {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid_live_requests_query"})
		return
	}
	c.JSON(http.StatusOK, manager.LiveRequestsSnapshot(limit))
}

func liveRequestsLimit(r *http.Request) (int, bool) {
	if r.ContentLength != 0 || len(r.TransferEncoding) != 0 {
		return 0, false
	}
	raw := r.URL.RawQuery
	if raw == "" {
		return 100, true
	}
	if strings.Contains(raw, "&") {
		return 0, false
	}
	values, err := url.ParseQuery(raw)
	if err != nil || len(values) != 1 || len(values["limit"]) != 1 {
		return 0, false
	}
	n, err := strconv.ParseUint(values.Get("limit"), 10, 8)
	return int(n), err == nil && n > 0 && n <= 200
}
