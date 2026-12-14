package openai

import (
	"context"
	"strconv"
	"strings"
	"time"

	"github.com/router-for-me/CLIProxyAPI/v8/internal/registry"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/thinking"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/api/handlers"
	coreauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
)

func websocketUpstreamSupportsIncrementalInput(attributes map[string]string, metadata map[string]any) bool {
	if len(attributes) > 0 {
		if raw := strings.TrimSpace(attributes["websockets"]); raw != "" {
			parsed, errParse := strconv.ParseBool(raw)
			if errParse == nil {
				return parsed
			}
		}
	}
	if len(metadata) == 0 {
		return false
	}
	raw, ok := metadata["websockets"]
	if !ok || raw == nil {
		return false
	}
	switch value := raw.(type) {
	case bool:
		return value
	case string:
		parsed, errParse := strconv.ParseBool(strings.TrimSpace(value))
		if errParse == nil {
			return parsed
		}
	default:
	}
	return false
}

func (h *OpenAIResponsesAPIHandler) websocketUpstreamSupportsIncrementalInputForModel(ctx context.Context, modelName string) bool {
	auths, _ := h.responsesWebsocketAvailableAuthsForModel(ctx, modelName)
	for _, auth := range auths {
		if responsesWebsocketAuthSupportsIncrementalInput(auth) {
			return true
		}
	}
	return false
}

func (h *OpenAIResponsesAPIHandler) websocketUpstreamSupportsCompactionReplayForModel(ctx context.Context, modelName string) bool {
	auths, _ := h.responsesWebsocketAvailableAuthsForModel(ctx, modelName)
	if len(auths) == 0 {
		return false
	}
	for _, auth := range auths {
		if !responsesWebsocketAuthSupportsCompactionReplay(auth) {
			return false
		}
	}
	return true
}

func (h *OpenAIResponsesAPIHandler) responsesWebsocketAvailableAuthsForModel(ctx context.Context, modelName string) ([]*coreauth.Auth, string) {
	if h == nil || h.AuthManager == nil {
		return nil, ""
	}
	resolvedModelName := h.responsesWebsocketResolvedModelName(ctx, modelName)
	providerSet, modelKey := responsesWebsocketProviderSetForModel(resolvedModelName)
	if len(providerSet) == 0 {
		return nil, modelKey
	}

	now := time.Now()
	auths := h.AuthManager.List()
	available := make([]*coreauth.Auth, 0, len(auths))
	for _, auth := range auths {
		// LTS: auto-model routing keeps its per-account gate in front of upstream's model match.
		if !h.AuthManager.CheckAutoRouteAccount(ctx, auth) || !h.responsesWebsocketAuthMatchesModel(auth, providerSet, resolvedModelName, modelKey, now) {
			continue
		}
		available = append(available, auth)
	}
	return available, modelKey
}

func (h *OpenAIResponsesAPIHandler) responsesWebsocketHasAlternativeReplayTarget(ctx context.Context, modelName string, rawJSON []byte, failedAuthID string) bool {
	if h == nil || h.BaseAPIHandler == nil || h.AuthManager == nil {
		return false
	}
	return h.HasAlternativeExecutionTarget(ctx, h.HandlerType(), modelName, rawJSON, failedAuthID)
}

func (h *OpenAIResponsesAPIHandler) responsesWebsocketUsesCodexWebsocketPassthrough(modelName string) bool {
	return h.responsesWebsocketUsesUpstreamWebsocketPassthrough(context.Background(), modelName)
}

func (h *OpenAIResponsesAPIHandler) responsesWebsocketUsesUpstreamWebsocketPassthrough(ctx context.Context, modelName string) bool {
	modelName = strings.TrimSpace(modelName)
	if h == nil || h.AuthManager == nil || modelName == "" {
		return false
	}
	auths, _ := h.responsesWebsocketAvailableAuthsForModel(ctx, modelName)
	if len(auths) == 0 {
		return false
	}
	provider := ""
	for _, auth := range auths {
		if auth == nil {
			return false
		}
		authProvider := strings.ToLower(strings.TrimSpace(auth.Provider))
		if authProvider != "codex" && authProvider != "xai" {
			return false
		}
		if provider == "" {
			provider = authProvider
			if _, ok := h.AuthManager.Executor(provider); !ok {
				return false
			}
		} else if authProvider != provider {
			return false
		}
		if !websocketUpstreamSupportsIncrementalInput(auth.Attributes, auth.Metadata) {
			return false
		}
	}
	return provider != ""
}

func responsesWebsocketAuthSupportsIncrementalInput(auth *coreauth.Auth) bool {
	if auth == nil {
		return false
	}
	return websocketUpstreamSupportsIncrementalInput(auth.Attributes, auth.Metadata)
}

