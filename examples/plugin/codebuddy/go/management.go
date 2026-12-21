package main

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"time"

	"github.com/router-for-me/CLIProxyAPI/v8/internal/patquota"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginabi"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginapi"
)

type codeBuddySummary struct {
	Provider   string            `json:"provider"`
	AuthIndex  string            `json:"auth_index"`
	Name       string            `json:"name,omitempty"`
	Label      string            `json:"label,omitempty"`
	Credential summaryCredential `json:"credential"`
	Account    summaryAccount    `json:"account"`
	Plan       *summaryPlan      `json:"plan,omitempty"`
	Catalog    *summaryCatalog   `json:"catalog,omitempty"`
	Quota      codeBuddyQuota    `json:"quota"`
	UpdatedAt  time.Time         `json:"updated_at"`
	Cached     bool              `json:"cached"`
}

type summaryCredential struct {
	Kind        string `json:"kind"`
	Fingerprint string `json:"fingerprint"`
}

type summaryAccount struct {
	Status          string                   `json:"status"`
	Code            string                   `json:"code,omitempty"`
	ID              string                   `json:"id,omitempty"`
	Name            string                   `json:"name,omitempty"`
	Email           string                   `json:"email,omitempty"`
	Source          string                   `json:"source,omitempty"`
	Scope           string                   `json:"scope,omitempty"`
	EnterpriseID    string                   `json:"enterprise_id,omitempty"`
	EnterpriseName  string                   `json:"enterprise_name,omitempty"`
	EnterpriseUser  string                   `json:"enterprise_user,omitempty"`
	AccountType     string                   `json:"account_type,omitempty"`
	EnterpriseUsers []summaryAccountIdentity `json:"enterprise_identities,omitempty"`
}

// summaryAccountIdentity 是 /v2/accounts 返回的同一 uid 下并列身份之一；
// type=ultimate/pro 等为企业档，type=personal 为个人档，lastLogin 标当前活跃身份。
type summaryAccountIdentity struct {
	Type           string `json:"type"`
	Name           string `json:"name,omitempty"`
	EnterpriseID   string `json:"enterprise_id,omitempty"`
	EnterpriseName string `json:"enterprise_name,omitempty"`
	EnterpriseUser string `json:"enterprise_user,omitempty"`
	LastLogin      bool   `json:"last_login,omitempty"`
}

type summaryCatalog struct {
	Status    string                         `json:"status"`
	Source    string                         `json:"source"`
	Scene     string                         `json:"scene,omitempty"`
	Count     int                            `json:"count"`
	FetchedAt time.Time                      `json:"fetched_at"`
	Models    []pluginapi.ModelInfo          `json:"models"`
	Hints     map[string]codeBuddyModelHints `json:"hints,omitempty"`
}

type summaryPlan struct {
	Status     string `json:"status"`
	Code       string `json:"code,omitempty"`
	Name       string `json:"name,omitempty"`
	Source     string `json:"source,omitempty"`
	CycleStart string `json:"cycle_start,omitempty"`
	CycleEnd   string `json:"cycle_end,omitempty"`
}

func (r *pluginRuntime) handleManagement(raw []byte) (pluginapi.ManagementResponse, error) {
	var req rpcManagementRequest
	if errDecode := decodeRequest(raw, &req); errDecode != nil {
		return pluginapi.ManagementResponse{}, errDecode
	}
	if !strings.EqualFold(strings.TrimSpace(req.Method), http.MethodGet) {
		return managementJSONResponse(http.StatusMethodNotAllowed, map[string]any{"error": "method_not_allowed"}), nil
	}
	if !strings.HasSuffix(strings.TrimRight(strings.TrimSpace(req.Path), "/"), "/plugins/codebuddy/summary") {
		return managementJSONResponse(http.StatusNotFound, map[string]any{"error": "not_found"}), nil
	}
	authIndex := strings.TrimSpace(req.Query.Get("auth_index"))
	if authIndex == "" {
		return managementJSONResponse(http.StatusBadRequest, map[string]any{"error": "auth_index_required"}), nil
	}
	if r.caller == nil {
		return managementJSONResponse(http.StatusServiceUnavailable, map[string]any{"error": "host_callback_unavailable"}), nil
	}
	authFile, errAuthFile := callHostAuthGet(r.caller, authIndex)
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
	if runtimeInfo, errRuntime := callHostAuthGetRuntime(r.caller, authIndex); errRuntime == nil {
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
		label = authLabelForDisplay(authFile.JSON)
	}

	result.Name, result.Label = name, label
	return managementJSONResponse(http.StatusOK, result), nil
}

