package config

import (
	"bytes"
	"errors"
	"reflect"
	"regexp"
	"strconv"
	"strings"

	"gopkg.in/yaml.v3"
)

// ConfigDiagnostic 只描述提交的 YAML 中可确认的问题，不包含配置值或解码器内部行号。
type ConfigDiagnostic struct {
	Code         string `json:"code"`
	Message      string `json:"message"`
	Field        string `json:"field,omitempty"`
	Line         int    `json:"line,omitempty"`
	Column       int    `json:"column,omitempty"`
	PreviousLine int    `json:"previous_line,omitempty"`
	Expected     string `json:"expected,omitempty"`
}

var configFieldName = regexp.MustCompile(`^[a-z][a-z0-9_-]{0,63}$`)
var duplicateConfigLocation = regexp.MustCompile(`^parse config document ([0-9]+): mapping key on line ([0-9]+) already defined at line ([0-9]+)$`)

// DiagnoseV8Config 只在写入被拒绝后调用。严格解码校验的是转换后的内部结构，
// 因此只能用原文的键节点定位；无法确认时省略位置，不猜测行号或回显原始错误。
func DiagnoseV8Config(source []byte, cause error) ConfigDiagnostic {
	fallback := ConfigDiagnostic{Code: "invalid_config", Message: "Configuration validation failed."}
	var doc yaml.Node
	if err := yaml.NewDecoder(bytes.NewReader(source)).Decode(&doc); err != nil || len(doc.Content) == 0 {
		return ConfigDiagnostic{Code: "invalid_yaml", Message: "Check the YAML syntax and indentation."}
	}
	var typeErr *yaml.TypeError
	reason := strings.TrimPrefix(cause.Error(), "parse config payload: ")
	if errors.As(cause, &typeErr) && len(typeErr.Errors) > 0 {
		reason = typeErr.Errors[0]
	}
	duplicate := duplicateConfigLocation.FindStringSubmatch(reason)
	unknown := (typeErr != nil && strings.Contains(reason, " not found in type ")) || strings.HasPrefix(reason, "unknown v8 configuration section ")
	mismatch := typeErr != nil && strings.Contains(reason, "cannot unmarshal ")
	switch {
	case duplicate != nil:
		// 流校验器的这条错误只含原始文档序号和行号，可保留后续文档的位置。
		fallback = ConfigDiagnostic{Code: "duplicate_config_key", Message: reason}
		fallback.Line, _ = strconv.Atoi(duplicate[2])
		fallback.PreviousLine, _ = strconv.Atoi(duplicate[3])
		if duplicate[1] != "1" {
			return fallback
		}
	case unknown:
		fallback = ConfigDiagnostic{Code: "unsupported_config_field", Message: "The configuration contains an unsupported field."}
	case mismatch:
		fallback = ConfigDiagnostic{Code: "invalid_config_type", Message: "A configuration value has the wrong type."}
	case strings.HasPrefix(reason, "parse config document ") && strings.Contains(reason, "yaml: line "):
		return ConfigDiagnostic{Code: "invalid_yaml", Message: "Check the YAML syntax and indentation."}
	}

	children := v8SectionChildren()
	children[""] = v8AllowedRoots()
	valueField := v8ValidationField(reason)
	var walk func(*yaml.Node, string) bool
	walk = func(node *yaml.Node, parent string) bool {
		// 动态映射、插件私有内容和别名不作为固定字段路径遍历。
		if node.Kind != yaml.MappingNode || children[parent] == nil {
			return false
		}
		seen := make(map[string]int)
		for i := 0; i+1 < len(node.Content); i += 2 {
			key, value := node.Content[i], node.Content[i+1]
			if key.Kind != yaml.ScalarNode || !configFieldName.MatchString(key.Value) {
				continue
			}
			path := key.Value
			if parent != "" {
				path = parent + "." + path
			}
			match := false
			switch {
			case duplicate != nil:
				match = key.Line == fallback.Line && seen[key.Value] == fallback.PreviousLine
				seen[key.Value] = key.Line
			case unknown:
				root, _, _ := strings.Cut(path, ".")
				match = !children[parent][key.Value] && (reason == "unknown v8 configuration section "+path ||
					strings.Contains(reason, "field "+root+" not found in type config.legacyConfig") ||
					strings.Contains(reason, "field "+key.Value+" not found in type "))
			case mismatch:
				if expected := invalidV8ScalarType(path, value, reason); expected != "" {
					fallback.Expected, match = expected, true
				}
			default:
				if reason == path+" must be a mapping" {
					fallback = ConfigDiagnostic{Code: "invalid_config_type", Message: "Expected a YAML mapping.", Expected: "mapping"}
					match = true
				} else if children[parent][key.Value] && path == valueField {
					fallback = ConfigDiagnostic{Code: "invalid_config_value", Message: "The configuration value is invalid.", Expected: v8ValueHint(path)}
					match = true
				}
			}
			if match {
				fallback.Field, fallback.Line, fallback.Column = path, key.Line, key.Column
				return true
			}
			if children[parent][key.Value] && walk(value, path) {
				return true
			}
		}
		return false
	}
	walk(doc.Content[0], "")
	return fallback
}