func responsesWebsocketBaseModelKey(modelName string) string {
	parsed := thinking.ParseSuffix(modelName)
	if baseModel := strings.TrimSpace(parsed.ModelName); baseModel != "" {
		return baseModel
	}
	return strings.TrimSpace(modelName)
}

func (h *OpenAIResponsesAPIHandler) responsesWebsocketPinnedAuthMatchesModel(auth *coreauth.Auth, modelName string, pinnedModelKey string, homeRuntime bool) bool {
	if auth == nil {
		return false
	}
	now := time.Now()
	if homeRuntime {
		modelKey := responsesWebsocketBaseModelKey(modelName)
		return strings.EqualFold(strings.TrimSpace(pinnedModelKey), strings.TrimSpace(modelKey)) &&
			responsesWebsocketAuthAvailableForModel(auth, modelKey, now)
	}
	// Routed turn models are concrete once the auto route is bound; the background
	// context only matters for a bare probe of an unbound "auto".
	resolvedModelName := h.responsesWebsocketResolvedModelName(context.Background(), modelName)
	providerSet, modelKey := responsesWebsocketProviderSetForModel(resolvedModelName)
	return h.responsesWebsocketAuthMatchesModel(auth, providerSet, resolvedModelName, modelKey, now)
}

// responsesWebsocketResolvedModelName resolves a bare "auto" request to the model of
// its auto route. LTS routes "auto" per request through Manager.ResolveAutoRoute
// (there is no registry-wide "first available model" fallback), so an auto route
// that cannot be resolved stays unresolved and matches no provider here.
func (h *OpenAIResponsesAPIHandler) responsesWebsocketResolvedModelName(ctx context.Context, modelName string) string {
	if h == nil || h.AuthManager == nil || thinking.ParseSuffix(modelName).ModelName != "auto" {
		return modelName
	}
	_, resolved, errResolve := h.AuthManager.ResolveAutoRoute(ctx, modelName, nil)
	if errResolve != nil || resolved == "" {
		return modelName
	}
	return resolved
}

func responsesWebsocketProviderSetForModel(resolvedModelName string) (map[string]struct{}, string) {
	parsed := thinking.ParseSuffix(resolvedModelName)
	baseModel := strings.TrimSpace(parsed.ModelName)
	providers := handlers.RegisteredModelProviders(resolvedModelName, baseModel)
	providerSet := make(map[string]struct{}, len(providers))
	for _, provider := range providers {
		providerKey := strings.TrimSpace(strings.ToLower(provider))
		if providerKey == "" {
			continue
		}
		providerSet[providerKey] = struct{}{}
	}
	exactModel := strings.TrimSpace(resolvedModelName)
	modelKey := baseModel
	if modelKey == "" {
		modelKey = exactModel
	} else if len(providerSet) > 0 && exactModel != baseModel && len(handlers.RegisteredModelProviders(baseModel, baseModel)) == 0 {
		modelKey = exactModel
	}
	return providerSet, modelKey
}

func (h *OpenAIResponsesAPIHandler) responsesWebsocketAuthMatchesModel(auth *coreauth.Auth, providerSet map[string]struct{}, resolvedModelName, modelKey string, now time.Time) bool {
	if auth == nil {
		return false
	}
	providerKey := strings.TrimSpace(strings.ToLower(auth.Provider))
	if _, ok := providerSet[providerKey]; !ok {
		return false
	}
	if (providerKey == "copilot" || providerKey == "devin") && h.AuthManager != nil && !h.AuthManager.HomeEnabled() {
		source := h.AuthManager.ResolveExecutionModel(auth, resolvedModelName)
		return source != "" && responsesWebsocketAuthAvailableForModel(auth, source, now)
	}
	exactModel := strings.TrimSpace(resolvedModelName)
	if exactModel != "" && exactModel != modelKey && registry.GetGlobalRegistry().ClientSupportsModel(auth.ID, exactModel) {
		return responsesWebsocketAuthAvailableForModel(auth, exactModel, now)
	}
	if modelKey != "" && !registry.GetGlobalRegistry().ClientSupportsModel(auth.ID, modelKey) {
		return false
	}
	return responsesWebsocketAuthAvailableForModel(auth, modelKey, now)
}

func responsesWebsocketAuthSupportsCompactionReplay(auth *coreauth.Auth) bool {
	if auth == nil {
		return false
	}
	return strings.EqualFold(strings.TrimSpace(auth.Provider), "codex")
}

func responsesWebsocketAuthAvailableForModel(auth *coreauth.Auth, modelName string, now time.Time) bool {
	return coreauth.IsAuthAvailableForModel(auth, modelName, now)
}
