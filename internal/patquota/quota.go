// Package patquota 将 PAT 插件的账号额度投影到宿主已有的配额协议。
package patquota

import (
	"math"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginapi"
)

type FetchRequest struct {
	pluginapi.QuotaFetchRequest
	HostCallbackID string `json:"host_callback_id,omitempty"`
}

func (r FetchRequest) ValidFor(provider string) bool {
	return strings.EqualFold(strings.TrimSpace(r.Provider), provider) &&
		strings.TrimSpace(r.AuthIndex) != "" && strings.TrimSpace(r.HostCallbackID) != ""
}

// Entry 只服务一个配置代次、凭据和账号索引。并发读取共享一次查询，
// 仅在打开 Summary 时补齐账号身份等详情，避免批量刷新请求账号和模型目录。
type Entry[T any] struct {
	mu       sync.Mutex
	fetched  time.Time
	detailed bool
	value    T
}

func (e *Entry[T]) Load(fetch func() T, details func(*T)) (T, bool) {
	e.mu.Lock()
	defer e.mu.Unlock()
	cached := time.Since(e.fetched) < time.Minute
	if !cached {
		e.value = fetch()
		e.fetched = time.Now()
		e.detailed = false
	}
	if details != nil && !e.detailed {
		details(&e.value)
		e.detailed = true
	}
	return e.value, cached
}

// Response 只接受完整合计。未知、部分可用和真实的 0 必须区分。
func Response(status, plan, unit string, total, used, remaining *float64) (pluginapi.QuotaFetchResponse, string) {
	var response pluginapi.QuotaFetchResponse
	switch status {
	case "available":
	case "partial", "unsupported", "not_configured", "auth_rejected", "rate_limited":
		return response, status
	default:
		return response, "upstream_error"
	}
	if !finite(total) || !finite(used) || !finite(remaining) {
		return response, "partial"
	}
	if name := strings.TrimSpace(plan); name != "" {
		response.Subscription = &pluginapi.QuotaSubscription{Plan: name}
	}
	response.Summary = []pluginapi.QuotaMetric{
		{Key: "pat_total", Label: "Total", Value: *total, Unit: unit},
		{Key: "pat_used", Label: "Used", Value: *used, Unit: unit},
		{Key: "pat_remaining", Label: "Remaining", Value: *remaining, Unit: unit},
	}
	return response, ""
}

func finite(value *float64) bool {
	return value != nil && !math.IsNaN(*value) && !math.IsInf(*value, 0)
}

// 只为有明确分母的有效资源包绘制进度，避免用到期日冒充重置时间。
func AddPackage(response *pluginapi.QuotaFetchResponse, group, name, reset string, total, remaining *float64) {
	if !finite(total) || *total <= 0 || !finite(remaining) {
		return
	}
	if len(response.Groups) == 0 {
		response.Groups = []pluginapi.QuotaGroup{{DisplayName: group}}
	}
	g := &response.Groups[0]
	window := "package-" + strconv.Itoa(len(g.Buckets)+1)
	if strings.TrimSpace(name) == "" {
		name = window
	}
	g.Buckets = append(g.Buckets, pluginapi.QuotaBucket{
		Window: window, Description: name, ResetTime: reset,
		RemainingFraction: max(0, min(1, *remaining / *total)),
	})
}
