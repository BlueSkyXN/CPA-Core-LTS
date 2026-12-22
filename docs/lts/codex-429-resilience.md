# Codex 429 resilience

This document defines the CPA-Core-LTS contract for Codex quota/capacity
fallback. It is intentionally separate from `codex.abnormal-reasoning-retry`:
the abnormal-reasoning guard handles suspicious successful responses, while
this feature handles a precisely classified upstream failure before a response
is delivered.

## Model fallback

`codex.model-fallback` is disabled by default. When enabled, Core first exhausts
the normal same-model credential selection and retry path. Only then may it try
the configured target models in order.

Supported triggers are:

- `usage-limit`: Codex `error.type=usage_limit_reached`, including its reset
  timing when present.
- `capacity`: the Codex model-capacity response that asks the client to try a
  different model.

Transient `rate_limit_error` / `rate_limit_exceeded` responses are not model
fallback signals. A bare HTTP 429 without one of the typed Codex classifications
does not activate this feature.

Example:

```yaml
codex:
  model-fallback:
    enabled: true
    triggers: [usage-limit, capacity]
    reasoning-continuity: same-model-only
    mappings:
      - from: gpt-5.6-sol
        to: [gpt-5.6-terra, gpt-5.5]
    global-targets: [gpt-5.4]
```

The source mapping is exact and case-insensitive after trimming. Target order is
significant. Duplicate and source-equivalent targets are removed in memory.
Existing config files are not rewritten to add defaults.

`global-targets` is a final, shared target list for source models whose normal
mapping did not deliver a response. It is deliberately stricter than
`mappings`: Core appends it only when a typed Codex
`error.type=usage_limit_reached` has produced a currently active, formal quota
cooldown for every eligible source credential. A pending recovery probe,
an ordinary or untyped HTTP 429, `rate_limit_error`, and
`rate_limit_exceeded` never activate the global targets. This keeps the global
fallback tied to confirmed exhaustion rather than to the HTTP status alone.
The typed cooldown provenance is retained internally on `ModelState`; when
`save-cooldown-status` is enabled it is persisted as the additive
`model_fallback_reason` field in the `.cds` record. Older records without that
field fail closed for global fallback until a new typed failure is observed.
Home control-plane dispatch uses a separate credential candidate inventory, so
`global-targets` also fail closed while Home mode is enabled rather than using
unrelated local auth cooldown state as proof about remote candidates.

The pool is scoped to the caller's resource permissions and the original request's selection rules. A disabled credential, a terminal authentication failure, an expired token with no renewal path or a separate account-wide quota hold cannot prove exhaustion and does not keep an otherwise exhausted pool open. At least one eligible source must have a confirmed ordinary usage cooldown. Temporary failures and pending renewal alone do not qualify. These rules also apply to Luna Reserve.

Mapped targets keep their existing precedence. Zero-dispatch mapped targets and
mapped targets that return another typed fallback signal allow selection to
continue into `global-targets`; a real dispatched request-invalid, auth,
transient, or other unclassified target error still stops the chain. Global
targets remain inside the Codex provider boundary and must be registered under
`codex`; the word "global" means shared by all Codex source mappings, not an
implicit cross-provider route.

The fallback path is limited to standard Codex response execution. It does not
apply to compact, image, or video requests. Streaming fallback is only possible
while the upstream failure is still in the bootstrap/pre-delivery phase; once a
stream has been returned and client-visible payload can be emitted, Core does
not replace it with a different model.

## Quota recovery and in-flight requests

A typed `usage_limit_reached` immediately enters normal cooldown processing. A prior success on the same conversation, Goal or execution session gives no exemption for the next request. A stream that has already been dispatched keeps its context and can finish if the provider permits it. A terminal limit after partial output is delivered to the client.

`upstream.codex.rate-limit-continuity` is optional and off by default. With session affinity and a stable session ID, Core fences stale results and admits one recovery request per credential and model after the cooldown expires. A successful probe restores normal routing. Another typed limit renews the cooldown. After a canceled or inconclusive probe, `observation-window-seconds` controls when to try again. The internal `FreshBlocked` phase now covers this recovery period. Closing a session or replacing a credential invalidates its attempts. The probe state is process-local.

Existing `established-success-threshold` and `established-session-ttl-seconds` keys still round-trip through configuration. They have no effect on admission or cooldown. No migration or restart is required to remove them. The underlying cooldown policy, including explicit cooling overrides, remains in force.

