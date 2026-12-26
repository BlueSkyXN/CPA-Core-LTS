package management

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net/http"
	"strings"
	"time"

	"github.com/MoeForge/moego/json"
	"github.com/MoeForge/moego/ojson"
	"github.com/gin-gonic/gin"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/usage"
	coreusage "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/usage"
	log "github.com/sirupsen/logrus"
)

type usageExportPayload struct {
	EvictedDetails uint64                   `json:"evicted_details,omitempty"`
	Version        int                      `json:"version"`
	ExportedAt     time.Time                `json:"exported_at"`
	Usage          usage.StatisticsSnapshot `json:"usage"`
}

type usageImportPayload struct {
	Version int                      `json:"version"`
	Usage   usage.StatisticsSnapshot `json:"usage"`
}

const (
	usageV1MigrationName               = "v1_uncached_input_tokens_to_v2"
	usageV2TimingMigrationName         = "v2_timing_contract_to_v3"
	usageCodeVersionUnsupported        = "usage_version_unsupported"
	usageCodeShapeInvalid              = "usage_shape_invalid"
	usageCodeV1TokenContractInvalid    = "usage_v1_token_contract_invalid"
	usageCodeV1CacheSemanticsAmbiguous = "usage_v1_cache_semantics_ambiguous"
	usageCodeV2TokenContractInvalid    = "usage_v2_token_contract_invalid"
	usageCodeV3TokenContractInvalid    = "usage_v3_token_contract_invalid"
	usageCodeV1TimingAmbiguous         = "usage_v1_timing_semantics_ambiguous"
	usageCodeV2TimingAmbiguous         = "usage_v2_timing_semantics_ambiguous"
	usageCodeV3TimingInvalid           = "usage_v3_timing_contract_invalid"
	usageCodeAggregateOverflow         = "usage_aggregate_overflow"
)

// GetUsageStatistics returns the in-memory request statistics snapshot.
func (h *Handler) GetUsageStatistics(c *gin.Context) {
	var snapshot usage.StatisticsSnapshot
	if h != nil && h.usageStats != nil {
		snapshot = h.usageStats.Snapshot()
	}
	c.JSON(http.StatusOK, gin.H{
		"usage":           snapshot,
		"failed_requests": snapshot.FailureCount,
	})
}

// ExportUsageStatistics returns all retained details and their matching aggregates.
func (h *Handler) ExportUsageStatistics(c *gin.Context) {
	ctx := context.Background()
	if c.Request != nil {
		ctx = c.Request.Context()
		if err := ctx.Err(); err != nil {
			_ = c.Error(err)
			c.Abort()
			return
		}
	}

	var snapshot usage.StatisticsSnapshot
	var evicted uint64
	if h != nil && h.usageStats != nil {
		snapshot, evicted = h.usageStats.ExportSnapshotReadOnly()
	}

	payload := usageExportPayload{
		EvictedDetails: evicted,
		Version:        usage.CanonicalExportVersion,
		ExportedAt:     time.Now().UTC(),
		Usage:          snapshot,
	}

	c.Header("Content-Type", "application/json; charset=utf-8")
	c.Status(http.StatusOK)
	if err := writeUsageExportJSONContext(ctx, c.Writer, payload); err != nil {
		_ = c.Error(err)
		if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) || ctx.Err() != nil {
			log.WithError(err).Debug("usage export aborted: client disconnected")
		} else {
			log.WithError(err).Warn("failed to stream usage export")
		}
		if !c.Writer.Written() {
			c.AbortWithStatusJSON(http.StatusInternalServerError, gin.H{"error": "failed to export usage statistics"})
			return
		}
		c.Abort()
	}
}

