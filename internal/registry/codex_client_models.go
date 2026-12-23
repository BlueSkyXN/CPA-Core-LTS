package registry

import (
	"bytes"
	_ "embed"
	"fmt"
	"strings"

	"github.com/MoeForge/moego/json"

	"github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/modelcatalog"
	log "github.com/sirupsen/logrus"
)

//go:embed models/codex_client_models.json
var embeddedCodexClientModelsJSON []byte

type codexClientModelsPayload struct {
	Models []map[string]any `json:"models"`
}

func init() {
	if _, err := loadCodexClientModelsFromBytes(embeddedCodexClientModelsJSON, "embed"); err != nil {
		log.Warnf("registry: failed to parse embedded codex_client_models.json (Codex client catalog will remain unavailable until a valid remote refresh): %v", err)
	}
}

// GetCodexClientModelsJSON returns the current Codex client model catalog.
func GetCodexClientModelsJSON() []byte {
	data, _ := GetCodexClientModelsSnapshot()
	return data
}

// GetCodexClientModelsRevision returns the current revision of the Codex client model catalog.
func GetCodexClientModelsRevision() uint64 {
	modelsCatalogStore.mu.RLock()
	defer modelsCatalogStore.mu.RUnlock()
	return modelsCatalogStore.codexRevision
}

// GetCodexClientModelsSnapshot returns a consistent catalog copy and revision.
// The revision changes only when validated catalog content changes.
func GetCodexClientModelsSnapshot() ([]byte, uint64) {
	modelsCatalogStore.mu.RLock()
	defer modelsCatalogStore.mu.RUnlock()
	return bytes.Clone(modelsCatalogStore.codexData), modelsCatalogStore.codexRevision
}

// CodexClientModelUsesResponsesLite reports whether the active template requests Responses Lite.
func CodexClientModelUsesResponsesLite(slug string) bool {
	modelsCatalogStore.mu.RLock()
	defer modelsCatalogStore.mu.RUnlock()
	return modelsCatalogStore.codex.UsesResponsesLite(slug)
}

// CodexClientModelThinkingLevels returns a copy of the template's supported reasoning levels.
func CodexClientModelThinkingLevels(slug string) []string {
	modelsCatalogStore.mu.RLock()
	defer modelsCatalogStore.mu.RUnlock()
	return modelsCatalogStore.codex.ThinkingLevels(slug)
}

type CodexPersistentTemplate = modelcatalog.CodexPersistentTemplate

// CodexClientPersistentTemplate returns the template from the current catalog.
// The selected route must independently advertise persistent mode.
func CodexClientPersistentTemplate(slug string) (CodexPersistentTemplate, bool) {
	modelsCatalogStore.mu.RLock()
	defer modelsCatalogStore.mu.RUnlock()
	return modelsCatalogStore.codex.PersistentTemplate(slug)
}

// loadCodexClientModelsFromBytes reports whether registered Codex models need refreshing.
func loadCodexClientModelsFromBytes(data []byte, source string) (bool, error) {
	if err := validateCodexClientModelsForLTS(data); err != nil {
		return false, fmt.Errorf("%s: %w", source, err)
	}

	data, err := qualifyAstraAsyncGuidance(data)
	if err != nil {
		return false, fmt.Errorf("%s: %w", source, err)
	}
	client, err := modelcatalog.ParseCodexClientModels(data)
	if err != nil {
		return false, fmt.Errorf("%s: %w", source, err)
	}

	store := modelsCatalogStore
	store.mu.Lock()
	defer store.mu.Unlock()
	if bytes.Equal(store.codexData, data) {
		return false, nil
	}
	store.codexData = bytes.Clone(data)
	store.codex = client
	store.codexRevision++
	if store.data == nil {
		return false, nil
	}
	next := *store.data
	if !next.ApplyCodexEffortUpdates(client) {
		return false, nil
	}
	store.data = &next
	return true, nil
}

func validateCodexClientModelsForLTS(data []byte) error {
	if err := ValidateCodexClientModelsJSON(data); err != nil {
		return err
	}
	if err := ValidateCodexClientModelsLTSCompatibility(data); err != nil {
		return fmt.Errorf("LTS compatibility: %w", err)
	}
	return nil
}

// ValidateCodexClientModelsJSON validates the fields required to serve a
// complete Codex client model catalog.
func ValidateCodexClientModelsJSON(data []byte) error {
	_, err := modelcatalog.ParseCodexClientModels(data)
	return err
}

// ValidateCodexClientModelsLTSCompatibility enforces the Codex client model
// capabilities required by CPA-Core-LTS without mixing downstream policy into
// the upstream-compatible catalog schema validator.
func ValidateCodexClientModelsLTSCompatibility(data []byte) error {
	var payload codexClientModelsPayload
	if err := json.Unmarshal(data, &payload); err != nil {
		return fmt.Errorf("decode Codex client model catalog: %w", err)
	}

	models := make(map[string]map[string]any, len(payload.Models))
	for _, model := range payload.Models {
		slug, _ := model["slug"].(string)
		slug = strings.TrimSpace(slug)
		if slug != "" {
			models[slug] = model
		}
	}

	requirements := []struct {
		slug      string
		required  []string
		forbidden []string
	}{
		{slug: "gpt-5.6-sol", required: []string{"max", "ultra"}},
		{slug: "gpt-5.6-terra", required: []string{"max", "ultra"}},
		{slug: "gpt-5.6-luna", required: []string{"max"}, forbidden: []string{"ultra"}},
		{slug: "gpt-6-astra", required: []string{"max", "ultra"}},
	}
	for _, requirement := range requirements {
		model, ok := models[requirement.slug]
		if !ok {
			return fmt.Errorf("Codex client model catalog is missing LTS model %q", requirement.slug)
		}
		levels, ok := model["supported_reasoning_levels"].([]any)
		if !ok {
			return fmt.Errorf("Codex client model %q has invalid supported_reasoning_levels", requirement.slug)
		}
		seen := make(map[string]struct{}, len(levels))
		for _, rawLevel := range levels {
			level, okLevel := rawLevel.(map[string]any)
			if !okLevel {
				continue
			}
			effort, _ := level["effort"].(string)
			effort = strings.TrimSpace(effort)
			if effort != "" {
				seen[effort] = struct{}{}
			}
		}
		for _, effort := range requirement.required {
			if _, ok = seen[effort]; !ok {
				return fmt.Errorf("Codex client model %q is missing required reasoning effort %q", requirement.slug, effort)
			}
		}
		for _, effort := range requirement.forbidden {
			if _, ok = seen[effort]; ok {
				return fmt.Errorf("Codex client model %q must not expose reasoning effort %q", requirement.slug, effort)
			}
		}
	}
	return nil
}