## Luna Reserve

The following v8 example enables explicit `gpt-reserve` requests and automatic fallback. Both switches default to false. Use only `enabled: true` for manual selection.

```yaml
upstream:
  codex:
    rate-limit-continuity:
      enabled: true
      observation-window-seconds: 30
    luna-reserve:
      enabled: true
      auto-fallback: true
```

- Only local personal Plus or Pro ChatGPT OAuth credentials with an account ID and an access token are candidates. Home dispatch, API keys, SIWC and custom upstream URLs are excluded. A catalog entry is only a route candidate. It cannot establish current availability.
- The explicit route sends `gpt-reserve` as the upstream model. `normal_model_slug` never changes the request. No client catalog override or desktop banner is required for automatic fallback.
- Automatic selection requires both switches and an active, typed ordinary quota cooldown on every eligible source credential. It runs after same-model retries, configured mappings and `global-targets`. It can run independently of `model-fallback.enabled`. Generic targets cannot opt into Reserve. Stateful reasoning, session pinning, retry budgets, flow control, resource policies and the pre-delivery boundary still apply.
- Before inference, Core checks the selected account with a bounded `GET https://chatgpt.com/backend-api/wham/usage` and `x-openai-codex-luna-reserve: 1`. It requires a matching account, a consistent user identity, an eligible plan, blocked ordinary usage, a `luna_reserve` offer and one available `gpt-reserve` bucket for `base_model_inference`. A failed or inconclusive check skips the candidate without generating an inference usage event. The probe never follows redirects.
- Concurrent requests share the check for one credential. Positive decisions expire within 30 seconds or at the earliest reset across the four ordinary and Reserve windows. A positive `reset_at` takes precedence. If absent or zero, `reset_after_seconds` is relative to receipt of the response, rounded to milliseconds. Zero seconds means expired. Negative or invalid times do not authorize dispatch. Negative decisions last at most five seconds. A configuration reload, changed credential or typed quota failure invalidates the cached result. Only the decision is cached. There is no background polling.
- A shared ordinary usage limit cools the registered ordinary models on that credential. With model-level cooling, the reporting model alone cools. A Reserve usage limit cools Reserve independently. Account-wide billing, subscription sharing and authentication errors retain their original scope.
- An automatic fallback records the original model in `alias`, the dispatched model as `gpt-reserve` and the provider-reported name in `upstream_model` when supplied. On the next request, Core tries the original model again. Disable `auto-fallback` to retain manual selection or disable `enabled` to turn off both paths.

### Troubleshooting a skipped Reserve candidate

Each credential check has a six-second timeout. Automatic fallback allows eight seconds from the first Reserve check for all probes and waits on other checks in the same logical request. A shorter caller deadline takes precedence. A valid cached decision can still be used without a new probe. This budget does not limit a dispatched inference or stream. Manual requests retain the per-credential timeout.

When local flow control is enabled, up to eight independent Reserve probes per manager can run concurrently without holding inference attempt slots. Credential checks are shared. Queue time for a probe counts toward its timeout. The credential, policy and cached decision must still be valid after the inference queue. An expired decision is rejected without another network call while holding a slot. Running out of probe capacity or the automatic time budget does not cache a rejection for the account.

