package usage

import (
	"net/url"
	"strings"
)

// Clear 让已被宿主标为敏感的最后一跳保持未知，不沿用跳转前的地址。
func (o *UpstreamObserver) Clear() {
	if o != nil {
		o.last.Store(nil)
	}
}

// CanonicalUpstreamDetails 将实际目标和体积观测合并到同一个传输字段。
// 旧记录只有体积信息，不能用凭据配置或入站路径补出目标。
func CanonicalUpstreamDetails(target UpstreamTarget, size RequestSize) (UpstreamTarget, RequestSize) {
	if !target.valid() {
		return UpstreamTarget{}, size.Canonical()
	}
	size.UpstreamTransport = target.UpstreamTransport
	return target, size.Canonical()
}

// SDK 写入和快照导入都可能绕过 observer。仅接纳能由同一套脱敏规则原样生成的完整目标。
func (t UpstreamTarget) valid() bool {
	if t.UpstreamOrigin == "" || len(t.UpstreamOrigin) > 328 || len(t.UpstreamEndpoint) > 1041 {
		return false
	}
	method, path := "", t.UpstreamEndpoint
	switch t.UpstreamTransport {
	case UpstreamTransportHTTP, UpstreamTransportWebsocketRelay:
		method, path, _ = strings.Cut(path, " ")
	case UpstreamTransportWebsocket:
	default:
		return false
	}
	if !strings.HasPrefix(path, "/") {
		return false
	}
	u, err := url.Parse(t.UpstreamOrigin + path)
	if err != nil {
		return false
	}
	safe := observedTarget(method, u, t.UpstreamTransport)
	return safe != nil && *safe == t
}
