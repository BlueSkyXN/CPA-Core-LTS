# Coding Plan native Go plugin

`zcode-coding-plan` v0.6.4 is a multi-account provider plugin maintained in this CPA-Core-LTS repository. It is a C-shared dynamic library, not a built-in provider or a Node worker. Product rules and ownership are in [SPEC.md](SPEC.md).

The plugin supports direct Anthropic Messages with Core's Responses HTTP JSON/SSE adapter and same-connection WebSocket continuation. The matching Core source also provides Chat Completions JSON/SSE conversion; updating the plugin alone on an older Core does not add that adapter. It does not execute tools, maintain another chat history, discover accounts, scan official application directories, query quota or implement interactive login. Use only credentials and client identity you are authorized to use. Local synthetic acceptance is not proof of upstream acceptance, pricing or production logging safety.

## Build and test

Go 1.26+, CGO and a C compiler are required. From the repository root:

```sh
# Node is used only for the optional cross-language synthetic crypto test.
CP_NODE="$(command -v node)" go -C examples/plugin/zcode-coding-plan/go test -race -count=1 ./...
go -C examples/plugin/zcode-coding-plan/go vet ./...
sh examples/plugin/zcode-coding-plan/test-cpa.sh

# macOS output; use .so on Linux or .dll with an appropriate Windows CGO toolchain.
mkdir -p examples/plugin/bin
go -C examples/plugin/zcode-coding-plan/go build -trimpath -buildmode=c-shared \
  -o ../../bin/zcode-coding-plan.dylib .
```

CI provides Node 24.14.0 for the crypto reference. Without `CP_NODE`, only that optional parity test is skipped; the library build and runtime never start Node. `test-cpa.sh` builds a temporary library and tests the current Core checkout by default; `CPA_SOURCE` may explicitly select another checkout. It uses synthetic credentials, an in-memory upstream transport and a loopback WebSocket listener. Module resolution can use the network; setting `GOPROXY=off GOSUMDB=off` works when dependencies are already cached. It never calls real model or quota endpoints.

The root `go test ./...` does not enter nested modules. The existing `provider-connectors` PR job explicitly runs this plugin's unit/race/vet and dynamic integration tests. `make -C examples/plugin build` also includes the Go library; when installing its `zcode-coding-plan-go.*` output, rename it to `zcode-coding-plan.*` to keep the configured plugin ID stable. Compiled artifacts are not tracked.

## Full provider image and installable packages

The existing full provider distribution now builds Coding Plan together with CodeBuddy, Copilot and Qoder from the same Core commit for Linux amd64/arm64. It retains the `pat-provider-delivery` workflow and `-pat-providers` image tags; the standard Core image is unchanged. See [the full-image guide](../PAT_DOCKER.md) in the repository.

The full image includes `/opt/cpa-pat-plugins/zcode-coding-plan.so` and a placeholder-only `auth.example.json` under `/opt/cpa-plugin-examples/zcode-coding-plan/`. No extra credential mounts, private configuration directories or environment variables are required: the account is one self-contained auth file (see below). The normal Core configuration and auth-directory persistence remain required.

Each architecture exports `zcode-coding-plan_<version>_linux_<arch>.zip`, containing the stable library name, README, SPEC, LICENSE and example JSON files. The shared provider checksum/manifest records the Core commit, plugin version and platform, plus the per-plugin `direct_anthropic` transport. The examples leave the logging acknowledgement disabled and contain no personal values.

PR builds export CI artifacts and run an egress-blocked four-plugin image smoke; they do not publish releases or images. Manual publication still requires an existing Core release tag and explicit `publish=true`, and does not move the standard latest image tag. Source availability or successful packaging must not be described as a released/downloadable artifact until publication actually completes.

## Host requirements

C ABI 1 / schema 6 plus all five host features are required:

- `anthropic-plugin-responses-v1`
- `plugin-model-compat-v1`
- `http-disable-redirects-v1`
- `sensitive-endpoints-v1`
- `plugin-management-v1`