// ImportUsageStatistics merges a previously exported usage snapshot into memory.
func (h *Handler) ImportUsageStatistics(c *gin.Context) {
	if h == nil || h.usageStats == nil {
		writeUsageImportError(c, usageCodeShapeInvalid, "usage statistics unavailable")
		return
	}
	if c.Request == nil || c.Request.Body == nil {
		writeUsageImportError(c, usageCodeShapeInvalid, "failed to read request body")
		return
	}

	payload, err := decodeAndValidateUsageImportStream(c.Request.Body)
	if err != nil {
		var streamErr *usageImportStreamError
		if errors.As(err, &streamErr) {
			writeUsageImportError(c, streamErr.code, streamErr.message)
			return
		}
		writeUsageImportError(c, usageCodeShapeInvalid, "invalid json")
		return
	}
	version := payload.Version

	migratedFromVersion := 0
	payload.Version = version
	if version == 1 {
		if err := payload.Usage.MigrateV1TokenStats(); err != nil {
			switch {
			case errors.Is(err, usage.ErrAmbiguousLegacyTokenStats):
				writeUsageImportError(c, usageCodeV1CacheSemanticsAmbiguous, usage.ErrAmbiguousLegacyTokenStats.Error())
			case errors.Is(err, usage.ErrInvalidLegacyTokenStats):
				writeUsageImportError(c, usageCodeV1TokenContractInvalid, usage.ErrInvalidLegacyTokenStats.Error())
			default:
				writeUsageImportError(c, usageCodeV1TokenContractInvalid, "invalid legacy usage payload")
			}
			return
		}
		if err := payload.Usage.ValidateCanonicalTokenStats(); err != nil {
			writeUsageImportError(c, usageCodeV1TokenContractInvalid, usage.ErrInvalidCanonicalTokenStats.Error())
			return
		}
		migratedFromVersion = 1
	} else if version == 2 {
		if payload.Usage.HasLegacyUncachedInputTokens() {
			writeUsageImportError(c, usageCodeV2TokenContractInvalid, "canonical usage payload must not contain uncached_input_tokens")
			return
		}
		if err := payload.Usage.ValidateCanonicalV2TokenStats(); err != nil {
			writeUsageImportError(c, usageCodeV2TokenContractInvalid, usage.ErrInvalidCanonicalTokenStats.Error())
			return
		}
		migratedFromVersion = 2
	} else {
		if payload.Usage.HasLegacyUncachedInputTokens() {
			writeUsageImportError(c, usageCodeV3TokenContractInvalid, "canonical usage payload must not contain uncached_input_tokens")
			return
		}
		if err := payload.Usage.ValidateCanonicalV3TokenStats(); err != nil {
			writeUsageImportError(c, usageCodeV3TokenContractInvalid, usage.ErrInvalidCanonicalTokenStats.Error())
			return
		}
	}
	if version == usage.CanonicalExportVersion {
		if err := payload.Usage.ValidateCanonicalTimingStats(); err != nil {
			writeUsageImportError(c, usageCodeV3TimingInvalid, err.Error())
			return
		}
	}

	result, err := h.usageStats.MergeSnapshot(payload.Usage)
	if err != nil {
		if errors.Is(err, usage.ErrUsageImportEvicted) {
			c.JSON(http.StatusConflict, gin.H{"code": "usage_detail_history_overlap", "error": err.Error()})
			return
		}
		if errors.Is(err, usage.ErrUsageAggregateOverflow) {
			writeUsageImportError(c, usageCodeAggregateOverflow, usage.ErrUsageAggregateOverflow.Error())
			return
		}
		if errors.Is(err, usage.ErrInvalidCanonicalTimingStats) {
			writeUsageImportError(c, usageCodeV3TimingInvalid, err.Error())
			return
		}
		writeUsageImportError(c, usageCodeShapeInvalid, "failed to merge usage statistics")
		return
	}
	total, failed := h.usageStats.Counts()
	response := gin.H{
		"added":           result.Added,
		"skipped":         result.Skipped,
		"total_requests":  total,
		"failed_requests": failed,
		"schema_version":  usage.CanonicalExportVersion,
	}
	if migratedFromVersion != 0 {
		response["migrated_from_version"] = migratedFromVersion
		migrations := []string{usageV2TimingMigrationName}
		if migratedFromVersion == 1 {
			migrations = []string{usageV1MigrationName, usageV2TimingMigrationName}
		}
		response["migrations"] = migrations
	}
	c.JSON(http.StatusOK, response)
}

var (
	errUsageV1TimingSemanticsAmbiguous = errors.New("version 1 timing semantics are ambiguous")
	errUsageV2TimingSemanticsAmbiguous = errors.New("version 2 timing semantics are ambiguous")
	errUsageV3TimingContractInvalid    = errors.New("version 3 timing contract is invalid")
)

