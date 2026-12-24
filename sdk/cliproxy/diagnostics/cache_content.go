package diagnostics

import (
	"strconv"
	"strings"

	"github.com/MoeForge/moego/ojson"
)

// 只有已扫描的请求才有 cache_markers 对象。空对象与旧版未采集分开。
type CacheMarkers struct {
	Items     []CacheMarker `json:"items,omitempty"`
	Truncated bool          `json:"truncated,omitempty"`
}

type CacheMarker struct {
	Path string `json:"path"`
	Mode string `json:"mode,omitempty"`
	TTL  string `json:"ttl,omitempty"`
}

type ContentSection struct {
	Count   int      `json:"count"`
	Digests []string `json:"digests,omitempty"`
}

func (m *CacheMarkers) add(path string, value ojson.Result) {
	if !value.IsObject() {
		return
	}
	if len(m.Items) >= 16 {
		m.Truncated = true
		return
	}
	item := CacheMarker{Path: path}
	mode := value.Get("type").Str
	if mode == "" {
		mode = value.Get("mode").Str
	}
	switch mode {
	case "ephemeral", "explicit", "implicit":
		item.Mode = strings.Clone(mode)
	}
	switch ttl := value.Get("ttl").Str; ttl {
	case "5m", "30m", "1h", "12h", "24h":
		item.TTL = strings.Clone(ttl)
	case "":
	default:
		item.TTL = "other"
	}
	m.Items = append(m.Items, item)
}

func (m *CacheMarkers) scanBlock(path string, block ojson.Result) {
	if !block.IsObject() {
		return
	}
	for _, field := range []string{"cache_control", "copilot_cache_control", "prompt_cache_breakpoint"} {
		if value := block.Get(field); value.IsObject() {
			m.add(path+"."+field, value)
		}
	}
}

// 位置只由固定字段名和数组下标生成。分项摘要用于定位相同前缀，
// 不保存正文、工具名称或任意配置值，也不把条目数换算成命中 token。
func (p *Payload) scanSection(key string, value ojson.Result) {
	limit := 16
	switch key {
	case "cache_control", "prompt_cache_breakpoint":
		p.Markers.add(key, value)
		return
	case "messages", "input", "contents":
		limit = 64
	case "tools", "system", "instructions", "systemInstruction", "system_instruction":
	default:
		return
	}
	if p.Sections == nil {
		p.Sections = make(map[string]ContentSection)
	}
	section := ContentSection{}
	if !value.IsArray() {
		if value.Type == ojson.String || value.IsObject() {
			p.Sections[key] = ContentSection{Count: 1, Digests: []string{p.Fields[key].Digest}}
		}
		return
	}
	value.ForEach(func(_, item ojson.Result) bool {
		index := section.Count
		section.Count++
		if index < limit {
			section.Digests = append(section.Digests, Hash(item.Raw))
		}
		if p.Markers.Truncated || !item.IsObject() ||
			(!strings.Contains(item.Raw, "cache_") && !strings.Contains(item.Raw, "\\u")) {
			return true
		}
		path := key + "[" + strconv.Itoa(index) + "]"
		p.Markers.scanBlock(path, item)
		for _, field := range []string{"content", "output"} {
			parts := item.Get(field)
			if !parts.IsArray() {
				continue
			}
			i := 0
			parts.ForEach(func(_, part ojson.Result) bool {
				p.Markers.scanBlock(path+"."+field+"["+strconv.Itoa(i)+"]", part)
				i++
				return !p.Markers.Truncated
			})
		}
		return true
	})
	p.Sections[key] = section
}
