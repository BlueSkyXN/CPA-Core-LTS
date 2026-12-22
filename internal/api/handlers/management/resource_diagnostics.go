package management

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"slices"
	"time"
	"unicode/utf8"

	"github.com/gin-gonic/gin"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/api/handlers"
	coreauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	coresession "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/session"
)

const maxDiagnosticReferences = 4096

type resourceDiagnosticsResponse struct {
	coreauth.ResourceRouteReport
	SchemaVersion int             `json:"schema_version"`
	Keys          []flowReference `json:"keys"`
	CredentialIDs []string        `json:"credential_ids"`
}

// QueryResourceDiagnostics reads local route availability without selecting an
// account, acquiring Flow capacity, or calling an upstream provider.
func (h *Handler) QueryResourceDiagnostics(c *gin.Context) {
	c.Header("Cache-Control", "no-store")
	q, valid := readResourceRouteQuery(c)
	if !valid {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid_resource_query"})
		return
	}
	h.mu.Lock()
	cfg, manager, host, path := h.readOnlyConfigLocked(), h.authManager, h.pluginHost, h.configFilePath
	h.mu.Unlock()
	if (cfg != nil && cfg.Home.Enabled) || manager.HomeEnabled() {
		c.AbortWithStatus(http.StatusNotFound)
		return
	}
	if cfg == nil || manager == nil {
		c.JSON(http.StatusServiceUnavailable, gin.H{"error": "resource_diagnostics_unavailable"})
		return
	}

	if q.View == "directory" {
		// The v8 editor reads the file. During a watcher reload its revision
		// may already differ from the accepted and applied runtime versions.
		snapshot, err := config.ReadConfigFileSnapshot(path)
		if err != nil {
			c.JSON(http.StatusServiceUnavailable, gin.H{"error": "resource_directory_unavailable"})
			return
		}
		raw := snapshot.Bytes()
		if !checkConfigRevision(c, raw, true) {
			return
		}
		if cfg.SourceHash != snapshot.SourceHash() {
			cfg, err = config.ParseConfigBytes(raw)
			if err != nil {
				c.JSON(http.StatusUnprocessableEntity, gin.H{"error": "invalid_config"})
				return
			}
		}
	}
	keys, valid, truncated := diagnosticKeyReferences(cfg.APIKeys, q.KeyRef)
	if !valid {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid_key_ref"})
		return
	}
	ids := cfg.ResourceCredentialIDs()
	if len(ids) > maxDiagnosticReferences {
		truncated = true
		ids = ids[:maxDiagnosticReferences]
	}
	if q.View == "directory" {
		c.JSON(http.StatusOK, gin.H{"schema_version": 1, "keys": keys, "credential_ids": ids, "partial": truncated})
		return
	}
	if q.Model != "" && cfg.ResourceNameIsSecret()(q.Model) {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid_resource_query"})
		return
	}

	if host != nil {
		// The built-in Host is installed even when no scheduler plugin is active.
		active := host.HasScheduler()
		q.SchedulerActive = &active
	}
	q.AcceptsModel = handlers.PassesTextRouteModelChecks
	q.ResolveProviders = handlers.RegisteredModelProviders
	q.SourceHash = cfg.SourceHash
	ctx, cancel := context.WithTimeout(c.Request.Context(), 15*time.Second)
	defer cancel()
	report, err := manager.InspectResourceRoutes(ctx, q)
	if err != nil {
		if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
			c.JSON(http.StatusRequestTimeout, gin.H{"error": "resource_diagnostics_timeout"})
			return
		}
		c.JSON(http.StatusServiceUnavailable, gin.H{"error": "resource_diagnostics_unavailable"})
		return
	}

	if truncated {
		report.Partial = true
		if !slices.Contains(report.Warnings, "partial") {
			report.Warnings = append(report.Warnings, "partial")
		}
	}
	c.JSON(http.StatusOK, resourceDiagnosticsResponse{ResourceRouteReport: report, SchemaVersion: 1, Keys: keys, CredentialIDs: ids})
}

// Bound the response, not the set of authorized caller references. A key
// copied from Flow can be valid even if it falls beyond the directory cap.
func diagnosticKeyReferences(configured []string, selected string) ([]flowReference, bool, bool) {
	keys := make([]flowReference, 0, min(len(configured), maxDiagnosticReferences))
	seen := make(map[string]bool)
	found, truncated := selected == "", false
	for i, key := range configured {
		ref := coresession.CallerScope(key)
		if ref == "" || seen[ref] {
			continue
		}
		if ref == selected {
			found = true
		}
		if len(keys) == maxDiagnosticReferences {
			truncated = true
			if ref == selected {
				keys[len(keys)-1] = flowReference{Ref: ref, Label: fmt.Sprintf("API Key %d", i+1)}
			}
			if found {
				break
			}
			continue
		}
		seen[ref] = true
		keys = append(keys, flowReference{Ref: ref, Label: fmt.Sprintf("API Key %d", i+1)})
	}
	return keys, found, truncated
}

func readResourceRouteQuery(c *gin.Context) (coreauth.ResourceRouteQuery, bool) {
	q := coreauth.ResourceRouteQuery{Protocol: "any", Limit: 100}
	body, err := io.ReadAll(http.MaxBytesReader(c.Writer, c.Request.Body, 4096))
	if err != nil || !utf8.Valid(body) || c.Request.URL.RawQuery != "" {
		return q, false
	}

	// A misspelled, null or repeated key_ref must never widen a query to
	// global health. Match the exact field names once each.
	fields := map[string]any{
		"view": &q.View, "key_ref": &q.KeyRef, "model": &q.Model,
		"protocol": &q.Protocol, "offset": &q.Offset, "limit": &q.Limit,
	}
	fieldCount := len(fields)
	dec := json.NewDecoder(bytes.NewReader(body))
	if token, err := dec.Token(); err != nil || token != json.Delim('{') {
		return q, false
	}
	for dec.More() {
		name, err := dec.Token()
		field, ok := name.(string)
		dst := fields[field]
		var raw json.RawMessage
		if err != nil || !ok || dst == nil || dec.Decode(&raw) != nil || string(raw) == "null" || json.Unmarshal(raw, dst) != nil {
			return q, false
		}
		delete(fields, field)
	}
	if token, err := dec.Token(); err != nil || token != json.Delim('}') {
		return q, false
	}
	if _, err := dec.Token(); err != io.EOF {
		return q, false
	}
	if q.View == "directory" {
		return q, len(fields) == fieldCount-1
	}
	return q, q.Valid()
}