func validateUsageImportRawShape(data []byte, version int) error {
	root, err := unmarshalUsageObject(data)
	if err != nil {
		return err
	}
	if err = rejectUsageFieldAliases(root, "version", "usage"); err != nil {
		return err
	}
	usageObject, err := requiredUsageObject(root, "usage")
	if err != nil {
		return err
	}
	if err = rejectUsageFieldAliases(
		usageObject,
		"total_requests",
		"success_count",
		"failure_count",
		"total_tokens",
		"apis",
		"requests_by_day",
		"requests_by_hour",
		"tokens_by_day",
		"tokens_by_hour",
	); err != nil {
		return err
	}
	apis, err := requiredUsageObject(usageObject, "apis")
	if err != nil {
		return err
	}
	for apiName, rawAPI := range apis {
		if strings.TrimSpace(apiName) == "" {
			return errors.New("usage API identity must not be blank")
		}
		apiObject, err := unmarshalUsageObject(rawAPI)
		if err != nil {
			return err
		}
		if err = rejectUsageFieldAliases(apiObject, "total_requests", "total_tokens", "models"); err != nil {
			return err
		}
		models, err := requiredUsageObject(apiObject, "models")
		if err != nil {
			return err
		}
		for _, rawModel := range models {
			modelObject, err := unmarshalUsageObject(rawModel)
			if err != nil {
				return err
			}
			if err = rejectUsageFieldAliases(modelObject, "total_requests", "total_tokens", "details"); err != nil {
				return err
			}
			details, err := requiredUsageArray(modelObject, "details")
			if err != nil {
				return err
			}
			for _, rawDetail := range details {
				detailObject, err := unmarshalUsageObject(rawDetail)
				if err != nil {
					return err
				}
				if err = rejectUsageFieldAliases(
					detailObject,
					"timestamp",
					"latency_ms",
					"ttfb_ms",
					"output_timing",
					"token_breakdown",
					"source",
					"auth_index",
					"account_id",
					"alias",
					"upstream_model",
					"upstream_origin",
					"upstream_endpoint",
					"reasoning_effort",
					"service_tier",
					"request_service_tier",
					"outbound_service_tier",
					"response_service_tier",
					"effective_service_tier",
					"response_cyber_program",

					"tokens",
					"failed",
					"generate",
					"failure_reason",
					"failure_status",
					"timing_version",
					"ttft_ms",
					"ttfa_ms",
					"trace_id",
					"size_version",
					"client_request_bytes",
					"client_request_encoding",
					"cache_observation",
					"reasoning_observation",
					"execution",
					"upstream_transport",
					"upstream_request_bytes",
					"upstream_request_wire_bytes",
					"upstream_request_encoding",
					"upstream_response_bytes",
				); err != nil {
					return err
				}
				if err := rejectUsageCacheObservationAliases(detailObject["cache_observation"]); err != nil {
					return err
				}
				if err := validateUsageTokenBreakdownRawShape(detailObject, version); err != nil {
					return err
				}
				if err := validateUsageReasoningShape(detailObject, version); err != nil {
					return err
				}
				if err := validateUsageExecutionShape(detailObject, version); err != nil {
					return err
				}
				if err := validateUsageTimingRawShape(detailObject, version); err != nil {
					return err
				}
				rawTokens, exists := detailObject["tokens"]
				if !exists || bytes.Equal(bytes.TrimSpace(rawTokens), []byte("null")) {
					continue
				}
				tokenObject, err := unmarshalUsageObject(rawTokens)
				if err != nil {
					return err
				}
				if err = rejectUsageFieldAliases(
					tokenObject,
					"input_tokens",
					"output_tokens",
					"reasoning_tokens",
					"cached_tokens",
					"cache_read_tokens",
					"cache_creation_tokens",
					"total_tokens",
					"uncached_input_tokens",
				); err != nil {
					return err
				}
			}
		}
	}
	for _, field := range []string{"requests_by_day", "requests_by_hour", "tokens_by_day", "tokens_by_hour"} {
		if rawMap, exists := usageObject[field]; exists {
			if _, err := unmarshalUsageObject(rawMap); err != nil {
				return err
			}
		}
	}
	return nil
}

// 在解码到结构体前检查已知字段，以免大小写别名覆盖原值。未知扩展仍可导入，
// 缺失、空值和计量状态的语义由 CacheObservation.Valid 校验。
func rejectUsageCacheObservationAliases(raw json.RawMessage) error {
	if len(raw) == 0 {
		return nil
	}
	var err error
	ojson.ParseBytes(raw).ForEach(func(key, value ojson.Result) bool {
		if err = checkFieldAliasSingle(key.Str, "version", "read", "write"); err != nil {
			return false
		}
		if key.Str == "read" || key.Str == "write" {
			value.ForEach(func(field, _ ojson.Result) bool {
				err = checkFieldAliasSingle(field.Str, "state", "value", "source")
				return err == nil
			})
		}
		return err == nil
	})
	return err
}

