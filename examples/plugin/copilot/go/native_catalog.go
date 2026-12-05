package main

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/router-for-me/CLIProxyAPI/v8/internal/auth/copilot"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginapi"
)

const (
	maxNativeCatalogBytes = 2 * 1024 * 1024
	maxNativeCatalogItems = 256
)

type catalogOwner struct{ id, index string }
type catalogKey struct {
	catalogOwner
	credential string
}

func (key catalogKey) closedBy(req pluginapi.CloseExecutionSessionRequest) bool {
	return closeMatches(&executionIdentity{authID: key.id, authIndex: key.index}, req)
}

type nativeCatalogEntry struct {
	models  []pluginapi.ModelInfo
	account *copilot.Catalog
	expires time.Time
}

type catalogFlight struct {
	done  chan struct{}
	entry nativeCatalogEntry
	err   error
}

// nativeModels 按凭证缓存账号目录；目录失败返回明确错误码，绝不伪造静态目录。
func (r *pluginRuntime) nativeModels(auth copilotAuth, callbackID string, cfg pluginConfig) ([]pluginapi.ModelInfo, error) {
	entry, err := r.nativeCatalog(auth, callbackID, cfg)
	if err != nil {
		return nil, err
	}
	return cloneModels(entry.models), nil
}

// catalogAllowsEndpoint 判断账号目录是否允许用某个上游端点调用该模型。目录只发布
// 声明了 HTTP 推理端点的模型，所以未声明端点的模型（仅 embeddings）对任何推理协议都不可用。
func catalogAllowsEndpoint(entry nativeCatalogEntry, model, endpoint string) bool {
	for _, item := range entry.models {
		if item.ID == model {
			return slices.Contains(item.SupportedEndpoints, endpoint)
		}
	}
	return false
}

// nativeCatalog 与 nativeModels 共用缓存，但同时保留账号声明的端点。
func (r *pluginRuntime) nativeCatalog(auth copilotAuth, callbackID string, cfg pluginConfig) (nativeCatalogEntry, error) {
	if cfg.CopilotAPIEndpoint == "" {
		return nativeCatalogEntry{}, newPluginCallError("models_unavailable", "Copilot API endpoint is not configured", http.StatusServiceUnavailable, false)
	}
	r.mu.Lock()
	epoch := cfg.generation
	key := catalogKey{auth.owner, sessionDigest([]string{copilotTokenCacheKey(auth, cfg.GitHubAPIEndpoint), cfg.CopilotAPIEndpoint, strconv.FormatUint(epoch, 10)})}
	cached := r.nativeCatalogs[key]
	if time.Now().Before(cached.expires) && cached.account.Active(time.Now()) == cached.account {
		r.mu.Unlock()
		return cloneCatalog(cached), nil
	}
	if flight := r.catalogFlights[key]; flight != nil {
		r.mu.Unlock()
		<-flight.done
		return cloneCatalog(flight.entry), flight.err
	}
	flight := &catalogFlight{done: make(chan struct{})}
	r.catalogFlights[key] = flight
	r.mu.Unlock()
	entry, err := r.fetchNativeCatalog(auth, callbackID, cfg, cached.account.Active(time.Now()))
	r.mu.Lock()
	if r.catalogFlights[key] != flight {
		entry, err = nativeCatalogEntry{}, newPluginCallError("catalog_closed", "Copilot credential directory was invalidated", http.StatusConflict, false)
	} else if err == nil && epoch == r.generation {
		entry.expires = time.Now().Add(cfg.ModelCacheTTL)
		r.nativeCatalogs[key] = entry
	}
	flight.entry, flight.err = entry, err
	if r.catalogFlights[key] == flight {
		delete(r.catalogFlights, key)
	}
	close(flight.done)
	r.mu.Unlock()
	return cloneCatalog(entry), err
}

func cloneCatalog(entry nativeCatalogEntry) nativeCatalogEntry {
	entry.models = cloneModels(entry.models)
	return entry
}