func (r *pluginRuntime) loadSummary(auth codeBuddyAuth, authIndex, callbackID string, includeDetails bool) codeBuddySummary {
	r.mu.Lock()
	cfg := r.config
	key := codeBuddySummaryCacheKey(auth, cfg, authIndex)
	entry := r.summaryCache[key]
	if entry == nil {
		entry = &patquota.Entry[codeBuddySummary]{}
		r.summaryCache[key] = entry
	}
	r.mu.Unlock()

	var details func(*codeBuddySummary)
	if includeDetails {
		details = func(result *codeBuddySummary) {
			r.loadAccountDetails(result, auth, callbackID, cfg)
		}
	}
	result, cached := entry.Load(func() codeBuddySummary {
		s := codeBuddySummary{
			Provider: pluginIdentifier, AuthIndex: authIndex,
			Credential: summaryCredential{Kind: codeBuddyCredentialKind(auth), Fingerprint: codeBuddyCredentialFingerprint(auth)},
			Account:    summaryAccount{Status: "fallback", Source: "auth_label"},
			Plan:       &summaryPlan{Status: "unknown", Code: "plan_not_verified"},
			Quota:      r.codeBuddyQuotaSummary(auth, callbackID),
			UpdatedAt:  time.Now().UTC(),
		}
		if cfg.PaymentTypeEndpoint != "" {
			if plan := r.fetchPaymentType(auth, callbackID); plan.Status != "unknown" {
				s.Plan = plan
			}
		}
		return s
	}, details)
	result.Cached = cached
	return result
}

