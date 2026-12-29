# Standard Dynamic Library Plugin Examples

This directory contains standard dynamic library plugin examples for the CLIProxyAPI C ABI.

## Native ABI selection

All 22 families (52 implementations) build with both entry points by default. The host selects `cliproxy_plugin_init_v2` when present, and never retries a failed call through v1. Use dual artifacts during rolling CLIProxyAPI and CLIProxyAPIHome upgrades. Publish v2-only artifacts only after every loading host has been upgraded. Artifact versions and the plugin distribution protocol do not select an ABI.

The LTS `GROUP=all MODE=dual` target also builds the Go implementations of CodeBuddy, Qoder and ZCode Coding Plan. These three ABI 1 plugins are separate from the dual-entry examples above and are excluded from `MODE=v2`.

V2 uses [Protobuf metadata](../../sdk/pluginabi/v2/contract.proto) and separate raw segments in both directions. Body bytes are not encoded in a JSON envelope. Inputs are immutable and expire at native return. Go handlers may borrow synchronously or decode owned data before starting a worker. Keep only the scoped host client, stream and callback IDs, and owned data. Reply once before returning; an async stream must explicitly select ASYNC and its independent producer can request activation on its first emit or close. Never wait on the initiating stack. Send structured failures with status, scope and retry information; the JSON envelope examples below apply only to ABI 1.

Build with Go 1.26.10+, CGO, a C compiler, CMake, Rust/Cargo and a static protobuf-c 1.5.2 installation (set `CMAKE_PREFIX_PATH` for a private prefix). Generation also needs Python 3 and protoc. From the repository root:

    make -C examples/plugin build MODE=dual GROUP=all
    make -C examples/plugin build MODE=v2 GROUP=simple
    make -C examples/plugin check
    python3 examples/plugin/scripts/generate_examples.py --check

Groups are generated, simple, special, streams and all. Default output goes to `bin/`; v2-only builds go to `bin/v2/` using Go tag `cpa_v2_only`, CMake option `CPA_V2_ONLY` or Rust feature `v2-only`. Native checks use Unix local test hosts, not a running server. Regenerate constant frames with `scripts/generate_examples.py` and the skeleton with `scripts/generate_simple.py`. The generated examples compile fixed metadata offline. For dynamic replies see `simple/`.

## Layout

- `simple/`: broad provider-native skeleton for the original synchronous capabilities.
- `model/`: model capability only.
- `auth/`: auth provider capability only.
- `frontend-auth/`: frontend auth provider capability only.
- `frontend-auth-exclusive/`: frontend auth provider that becomes the only request authentication provider when selected.
- `executor/`: executor capability only.
- `protocol-format/`: minimal executor focused on input/output format declarations.
- `request-translator/`: request translation capability only.
- `request-normalizer/`: request normalization capability only.
- `codex-service-tier/`: Go-only request normalizer that sets Codex `gpt-5.5` requests to the priority service tier when enabled.
- `request-lifecycle/`: Go-only request admission example with concurrency control, active HTTP termination, and terminal callbacks.
- `scheduler/`: Go-only scheduler that can select a configured auth ID, delegate to a built-in scheduler, or deny picks.
- `claude-web-search-router/`: ModelRouter + executor for Claude Code built-in `web_search` (antigravity / codex / xai / Tavily). See `claude-web-search-router/README.md`.
- `codebuddy/`: schema 5 CodeBuddy AuthProvider/ModelsForAuth/Executor and read-only Summary integration over the direct HTTPS lane; models are discovered per PAT.
- `zcode-coding-plan/`: native Go single-account Coding Plan plugin with inline single-file credentials, built-in GLM model defaults and generic Panel readiness, and Anthropic/Responses JSON/SSE/WS integration. See [setup and safety boundaries](zcode-coding-plan/README.md).
- `qoder/`: schema 5 Qoder AuthProvider/ModelsForAuth/Executor with PAT-only auth, native Go `direct_openai` execution with built-in China-zone endpoint defaults, legacy auth-file compatibility, and a read-only Summary over the Qoder OpenAPI.
- `response-translator/`: response translation capability only.
- `response-normalizer/`: response normalization capability only.
- `thinking/`: thinking applier capability only.
- `usage/`: usage observer capability only.
- `cli/`: command-line capability only.
- `management-api/`: Management API and resource capability only.
- `host-callback/`: minimal plugin resource that demonstrates host callbacks.
- `host-callback-auth-files/`: Go-only plugin resource that calls host auth file callbacks.
- `host-model-callback/`: Go-only plugin resource that calls the host model execution callbacks.