func validateUsageReasoningShape(detail map[string]json.RawMessage, version int) error {
	raw, ok := detail["reasoning_observation"]
	if !ok {
		return nil
	}
	if version != 3 {
		return errors.New("reasoning_observation requires canonical usage v3")
	}
	fields, err := unmarshalUsageObject(raw)
	if err != nil {
		return err
	}
	for key, value := range fields {
		switch key {
		case "version":
		case "tokens", "effort":
			var state string
			if json.Unmarshal(value, &state) != nil || state == "" {
				return errors.New("invalid reasoning observation field")
			}
		default:
			return errors.New("unknown reasoning observation field")
		}
	}
	return nil
}

func validateUsageExecutionShape(detail map[string]json.RawMessage, version int) error {
	raw, ok := detail["execution"]
	if !ok {
		return nil
	}
	if version != 3 {
		return errors.New("execution requires canonical usage v3")
	}
	fields, err := unmarshalUsageObject(raw)
	if err != nil {
		return err
	}
	// The typed record omits empty strings and ignores unknown keys. Reject
	// either before decoding so accepted v3 archives round-trip losslessly.
	for key, value := range fields {
		v := bytes.TrimSpace(value)
		if bytes.Equal(v, []byte("null")) {
			return errors.New("null execution field")
		}
		switch key {
		case "request_kind", "client_transport", "compaction_mode", "summary_model":
			if bytes.Equal(v, []byte(`""`)) {
				return errors.New("empty execution field")
			}
		case "planning_requests", "inference_requests":
			// A present zero survives as a non-nil counter.
		default:
			return errors.New("unknown execution field")
		}
	}
	var e coreusage.Execution
	if json.Unmarshal(raw, &e) != nil || !e.Valid() {
		return errors.New("invalid usage execution")
	}
	return nil
}

func validateUsageTimingRawShape(detail map[string]json.RawMessage, version int) error {
	if raw, ok := detail["output_timing"]; ok {
		if version == 1 {
			return errUsageV1TimingSemanticsAmbiguous
		}
		if version == 2 {
			return errUsageV2TimingSemanticsAmbiguous
		}
		var timing coreusage.OutputTiming
		if err := json.Unmarshal(raw, &timing); err != nil || !timing.Valid() {
			return errUsageV3TimingContractInvalid
		}
		if timing.DurationMS != nil {
			latency, validLatency := rawNonNegativeInt64(detail["latency_ms"])
			first, validFirst := rawNonNegativeInt64(detail["ttfb_ms"])
			if !validLatency || !validFirst || first > latency || *timing.DurationMS > latency-first {
				return errUsageV3TimingContractInvalid
			}
		}
	}

	_, hasTimingVersion := detail["timing_version"]
	_, hasTTFB := detail["ttfb_ms"]
	_, hasTTFT := detail["ttft_ms"]
	_, hasTTFA := detail["ttfa_ms"]
	if rawLatency, hasLatency := detail["latency_ms"]; hasLatency {
		if _, ok := rawNonNegativeInt64(rawLatency); !ok {
			if version == 3 {
				return errUsageV3TimingContractInvalid
			}
			return errors.New("legacy latency_ms must be a non-negative integer")
		}
	}

	if version == 1 || version == 2 {
		if hasTimingVersion || hasTTFT || hasTTFA {
			if version == 1 {
				return errUsageV1TimingSemanticsAmbiguous
			}
			return errUsageV2TimingSemanticsAmbiguous
		}
		if !hasTTFB {
			return nil
		}
		ttfb, ok := rawNonNegativeInt64(detail["ttfb_ms"])
		if !ok {
			return errors.New("legacy ttfb_ms must be a non-negative integer")
		}
		latency, latencyOK := rawNonNegativeInt64(detail["latency_ms"])
		if !latencyOK || ttfb > latency {
			return errors.New("legacy ttfb_ms must not exceed latency_ms")
		}
		return nil
	}

	if hasTimingVersion {
		var timingVersion uint32
		if !rawInteger(detail["timing_version"]) || json.Unmarshal(detail["timing_version"], &timingVersion) != nil || timingVersion != 1 {
			return errUsageV3TimingContractInvalid
		}
	}

	var ttfb, ttft, ttfa int64
	if hasTTFB {
		var ok bool
		ttfb, ok = rawNonNegativeInt64(detail["ttfb_ms"])
		if !ok {
			return errUsageV3TimingContractInvalid
		}
	}
	if hasTTFT {
		var ok bool
		ttft, ok = rawNonNegativeInt64(detail["ttft_ms"])
		if !ok {
			return errUsageV3TimingContractInvalid
		}
	}
	if hasTTFA {
		var ok bool
		ttfa, ok = rawNonNegativeInt64(detail["ttfa_ms"])
		if !ok {
			return errUsageV3TimingContractInvalid
		}
	}
	if !hasTTFB && (hasTTFT || hasTTFA) {
		return errUsageV3TimingContractInvalid
	}
	if hasTTFB || hasTTFT || hasTTFA {
		latency, ok := rawNonNegativeInt64(detail["latency_ms"])
		if !ok || ttfb > latency || ttft > latency || ttfa > latency {
			return errUsageV3TimingContractInvalid
		}
		if (hasTTFT || hasTTFA) && !hasTimingVersion {
			return errUsageV3TimingContractInvalid
		}
	}
	return nil
}