func (r *pluginRuntime) loadAccountDetails(result *codeBuddySummary, auth codeBuddyAuth, callbackID string, cfg pluginConfig) {
	if catalog, errCatalog := r.catalogForAuth(auth, callbackID); errCatalog == nil {
		status := "available"
		if catalog.Stale {
			status = "stale"
		}
		result.Catalog = &summaryCatalog{Status: status, Source: "v3/config", Scene: catalog.Scene, Count: len(catalog.Models), FetchedAt: catalog.FetchedAt, Models: catalog.Models, Hints: catalog.Hints}
		if catalog.EnterpriseID != "" {
			result.Account = summaryAccount{
				Status: "partial",
				ID:     catalog.EnterpriseID,
				Source: "catalog",
				Scope:  "tenant", EnterpriseID: catalog.EnterpriseID, Code: "member_identity_unverified",
			}
		}
	}
	if cfg.AccountEndpoint != "" {
		if account := r.fetchCodeBuddyAccount(auth, callbackID); account.Status == "available" {
			result.Account = account
		}
	}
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

func callHostAuthGet(caller hostCaller, authIndex string) (pluginapi.HostAuthGetResponse, error) {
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

func callHostAuthGetRuntime(caller hostCaller, authIndex string) (pluginapi.HostAuthGetRuntimeResponse, error) {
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

// fetchCodeBuddyAccount 读取 /v2/accounts：2026-11-14 实测 PAT 可访问，
// 返回同一 uid 的全部身份（企业 ultimate/pro + personal），lastLogin 标活跃身份。
// 旧默认 /v2/plugin/accounts 属 OAuth 会话族，PAT 恒 401，仅保留为显式覆盖。
func (r *pluginRuntime) fetchCodeBuddyAccount(auth codeBuddyAuth, callbackID string) summaryAccount {
	cfg := r.loadedConfig()
	if strings.TrimSpace(cfg.AccountEndpoint) == "" || strings.TrimSpace(callbackID) == "" {
		return summaryAccount{Status: "fallback", Source: "auth_label"}
	}
	headers := make(http.Header)
	headers.Set("Accept", "application/json")
	headers.Set("X-API-Key", auth.APIKey)
	headers.Set("X-Product", "SaaS")
	headers.Set("User-Agent", cfg.CatalogUserAgent)
	response, errRequest := doHostHTTP(r.caller, hostHTTPRequest{
		HostCallbackID: callbackID,
		Method:         http.MethodGet,
		URL:            cfg.AccountEndpoint,
		Headers:        headers,
	})
	if errRequest != nil {
		return summaryAccount{Status: "upstream_error", Code: "account_request_failed"}
	}
	if response.StatusCode == http.StatusUnauthorized || response.StatusCode == http.StatusForbidden {
		return summaryAccount{Status: "unsupported", Code: "account_auth_rejected"}
	}
	if response.StatusCode < 200 || response.StatusCode >= 300 || len(response.Body) == 0 || len(response.Body) > 256*1024 {
		return summaryAccount{Status: "upstream_error", Code: "account_http_error"}
	}
	return parseCodeBuddyAccount(response.Body)
}

func parseCodeBuddyAccount(raw []byte) summaryAccount {
	decoder := json.NewDecoder(strings.NewReader(string(raw)))
	decoder.UseNumber()
	var root any
	if errDecode := decoder.Decode(&root); errDecode != nil {
		return summaryAccount{Status: "upstream_error", Code: "account_response_invalid"}
	}
	rootMap, ok := root.(map[string]any)
	if !ok {
		return summaryAccount{Status: "upstream_error", Code: "account_response_invalid"}
	}
	if code := stringOrNumber(rootMap, "code"); code != "" && code != "0" {
		return summaryAccount{Status: "unsupported", Code: "account_rejected"}
	}
	data := mapValue(rootMap, "data")
	if data == nil {
		data = rootMap
	}
	accounts := arrayValue(data, "accounts")
	if len(accounts) == 0 {
		// 兼容单账号对象形态（显式覆盖旧端点时）。
		if single := mapValue(data, "account"); single != nil {
			accounts = []any{map[string]any(single)}
		} else if data != nil && mapHasKey(data, "uid") {
			accounts = []any{map[string]any(data)}
		}
	}
	if len(accounts) == 0 {
		return summaryAccount{Status: "unsupported", Code: "account_fields_missing"}
	}
	result := summaryAccount{Status: "available", Source: "account_endpoint"}
	for _, rawAccount := range accounts {
		item, okItem := rawAccount.(map[string]any)
		if !okItem {
			continue
		}
		identity := summaryAccountIdentity{
			Type:           stringValue(item, "type"),
			Name:           stringValue(item, "nickname"),
			EnterpriseID:   stringValue(item, "enterpriseId"),
			EnterpriseName: stringValue(item, "enterpriseName"),
			EnterpriseUser: stringValue(item, "enterpriseUserName"),
			LastLogin:      boolValue(item, "lastLogin"),
		}
		if result.ID == "" {
			result.ID = stringValue(item, "uid", "id", "user_id")
		}
		if identity.Name != "" && result.Name == "" {
			result.Name = identity.Name
		}
		result.EnterpriseUsers = append(result.EnterpriseUsers, identity)
		// lastLogin 的身份是当前活跃身份；优先展示企业身份。
		if identity.EnterpriseID != "" && (identity.LastLogin || result.Scope == "") {
			result.Scope = "enterprise_member"
			result.EnterpriseID = identity.EnterpriseID
			result.EnterpriseName = identity.EnterpriseName
			result.EnterpriseUser = identity.EnterpriseUser
			result.AccountType = identity.Type
		}
	}
	if result.Scope == "" && len(result.EnterpriseUsers) > 0 {
		result.Scope = "personal"
		result.AccountType = result.EnterpriseUsers[0].Type
	}
	if result.ID == "" && result.Name == "" {
		return summaryAccount{Status: "unsupported", Code: "account_fields_missing"}
	}
	return result
}

// fetchPaymentType 读取 get-payment-type；free 不等于"个人免费账号"，
// 只作为计费形态线索展示，plan 身份仍以 /v2/accounts 为准。
func (r *pluginRuntime) fetchPaymentType(auth codeBuddyAuth, callbackID string) *summaryPlan {
	cfg := r.loadedConfig()
	if strings.TrimSpace(cfg.PaymentTypeEndpoint) == "" || strings.TrimSpace(callbackID) == "" {
		return &summaryPlan{Status: "unknown", Code: "plan_not_verified"}
	}
	headers := make(http.Header)
	headers.Set("Accept", "application/json")
	headers.Set("Content-Type", "application/json")
	headers.Set("X-API-Key", auth.APIKey)
	headers.Set("X-Product", "SaaS")
	headers.Set("User-Agent", cfg.CatalogUserAgent)
	response, errRequest := doHostHTTP(r.caller, hostHTTPRequest{
		HostCallbackID: callbackID,
		Method:         http.MethodPost,
		URL:            cfg.PaymentTypeEndpoint,
		Headers:        headers,
		Body:           []byte("{}"),
	})
	if errRequest != nil {
		return &summaryPlan{Status: "unknown", Code: "payment_type_request_failed"}
	}
	if response.StatusCode == http.StatusUnauthorized || response.StatusCode == http.StatusForbidden {
		return &summaryPlan{Status: "unknown", Code: "payment_type_auth_rejected"}
	}
	if response.StatusCode < 200 || response.StatusCode >= 300 || len(response.Body) == 0 || len(response.Body) > 16*1024 {
		return &summaryPlan{Status: "unknown", Code: "payment_type_http_error"}
	}
	decoder := json.NewDecoder(strings.NewReader(string(response.Body)))
	decoder.UseNumber()
	var root any
	if errDecode := decoder.Decode(&root); errDecode != nil {
		return &summaryPlan{Status: "unknown", Code: "payment_type_invalid"}
	}
	rootMap, ok := root.(map[string]any)
	if !ok {
		return &summaryPlan{Status: "unknown", Code: "payment_type_invalid"}
	}
	if code := stringOrNumber(rootMap, "code"); code != "" && code != "0" {
		return &summaryPlan{Status: "unknown", Code: "payment_type_rejected"}
	}
	data := mapValue(rootMap, "data")
	if data == nil {
		data = rootMap
	}
	paymentType := stringValue(data, "paymentType", "payment_type")
	if paymentType == "" {
		return &summaryPlan{Status: "unknown", Code: "payment_type_missing"}
	}
	return &summaryPlan{Status: "available", Name: paymentType, Source: "get-payment-type"}
}

func codeBuddyCredentialKind(auth codeBuddyAuth) string {
	if auth.AuthMode == "api_key" {
		return "api_key_legacy"
	}
	return "pat"
}

func boolValue(value map[string]any, key string) bool {
	for candidate, raw := range value {
		if strings.EqualFold(candidate, key) {
			if typed, ok := raw.(bool); ok {
				return typed
			}
		}
	}
	return false
}

func codeBuddyCredentialFingerprint(auth codeBuddyAuth) string {
	sum := sha256.Sum256([]byte(auth.APIKey))
	return hex.EncodeToString(sum[:8])
}

func codeBuddySummaryCacheKey(auth codeBuddyAuth, cfg pluginConfig, authIndex string) string {
	sum := sha256.Sum256([]byte(strings.Join([]string{
		codeBuddyCredentialFingerprint(auth), strings.TrimSpace(authIndex), cfg.CatalogEndpoint, cfg.CatalogUserAgent, cfg.BillingEndpoint, cfg.EnterpriseUsageEndpoint, cfg.AccountEndpoint, cfg.PaymentTypeEndpoint,
	}, "\x00")))
	return hex.EncodeToString(sum[:])
}

func cloneCodeBuddySummary(input codeBuddySummary) codeBuddySummary {
	// Summary 只包含脱敏 JSON，深复制嵌套模型、thinking、hint 和金额指针。
	raw, _ := json.Marshal(input)
	var output codeBuddySummary
	_ = json.Unmarshal(raw, &output)
	return output
}
