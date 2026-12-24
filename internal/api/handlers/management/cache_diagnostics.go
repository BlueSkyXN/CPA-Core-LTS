package management

import (
	"encoding/hex"
	"net/http"
	"net/url"
	"strconv"
	"strings"

	"github.com/gin-gonic/gin"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/diagnostics"
)

func validDiagnosticHash(value string) bool {
	if len(value) != 64 {
		return false
	}
	_, err := hex.DecodeString(value)
	return err == nil
}

func (h *Handler) GetCacheDiagnostics(c *gin.Context) {
	id := strings.ToLower(strings.TrimSpace(c.Param("id")))
	if !validDiagnosticHash(id) {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid diagnostic id"})
		return
	}
	if h.authManager == nil {
		c.JSON(http.StatusNotImplemented, gin.H{"error": "cache diagnostics unavailable"})
		return
	}
	trace, ok := h.authManager.CacheDiagnostics(id)
	if !ok || (c.Query("instance_id") != "" && trace.InstanceID != c.Query("instance_id")) {
		c.JSON(http.StatusNotFound, gin.H{"error": "diagnostic record unavailable"})
		return
	}
	c.Header("Cache-Control", "no-store")
	c.JSON(http.StatusOK, trace)
}

func (h *Handler) GetCacheDiagnosticsCapabilities(c *gin.Context) {
	if h.authManager == nil {
		c.JSON(http.StatusNotImplemented, gin.H{"error": "cache diagnostics unavailable"})
		return
	}
	cfg := h.configSnapshot()
	enabled := cfg != nil && cfg.UsageStatisticsEnabled
	c.Header("Cache-Control", "no-store")
	c.JSON(http.StatusOK, gin.H{
		"version": 1, "recording_enabled": enabled, "request_details": true, "session_snapshot": true,
		"trace_search_version": 1, "inventory_version": 1, "lookup_id_types": diagnostics.LookupIDTypes,
		"retention_seconds": int(diagnostics.Retention.Seconds()), "store": h.authManager.CacheDiagnosticsOverview(),
	})
}

func (h *Handler) GetCacheInventory(c *gin.Context) {
	c.Header("Cache-Control", "no-store")
	if h.authManager == nil {
		c.JSON(http.StatusNotImplemented, gin.H{"code": "cache_diagnostics_unavailable"})
		return
	}
	invalid := func() { c.JSON(http.StatusBadRequest, gin.H{"code": "cache_inventory_query_invalid"}) }
	if len(c.Request.URL.RawQuery) > 1024 {
		invalid()
		return
	}
	values, err := url.ParseQuery(c.Request.URL.RawQuery)
	if err != nil {
		invalid()
		return
	}
	offset, limit := 0, 30
	for key, entries := range values {
		if len(entries) != 1 {
			invalid()
			return
		}
		switch key {
		case "kind", "instance_id":
		case "offset":
			offset, err = strconv.Atoi(entries[0])
		case "limit":
			limit, err = strconv.Atoi(entries[0])
		default:
			invalid()
			return
		}
		if err != nil {
			invalid()
			return
		}
	}
	kind := values.Get("kind")
	switch kind {
	case "session_binding", "lcp", "oauth_binding", "oauth_trajectory":
	default:
		invalid()
		return
	}
	if limit < 1 || limit > maxCacheTracePage || offset < 0 || offset > 1<<31-1 {
		invalid()
		return
	}
	page := h.authManager.SnapshotCacheInventory(kind, offset, limit)
	if id := values.Get("instance_id"); id != "" && id != page.InstanceID {
		c.JSON(http.StatusConflict, gin.H{"code": "cache_inventory_instance_changed"})
		return
	}
	c.JSON(http.StatusOK, page)
}

func (h *Handler) QueryCacheSession(c *gin.Context) {
	c.Header("Cache-Control", "no-store")
	var query struct {
		Provider      string `json:"provider"`
		Model         string `json:"model"`
		SessionHash   string `json:"session_hash"`
		DiagnosticsID string `json:"diagnostics_id"`
	}
	c.Request.Body = http.MaxBytesReader(c.Writer, c.Request.Body, 4096)
	if err := c.ShouldBindJSON(&query); err != nil || !validDiagnosticHash(query.SessionHash) || strings.TrimSpace(query.Provider) == "" || strings.TrimSpace(query.Model) == "" || len(query.Model) > 192 || len(query.Provider) > 192 {
		c.JSON(http.StatusBadRequest, gin.H{"error": "provider, model and session_hash are required"})
		return
	}
	if h.authManager == nil {
		c.JSON(http.StatusNotImplemented, gin.H{"error": "session snapshot unavailable"})
		return
	}
	if query.DiagnosticsID != "" && !validDiagnosticHash(query.DiagnosticsID) {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid diagnostic id"})
		return
	}
	c.JSON(http.StatusOK, h.authManager.SnapshotCacheSession(strings.TrimSpace(query.Provider), strings.TrimSpace(query.Model), strings.ToLower(query.SessionHash), strings.ToLower(query.DiagnosticsID)))
}
