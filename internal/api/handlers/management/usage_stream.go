package management

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"io"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/MoeForge/moego/json"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/usage"
	coreusage "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/usage"
)

// writeUsageExportJSON streams a canonical usage export payload directly to w
// without materializing a single multi-hundred-megabyte JSON byte buffer.
func writeUsageExportJSON(w io.Writer, payload usageExportPayload) error {
	return writeUsageExportJSONContext(context.Background(), w, payload)
}

func writeUsageExportJSONContext(ctx context.Context, w io.Writer, payload usageExportPayload) error {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	bw := bufio.NewWriterSize(w, 64<<10)
	var err error
	checkCtx := func() bool {
		if err != nil {
			return false
		}
		if ctxErr := ctx.Err(); ctxErr != nil {
			err = ctxErr
			return false
		}
		return true
	}
	writeStr := func(s string) {
		if err != nil {
			return
		}
		_, err = bw.WriteString(s)
	}
	writeBytes := func(b []byte) {
		if err != nil {
			return
		}
		_, err = bw.Write(b)
	}
	writeJSONVal := func(v any) {
		if err != nil {
			return
		}
		raw, mErr := json.Marshal(v)
		if mErr != nil {
			err = mErr
			return
		}
		_, err = bw.Write(raw)
	}
	writeInt64Map := func(m map[string]int64) {
		if err != nil {
			return
		}
		if m == nil {
			writeStr("null")
			return
		}
		keys := make([]string, 0, len(m))
		for k := range m {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		writeStr("{")
		for i, k := range keys {
			if i > 0 {
				writeStr(",")
			}
			writeJSONVal(k)
			writeStr(":")
			writeStr(strconv.FormatInt(m[k], 10))
		}
		writeStr("}")
	}

	writeStr("{")
	if payload.EvictedDetails != 0 {
		writeStr(`"evicted_details":`)
		writeStr(strconv.FormatUint(payload.EvictedDetails, 10))
		writeStr(",")
	}
	writeStr(`"version":`)
	writeStr(strconv.Itoa(payload.Version))
	writeStr(`,"exported_at":`)
	writeJSONVal(payload.ExportedAt)
	writeStr(`,"usage":{"total_requests":`)
	writeStr(strconv.FormatInt(payload.Usage.TotalRequests, 10))
	writeStr(`,"success_count":`)
	writeStr(strconv.FormatInt(payload.Usage.SuccessCount, 10))
	writeStr(`,"failure_count":`)
	writeStr(strconv.FormatInt(payload.Usage.FailureCount, 10))
	writeStr(`,"total_tokens":`)
	writeStr(strconv.FormatInt(payload.Usage.TotalTokens, 10))
	writeStr(`,"apis":`)
	if payload.Usage.APIs == nil {
		writeStr("null")
	} else {
		apiKeys := make([]string, 0, len(payload.Usage.APIs))
		for k := range payload.Usage.APIs {
			apiKeys = append(apiKeys, k)
		}
		sort.Strings(apiKeys)
		writeStr("{")
		for ai, apiName := range apiKeys {
			if ai > 0 {
				writeStr(",")
			}
			apiSnap := payload.Usage.APIs[apiName]
			writeJSONVal(apiName)
			writeStr(`:{"total_requests":`)
			writeStr(strconv.FormatInt(apiSnap.TotalRequests, 10))
			writeStr(`,"total_tokens":`)
			writeStr(strconv.FormatInt(apiSnap.TotalTokens, 10))
			writeStr(`,"models":`)
			if apiSnap.Models == nil {
				writeStr("null")
			} else {
				modelKeys := make([]string, 0, len(apiSnap.Models))
				for mk := range apiSnap.Models {
					modelKeys = append(modelKeys, mk)
				}
				sort.Strings(modelKeys)
				writeStr("{")
				for mi, modelName := range modelKeys {
					if mi > 0 {
						writeStr(",")
					}
					modelSnap := apiSnap.Models[modelName]
					writeJSONVal(modelName)
					writeStr(`:{"total_requests":`)
					writeStr(strconv.FormatInt(modelSnap.TotalRequests, 10))
					writeStr(`,"total_tokens":`)
					writeStr(strconv.FormatInt(modelSnap.TotalTokens, 10))
					writeStr(`,"details":`)
					if modelSnap.Details == nil {
						writeStr("null")
					} else {
						writeStr("[")
						for di := range modelSnap.Details {
							if di&63 == 0 && !checkCtx() {
								break
							}
							if di > 0 {
								writeStr(",")
							}
							rawDetail, mErr := json.Marshal(&modelSnap.Details[di])
							if mErr != nil {
								err = mErr
								break
							}
							writeBytes(rawDetail)
							if err != nil {
								break
							}
						}
						if err != nil {
							return err
						}
						writeStr("]")
					}
					writeStr("}")
				}
				writeStr("}")
			}
			writeStr("}")
		}
		writeStr("}")
	}
	writeStr(`,"requests_by_day":`)
	writeInt64Map(payload.Usage.RequestsByDay)
	writeStr(`,"requests_by_hour":`)
	writeInt64Map(payload.Usage.RequestsByHour)
	writeStr(`,"tokens_by_day":`)
	writeInt64Map(payload.Usage.TokensByDay)
	writeStr(`,"tokens_by_hour":`)
	writeInt64Map(payload.Usage.TokensByHour)
	if !checkCtx() {
		return err
	}
	writeStr("}}")
	if err != nil {
		return err
	}
	return bw.Flush()
}

type usageImportStreamError struct {
	code    string
	message string
}

func (e *usageImportStreamError) Error() string { return e.message }

type trackingReader struct {
	r   io.Reader
	err error
}

func (t *trackingReader) Read(p []byte) (int, error) {
	n, err := t.r.Read(p)
	if err != nil && !errors.Is(err, io.EOF) && t.err == nil {
		t.err = err
	}
	return n, err
}

// usageImportScratch reuses per-detail maps across streaming rows to avoid
// millions of transient map allocations when importing large backups.
type usageImportScratch struct {
	seenStack    []map[string]struct{}
	detailObj    map[string]json.RawMessage
	tokenObj     map[string]json.RawMessage
	breakdownObj map[string]json.RawMessage
	groupObj     map[string]json.RawMessage
}

func newUsageImportScratch() *usageImportScratch {
	return &usageImportScratch{
		detailObj:    make(map[string]json.RawMessage, 32),
		tokenObj:     make(map[string]json.RawMessage, 8),
		breakdownObj: make(map[string]json.RawMessage, 8),
		groupObj:     make(map[string]json.RawMessage, 6),
	}
}

func (s *usageImportScratch) seenAt(depth int) map[string]struct{} {
	for len(s.seenStack) <= depth {
		s.seenStack = append(s.seenStack, make(map[string]struct{}, 16))
	}
	m := s.seenStack[depth]
	clear(m)
	return m
}

func (s *usageImportScratch) consumeUniqueValue(decoder *json.Decoder, depth int) error {
	token, err := decoder.Token()
	if err != nil {
		return err
	}
	delim, isDelim := token.(json.Delim)
	if !isDelim {
		return nil
	}
	switch delim {
	case '{':
		seen := s.seenAt(depth)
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
			if err = s.consumeUniqueValue(decoder, depth+1); err != nil {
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
			if err = s.consumeUniqueValue(decoder, depth+1); err != nil {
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

func (s *usageImportScratch) rejectDuplicateFieldsBytes(data []byte) error {
	next, err := s.scanUniqueJSONBytes(data, 0, 0)
	if err != nil {
		return err
	}
	next = skipJSONWS(data, next)
	if next != len(data) {
		return errors.New("usage import must contain one JSON value")
	}
	return nil
}

func skipJSONWS(data []byte, pos int) int {
	for pos < len(data) {
		switch data[pos] {
		case ' ', '\t', '\r', '\n':
			pos++
		default:
			return pos
		}
	}
	return pos
}

func scanJSONString(data []byte, pos int) (key string, next int, err error) {
	if pos >= len(data) || data[pos] != '"' {
		return "", pos, errors.New("expected JSON string")
	}
	start := pos
	pos++
	hasEscape := false
	for pos < len(data) {
		c := data[pos]
		if c == '\\' {
			hasEscape = true
			pos += 2
			continue
		}
		if c == '"' {
			end := pos + 1
			if !hasEscape {
				return string(data[start+1 : pos]), end, nil
			}
			var unescaped string
			if err := json.Unmarshal(data[start:end], &unescaped); err != nil {
				return "", end, err
			}
			return unescaped, end, nil
		}
		if c < 0x20 {
			return "", pos, errors.New("invalid control char in JSON string")
		}
		pos++
	}
	return "", pos, io.ErrUnexpectedEOF
}

func (s *usageImportScratch) scanUniqueJSONBytes(data []byte, pos int, depth int) (int, error) {
	pos = skipJSONWS(data, pos)
	if pos >= len(data) {
		return pos, io.ErrUnexpectedEOF
	}
	switch data[pos] {
	case '{':
		pos = skipJSONWS(data, pos+1)
		if pos >= len(data) {
			return pos, io.ErrUnexpectedEOF
		}
		if data[pos] == '}' {
			return pos + 1, nil
		}
		seen := s.seenAt(depth)
		for {
			pos = skipJSONWS(data, pos)
			key, next, err := scanJSONString(data, pos)
			if err != nil {
				return next, err
			}
			if _, exists := seen[key]; exists {
				return next, errors.New("duplicate usage object key")
			}
			seen[key] = struct{}{}
			pos = skipJSONWS(data, next)
			if pos >= len(data) || data[pos] != ':' {
				return pos, errors.New("expected ':' after object key")
			}
			pos, err = s.scanUniqueJSONBytes(data, pos+1, depth+1)
			if err != nil {
				return pos, err
			}
			pos = skipJSONWS(data, pos)
			if pos >= len(data) {
				return pos, io.ErrUnexpectedEOF
			}
			if data[pos] == ',' {
				pos++
				continue
			}
			if data[pos] == '}' {
				return pos + 1, nil
			}
			return pos, errors.New("invalid usage object")
		}
	case '[':
		pos = skipJSONWS(data, pos+1)
		if pos >= len(data) {
			return pos, io.ErrUnexpectedEOF
		}
		if data[pos] == ']' {
			return pos + 1, nil
		}
		for {
			var err error
			pos, err = s.scanUniqueJSONBytes(data, pos, depth+1)
			if err != nil {
				return pos, err
			}
			pos = skipJSONWS(data, pos)
			if pos >= len(data) {
				return pos, io.ErrUnexpectedEOF
			}
			if data[pos] == ',' {
				pos++
				continue
			}
			if data[pos] == ']' {
				return pos + 1, nil
			}
			return pos, errors.New("invalid usage array")
		}
	case '"':
		_, next, err := scanJSONString(data, pos)
		return next, err
	default:
		// Primitive literal (number, true, false, null): consume until delimiter/whitespace.
		start := pos
		for pos < len(data) {
			switch data[pos] {
			case ' ', '\t', '\r', '\n', ',', '}', ']':
				goto donePrim
			default:
				pos++
			}
		}
	donePrim:
		if pos == start {
			return pos, errors.New("invalid JSON value")
		}
		return pos, nil
	}
}

func checkFieldAliasSingle(key string, fields ...string) error {
	for _, field := range fields {
		if key != field && strings.EqualFold(key, field) {
			return errors.New("usage field names are case-sensitive")
		}
	}
	return nil
}

var (
	usageTopFields  = []string{"version", "usage"}
	usageRootFields = []string{
		"total_requests", "success_count", "failure_count", "total_tokens",
		"apis", "requests_by_day", "requests_by_hour", "tokens_by_day", "tokens_by_hour",
	}
	usageAPIFields    = []string{"total_requests", "total_tokens", "models"}
	usageModelFields  = []string{"total_requests", "total_tokens", "details"}
	usageDetailFields = []string{
		"timestamp", "latency_ms", "ttfb_ms", "output_timing", "token_breakdown",
		"source", "auth_index", "account_id", "alias", "upstream_model", "reasoning_effort",
		"upstream_origin", "upstream_endpoint",
		"service_tier", "request_service_tier", "outbound_service_tier",
		"response_service_tier", "effective_service_tier", "response_cyber_program",
		"tokens", "failed", "generate", "failure_reason", "failure_status",
		"timing_version", "ttft_ms", "ttfa_ms", "trace_id", "size_version",
		"cache_observation", "reasoning_observation", "execution", "client_request_bytes", "client_request_encoding", "upstream_transport",
		"upstream_request_bytes", "upstream_request_wire_bytes",
		"upstream_request_encoding", "upstream_response_bytes",
	}
	usageTokenFields = []string{
		"input_tokens", "output_tokens", "reasoning_tokens", "cached_tokens",
		"cache_read_tokens", "cache_creation_tokens", "total_tokens", "uncached_input_tokens",
	}
)

// decodeAndValidateUsageImportStream parses and validates a usage import payload
// in a single streaming pass over r, avoiding buffering the entire JSON body or
// materializing intermediate raw maps for all details simultaneously.
func decodeAndValidateUsageImportStream(r io.Reader) (usageImportPayload, error) {
	tr := &trackingReader{r: r}
	br := bufio.NewReaderSize(tr, 64<<10)
	dec := json.NewDecoder(br)
	scratch := newUsageImportScratch()

	// Expect root '{'
	tok, err := dec.Token()
	if err != nil {
		if tr.err != nil {
			return usageImportPayload{}, &usageImportStreamError{code: usageCodeShapeInvalid, message: "failed to read request body"}
		}
		return usageImportPayload{}, &usageImportStreamError{code: usageCodeShapeInvalid, message: "invalid json"}
	}
	if delim, ok := tok.(json.Delim); !ok || delim != '{' {
		return usageImportPayload{}, &usageImportStreamError{code: usageCodeShapeInvalid, message: "invalid json"}
	}

	var payload usageImportPayload
	seenTop := make(map[string]struct{}, 8)
	var hasVersion, versionValid, hasUsage bool
	var versionErr error
	var aliasErr error
	var usageStreamErr error
	var deferredUsage json.RawMessage

	for dec.More() {
		keyTok, errKey := dec.Token()
		if errKey != nil {
			if tr.err != nil {
				return usageImportPayload{}, &usageImportStreamError{code: usageCodeShapeInvalid, message: "failed to read request body"}
			}
			return usageImportPayload{}, &usageImportStreamError{code: usageCodeShapeInvalid, message: "invalid json"}
		}
		key, ok := keyTok.(string)
		if !ok {
			return usageImportPayload{}, &usageImportStreamError{code: usageCodeShapeInvalid, message: "invalid json"}
		}
		if _, dup := seenTop[key]; dup {
			return usageImportPayload{}, &usageImportStreamError{code: usageCodeShapeInvalid, message: "invalid json"}
		}
		seenTop[key] = struct{}{}
		if aliasErr == nil {
			aliasErr = checkFieldAliasSingle(key, usageTopFields...)
		}

		switch key {
		case "version":
			var rawVer json.RawMessage
			if errDec := dec.Decode(&rawVer); errDec != nil {
				if tr.err != nil {
					return usageImportPayload{}, &usageImportStreamError{code: usageCodeShapeInvalid, message: "failed to read request body"}
				}
				return usageImportPayload{}, &usageImportStreamError{code: usageCodeShapeInvalid, message: "invalid json"}
			}
			if errDup := scratch.rejectDuplicateFieldsBytes(rawVer); errDup != nil {
				return usageImportPayload{}, &usageImportStreamError{code: usageCodeShapeInvalid, message: "invalid json"}
			}
			hasVersion = true
			if bytes.Equal(bytes.TrimSpace(rawVer), []byte("null")) {
				versionErr = errors.New("usage import version must be an integer")
				continue
			}
			var v int
			if errVer := json.Unmarshal(rawVer, &v); errVer != nil {
				versionErr = errVer
				continue
			}
			payload.Version = v
			versionValid = v == 1 || v == 2 || v == usage.CanonicalExportVersion
		case "usage":
			hasUsage = true
			if hasVersion && versionValid && versionErr == nil && aliasErr == nil {
				// Fast path: version is already known and valid — stream usage directly!
				errStream := scratch.decodeUsageObject(dec, payload.Version, &payload.Usage)
				if errStream != nil {
					// Preserve JSON syntax / duplicate-key priority vs semantic errors.
					var semErr *usageImportStreamError
					if errors.As(errStream, &semErr) {
						if tr.err != nil {
							return usageImportPayload{}, &usageImportStreamError{code: usageCodeShapeInvalid, message: "failed to read request body"}
						}
						return usageImportPayload{}, semErr
					}
					if tr.err != nil {
						return usageImportPayload{}, &usageImportStreamError{code: usageCodeShapeInvalid, message: "failed to read request body"}
					}
					return usageImportPayload{}, &usageImportStreamError{code: usageCodeShapeInvalid, message: "invalid json"}
				}
			} else if !hasVersion {
				// Rare out-of-order JSON ("usage" before "version"): capture raw usage slice and stream after reading version.
				if errDec := dec.Decode(&deferredUsage); errDec != nil {
					if tr.err != nil {
						return usageImportPayload{}, &usageImportStreamError{code: usageCodeShapeInvalid, message: "failed to read request body"}
					}
					return usageImportPayload{}, &usageImportStreamError{code: usageCodeShapeInvalid, message: "invalid json"}
				}
				if errDup := scratch.rejectDuplicateFieldsBytes(deferredUsage); errDup != nil {
					return usageImportPayload{}, &usageImportStreamError{code: usageCodeShapeInvalid, message: "invalid json"}
				}
			} else {
				// Version already invalid/unsupported or alias error: validate JSON syntax & unique keys so error precedence matches.
				if errSkip := scratch.consumeUniqueValue(dec, 0); errSkip != nil {
					if tr.err != nil {
						return usageImportPayload{}, &usageImportStreamError{code: usageCodeShapeInvalid, message: "failed to read request body"}
					}
					return usageImportPayload{}, &usageImportStreamError{code: usageCodeShapeInvalid, message: "invalid json"}
				}
			}
		default:
			if errSkip := scratch.consumeUniqueValue(dec, 0); errSkip != nil {
				if tr.err != nil {
					return usageImportPayload{}, &usageImportStreamError{code: usageCodeShapeInvalid, message: "failed to read request body"}
				}
				return usageImportPayload{}, &usageImportStreamError{code: usageCodeShapeInvalid, message: "invalid json"}
			}
		}
	}

	closing, errClose := dec.Token()
	if errClose != nil || closing != json.Delim('}') {
		if tr.err != nil {
			return usageImportPayload{}, &usageImportStreamError{code: usageCodeShapeInvalid, message: "failed to read request body"}
		}
		return usageImportPayload{}, &usageImportStreamError{code: usageCodeShapeInvalid, message: "invalid json"}
	}
	if _, errTail := dec.Token(); !errors.Is(errTail, io.EOF) {
		if tr.err != nil {
			return usageImportPayload{}, &usageImportStreamError{code: usageCodeShapeInvalid, message: "failed to read request body"}
		}
		return usageImportPayload{}, &usageImportStreamError{code: usageCodeShapeInvalid, message: "invalid json"}
	}
	if tr.err != nil {
		return usageImportPayload{}, &usageImportStreamError{code: usageCodeShapeInvalid, message: "failed to read request body"}
	}

	// Enforce exact error precedence matching original ImportUsageStatistics:
	if aliasErr != nil || versionErr != nil {
		return usageImportPayload{}, &usageImportStreamError{code: usageCodeShapeInvalid, message: "invalid json"}
	}
	if !hasVersion || !versionValid {
		return usageImportPayload{}, &usageImportStreamError{code: usageCodeVersionUnsupported, message: "unsupported version"}
	}
	if !hasUsage {
		return usageImportPayload{}, &usageImportStreamError{code: usageCodeShapeInvalid, message: "invalid usage shape"}
	}
	if usageStreamErr != nil {
		return usageImportPayload{}, usageStreamErr
	}
	if deferredUsage != nil {
		subDec := json.NewDecoder(bytes.NewReader(deferredUsage))
		if errStream := scratch.decodeUsageObject(subDec, payload.Version, &payload.Usage); errStream != nil {
			var semErr *usageImportStreamError
			if errors.As(errStream, &semErr) {
				return usageImportPayload{}, semErr
			}
			return usageImportPayload{}, &usageImportStreamError{code: usageCodeShapeInvalid, message: "invalid json"}
		}
		deferredUsage = nil
	}
	if payload.Usage.APIs == nil {
		return usageImportPayload{}, &usageImportStreamError{code: usageCodeShapeInvalid, message: "invalid usage.apis"}
	}
	return payload, nil
}

func mapRawShapeError(err error, version int) *usageImportStreamError {
	switch {
	case errors.Is(err, errUsageV1TimingSemanticsAmbiguous):
		return &usageImportStreamError{code: usageCodeV1TimingAmbiguous, message: err.Error()}
	case errors.Is(err, errUsageV2TimingSemanticsAmbiguous):
		return &usageImportStreamError{code: usageCodeV2TimingAmbiguous, message: err.Error()}
	case errors.Is(err, usage.ErrInvalidCanonicalTokenStats), errors.Is(err, usage.ErrInvalidLegacyTokenStats):
		if version == 1 {
			return &usageImportStreamError{code: usageCodeV1TokenContractInvalid, message: usage.ErrInvalidLegacyTokenStats.Error()}
		}
		if version == usage.CanonicalExportVersion {
			return &usageImportStreamError{code: usageCodeV3TokenContractInvalid, message: usage.ErrInvalidCanonicalTokenStats.Error()}
		}
		return &usageImportStreamError{code: usageCodeV2TokenContractInvalid, message: usage.ErrInvalidCanonicalTokenStats.Error()}
	case errors.Is(err, errUsageV3TimingContractInvalid):
		return &usageImportStreamError{code: usageCodeV3TimingInvalid, message: err.Error()}
	default:
		return &usageImportStreamError{code: usageCodeShapeInvalid, message: "invalid usage shape"}
	}
}

func (s *usageImportScratch) decodeUsageObject(dec *json.Decoder, version int, dst *usage.StatisticsSnapshot) error {
	tok, err := dec.Token()
	if err != nil {
		return err
	}
	if tok == nil {
		return &usageImportStreamError{code: usageCodeShapeInvalid, message: "invalid usage shape"}
	}
	if delim, ok := tok.(json.Delim); !ok || delim != '{' {
		return &usageImportStreamError{code: usageCodeShapeInvalid, message: "invalid usage shape"}
	}

	seen := make(map[string]struct{}, 12)
	var hasAPIs bool
	var firstSemErr *usageImportStreamError
	recordSem := func(err error) {
		if firstSemErr == nil && err != nil {
			var se *usageImportStreamError
			if errors.As(err, &se) {
				firstSemErr = se
			} else {
				firstSemErr = mapRawShapeError(err, version)
			}
		}
	}

	for dec.More() {
		keyTok, errKey := dec.Token()
		if errKey != nil {
			return errKey
		}
		key, ok := keyTok.(string)
		if !ok {
			return errors.New("usage object key must be a string")
		}
		if _, dup := seen[key]; dup {
			return errors.New("duplicate usage object key")
		}
		seen[key] = struct{}{}
		if errAlias := checkFieldAliasSingle(key, usageRootFields...); errAlias != nil {
			recordSem(errAlias)
		}

		switch key {
		case "apis":
			hasAPIs = true
			if firstSemErr != nil {
				if errSkip := s.consumeUniqueValue(dec, 0); errSkip != nil {
					return errSkip
				}
				continue
			}
			apis, errAPIs := s.decodeAPIsObject(dec, version)
			if errAPIs != nil {
				var se *usageImportStreamError
				if errors.As(errAPIs, &se) {
					recordSem(se)
					continue
				}
				return errAPIs
			}
			dst.APIs = apis
		case "total_requests", "success_count", "failure_count", "total_tokens":
			var raw json.RawMessage
			if errDec := dec.Decode(&raw); errDec != nil {
				return errDec
			}
			if errDup := s.rejectDuplicateFieldsBytes(raw); errDup != nil {
				return errDup
			}
			var val int64
			if errVal := json.Unmarshal(raw, &val); errVal != nil {
				recordSem(&usageImportStreamError{code: usageCodeShapeInvalid, message: "invalid json"})
				continue
			}
			switch key {
			case "total_requests":
				dst.TotalRequests = val
			case "success_count":
				dst.SuccessCount = val
			case "failure_count":
				dst.FailureCount = val
			case "total_tokens":
				dst.TotalTokens = val
			}
		case "requests_by_day", "requests_by_hour", "tokens_by_day", "tokens_by_hour":
			var raw json.RawMessage
			if errDec := dec.Decode(&raw); errDec != nil {
				return errDec
			}
			if errDup := s.rejectDuplicateFieldsBytes(raw); errDup != nil {
				return errDup
			}
			if bytes.Equal(bytes.TrimSpace(raw), []byte("null")) {
				recordSem(errors.New("usage value must be an object"))
				continue
			}
			var m map[string]int64
			if errMap := json.Unmarshal(raw, &m); errMap != nil || m == nil {
				// Verify if it's a valid JSON object (e.g. non-int value -> invalid json, non-object -> invalid usage shape).
				if _, errObj := unmarshalUsageObject(raw); errObj != nil {
					recordSem(errors.New("usage value must be an object"))
				} else {
					recordSem(&usageImportStreamError{code: usageCodeShapeInvalid, message: "invalid json"})
				}
				continue
			}
			switch key {
			case "requests_by_day":
				dst.RequestsByDay = m
			case "requests_by_hour":
				dst.RequestsByHour = m
			case "tokens_by_day":
				dst.TokensByDay = m
			case "tokens_by_hour":
				dst.TokensByHour = m
			}
		default:
			if errSkip := s.consumeUniqueValue(dec, 0); errSkip != nil {
				return errSkip
			}
		}
	}
	closing, errClose := dec.Token()
	if errClose != nil {
		return errClose
	}
	if closing != json.Delim('}') {
		return errors.New("invalid usage object")
	}
	if firstSemErr != nil {
		return firstSemErr
	}
	if !hasAPIs {
		return &usageImportStreamError{code: usageCodeShapeInvalid, message: "invalid usage shape"}
	}
	return nil
}

func (s *usageImportScratch) decodeAPIsObject(dec *json.Decoder, version int) (map[string]usage.APISnapshot, error) {
	tok, err := dec.Token()
	if err != nil {
		return nil, err
	}
	if tok == nil {
		return nil, &usageImportStreamError{code: usageCodeShapeInvalid, message: "invalid usage shape"}
	}
	if delim, ok := tok.(json.Delim); !ok || delim != '{' {
		return nil, &usageImportStreamError{code: usageCodeShapeInvalid, message: "invalid usage shape"}
	}

	apis := make(map[string]usage.APISnapshot)
	var firstSemErr *usageImportStreamError
	recordSem := func(err error) {
		if firstSemErr == nil && err != nil {
			var se *usageImportStreamError
			if errors.As(err, &se) {
				firstSemErr = se
			} else {
				firstSemErr = mapRawShapeError(err, version)
			}
		}
	}

	for dec.More() {
		keyTok, errKey := dec.Token()
		if errKey != nil {
			return nil, errKey
		}
		apiName, ok := keyTok.(string)
		if !ok {
			return nil, errors.New("usage object key must be a string")
		}
		if _, dup := apis[apiName]; dup {
			return nil, errors.New("duplicate usage object key")
		}
		if strings.TrimSpace(apiName) == "" {
			recordSem(errors.New("usage API identity must not be blank"))
		}
		if firstSemErr != nil {
			if errSkip := s.consumeUniqueValue(dec, 0); errSkip != nil {
				return nil, errSkip
			}
			apis[apiName] = usage.APISnapshot{}
			continue
		}
		apiSnap, errAPI := s.decodeSingleAPI(dec, version)
		if errAPI != nil {
			var se *usageImportStreamError
			if errors.As(errAPI, &se) {
				recordSem(se)
				apis[apiName] = usage.APISnapshot{}
				continue
			}
			return nil, errAPI
		}
		apis[apiName] = apiSnap
	}
	closing, errClose := dec.Token()
	if errClose != nil {
		return nil, errClose
	}
	if closing != json.Delim('}') {
		return nil, errors.New("invalid usage object")
	}
	if firstSemErr != nil {
		return nil, firstSemErr
	}
	return apis, nil
}

func (s *usageImportScratch) decodeSingleAPI(dec *json.Decoder, version int) (usage.APISnapshot, error) {
	tok, err := dec.Token()
	if err != nil {
		return usage.APISnapshot{}, err
	}
	if tok == nil {
		return usage.APISnapshot{}, &usageImportStreamError{code: usageCodeShapeInvalid, message: "invalid usage shape"}
	}
	if delim, ok := tok.(json.Delim); !ok || delim != '{' {
		return usage.APISnapshot{}, &usageImportStreamError{code: usageCodeShapeInvalid, message: "invalid usage shape"}
	}

	var apiSnap usage.APISnapshot
	seen := make(map[string]struct{}, 4)
	var hasModels bool
	var firstSemErr *usageImportStreamError
	recordSem := func(err error) {
		if firstSemErr == nil && err != nil {
			var se *usageImportStreamError
			if errors.As(err, &se) {
				firstSemErr = se
			} else {
				firstSemErr = mapRawShapeError(err, version)
			}
		}
	}

	for dec.More() {
		keyTok, errKey := dec.Token()
		if errKey != nil {
			return usage.APISnapshot{}, errKey
		}
		key, ok := keyTok.(string)
		if !ok {
			return usage.APISnapshot{}, errors.New("usage object key must be a string")
		}
		if _, dup := seen[key]; dup {
			return usage.APISnapshot{}, errors.New("duplicate usage object key")
		}
		seen[key] = struct{}{}
		if errAlias := checkFieldAliasSingle(key, usageAPIFields...); errAlias != nil {
			recordSem(errAlias)
		}

		switch key {
		case "models":
			hasModels = true
			if firstSemErr != nil {
				if errSkip := s.consumeUniqueValue(dec, 0); errSkip != nil {
					return usage.APISnapshot{}, errSkip
				}
				continue
			}
			models, errModels := s.decodeModelsObject(dec, version)
			if errModels != nil {
				var se *usageImportStreamError
				if errors.As(errModels, &se) {
					recordSem(se)
					continue
				}
				return usage.APISnapshot{}, errModels
			}
			apiSnap.Models = models
		case "total_requests", "total_tokens":
			var raw json.RawMessage
			if errDec := dec.Decode(&raw); errDec != nil {
				return usage.APISnapshot{}, errDec
			}
			if errDup := s.rejectDuplicateFieldsBytes(raw); errDup != nil {
				return usage.APISnapshot{}, errDup
			}
			var val int64
			if errVal := json.Unmarshal(raw, &val); errVal != nil {
				recordSem(&usageImportStreamError{code: usageCodeShapeInvalid, message: "invalid json"})
				continue
			}
			if key == "total_requests" {
				apiSnap.TotalRequests = val
			} else {
				apiSnap.TotalTokens = val
			}
		default:
			if errSkip := s.consumeUniqueValue(dec, 0); errSkip != nil {
				return usage.APISnapshot{}, errSkip
			}
		}
	}
	closing, errClose := dec.Token()
	if errClose != nil {
		return usage.APISnapshot{}, errClose
	}
	if closing != json.Delim('}') {
		return usage.APISnapshot{}, errors.New("invalid usage object")
	}
	if firstSemErr != nil {
		return usage.APISnapshot{}, firstSemErr
	}
	if !hasModels {
		return usage.APISnapshot{}, &usageImportStreamError{code: usageCodeShapeInvalid, message: "invalid usage shape"}
	}
	return apiSnap, nil
}

func (s *usageImportScratch) decodeModelsObject(dec *json.Decoder, version int) (map[string]usage.ModelSnapshot, error) {
	tok, err := dec.Token()
	if err != nil {
		return nil, err
	}
	if tok == nil {
		return nil, &usageImportStreamError{code: usageCodeShapeInvalid, message: "invalid usage shape"}
	}
	if delim, ok := tok.(json.Delim); !ok || delim != '{' {
		return nil, &usageImportStreamError{code: usageCodeShapeInvalid, message: "invalid usage shape"}
	}

	models := make(map[string]usage.ModelSnapshot)
	var firstSemErr *usageImportStreamError
	recordSem := func(err error) {
		if firstSemErr == nil && err != nil {
			var se *usageImportStreamError
			if errors.As(err, &se) {
				firstSemErr = se
			} else {
				firstSemErr = mapRawShapeError(err, version)
			}
		}
	}

	for dec.More() {
		keyTok, errKey := dec.Token()
		if errKey != nil {
			return nil, errKey
		}
		modelName, ok := keyTok.(string)
		if !ok {
			return nil, errors.New("usage object key must be a string")
		}
		if _, dup := models[modelName]; dup {
			return nil, errors.New("duplicate usage object key")
		}
		if firstSemErr != nil {
			if errSkip := s.consumeUniqueValue(dec, 0); errSkip != nil {
				return nil, errSkip
			}
			models[modelName] = usage.ModelSnapshot{}
			continue
		}
		modelSnap, errModel := s.decodeSingleModel(dec, version)
		if errModel != nil {
			var se *usageImportStreamError
			if errors.As(errModel, &se) {
				recordSem(se)
				models[modelName] = usage.ModelSnapshot{}
				continue
			}
			return nil, errModel
		}
		models[modelName] = modelSnap
	}
	closing, errClose := dec.Token()
	if errClose != nil {
		return nil, errClose
	}
	if closing != json.Delim('}') {
		return nil, errors.New("invalid usage object")
	}
	if firstSemErr != nil {
		return nil, firstSemErr
	}
	return models, nil
}

func (s *usageImportScratch) decodeSingleModel(dec *json.Decoder, version int) (usage.ModelSnapshot, error) {
	tok, err := dec.Token()
	if err != nil {
		return usage.ModelSnapshot{}, err
	}
	if tok == nil {
		return usage.ModelSnapshot{}, &usageImportStreamError{code: usageCodeShapeInvalid, message: "invalid usage shape"}
	}
	if delim, ok := tok.(json.Delim); !ok || delim != '{' {
		return usage.ModelSnapshot{}, &usageImportStreamError{code: usageCodeShapeInvalid, message: "invalid usage shape"}
	}

	var modelSnap usage.ModelSnapshot
	seen := make(map[string]struct{}, 4)
	var hasDetails bool
	var firstSemErr *usageImportStreamError
	recordSem := func(err error) {
		if firstSemErr == nil && err != nil {
			var se *usageImportStreamError
			if errors.As(err, &se) {
				firstSemErr = se
			} else {
				firstSemErr = mapRawShapeError(err, version)
			}
		}
	}

	for dec.More() {
		keyTok, errKey := dec.Token()
		if errKey != nil {
			return usage.ModelSnapshot{}, errKey
		}
		key, ok := keyTok.(string)
		if !ok {
			return usage.ModelSnapshot{}, errors.New("usage object key must be a string")
		}
		if _, dup := seen[key]; dup {
			return usage.ModelSnapshot{}, errors.New("duplicate usage object key")
		}
		seen[key] = struct{}{}
		if errAlias := checkFieldAliasSingle(key, usageModelFields...); errAlias != nil {
			recordSem(errAlias)
		}

		switch key {
		case "details":
			hasDetails = true
			if firstSemErr != nil {
				if errSkip := s.consumeUniqueValue(dec, 0); errSkip != nil {
					return usage.ModelSnapshot{}, errSkip
				}
				continue
			}
			details, errDetails := s.decodeDetailsArray(dec, version)
			if errDetails != nil {
				var se *usageImportStreamError
				if errors.As(errDetails, &se) {
					recordSem(se)
					continue
				}
				return usage.ModelSnapshot{}, errDetails
			}
			modelSnap.Details = details
		case "total_requests", "total_tokens":
			var raw json.RawMessage
			if errDec := dec.Decode(&raw); errDec != nil {
				return usage.ModelSnapshot{}, errDec
			}
			if errDup := s.rejectDuplicateFieldsBytes(raw); errDup != nil {
				return usage.ModelSnapshot{}, errDup
			}
			var val int64
			if errVal := json.Unmarshal(raw, &val); errVal != nil {
				recordSem(&usageImportStreamError{code: usageCodeShapeInvalid, message: "invalid json"})
				continue
			}
			if key == "total_requests" {
				modelSnap.TotalRequests = val
			} else {
				modelSnap.TotalTokens = val
			}
		default:
			if errSkip := s.consumeUniqueValue(dec, 0); errSkip != nil {
				return usage.ModelSnapshot{}, errSkip
			}
		}
	}
	closing, errClose := dec.Token()
	if errClose != nil {
		return usage.ModelSnapshot{}, errClose
	}
	if closing != json.Delim('}') {
		return usage.ModelSnapshot{}, errors.New("invalid usage object")
	}
	if firstSemErr != nil {
		return usage.ModelSnapshot{}, firstSemErr
	}
	if !hasDetails {
		return usage.ModelSnapshot{}, &usageImportStreamError{code: usageCodeShapeInvalid, message: "invalid usage shape"}
	}
	return modelSnap, nil
}

func (s *usageImportScratch) decodeDetailsArray(dec *json.Decoder, version int) ([]usage.RequestDetail, error) {
	tok, err := dec.Token()
	if err != nil {
		return nil, err
	}
	if tok == nil {
		return nil, &usageImportStreamError{code: usageCodeShapeInvalid, message: "invalid usage shape"}
	}
	if delim, ok := tok.(json.Delim); !ok || delim != '[' {
		return nil, &usageImportStreamError{code: usageCodeShapeInvalid, message: "invalid usage shape"}
	}

	// 汇总可能含已淘汰的历史记录。小数组自然增长，达到分块大小后只为实际
	// 到达的下一条记录开新块，避免重复复制整个模型的明细。
	const detailBlockSize = 256
	var blocks [][]usage.RequestDetail
	details := make([]usage.RequestDetail, 0)
	var rawDetail json.RawMessage
	var firstSemErr *usageImportStreamError
	recordSem := func(err error) {
		if firstSemErr == nil && err != nil {
			var se *usageImportStreamError
			if errors.As(err, &se) {
				firstSemErr = se
			} else {
				firstSemErr = mapRawShapeError(err, version)
			}
		}
	}

	for dec.More() {
		rawDetail = rawDetail[:0]
		if errDec := dec.Decode(&rawDetail); errDec != nil {
			return nil, errDec
		}
		if errDup := s.rejectDuplicateFieldsBytes(rawDetail); errDup != nil {
			return nil, errDup
		}
		if firstSemErr != nil {
			continue
		}
		if errShape := s.validateDetailRawShape(rawDetail, version); errShape != nil {
			recordSem(errShape)
			continue
		}
		var detail usage.RequestDetail
		if errUnmarshal := json.Unmarshal(rawDetail, &detail); errUnmarshal != nil {
			if errors.Is(errUnmarshal, usage.ErrInvalidLegacyTokenStats) || errors.Is(errUnmarshal, usage.ErrInvalidCanonicalTokenStats) {
				recordSem(errUnmarshal)
				continue
			}
			recordSem(&usageImportStreamError{code: usageCodeShapeInvalid, message: "invalid json"})
			continue
		}
		// 旧版归档也可能携带扩展观测。仅合并能按 v3 再次恢复的记录。
		if !detail.CacheObservation.Valid() || !detail.ReasoningObservation.Valid(detail.ReasoningEffort, detail.Tokens.ReasoningTokens) {
			recordSem(usage.ErrInvalidCanonicalTokenStats)
			continue
		}
		if len(details) == detailBlockSize {
			blocks = append(blocks, details)
			details = make([]usage.RequestDetail, 0, detailBlockSize)
		}
		details = append(details, detail)
	}
	closing, errClose := dec.Token()
	if errClose != nil {
		return nil, errClose
	}
	if closing != json.Delim(']') {
		return nil, errors.New("invalid usage array")
	}
	if firstSemErr != nil {
		return nil, firstSemErr
	}
	if len(blocks) > 0 {
		return slices.Concat(append(blocks, details)...), nil
	}
	return details, nil
}

func (s *usageImportScratch) validateDetailRawShape(rawDetail []byte, version int) error {
	if bytes.Equal(bytes.TrimSpace(rawDetail), []byte("null")) {
		return errors.New("usage value must be an object")
	}
	clear(s.detailObj)
	if err := json.Unmarshal(rawDetail, &s.detailObj); err != nil || s.detailObj == nil {
		if err != nil {
			return err
		}
		return errors.New("usage value must be an object")
	}
	if err := rejectUsageFieldAliases(s.detailObj, usageDetailFields...); err != nil {
		return err
	}
	if err := rejectUsageCacheObservationAliases(s.detailObj["cache_observation"]); err != nil {
		return err
	}
	if err := s.validateTokenBreakdownRawShape(s.detailObj, version); err != nil {
		return err
	}
	if err := validateUsageReasoningShape(s.detailObj, version); err != nil {
		return err
	}
	if err := validateUsageExecutionShape(s.detailObj, version); err != nil {
		return err
	}
	if err := validateUsageTimingRawShape(s.detailObj, version); err != nil {
		return err
	}
	rawTokens, exists := s.detailObj["tokens"]
	if !exists || bytes.Equal(bytes.TrimSpace(rawTokens), []byte("null")) {
		return nil
	}
	clear(s.tokenObj)
	if err := json.Unmarshal(rawTokens, &s.tokenObj); err != nil || s.tokenObj == nil {
		if err != nil {
			return err
		}
		return errors.New("usage value must be an object")
	}
	return rejectUsageFieldAliases(s.tokenObj, usageTokenFields...)
}

func (s *usageImportScratch) validateTokenBreakdownRawShape(detail map[string]json.RawMessage, version int) error {
	raw, exists := detail["token_breakdown"]
	if !exists {
		return nil
	}
	if version != 3 {
		return usage.ErrInvalidCanonicalTokenStats
	}
	if bytes.Equal(bytes.TrimSpace(raw), []byte("null")) {
		return usage.ErrInvalidCanonicalTokenStats
	}
	clear(s.breakdownObj)
	if err := json.Unmarshal(raw, &s.breakdownObj); err != nil || s.breakdownObj == nil {
		return usage.ErrInvalidCanonicalTokenStats
	}
	if err := rejectUsageFieldAliases(s.breakdownObj, "schema_version", "quality", "total_tokens", "unclassified_tokens", "input", "output"); err != nil {
		return usage.ErrInvalidCanonicalTokenStats
	}
	for _, key := range []string{"schema_version", "total_tokens", "unclassified_tokens"} {
		if _, ok := rawNonNegativeInt64(s.breakdownObj[key]); !ok {
			return usage.ErrInvalidCanonicalTokenStats
		}
	}
	var quality string
	if json.Unmarshal(s.breakdownObj["quality"], &quality) != nil || quality == "" {
		return usage.ErrInvalidCanonicalTokenStats
	}
	validateGroup := func(group string, keys []string) error {
		rawGroup, ok := s.breakdownObj[group]
		if !ok || bytes.Equal(bytes.TrimSpace(rawGroup), []byte("null")) {
			return usage.ErrInvalidCanonicalTokenStats
		}
		clear(s.groupObj)
		if err := json.Unmarshal(rawGroup, &s.groupObj); err != nil || s.groupObj == nil {
			return usage.ErrInvalidCanonicalTokenStats
		}
		if err := rejectUsageFieldAliases(s.groupObj, keys...); err != nil {
			return usage.ErrInvalidCanonicalTokenStats
		}
		for _, key := range keys {
			if _, ok := rawNonNegativeInt64(s.groupObj[key]); !ok {
				return usage.ErrInvalidCanonicalTokenStats
			}
		}
		return nil
	}
	if err := validateGroup("input", []string{"total_tokens", "uncached_tokens", "cache_read_tokens", "cache_write_tokens"}); err != nil {
		return err
	}
	if err := validateGroup("output", []string{"total_tokens", "non_reasoning_tokens", "reasoning_tokens"}); err != nil {
		return err
	}
	var breakdown coreusage.TokenBreakdown
	if json.Unmarshal(raw, &breakdown) != nil || !breakdown.Valid() {
		return usage.ErrInvalidCanonicalTokenStats
	}
	return nil
}

// Keep unused time import check clean if needed.
var _ = time.UTC
