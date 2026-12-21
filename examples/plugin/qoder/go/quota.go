package main

import (
	"net/http"

	"github.com/router-for-me/CLIProxyAPI/v8/internal/patquota"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginapi"
)

func (r *pluginRuntime) fetchQuota(raw []byte) (pluginapi.QuotaFetchResponse, error) {
	var req patquota.FetchRequest
	if decodeRequest(raw, &req) != nil || !req.ValidFor(pluginIdentifier) {
		return pluginapi.QuotaFetchResponse{}, newPluginCallError("invalid_request", "Invalid Qoder quota request", http.StatusBadRequest, false)
	}
	auth, err := parseStoredAuth(req.StorageJSON)
	if err != nil {
		return pluginapi.QuotaFetchResponse{}, newPluginCallError("invalid_auth", "Invalid Qoder credential", http.StatusBadRequest, false)
	}
	s := r.loadSummary(auth, req.AuthIndex, req.HostCallbackID, false)
	q := s.Quota
	var plan string
	if s.Plan != nil && (s.Plan.Status == "available" || s.Plan.Status == "partial") {
		plan = firstNonEmpty(s.Plan.Name, s.Plan.PlanTier)
	}
	response, failure := patquota.Response(q.Status, plan, q.Unit, q.Total, q.Used, q.Remaining)
	if failure != "" {
		if q.Code == "no_active_packages" {
			failure = "no_active_packages"
		}
		return response, newPluginCallError("quota_"+failure, "Qoder quota: "+failure, http.StatusBadGateway, failure == "rate_limited" || failure == "upstream_error")
	}
	for _, pkg := range q.Packages {
		if qoderQuotaPackageContributes(pkg) {
			patquota.AddPackage(&response, "Qoder", pkg.Name, "", pkg.Total, pkg.Remaining)
		}
	}
	return response, nil
}