// 只复核与实际解码错误类型一致的基础字段，不执行自定义解码器。
func invalidV8ScalarType(path string, value *yaml.Node, reason string) string {
	for _, field := range v8Paths {
		if field.current != path {
			continue
		}
		typ := reflect.TypeOf(Config{}).FieldByIndex(v8FieldIndexes[field.old]).Type
		if typ.PkgPath() != "" || !strings.HasSuffix(reason, " into "+typ.String()) || value.Kind == yaml.AliasNode {
			return ""
		}
		var expected string
		switch typ.Kind() {
		case reflect.Bool:
			expected = "boolean"
		case reflect.Int, reflect.Int32, reflect.Int64, reflect.Uint, reflect.Uint32, reflect.Uint64:
			expected = "integer"
		case reflect.Float32, reflect.Float64:
			expected = "number"
		case reflect.String:
			expected = "string"
		case reflect.Slice:
			if value.Kind != yaml.SequenceNode {
				return "sequence"
			}
			return ""
		default:
			return ""
		}
		if value.Decode(reflect.New(typ).Interface()) != nil {
			return expected
		}
	}
	return ""
}

// 部分业务校验仍使用内部字段名。只认完整路径，跳过日志前缀和具体取值。
func v8ValidationField(reason string) string {
	reason = strings.TrimPrefix(reason, "invalid config: ")
	field, _, _ := strings.Cut(strings.TrimPrefix(reason, "invalid "), " ")
	field = strings.TrimSuffix(field, ":")
	if !strings.Contains(field, ".") {
		return ""
	}
	for _, p := range v8Paths {
		if p.old == field {
			return p.current
		}
	}
	return field
}

func v8ValueHint(path string) string {
	switch path {
	case "client.codex.compaction.prompt-profile":
		return "codex, legacy"
	case "upstream.codex.cache-affinity.strategy":
		return "legacy, stable-id, client-aware"
	case "upstream.codex.outbound.transport":
		return strings.Join([]string{CodexOutboundTransportFollow, CodexOutboundTransportWebsocket, CodexOutboundTransportAuto}, ", ")
	case "upstream.codex.outbound.request-compression":
		return CodexRequestCompressionAuto + ", " + CodexRequestCompressionNone
	case "upstream.codex.outbound.accept-encoding":
		return CodexAcceptEncodingLegacy + ", " + CodexAcceptEncodingOfficial
	case "upstream.codex.zcode-context-usage":
		return "disabled, observe, correct"
	case "server.kv-store.ttl-refresh-threshold":
		return "[0, 1)"
	case "server.kv-store.sync-mode":
		return strings.Join([]string{KVStoreSyncModeSync, KVStoreSyncModeBatch, KVStoreSyncModePeriodic}, ", ")
	}
	return ""
}
