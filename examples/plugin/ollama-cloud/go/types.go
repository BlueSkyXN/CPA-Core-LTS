package main

import (
	_ "embed"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"strings"

	"github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginabi"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginapi"
)

const (
	providerID    = "ollama-cloud"
	pluginVersion = "0.1.3"
)

//go:embed ollama.svg
var logoSVG []byte

// The integration test builds the same library against a loopback Ollama fixture.
var cloudOrigin = "https://ollama.com"

type hostCall func(method string, payload any) (json.RawMessage, error)

type account struct {
	Type  string `json:"type"`
	Key   string `json:"api_key"`
	Label string `json:"label"`
}

func parseAccount(req pluginapi.AuthParseRequest) (pluginapi.AuthParseResponse, error) {
	var kind struct {
		Type string `json:"type"`
	}
	if json.Unmarshal(req.RawJSON, &kind) != nil || !strings.EqualFold(strings.TrimSpace(kind.Type), providerID) {
		return pluginapi.AuthParseResponse{}, nil
	}
	var a account
	if json.Unmarshal(req.RawJSON, &a) != nil || !validKey(a.Key) {
		return pluginapi.AuthParseResponse{}, errors.New("enter a valid Ollama Cloud API key")
	}
	label := strings.TrimSpace(a.Label)
	if label == "" {
		label = "Ollama Cloud"
	}
	return pluginapi.AuthParseResponse{Handled: true, Auth: pluginapi.AuthData{
		Provider: providerID, FileName: req.FileName, Label: label, StorageJSON: req.RawJSON,
		// Use CPA's OAuth routing and aliases for this file-backed account.
		// Ollama still authenticates with a long-lived key sent only in the header.
		Attributes: map[string]string{
			"auth_kind":            "oauth",
			"auth_mode":            "api_key",
			"base_url":             cloudOrigin + "/v1",
			"header:Authorization": "Bearer " + a.Key,
		},
	}}, nil
}

func validKey(value string) bool {
	return value != "" && strings.IndexFunc(value, func(r rune) bool { return r < '!' || r > '~' }) < 0
}

func dispatch(method string, raw []byte, call hostCall) (any, error) {
	switch method {
	case pluginabi.MethodPluginRegister, pluginabi.MethodPluginReconfigure:
		return map[string]any{
			"schema_version": pluginabi.SchemaVersion,
			"metadata": pluginapi.Metadata{
				Name:             "cpa-provider-ollama-cloud",
				Version:          pluginVersion,
				Author:           "BlueSkyXN",
				GitHubRepository: "https://github.com/BlueSkyXN/CPA-Core-LTS",
				Logo:             "data:image/svg+xml;base64," + base64.StdEncoding.EncodeToString(logoSVG),
			},
			"capabilities": map[string]bool{"auth_provider": true, "auth_import_only": true, "model_provider": true, "quota_provider": true},
		}, nil
	case pluginabi.MethodPluginQuiesce, pluginabi.MethodPluginShutdown:
		return struct{}{}, nil
	case pluginabi.MethodAuthIdentifier, pluginabi.MethodQuotaIdentifier:
		return map[string]string{"identifier": providerID}, nil
	case pluginabi.MethodAuthParse:
		var req pluginapi.AuthParseRequest
		if err := json.Unmarshal(raw, &req); err != nil {
			return nil, errors.New("invalid account request")
		}
		return parseAccount(req)
	case pluginabi.MethodAuthRefresh:
		// This is a long-lived API key. Rotation happens by editing the auth file.
		return pluginapi.AuthRefreshResponse{}, nil
	case pluginabi.MethodModelStatic:
		return pluginapi.ModelResponse{Provider: providerID}, nil
	case pluginabi.MethodModelForAuth:
		var req struct {
			pluginapi.AuthModelRequest
			Callback string `json:"host_callback_id"`
		}
		if json.Unmarshal(raw, &req) != nil || req.AuthProvider != providerID {
			return nil, errors.New("invalid Ollama model request")
		}
		return cloudModels(call, req.Callback)
	case pluginabi.MethodQuotaDescribe:
		return pluginapi.QuotaDescribeResponse{DisplayName: "Ollama Cloud", SupportedProviders: []string{providerID}}, nil
	case pluginabi.MethodQuotaFetch:
		var req struct {
			pluginapi.QuotaFetchRequest
			Callback string `json:"host_callback_id"`
		}
		if json.Unmarshal(raw, &req) != nil || req.Provider != providerID {
			return nil, errors.New("select an Ollama Cloud credential")
		}
		var a account
		if json.Unmarshal(req.StorageJSON, &a) != nil || !strings.EqualFold(strings.TrimSpace(a.Type), providerID) || !validKey(a.Key) {
			return nil, errors.New("invalid Ollama Cloud credential")
		}
		return cloudQuota(call, req.Callback, a.Key)
	default:
		return nil, pluginabi.NewError("unsupported_operation", "unsupported Ollama Cloud operation", http.StatusNotImplemented)
	}
}

func cloudGet(call hostCall, callback, path, key string, target any) error {
	headers := http.Header{"Accept": {"application/json"}}
	if key != "" {
		headers.Set("Authorization", "Bearer "+key)
	}
	response, err := call(pluginabi.MethodHostHTTPDo, map[string]any{
		"host_callback_id": callback, "url": cloudOrigin + path, "method": http.MethodGet,
		"headers": headers, "disable_redirects": true,
	})
	if err != nil {
		return err
	}
	var upstream pluginapi.HTTPResponse
	if json.Unmarshal(response, &upstream) != nil {
		return errors.New("invalid Ollama transport response")
	}
	if upstream.StatusCode != http.StatusOK {
		message := fmt.Sprintf("Ollama %s returned HTTP %d", path, upstream.StatusCode)
		if upstream.StatusCode == http.StatusTooManyRequests {
			if seconds, err := strconv.Atoi(upstream.Headers.Get("Retry-After")); err == nil && seconds > 0 {
				message += fmt.Sprintf(", retry in %d seconds", seconds)
			}
		}
		return pluginabi.NewError("ollama_http_error", message, upstream.StatusCode)
	}
	if json.Unmarshal(upstream.Body, target) != nil {
		return fmt.Errorf("invalid Ollama response for %s", path)
	}
	return nil
}

func cloudModels(call hostCall, callback string) (pluginapi.ModelResponse, error) {
	var catalog struct {
		Models *[]struct {
			Model string `json:"model"`
			Name  string `json:"name"`
		} `json:"models"`
	}
	result := pluginapi.ModelResponse{Provider: providerID}
	// /api/tags is a public cloud catalog. No credential is required.
	if err := cloudGet(call, callback, "/api/tags", "", &catalog); err != nil {
		return result, err
	}
	if catalog.Models == nil {
		return result, errors.New("Ollama catalog is missing models")
	}
	seen := make(map[string]bool)
	for _, entry := range *catalog.Models {
		name := strings.TrimSpace(entry.Model)
		if name == "" {
			name = strings.TrimSpace(entry.Name)
		}
		if name == "" || seen[name] {
			continue
		}
		seen[name] = true
		// /api/tags does not describe effort levels. Let Ollama resolve them
		// instead of treating missing metadata as a non-thinking model.
		result.Models = append(result.Models, pluginapi.ModelInfo{
			ID: name, Name: name, DisplayName: name, Object: "model",
			OwnedBy: "ollama", Type: providerID, UserDefined: true,
		})
	}
	return result, nil
}