Most standard capability examples contain `go/`, `c/`, and `rust/` subdirectories. Specialized examples may provide only the implementation language they need.

## Codex Service Tier

`codex-service-tier` declares the request normalization capability. When `fast` is `true`, it sets `service_tier` to `priority` for requests where `req.ToFormat` is `codex` and `req.Model` is `gpt-5.5`.

```yaml
plugins:
  configs:
    codex-service-tier:
      enabled: true
      priority: 1
      fast: false
```

## Request Lifecycle

`request-lifecycle` combines `request_interceptor` with `request_lifecycle_plugin`. It acquires a concurrency slot before auth selection, can return a custom `403` or `429` response without contacting an upstream model, and releases admitted slots from `request.complete` on success, failure, rejection, or cancellation.

```yaml
plugins:
  configs:
    request-lifecycle:
      enabled: true
      priority: 100
      max_concurrency: 2
      reject_keyword: "blocked"
```

See `request-lifecycle/README.md` for build instructions and lifecycle semantics.

## Provider Execution Lifecycle (schema 5)

Schema 5 adds typed `RequestID`, `ExecutionSessionID`, `CallerScope`, `WorkspaceIdentity`, and `AuthIndex` fields to executor requests and three optional provider capabilities. Plugins must key native sessions by provider/auth/session plus the caller/workspace namespace; `CallerScope` is irreversible and `WorkspaceIdentity` must be opaque and secret-safe rather than a raw path:

- `execution_canceller` / `executor.cancel` interrupts one active execution while preserving its session;
- `execution_session_closer` / `executor.close_session` releases one session, one auth's sessions, or all plugin sessions;
- `provider_readiness` / `executor.readiness` reports `plugin_installed`, `runner_installed`, `protocol_ready`, `auth_ready`, and `session_ready` separately.

Cancel and close calls are idempotent lifecycle operations. A plugin that advertises them must allow the host to call them concurrently with `executor.execute` or `executor.execute_stream`; it must not implement cancel by closing the whole session. The host bounds how long Core waits during context cancellation, plugin replacement, auth removal, and shutdown. A timed-out native call may still be running, so the plugin/Runner remains responsible for cooperative cancellation, graceful drain, and kill fallback.

Pre-execution admission uses `Purpose=admission` and probes plugin, runner, protocol, and the selected auth with a bounded host timeout. It receives the selected auth's provider-owned storage, metadata, and attributes, which are credential-bearing and must never enter diagnostics or logs. Admission intentionally omits `ExecutionSessionID`: `executor.execute` or `executor.execute_stream` may be the operation that creates or attaches the vendor-native session. Explicit status probes use `Purpose=diagnostic`; supply `ExecutionSessionID` when checking an already-known session. Probes may inspect or start configured local runner resources, but must remain idempotent/non-interactive and must not execute a model turn, create a vendor session, mutate a workspace, persist credentials, or trigger billable work. Provider/runner/protocol failures stop credential fallback without cooling the selected auth; an `auth_ready` failure may rotate to another credential without cooling the failed one. Admission runs before selected-auth callbacks, dispatch markers, and result accounting, so a rejected candidate is not reported or counted as an upstream attempt and any provisional session-affinity binding is released.

Plugins that negotiate schema 4 or earlier continue to execute without these optional methods. Their RPC executor request omits the new typed fields; the existing metadata extension bag remains available for compatibility. `RequestID` identifies one execution across auth retries and is distinct from the HTTP/logging trace ID. `ExecutionSessionID` is populated only for an explicit Core-owned lifecycle; an affinity-only `derived_session_id` remains metadata and must not be treated as a native session.

## Native library lifetime on macOS

The host detects libraries that embed a Go runtime through their Go build information — plain `c-shared` plugins and Go archives linked into a C or Rust shell alike — and loads them with `RTLD_NODELETE` on macOS. Plugin shutdown still drains calls, unregisters capabilities and releases host callback resources. The library's code and embedded Go runtime remain mapped until Core exits, matching the lifetime flag emitted by Go's ELF linker on Linux. Unmapping a Go runtime while its threads remain alive can hang or crash the host after shutdown. Do not strip Go build information from plugin binaries; binaries the host cannot classify fall back to plain unload behavior.