Missing capability declarations reject registration/reconfiguration before secrets or network use. Use the companion [Panel management feature](https://github.com/BlueSkyXN/CPA-Panel-LTS/pull/95) for generic configuration and readiness controls. No auth-list, auth-read, auth-write or model-execute permissions are needed.

## Accounts: one self-contained file per account

The only account form is one JSON file with inline credentials, exactly like the Qoder/CodeBuddy PAT files:

```json
{"type":"zcode-coding-plan","label":"Coding Plan","api_key":"<your key>","device_id":"<device id>","request_retry":0}
```

- Panel's add-account form requires plugin 0.4.0 or newer and accepts a manually entered, complete `ID.SECRET` API key. You may enter an existing client `deviceMid` as `device_id`; an explicit value wins. When the form's device ID field is blank, Panel preserves the saved ID while editing or generates and saves one UUID v4 for a new account. Manual entry does not require an official client installation; importing an existing ID is optional and neither path guarantees upstream acceptance or billing discounts.
- A JSON file uploaded directly or placed in the auth directory must already contain both a complete `api_key` and a non-empty `device_id`. Replace both placeholders in `auth.example.json` before use; Core and the plugin do not fill a missing device ID. The plugin reuses the saved ID and never generates a per-request replacement.
- Panel saves `request_retry: 0` on both creation and editing. Legacy `config_file` auth references and removed private/prompt management fields are rejected. When saving inline credentials, Panel removes the obsolete account reference while preserving shared account settings; administrators must remove obsolete plugin config fields separately.
- Credentials load only while `host_logging_disabled` is explicitly true in **Panel → Plugins → Edit config**. Setting it true does not disable any logger; it acknowledges that CPA raw request and error-body logs are off. A successful reconfiguration to false or inherit discards cached credentials/signing state, blocks new execution and reports not-ready. Reconfirming allows the selected account to load again.
- The default models are `glm-5.3`, `glm-5.3-flash`, and `glm-5.4`. The plugin uses a 1,000,000-token context limit, a 128,000-token output ceiling, and low/high/max thinking levels. The default upstream is `bigmodel` (`https://open.bigmodel.cn/api/anthropic/v1/messages`). Set `upstream: zai` to use `api.z.ai`. Each account defaults to 10 in-flight requests. The plugin forwards caller system prompts as supplied.
- Core's Responses and Chat Completions adapters default omitted output budgets to 64,000 tokens, capped by the selected model's output ceiling. Set `max_output_tokens` (Responses) or `max_tokens` / `max_completion_tokens` (Chat) to request another budget. Native Messages requires a positive `max_tokens`. Changing `model_limits.output` changes the ceiling; it does not raise the default request budget.
- In Panel, `models` replaces the default allowlist and `model_limits` overrides limits for an exact model ID. Clear `models` to use the current defaults.

Upload each account through the Panel Auth Files page or place its file in your configured auth directory. From 0.5.0, one plugin instance supports multiple accounts. Ownership follows Core's stable `AuthID`, not the API key: credentials, signers, in-flight counts and retirement state are isolated even when two files contain the same key. Core continues to own account selection, weights, cooldowns and usage attribution; duplicating a key does not multiply upstream quota. Existing inline auth files need no migration.

Updating an account's key or device ID replaces only its signer once that account's requests finish; an overlapping update returns busy and can be retried without blocking other accounts. Removing an account cancels only its executions and drops its credential/signing cache after cleanup. The same AuthID can be re-added after cleanup; another account can load while cleanup is still running. Ordinary conversation closure does not remove account state. Disabling an account follows Core's existing scheduling semantics rather than acting as an immediate cancellation of its active requests.

The `upstream`, base `models`, `model_limits` and logging acknowledgement remain plugin-wide: this does not mix bigmodel and zai accounts in one instance. Diagnostic readiness and model discovery do not consume execution slots or call upstream. Admission readiness can skip an already-full account through Core's existing credential selection; the execution-side check enforces the per-account limit atomically. No local request is queued or replayed by the plugin.

Add `glm-5.3-flashx` explicitly to the global `models` list or to an account's `exmodel` array, for example `"exmodel":["glm-5.3-flashx"]`. Missing, null or empty `exmodel` arrays add nothing. The plugin trims, validates and deduplicates the IDs, then combines the base catalog with that account's `exmodel` for discovery and execution. Core applies per-account `excluded_models`, aliases and prefixes. Upstream access depends on the selected account's entitlement.

`glm-5.3-flashx` reuses the `glm-5.3-flash` template for limits, thinking, images and native-search declarations. Template lookup ignores letter case. The allowlist and `model_limits` keys match the registered ID exactly. The selected model ID is preserved in the upstream request and usage attribution. Use the lowercase IDs shown in the default catalog. Custom IDs use the explicit settings for that ID and advertise text input.

Changing only `exmodel` replaces that account's configuration snapshot without replacing its signer or cancelling active requests. New admissions use the updated directory; stale snapshots are rejected. Global reconfiguration retains each account's extra-model list. The companion Panel provides an account-level extra-model editor for plugin 0.6.0 or later, preserves credentials when those edit fields are blank, and preserves stored lists when connected to an older plugin.

Panel **Plugins → Edit config** exposes the four public fields (host_logging_disabled, upstream, models, model_limits). Boolean fields distinguish inherit, true and false; choosing inherit removes that override. **Manage accounts** opens the existing account page. **Check readiness** loads available accounts but does not automatically probe; select an account and click the diagnostic button. Provider-only results cannot claim auth readiness. Local readiness does not verify remote acceptance or billing.

Configuration saved means the existing PATCH persisted its fields, not that asynchronous runtime reconfiguration succeeded. Check registration/effective status and explicit readiness separately. While the plugin is accepting work, reapplying the same parsed management settings is a no-op: it preserves account snapshots, signers and active requests, including when Core reloads unrelated routing or provider settings. Changing any of the four plugin settings still requires active requests to finish; a busy rejection preserves only the plugin's old memory snapshot and does not guarantee that Core retains registration. A stopped plugin still runs initialization when the same settings are reapplied. Core's existing reload behavior is unchanged.

### Get credentials from local ZCode on macOS

If you already use ZCode on your Mac, you can read the saved Coding Plan API key and device ID from its default `~/.zcode/v2/` data directory. These commands use only macOS tools (`plutil`, `tee`, `pbcopy`); no Python, jq or additional installation is needed. Run them in **your Mac terminal**, not on the Core server or inside its container.

**API key (China / bigmodel):**

```sh
(v=$(plutil -extract provider.builtin:bigmodel-coding-plan.options.apiKey raw -expect string "$HOME/.zcode/v2/config.json") && [ -n "$v" ] && [ "${v#enc:}" = "$v" ] && printf '%s\n' "$v" | tee /dev/tty | pbcopy)
```

For an international z.ai account, replace `builtin:bigmodel-coding-plan` with `builtin:zai-coding-plan`. Match the account to the plugin's `upstream` (`bigmodel` or `zai`); choosing a command does not change the server's upstream.

**Device ID:**

```sh
(v=$(plutil -extract deviceMid raw -expect string "$HOME/.zcode/v2/telemetry-state.json") && [ -n "$v" ] && [ "${v#enc:}" = "$v" ] && printf '%s\n' "$v" | tee /dev/tty | pbcopy)
```

Run the API key command and paste the result into its form field before running the device ID command, which replaces the clipboard. **Successful commands display the full value in the terminal and copy it to the clipboard. Do not record your screen, share screenshots or use a shared terminal.** They do not change ZCode's files or upload credentials.

A missing file/key, a non-string or empty value, or an `enc:` encrypted value stops the command before display/copy. The empty/encrypted checks stop silently; a failed extraction may show a local error. Do not paste error output as an API key. Check the client data directory, region and saved account; clients using another directory or storage format may not expose these fields. This reads an already-saved key, not an OAuth token or encrypted credential, and does not decrypt anything. Extraction and local readiness do not establish key validity, subscription entitlement or upstream acceptance.

The companion Panel's Coding Plan account form provides a **Get credentials from local ZCode (macOS)** help section with separate **Copy command** buttons. It opens by default when the browser appears to run on macOS and remains manually expandable on other devices. Browser detection does not describe the Core host OS. Panel only copies command text; it does not read local files, run commands or read credentials from the clipboard automatically.

## Supported request shape

Caller system prompts are preserved. Template files, prompt modes and per-request prompt selection were removed. `x_coding_plan` is rejected and `X-Coding-Plan-Prompt` no longer selects a policy. Controls stripped from the effective Core payload are never restored from `OriginalRequest`.

The built-in GLM templates emit `low`, `high` and `max` effort. Input compatibility maps `xhigh` to `max` and `medium`/`med` to `high`; `low`/`high`/`max` remain unchanged. Normalize aliases before checking field conflicts, including OriginalRequest diagnostics. Native Messages may supply `reasoning_effort` or `output_config.effort`; Responses supplies `reasoning.effort`, and Chat Completions supplies `reasoning_effort`, which Core translates before plugin execution. Responses and Chat use the selected account/model capabilities, not another provider's same-name model. The plugin normalizes the effective control to `reasoning_effort` plus `thinking.type=enabled`, without inventing token budgets. Conflicting fields, unsupported levels, manual budgets and disabled thinking are rejected. Omitting controls preserves the upstream default. Optional custom model IDs do not inherit unverified built-in thinking/image capabilities.

### Native Messages and Claude Code compaction

Native `/v1/messages` requests stay in Anthropic format. The plugin accepts `user`, `assistant` and `system` roles and preserves message order, system text blocks, `clear_at`, per-message `output_config`, and `tool_addition`/`tool_removal` blocks. It does not move system messages into the top-level prompt, turn them into user messages, or flatten tool changes. Empty-content effort messages are preserved. Inline tool definitions use the same validation as top-level tools, including rejection of unsupported provider-native tools. Placement, tool-reference resolution and model-specific extension support are decided by the upstream; existing size, cache and tool-result pairing checks still apply.

The fixed zcode identity and default `mid-conversation-system-2026-04-07` beta remain unchanged. Caller-requested values from this list are merged into the model request's `Anthropic-Beta` header, without duplication:

- `mid-conversation-system-2026-04-07`
- `mid-conversation-system-clear-at-2026-08-21`
- `mid-conversation-output-config-2026-07-01`
- `per-turn-control-2026-07-01`
- `mid-conversation-tool-changes-2026-07-01`
- `inline-tools-2026-09-15`

Other caller headers and beta values do not replace provider credentials or identity. These headers are forwarded only when requested, not synthesized from message content. Per-message controls are not folded into the existing top-level GLM thinking normalization. The plugin still performs its existing metadata and top-level control handling, so passthrough means preserving JSON message semantics, not byte-identical request bodies.

This removes the plugin-local `Unsupported message role` failure for system messages used in Claude Code history and compaction requests. It does not add Anthropic server-side compaction or prove that BigModel/Z.AI accepts every extension. The dynamic-library tests verify native JSON/SSE dispatch, unchanged history, zcode signing and single usage attribution using a synthetic upstream; real `/compact`, extension semantics and billing entitlement require separate deployment acceptance. `unknown provider for model glm5-3` is a separate routing error: use a registered model ID such as `glm-5.3`, unless an explicit alias was configured.

### Reasoning display compatibility

With the matching Core source, `reasoning.summary: "auto"` in Responses (including summary-only requests) is translated to `thinking.display: "summarized"`. Built-in GLM models accept effective `thinking.display: "summarized"` and `"updates"` locally and omit `display` from the upstream request. Chat's non-`none` effort retains Core's existing implicit request for visible reasoning. Native Messages may send `thinking: {"type":"enabled","display":"summarized"}` or `thinking: {"type":"adaptive","display":"updates"}`. Effort, enabled thinking and boolean `clear_thinking` are preserved.

Public thinking text returned by the provider stays separate from the final answer:

| Client protocol | JSON | SSE |
|---|---|---|
| Responses | reasoning item `summary[].text` (`summary_text`) | `response.reasoning_summary_text.delta` and matching part/done events |
| Chat Completions | `choices[].message.reasoning_content` | `choices[].delta.reasoning_content` |
| Messages | `content[]` thinking blocks | thinking blocks / `thinking_delta` |

The text is not compressed or regenerated. `concise`/`detailed` currently select the same summary-compatible display channel; they do not guarantee a particular summary length. No second model call or raw/summary duplication is introduced. Only provider-public text is displayed; signatures and redacted/encrypted payloads are not decrypted or rendered as reasoning. Responses/Messages retain their existing opaque replay handling; Chat `reasoning_content` is a text compatibility extension, not a lossless carrier for Anthropic signatures.

Effective `thinking.display: "omitted"` is still rejected before upstream dispatch, as are invalid display values/types. Responses `summary: "none"` or `null` is not equivalent to leaving the field out: Core converts it to `omitted` when thinking is active. Without an active target thinking mode, the shared converter may not carry that hide intent; this change does not provide reliable server-side hiding. Do not use these fields as a privacy guarantee. Controls removed by Core normalizers are never restored from `OriginalRequest`.

Current Codex and ZCode clients can consume the summary compatibility channel without raw-only output. The offline dynamic-library suite covers all three protocol adapters; actual client UI rendering and live upstream acceptance remain separate checks. Installing this source does not edit client settings, publish packages or update a deployment; xAI/Grok's existing normalization remains unchanged.

The field names and mandatory thinking behavior follow the official [GLM-5.3 model guide](https://docs.bigmodel.cn/cn/guide/models/text/glm-5.3.md) and [migration guide](https://docs.bigmodel.cn/cn/guide/start/migrate-to-glm-new.md). These guides demonstrate Chat Completions fields; the plugin's normalization over its Anthropic-compatible endpoint is covered by synthetic wire assertions, not a claim of live upstream acceptance. Real account/provider acceptance remains a deployment check.

`glm-5.3-flash`, `glm-5.3-flashx`, and `glm-5.4` receive image blocks directly. The plugin accepts Anthropic image blocks and images translated from Responses or Chat Completions. Supported sources are base64 JPEG, PNG, GIF and WebP, and HTTP(S) image URLs without embedded credentials. The plugin validates and forwards the source for upstream processing.

For `glm-5.3`, `gateway_vision` enables image input through Coding Plan's server-side vision service. The plugin adds the `image_analysis` declaration to `glm-5.3` requests containing images. Set `gateway_vision: false` to make `glm-5.3` text-only. Outside the gateway vision route, the plugin removes legacy `type: image_analysis` declarations, references to those deleted definitions, and tool choices that they leave without a target. Ordinary functions named `image_analysis` and their references remain available.

### Client tools and native WebSearch

Client-executed function/custom tools remain supported across Responses, Chat and Messages. Core translates OpenAI function/custom definitions into Anthropic `name` plus `input_schema`; MCP search and coding tools use this same path. A client-executed function named `web_search` is valid. The plugin does not execute any tool itself.

Provider-native web search (`web_search_20250305` / `web_search_20260209`) is supported and executed upstream: GLM Coding Plan answers through `web_search_prime` server blocks plus assistant-side bare `tool_result` hits (the hit payload alternates between a Python-repr carrier form `[{'text': [...]}]` and a double-quoted JSON form `[[{...}]]`; Core accepts both), which Core folds into a single Responses `web_search_call`. Other provider-native tool types remain unsupported. Supplying an `input_schema` does not turn a server tool into a client tool. Native definitions fail before signing/model dispatch, with a specific WebSearch diagnostic; malformed client definitions identify their `tools[index]` field without echoing caller-provided names or schemas. Search history round-trips through Core's server-tool pair translation; `web_fetch` history is still rejected explicitly.

From 0.6.2, the plugin and matching Core preserve provider-executed `webReader` output through Responses. Core maps its `server_tool_use` and assistant-side `tool_result` to `web_search_call` with `action.type: "open_page"` and the requested URL. The existing `results` field retains the original result block, including the JSON string containing each page's `url`, `content`, and additional fields. On a BigModel replay route, Core restores the reader call and result, and this plugin accepts that paired assistant history. Update Core and the Coding Plan plugin together to support both the first response and the next request. This response compatibility does not add new client tool declarations; native `web_fetch_*` declarations retain the input validation above.

The matching Core preserves optional plugin `ModelInfo.NativeCapabilities.WebSearch` metadata. Coding Plan declares it `true` for `glm-5.3`, `glm-5.3-flash`, and `glm-5.3-flashx`. The first two were verified on 2026-10-01. Flashx inherits the Flash declaration. The declaration for `glm-5.4` and custom IDs is left unknown. CPA-aware `/v1/models?client_version=cpa` consumers receive `cpa_capabilities.web_search=true` for models with a positive declaration. Other clients use their own capability settings.

Coding Plan additionally declares `ModelInfo.NativeCapabilities.WebSearchReplay = "bigmodel"` on the same model IDs. Core's Responses translator uses that field to replay refer-tagged BigModel results verbatim. Native Anthropic routes use Anthropic's `encrypted_content` replay format.

When a Responses request continues on `glm-5.4`, Core includes readable BigModel search hits and page contents from the request as assistant text. This fallback requires the results to be present in the effective request. Search result caching is scoped by model, account, caller and session.

For ZCode, set only this model property, preserving ordinary tool support and the rest of the model configuration:

```json
{"properties":{"supportsNativeWebSearch":false}}
```

Merge it into the relevant provider/model rule in the active `provider_config.json`, under `config.modelConfigRules.manualProviderModelRules[].config` for a manually configured model. The current client keeps that file under its selected data base directory's `.zcode/v2/`; it is not the older `config.json`. Do not create a second automatic and manual rule for the same provider/model. This disables only the built-in WebSearch exposed for that model. ZCode's built-in WebSearch makes a second provider-native model request; it is not an independent client-side search service and has no automatic external-search fallback. Use a separately configured client-executed function/MCP search tool when needed. After changing capabilities, start a new conversation if the old history contains server-tool blocks. Do not disable all tools, fabricate schemas, or silently remove tools to force a successful response.

Strict output schemas, priority tier, HTTP store/background, files, server tools and unsupported cache shapes fail explicitly. HTTP multi-turn requests must carry full input; a response ID alone does not restore HTTP history. WS input remains an array, and an explicit previous response ID must match the connection's latest response. The offline suite loads the actual C-shared library into the current Core and covers three-protocol JSON/SSE client tools plus native-tool pre-dispatch rejection. It uses synthetic credentials and an in-memory upstream transport, not a real search service or client UI.

## Upstream error diagnostics

From 0.6.1, HTTP rejection bodies and SSE error events retain bounded business codes separately from the existing HTTP status and error classification. With the matching Core, usage `failure_reason` records a provider-scoped value such as `bigmodel_1301` or `zai_1301`. Panel can display `1301 · Content safety block`; older Panels display the raw reason. Older Core versions ignore the optional diagnostic field and keep their existing usage classification.

Code 1301 reports a content safety check on input or generated content. It does not identify the specific category or establish an account restriction. Unknown numeric codes remain available without an inferred explanation. Raw upstream messages, user content and signing material are not copied into these diagnostics; known codes use fixed descriptions.

A warning in the existing application log includes the request ID, failure phase, original HTTP status, mapped status and safe reason. This works with `request-log: false`: `logging-to-file` selects `main.log` or stdout. For example, `upstream_http=200 status=502 phase=sse_error` means an error event arrived after a successful HTTP handshake. Error-body reads are limited to 16 KiB and two seconds after an HTTP rejection; successful streams have no added timeout. Retry, cooldown and account selection policies are unchanged.

## Safety and validation boundary

- Handshake and model requests both disable redirects; 307/308 cannot replay credentials or bodies elsewhere.
- SensitiveEndpoints protects the handshake credential exchange, not arbitrary model bodies, device fields or dynamic signature headers. Production logging still needs a separate audit.
- Cancellation closes owned handshake/model response handles. Normal message_stop finishes without waiting for EOF or counting a second terminal event.
- A plugin execution dispatches at most one model request. Disable unsuitable caller/Core retries and fallbacks separately; this is not an end-to-end exactly-once guarantee.
- Core unload drains active RPCs and does not force-cancel them. Stop traffic and cancel/finish requests before unload/restart. Tests isolate each C-shared scenario in a child process; they do not prove arbitrary hot replacement safety.

On macOS, the matching Core keeps Go dynamic libraries mapped after logical unload so their embedded runtime threads cannot execute unmapped code. Host callbacks and plugin registration are still released. Restart Core when replacing a plugin binary to load a fresh image and reclaim resident library memory; see [native library lifetime](../README.md#native-library-lifetime-on-macos).

Local validation covers macOS arm64 Go 1.27.2/1.26.5 dynamic JSON/SSE/WS and management flows at default concurrency, plus unit/race/vet and synthetic crypto parity. The PR workflow also runs the dynamic suite on Linux and macOS, including a macOS Go-versus-C library mapping regression. Linux results require the current PR run; Windows dynamic runtime and live provider acceptance are separate checks.