An explicit request rejected by the Reserve eligibility check returns HTTP 429 with `Luna Reserve is not available for this Codex account`. Automatic fallback skips that candidate and preserves the previous error if no other target is dispatched. To identify the cause, look for `operation="luna_reserve"` in the server log or `method=luna_reserve` in the [request trace](cache-diagnostics.md#luna-reserve).

| `result` | Interpretation |
| --- | --- |
| `eligible` | The check passed. Use the inference attempts to verify actual dispatch. |
| `ineligible` | The account does not currently meet a requirement. Check `reason` to distinguish available ordinary quota from an exhausted Reserve bucket. |
| `probe_error` | The quota service timed out, returned a non-200 status or could not be reached or read. Eligibility is unknown. |
| `inconclusive` | The response was incomplete, invalid, inconsistent or stale. Eligibility is unknown. |
| `blocked` | A local condition prevented selection or use of a result. No new negative decision is cached. |

Fresh probe errors, malformed data and identity conflicts log at warning level. Missing optional offer or extra-limit fields remain inconclusive and log at info level, as do fresh ineligible decisions. Successful checks, local blocks and reused decisions log at debug level. Probe diagnostics do not add inference attempts or change usage totals.

## Reasoning signature boundary

Model fallback does **not** repair or migrate
`reasoning.encrypted_content`. CPA-Core-LTS can validate the transport shape of
a GPT reasoning signature, but it cannot prove that a different model can
decrypt or accept it.

The default `reasoning-continuity: same-model-only` policy therefore blocks a
cross-model fallback before target auth selection when any source-scoped state
is present:

- the translated request already contains a reasoning item; or
- the source model/session has cached Codex reasoning replay state.
- `previous_response_id` or an incremental WebSocket request;
- a pinned auth or an established execution session.

On the first frame only, the mediated Responses WebSocket handler can attest to a self-contained `response.create` with fresh user text and optional system or developer messages. Its connection ID alone does not block fallback. The handler checks the original and prepared input. The manager and executor still check pins, reasoning and replay state. An incremental request, an item reference, a previous turn, a tool history or a passthrough connection cannot use this exception.

This still permits normal same-model auth failover, whose replay cache is scoped
by model and session rather than auth ID.

`reasoning-continuity: context-reset` is an explicit lossy mode. It is allowed
for stateful Responses WebSocket turns only when the CPA handler has constructed
a complete transcript, verified all function/custom-tool call and output pairs,
and added its internal replay marker before any payload from that turn is sent
to the client. End-to-end WebSocket passthrough, bare incremental input, an
unpaired tool transcript, any request retaining `previous_response_id`, and an
already-delivered stream are blocked rather than guessed.

The source replay-cache preflight uses the same resolver as the Codex executor.
The executor attaches the final source model/session scope after request
interception, translation, payload shaping, and header resolution to the typed
source error. Fallback checks that exact scope before target auth selection, so
lowercase/Gin-only headers or an after-auth payload rewrite cannot bypass the
continuity gate.

For an approved reset Core removes all reasoning items and
`previous_response_id`, releases the source auth pin, closes the source
execution session, and reselects auth using the target model. If source replay
state contains function/custom-tool calls needed by tool outputs in the current
request, those replayable call items may be retained so the tool pair remains
valid. No reasoning signature is copied to the target model, and normal target
model replay injection is skipped for that fallback attempt.

This mode means "continue without model-private reasoning history". It must not
be described as signature repair, signature translation, or equivalent
reasoning continuity.

## Retry, usage, and auth state

- Same-model auth selection and ordinary retry run before model fallback.
- Per-source mappings run before confirmed-cooldown-only `global-targets` and optional Luna Reserve.
- Source and fallback targets share one request-level abnormal-reasoning retry
  counter, hedge state, and `UsageAccumulator`; fallback cannot reset or extend
  the configured retry/hedge budget. A target gets one auth-selection wave,
  while that wave still follows `max-retry-credentials`.
- With `client-usage-aggregation: sum`, all dispatched source and target
  attempts participate in the client-visible aggregate. The default
  delivered-only policy continues to expose only the delivered result.
- Each dispatched attempt keeps normal attempt-level usage/failure attribution
  to its actual auth and model.
- A fallback blocked locally by the reasoning gate is a zero-dispatch outcome:
  it does not cool down the target model and does not create a synthetic upstream
  failure usage record.
- A local resource denial on an automatic fallback target skips that target without replacing the last dispatched error. A direct request for a forbidden model still returns 403. An upstream permission error after dispatch is preserved.
- `auth_not_found`, target model cooldown, and continuity-observation-pending
  are zero-dispatch target outcomes and continue ordered target selection. A
  typed target usage-limit/capacity also continues to the next target. A local
  continuity block returns the original source error; a real dispatched
  request-invalid, auth, transient, or other non-fallback target error stops
  selection and is returned unchanged. If every target is zero-dispatch, Core
  returns the original source typed 429.
- Selected-auth callbacks are withheld for skipped and locally blocked targets;
  only an auth that reaches the executor dispatch boundary and becomes the final
  outcome is published to the external WebSocket pinning path.
- A failed source model and a successful target model retain independent model
  availability state.

## Downstream surface

The Panel visual editor exposes quota recovery and the two Reserve switches under Codex optimization. Quota cards describe the most recent passive snapshot. The execution-time check remains authoritative. A client connected to Core through an API key can use server-side fallback without implementing ChatGPT account banners or the official client quota UI.
