package main

import (
	"encoding/json"
	"fmt"
	"net/http"
	"strings"

	"github.com/router-for-me/CLIProxyAPI/v8/internal/patquota"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginabi"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginapi"
)

func (r *pluginRuntime) handleManagement(raw []byte) (pluginapi.ManagementResponse, error) {
	var req rpcManagementRequest
	if errDecode := decodeRequest(raw, &req); errDecode != nil {
		return pluginapi.ManagementResponse{}, errDecode
	}
	if !strings.EqualFold(strings.TrimSpace(req.Method), http.MethodGet) {
		return managementJSONResponse(http.StatusMethodNotAllowed, map[string]any{"error": "method_not_allowed"}), nil
	}
	if !strings.HasSuffix(strings.TrimRight(strings.TrimSpace(req.Path), "/"), "/plugins/qoder/summary") {
		return managementJSONResponse(http.StatusNotFound, map[string]any{"error": "not_found"}), nil
	}
	authIndex := strings.TrimSpace(req.Query.Get("auth_index"))
	if authIndex == "" {
		return managementJSONResponse(http.StatusBadRequest, map[string]any{"error": "auth_index_required"}), nil
	}
	if r.caller == nil {
		return managementJSONResponse(http.StatusServiceUnavailable, map[string]any{"error": "host_callback_unavailable"}), nil
	}
	authFile, errAuthFile := callQoderHostAuthGet(r.caller, authIndex)
	if errAuthFile != nil || len(authFile.JSON) == 0 {
		return managementJSONResponse(http.StatusNotFound, map[string]any{"error": "auth_not_found"}), nil
	}
	auth, errAuth := parseStoredAuth(authFile.JSON)
	if errAuth != nil {
		return managementJSONResponse(http.StatusBadRequest, map[string]any{"error": "invalid_auth"}), nil
	}

	result := r.loadSummary(auth, authIndex, req.HostCallbackID, true)
	name := strings.TrimSpace(authFile.Name)
	label := auth.Label
	if runtimeInfo, errRuntime := callQoderHostAuthGetRuntime(r.caller, authIndex); errRuntime == nil {
		if strings.TrimSpace(runtimeInfo.Auth.Name) != "" {
			name = strings.TrimSpace(runtimeInfo.Auth.Name)
		}
		if strings.TrimSpace(runtimeInfo.Auth.Label) != "" {
			label = strings.TrimSpace(runtimeInfo.Auth.Label)
		}
	}
	if name == "" {
		name = authIndex
	}
	if label == "" {
		label = "Qoder PAT"
	}

	result.Name = name
	result.Label = label
	return managementJSONResponse(http.StatusOK, result), nil
}

func (r *pluginRuntime) loadSummary(auth qoderAuth, authIndex, callbackID string, includeDetails bool) qoderSummary {
	r.mu.Lock()
	cfg := r.config
	key := qoderSummaryCacheKey(auth, cfg.OpenAPIEndpoint, authIndex)
	entry := r.summaryCache[key]
	if entry == nil {
		entry = &patquota.Entry[qoderSummary]{}
		r.summaryCache[key] = entry
	}
	r.mu.Unlock()

	var details func(*qoderSummary)
	if includeDetails {
		details = func(result *qoderSummary) {
			if result.Account.Status != "fallback" || cfg.OpenAPIEndpoint == "" || callbackID == "" || r.caller == nil {
				return
			}
			state, err := r.cachedPATToken(auth, callbackID, cfg, "")
			if err != nil {
				result.Account = qoderAccountSummary{Status: qoderStatusForHTTP(tokenErrorStatus(err)), Code: "pat_exchange_failed"}
				return
			}
			if status, raw := r.qoderJSONWithRefresh(cfg, auth, callbackID, &state, "/api/v1/userinfo"); status == http.StatusOK {
				result.Account = parseQoderAccount(raw)
			} else {
				result.Account = qoderComponentError(status, "userinfo")
			}
		}
	}
	result, cached := entry.Load(func() qoderSummary {
		return r.qoderSummary(cfg, auth, callbackID)
	}, details)
	result.AuthIndex = authIndex
	result.Cached = cached
	return result
}

func managementJSONResponse(status int, value any) pluginapi.ManagementResponse {
	raw, errMarshal := json.Marshal(value)
	if errMarshal != nil {
		raw = []byte(`{"error":"management_response_encode_failed"}`)
		status = http.StatusInternalServerError
	}
	return pluginapi.ManagementResponse{
		StatusCode: status,
		Headers:    http.Header{"Content-Type": []string{"application/json"}},
		Body:       raw,
	}
}

func callQoderHostAuthGet(caller hostCaller, authIndex string) (pluginapi.HostAuthGetResponse, error) {
	raw, errCall := caller.Call(pluginabi.MethodHostAuthGet, pluginapi.HostAuthGetRequest{AuthIndex: authIndex})
	if errCall != nil {
		return pluginapi.HostAuthGetResponse{}, fmt.Errorf("host auth get failed")
	}
	var response pluginapi.HostAuthGetResponse
	if errDecode := json.Unmarshal(raw, &response); errDecode != nil {
		return pluginapi.HostAuthGetResponse{}, fmt.Errorf("decode host auth get response")
	}
	return response, nil
}

func callQoderHostAuthGetRuntime(caller hostCaller, authIndex string) (pluginapi.HostAuthGetRuntimeResponse, error) {
	raw, errCall := caller.Call(pluginabi.MethodHostAuthGetRuntime, pluginapi.HostAuthGetRequest{AuthIndex: authIndex})
	if errCall != nil {
		return pluginapi.HostAuthGetRuntimeResponse{}, fmt.Errorf("host auth runtime get failed")
	}
	var response pluginapi.HostAuthGetRuntimeResponse
	if errDecode := json.Unmarshal(raw, &response); errDecode != nil {
		return pluginapi.HostAuthGetRuntimeResponse{}, fmt.Errorf("decode host auth runtime response")
	}
	return response, nil
}

func qoderSummaryCacheKey(auth qoderAuth, endpoint, authIndex string) string {
	return qoderTokenCacheKey(auth, endpoint) + ":summary:" + strings.TrimSpace(authIndex)
}