func rawInteger(raw json.RawMessage) bool {
	if len(bytes.TrimSpace(raw)) == 0 || bytes.Equal(bytes.TrimSpace(raw), []byte("null")) {
		return false
	}
	var value int64
	return json.Unmarshal(raw, &value) == nil
}

func rawNonNegativeInt64(raw json.RawMessage) (int64, bool) {
	if !rawInteger(raw) {
		return 0, false
	}
	var value int64
	if err := json.Unmarshal(raw, &value); err != nil || value < 0 {
		return 0, false
	}
	return value, true
}

func rejectUsageFieldAliases(object map[string]json.RawMessage, fields ...string) error {
	for key := range object {
		for _, field := range fields {
			if key != field && strings.EqualFold(key, field) {
				return errors.New("usage field names are case-sensitive")
			}
		}
	}
	return nil
}

func requiredUsageObject(object map[string]json.RawMessage, field string) (map[string]json.RawMessage, error) {
	raw, exists := object[field]
	if !exists {
		return nil, errors.New("missing usage object")
	}
	return unmarshalUsageObject(raw)
}

func unmarshalUsageObject(data []byte) (map[string]json.RawMessage, error) {
	if bytes.Equal(bytes.TrimSpace(data), []byte("null")) {
		return nil, errors.New("usage value must be an object")
	}
	var object map[string]json.RawMessage
	if err := json.Unmarshal(data, &object); err != nil || object == nil {
		if err != nil {
			return nil, err
		}
		return nil, errors.New("usage value must be an object")
	}
	return object, nil
}

func requiredUsageArray(object map[string]json.RawMessage, field string) ([]json.RawMessage, error) {
	raw, exists := object[field]
	if !exists || bytes.Equal(bytes.TrimSpace(raw), []byte("null")) {
		return nil, errors.New("missing usage array")
	}
	var values []json.RawMessage
	if err := json.Unmarshal(raw, &values); err != nil || values == nil {
		if err != nil {
			return nil, err
		}
		return nil, errors.New("usage value must be an array")
	}
	return values, nil
}

func usageImportVersion(data []byte) (int, error) {
	if err := rejectDuplicateUsageJSONFields(data); err != nil {
		return 0, err
	}
	var envelope map[string]json.RawMessage
	if err := json.Unmarshal(data, &envelope); err != nil || envelope == nil {
		if err != nil {
			return 0, err
		}
		return 0, errors.New("usage import root must be an object")
	}
	if err := rejectUsageFieldAliases(envelope, "version", "usage"); err != nil {
		return 0, err
	}
	rawVersion, exists := envelope["version"]
	if !exists {
		return 0, nil
	}
	if bytes.Equal(bytes.TrimSpace(rawVersion), []byte("null")) {
		return 0, errors.New("usage import version must be an integer")
	}
	var version int
	if err := json.Unmarshal(rawVersion, &version); err != nil {
		return 0, err
	}
	return version, nil
}