Ordinary C/Rust libraries keep the existing unload behavior. Restart Core after replacing a Go plugin binary on macOS; loading the same path again may reuse the resident image, and its mapped memory is reclaimed only when the process exits.

## Host Auth Files Callback

`host-callback-auth-files` declares the Management API capability and exposes a browser resource named `Host Auth Files`. The resource demonstrates `host.auth.list`, `host.auth.get` (physical JSON file), `host.auth.get_runtime`, and `host.auth.save`.

```yaml
plugins:
  configs:
    host-callback-auth-files:
      enabled: true
      priority: 1
      permissions:
        auth-list: true
        auth-read: true
        auth-write: true
```

See `host-callback-auth-files/README.md` for URL examples.

## Host Model Callback

`host-model-callback` declares the Management API capability and exposes a browser resource named `Host Model Callback`. The resource calls `host.model.execute` for non-streaming requests and `host.model.execute_stream` plus `host.model.stream_read` for streaming requests. It demonstrates explicit stream close with `host.model.stream_close` and an `implicit_close=true` option for RPC-scope host cleanup.

When the resource forwards its `host_callback_id`, CPA identifies the plugin that initiated the host model callback and skips that same plugin's interceptors for the nested execution. This makes host model callbacks non-recursive for the caller while allowing other plugins to intercept the nested request.

```yaml
plugins:
  configs:
    host-model-callback:
      enabled: true
      priority: 1
      permissions:
        model-execute: true
```

The default example model is `gpt-5.5`, but the request succeeds only when the current CPA model and auth configuration can route that model.

## Host HTTP Callback Cancellation

Shared-library plugins can make `host.http.do` and `host.http.do_stream` cancelable before a response or `stream_id` is returned:

1. Call `host.http.operation_open` with the same live `host_callback_id` that the HTTP request will use, if any. The callback ID must belong to the calling plugin. The response contains a host-generated `operation_id` scoped to that plugin.
2. Include that `operation_id` at the top level of the `host.http.do` or `host.http.do_stream` request, and forward the same `host_callback_id` used when opening the operation.
3. Call `host.http.cancel` with the same `operation_id` to cancel the in-flight request. For an opened stream, cancellation also closes its host-side stream entry; `host.http.stream_close` remains supported.

Each operation ID can be claimed by one HTTP callback. HTTP stream IDs are also scoped to the owning plugin. Cancel an opened operation if it will not be used, and close streams when finished. This API provides explicit cancellation, not a host-managed per-call timeout; a plugin that wants a deadline must arrange its own cancellation call.

## Scheduler

`scheduler` declares the scheduler capability. It can select a configured auth ID from the candidate list, delegate to the built-in `fill-first` or `round-robin` scheduler, or reject picks when `deny` is `true`.

```yaml
plugins:
  configs:
    scheduler:
      enabled: true
      priority: 1
      auth_id: ""
      delegate: ""
      deny: false
```

`auth_id` selects a matching candidate when `delegate` is empty. `delegate` accepts `""`, `fill-first`, or `round-robin`; other non-empty values leave the pick unhandled. `deny` returns a scheduler error.

## Native Responses SSE

When an executor streams `openai-response` over HTTP, preserve every SSE line ending and the blank line after each event. The host reads successive `ExecutorStreamChunk.Payload` values as a byte stream. You can split a field across callbacks or send several events in one callback.

```go
chunks := []pluginapi.ExecutorStreamChunk{
    {Payload: []byte("event: response.completed\n")},
    {Payload: []byte("da")},
    {Payload: []byte("ta: {\"type\":\"response.completed\",\"response\":{\"id\":\"resp_1\",\"status\":\"completed\",\"output\":[]}}\n\n")},
}
```

If your plugin previously sent one field per callback without line endings, add LF, CRLF or CR after each field and an empty line after the final field. Without the separator, the next field becomes part of the previous value. The client may miss the completion and the host may miss its usage. Send the terminating blank line as soon as the event is ready so the client can finish while the producer is still open.

## Plugin Executor Error Handling and HTTP Status