func (r *pluginRuntime) fetchNativeCatalog(auth copilotAuth, callbackID string, cfg pluginConfig, previous *copilot.Catalog) (nativeCatalogEntry, error) {
	if callbackID == "" || r.caller == nil {
		return nativeCatalogEntry{}, newPluginCallError("catalog_unavailable", "Copilot catalog requires a host callback context", http.StatusServiceUnavailable, true)
	}
	state, err := r.cachedCopilotToken(auth, callbackID, cfg, "")
	if err != nil {
		return nativeCatalogEntry{}, err
	}
	// 401 只重试一次：带 rejectedToken 强制重换短时 token 后重放目录请求。
	for attempt := 0; attempt < 2; attempt++ {
		response, errRequest := doHostHTTP(r.caller, hostHTTPRequest{
			HostCallbackID: callbackID, Method: http.MethodGet,
			URL: cfg.CopilotAPIEndpoint + "/models", Headers: copilotCatalogHeaders(cfg, state.Token),
		})
		if errRequest != nil {
			return nativeCatalogEntry{}, newPluginCallError("catalog_unavailable", "Copilot catalog request failed", http.StatusBadGateway, true)
		}
		if response.StatusCode != http.StatusOK {
			if attempt == 0 && response.StatusCode == http.StatusUnauthorized {
				state, err = r.cachedCopilotToken(auth, callbackID, cfg, state.Token)
				if err != nil {
					return nativeCatalogEntry{}, err
				}
				continue
			}
			return nativeCatalogEntry{}, copilotUpstreamError(response.StatusCode, response.Body)
		}
		entry, parseErr := parseNativeCatalog(response.Body, cfg.ExcludedModelPrefixes)
		if entry.account == nil {
			return entry, parseErr
		}
		client := &http.Client{Transport: engineTransport{caller: r.caller, callback: callbackID, cfg: cfg}, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
		meta, metaErr := copilot.FetchAutoMetadata(context.Background(), client, sharedCopilotOrigin, state.Token, auth.GitHubToken)
		var status copilot.HTTPError
		switch {
		case metaErr == nil:
			entry.account = entry.account.WithAuto(meta)
		case errors.As(metaErr, &status) && (status.Code == 401 || status.Code == 403 || status.Code == 404):
		default:
			entry.account = entry.account.WithPreviousAuto(previous)
		}
		for _, tier := range copilot.FusionModels {
			if entry.account.HasTier(tier.Tier) && !modelExcludedByPrefix(tier.Model, cfg.ExcludedModelPrefixes) && !modelExcludedByPrefix(strings.TrimPrefix(tier.Model, copilot.ModelPrefix), cfg.ExcludedModelPrefixes) {
				entry.models = append(entry.models, pluginapi.ModelInfo{ID: tier.Model, DisplayName: tier.Name, OwnedBy: "copilot", SupportedEndpoints: []string{copilot.Chat, copilot.Responses}, SupportedGenerationMethods: []string{"chat"}})
			}
		}
		if len(entry.models) > 0 {
			return entry, nil
		}
		return entry, parseErr
	}
	return nativeCatalogEntry{}, newPluginCallError("models_schema_invalid", "Copilot catalog contains no valid enabled models", http.StatusBadGateway, true)
}

func copilotCatalogError() error {
	return newPluginCallError("models_schema_invalid", "Copilot catalog contains no valid enabled models or has an invalid schema", http.StatusBadGateway, true)
}

func parseNativeCatalog(raw []byte, excludedPrefixes []string) (nativeCatalogEntry, error) {
	entry := nativeCatalogEntry{}
	if len(raw) == 0 || len(raw) > maxNativeCatalogBytes {
		return entry, copilotCatalogError()
	}
	var object struct {
		Data []json.RawMessage `json:"data"`
	}
	if json.Unmarshal(raw, &object) != nil || object.Data == nil {
		return entry, copilotCatalogError()
	}
	if len(object.Data) > maxNativeCatalogItems {
		return entry, copilotCatalogError()
	}
	seen := make(map[string]struct{}, len(object.Data))
	physical := make([]copilot.Model, 0, len(object.Data))
	for _, rawModel := range object.Data {
		var model copilotCatalogModel
		if json.Unmarshal(rawModel, &model) != nil {
			return entry, copilotCatalogError()
		}
		id := strings.TrimSpace(model.ID)
		if id == "" || len(id) > 512 || strings.ContainsAny(id, "\x00\r\n") {
			return entry, copilotCatalogError()
		}
		// policy.state 一旦声明，只有 enabled 才发布；未声明视为可用。
		if model.Policy != nil && !strings.EqualFold(strings.TrimSpace(model.Policy.State), "enabled") {
			continue
		}
		if len(copilotGenerationMethods(model)) == 0 {
			continue
		}
		if modelExcludedByPrefix(id, excludedPrefixes) {
			continue
		}
		if _, exists := seen[id]; exists {
			continue
		}
		if copilot.ModelTier(copilot.ModelPrefix+strings.TrimPrefix(id, copilot.ModelPrefix)) != "" || strings.TrimPrefix(id, copilot.ModelPrefix) == "auto" {
			continue
		}
		var entryModel copilot.Model
		if err := json.Unmarshal(rawModel, &entryModel); err != nil {
			return entry, copilotCatalogError()
		}
		entryModel.Endpoints = copilotInferenceEndpoints(model)
		physical = append(physical, entryModel)
		seen[id] = struct{}{}
		entry.models = append(entry.models, copilotModelInfo(model))
	}
	entry.account = copilot.NewCatalog(physical, time.Now())
	if len(entry.models) == 0 {
		return entry, copilotCatalogError()
	}
	return entry, nil
}

func modelExcludedByPrefix(id string, prefixes []string) bool {
	for _, prefix := range prefixes {
		if prefix != "" && strings.HasPrefix(id, prefix) {
			return true
		}
	}
	return false
}

// copilotCatalogHeaders 用于 GET /models：与 chat 共用身份串，但保持 JSON Accept。
func copilotCatalogHeaders(cfg pluginConfig, token string) http.Header {
	headers := copilotIdentityHeaders(cfg)
	headers.Set("Authorization", "Bearer "+token)
	headers.Set("Openai-Intent", "conversation-agent")
	return headers
}

func cloneModels(input []pluginapi.ModelInfo) []pluginapi.ModelInfo {
	out := append([]pluginapi.ModelInfo(nil), input...)
	for i := range out {
		out[i].SupportedGenerationMethods = append([]string(nil), out[i].SupportedGenerationMethods...)
		out[i].SupportedEndpoints = slices.Clone(out[i].SupportedEndpoints)
		out[i].SupportedInputModalities = append([]string(nil), out[i].SupportedInputModalities...)
		out[i].SupportedOutputModalities = append([]string(nil), out[i].SupportedOutputModalities...)
		out[i].SupportedParameters = append([]string(nil), out[i].SupportedParameters...)
		if out[i].Thinking != nil {
			thinking := *out[i].Thinking
			thinking.Levels = append([]string(nil), thinking.Levels...)
			out[i].Thinking = &thinking
		}
	}
	return out
}