func rejectDuplicateUsageJSONFields(data []byte) error {
	decoder := json.NewDecoder(bytes.NewReader(data))
	if err := consumeUniqueJSONValue(decoder); err != nil {
		return err
	}
	if _, err := decoder.Token(); !errors.Is(err, io.EOF) {
		if err != nil {
			return err
		}
		return errors.New("usage import must contain one JSON value")
	}
	return nil
}

func consumeUniqueJSONValue(decoder *json.Decoder) error {
	token, err := decoder.Token()
	if err != nil {
		return err
	}
	delimiter, isDelimiter := token.(json.Delim)
	if !isDelimiter {
		return nil
	}

	switch delimiter {
	case '{':
		seen := make(map[string]struct{})
		for decoder.More() {
			keyToken, err := decoder.Token()
			if err != nil {
				return err
			}
			key, ok := keyToken.(string)
			if !ok {
				return errors.New("usage object key must be a string")
			}
			if _, exists := seen[key]; exists {
				return errors.New("duplicate usage object key")
			}
			seen[key] = struct{}{}
			if err = consumeUniqueJSONValue(decoder); err != nil {
				return err
			}
		}
		closing, err := decoder.Token()
		if err != nil {
			return err
		}
		if closing != json.Delim('}') {
			return errors.New("invalid usage object")
		}
	case '[':
		for decoder.More() {
			if err = consumeUniqueJSONValue(decoder); err != nil {
				return err
			}
		}
		closing, err := decoder.Token()
		if err != nil {
			return err
		}
		if closing != json.Delim(']') {
			return errors.New("invalid usage array")
		}
	default:
		return errors.New("invalid usage JSON delimiter")
	}
	return nil
}

func writeUsageImportTokenContractError(c *gin.Context, version int) {
	if version == 1 {
		writeUsageImportError(c, usageCodeV1TokenContractInvalid, usage.ErrInvalidLegacyTokenStats.Error())
		return
	}
	if version == usage.CanonicalExportVersion {
		writeUsageImportError(c, usageCodeV3TokenContractInvalid, usage.ErrInvalidCanonicalTokenStats.Error())
		return
	}
	writeUsageImportError(c, usageCodeV2TokenContractInvalid, usage.ErrInvalidCanonicalTokenStats.Error())
}

func writeUsageImportError(c *gin.Context, code, message string) {
	c.JSON(http.StatusBadRequest, gin.H{
		"error": message,
		"code":  code,
	})
}

func validateUsageTokenBreakdownRawShape(detail map[string]json.RawMessage, version int) error {
	raw, exists := detail["token_breakdown"]
	if !exists {
		return nil
	}
	if version != 3 {
		return usage.ErrInvalidCanonicalTokenStats
	}
	object, err := unmarshalUsageObject(raw)
	if err != nil {
		return usage.ErrInvalidCanonicalTokenStats
	}
	if err := rejectUsageFieldAliases(object, "schema_version", "quality", "total_tokens", "unclassified_tokens", "input", "output"); err != nil {
		return usage.ErrInvalidCanonicalTokenStats
	}
	for _, key := range []string{"schema_version", "total_tokens", "unclassified_tokens"} {
		if _, ok := rawNonNegativeInt64(object[key]); !ok {
			return usage.ErrInvalidCanonicalTokenStats
		}
	}
	var quality string
	if json.Unmarshal(object["quality"], &quality) != nil || quality == "" {
		return usage.ErrInvalidCanonicalTokenStats
	}
	for group, keys := range map[string][]string{
		"input":  {"total_tokens", "uncached_tokens", "cache_read_tokens", "cache_write_tokens"},
		"output": {"total_tokens", "non_reasoning_tokens", "reasoning_tokens"},
	} {
		fields, err := requiredUsageObject(object, group)
		if err != nil {
			return usage.ErrInvalidCanonicalTokenStats
		}
		if err := rejectUsageFieldAliases(fields, keys...); err != nil {
			return usage.ErrInvalidCanonicalTokenStats
		}
		for _, key := range keys {
			if _, ok := rawNonNegativeInt64(fields[key]); !ok {
				return usage.ErrInvalidCanonicalTokenStats
			}
		}
	}
	var breakdown coreusage.TokenBreakdown
	if json.Unmarshal(raw, &breakdown) != nil || !breakdown.Valid() {
		return usage.ErrInvalidCanonicalTokenStats
	}
	return nil
}