When a plugin executor encounters an upstream failure (such as `401 Unauthorized` for invalid credentials, `403 Forbidden` for model permission/quota limits, or `429 Too Many Requests` for rate limits), it should report the HTTP status code in the error envelope:

- In the ABI 1 JSON RPC error envelope, set the `http_status` field inside the `error` object (`pluginabi.Error.HTTPStatus`).
- If `http_status` is omitted or `0`, CPA defaults to returning HTTP `500 Internal Server Error` (`server_error` / `internal_server_error`), which clients typically treat as a temporary gateway outage and retry with backoff.
- When `http_status` is set, CPA maps the status into client-visible error responses:
  - `401` -> HTTP 401 with `type: "authentication_error"`, `code: "invalid_api_key"`
  - `403` -> HTTP 403 with `type: "permission_error"`, `code: "insufficient_quota"`
  - `429` -> HTTP 429 with `type: "rate_limit_error"`, `code: "rate_limit_exceeded"`
  - `404` -> HTTP 404 with `type: "invalid_request_error"`, `code: "model_not_found"`
  - `>=500` -> HTTP 5xx with `type: "server_error"`, `code: "internal_server_error"`
- **Important**: Both non-streaming (`executor.execute`) and streaming (`executor.execute_stream`) call sites must include `http_status` so failures are classified consistently.
- Because ABI 1 plugins communicate across the C ABI via serialized JSON buffers, the status code must be encoded in the serialized JSON envelope (e.g. using `pluginabi.NewErrorEnvelope` or a custom envelope struct with an `http_status` field). Returning an unmarshaled Go error does not traverse the C ABI boundary.

If non-streaming `executor.execute` fails after observing upstream usage (for example, a truncated stream), it can return `error.partial_usage` alongside the original error, e.g. `{"input_tokens":10,"output_tokens":2,"total_tokens":12}`. Send only observed nonnegative integer counts. Optional `cache_read_tokens` and `cache_creation_tokens` are included in input; `reasoning_tokens` are included in output. Omit unknown counts; an observed `0` is meaningful. Supporting hosts attach the counts to the one selected-credential failure record. Invalid counts do not change the error; older hosts ignore this field. Streaming executors continue reporting usage in stream frames only. After client cancellation, the host can settle a late RPC error within its cancellation window.

Go plugins can import `github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginabi` and use `pluginabi.NewErrorEnvelope(code, message, httpStatus)`:

```go
// Recommended: construct an error envelope directly using sdk/pluginabi
rawEnvelope, errMarshal := pluginabi.NewErrorEnvelope("insufficient_quota", "plan limit reached", http.StatusForbidden)
```

Alternatively, plugins defining a custom envelope struct can declare an `HTTPStatus` field (`json:"http_status,omitempty"`):

```go
type envelopeError struct {
	Code       string `json:"code"`
	Message    string `json:"message"`
	HTTPStatus int    `json:"http_status,omitempty"`
}

func errorEnvelope(code, message string, httpStatus ...int) []byte {
	status := 0
	if len(httpStatus) > 0 {
		status = httpStatus[0]
	}
	raw, _ := json.Marshal(envelope{
		OK: false,
		Error: &envelopeError{
			Code:       code,
			Message:    message,
			HTTPStatus: status,
		},
	})
	return raw
}
```

## Build All Examples

```bash
make -C examples/plugin list
make -C examples/plugin build
```

Artifacts are written to `examples/plugin/bin`.

When building prebuilt `c-shared` plugin release artifacts on CI runners for distribution across diverse machines, pin the baseline CPU instruction set so compiler-emitted instructions (such as AVX/AVX2/AVX-512 on modern `ubuntu-latest` runners) do not trigger `SIGILL` on older CPUs or virtualized hosts:

- `amd64`: `GOAMD64=v1 CGO_CFLAGS="-march=x86-64"`
- `arm64`: `GOARM64=v8.0 CGO_CFLAGS="-march=armv8-a"`

## Notes

`protocol-format` uses a minimal executor because format declarations belong to executor capabilities.

`host-callback` uses a minimal plugin resource because host callbacks are invoked from plugin methods and are not standalone capabilities.

Menu resources returned by `management.register` through the `resources` field are exposed by CPA under `/v0/resource/plugins/<pluginID>/...`. Authenticated plugin Management API routes remain under `/v0/management/...`.
