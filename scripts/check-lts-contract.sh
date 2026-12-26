#!/usr/bin/env bash
set -euo pipefail

echo "Checking CPA-Core-LTS protected contract sentinels..."

test -d internal/usage
test -f docs/lts/protected-deltas.yaml
test -f docs/lts/core-feature-contracts.yaml
test -f docs/lts/downstream-patches.yaml

require_path() {
  local path="$1"
  if [ ! -e "$path" ]; then
    echo "missing required LTS contract path: $path" >&2
    exit 1
  fi
}

require_absent_path() {
  local path="$1"
  if [ -e "$path" ]; then
    echo "forbidden LTS contract path present: $path" >&2
    exit 1
  fi
}

require_grep() {
  local pattern="$1"
  shift
  if ! git grep -n -- "$pattern" -- "$@" >/dev/null; then
    echo "missing required LTS contract marker '$pattern' in: $*" >&2
    exit 1
  fi
}

forbid_grep() {
  local pattern="$1"
  shift
  if git grep -n -I -E -- "$pattern" -- "$@"; then
    echo "forbidden LTS contract marker '$pattern' found in: $*" >&2
    exit 1
  fi
}

forbid_grep_ci() {
  local pattern="$1"
  shift
  if git grep -n -I -i -E -- "$pattern" -- "$@"; then
    echo "forbidden promotional marker '$pattern' found in: $*" >&2
    exit 1
  fi
}

require_grep 'auto-model:' config.example.yaml
require_grep 'X-CPA-AUTO-MODEL' internal/api/handlers/management/handler.go
require_grep 'X-CPA-AUTO-MODEL' internal/api/server_middleware.go

require_path docs/lts/reasoning-effort-policy.md
require_grep 'reasoning-effort' internal/config/config_v8.go config.example.yaml
require_grep 'X-CPA-REASONING-EFFORT-POLICY' internal/api/handlers/management/handler.go
require_grep 'X-CPA-REASONING-EFFORT-POLICY' internal/api/server_middleware.go

require_path internal/pluginhost/zcode_context_usage.go
require_path docs/lts/zcode-context-usage.md
require_grep 'zcode-context-usage' config.example.yaml internal/config/config_types.go

module_path="$(sed -n 's/^module //p' go.mod)"
if [ "$module_path" != "github.com/router-for-me/CLIProxyAPI/v8" ]; then
  echo "unexpected Go module path: $module_path" >&2
  exit 1
fi

# Keep CPA-Core-LTS documentation commercial-neutral across future upstream syncs.
for promotional_asset in \
  assets/apikey.png \
  assets/aicodemirror.png \
  assets/apimart-en.png \
  assets/apimart-zh.png \
  assets/bmoplus.png \
  assets/catapi.png \
  assets/claudeapi.png \
	assets/code0.png \
	assets/cubence.png \
	assets/cyberpay.jpg \
	assets/fastaitoken.png \
	assets/fennoai.png \
  assets/lingtrue.png \
  assets/packycode-cn.png \
  assets/packycode-en.png \
  assets/packycode.png \
  assets/poixeai.png \
  assets/qiniucloud.png \
  assets/runapi.png \
  assets/unity2.jpg \
  assets/visioncoder.png; do
  require_absent_path "$promotional_asset"
done
forbid_grep_ci '(^|[^[:alnum:]_])(sponsor(ship)?|affiliate)([^[:alnum:]_]|$)|赞助|スポンサー|[?&](aff|invitecode|utm_source)=|promo[[:space:]_-]*code|优惠码|邀请码|专属(链接|福利)|専用リンク' \
  README.md README_CN.md README_JA.md

if git grep -n "github.com/router-for-me/CLIProxyAPI/v6" -- . ':(exclude)scripts/check-lts-contract.sh'; then
  echo "legacy v6 module path references found; CPA-Core-LTS now follows upstream /v8" >&2
  exit 1
fi

forbid_grep 'github[.]com/router-for-me/CLIProxyAPI/v7([^[:alnum:]_]|$)' '*.go' '*go.mod' '*.md'

if git grep -n -I -E '^(<{7}( |$)|\|{7}( |$)|={7}$|>{7}( |$))' -- . ':(exclude)scripts/check-lts-contract.sh'; then
  echo "committed Git merge conflict markers found in tracked files" >&2
  exit 1
fi

grep -R "usage-statistics-enabled" -n \
  internal config.example.yaml README.md README_CN.md README_JA.md docs \
  --exclude-dir=.git \
  --exclude-dir=local \
  --exclude-dir=vendor \
  --exclude-dir=node_modules \
  >/dev/null

grep -R "/v0/management/usage" -n \
  internal config.example.yaml README.md README_CN.md README_JA.md docs \
  --exclude-dir=.git \
  --exclude-dir=local \
  --exclude-dir=vendor \
  --exclude-dir=node_modules \
  >/dev/null

grep -R "/v0/management/usage/export" -n \
  internal config.example.yaml README.md README_CN.md README_JA.md docs \
  --exclude-dir=.git \
  --exclude-dir=local \
  --exclude-dir=vendor \
  --exclude-dir=node_modules \
  >/dev/null

grep -R "/v0/management/usage/import" -n \
  internal config.example.yaml README.md README_CN.md README_JA.md docs \
  --exclude-dir=.git \
  --exclude-dir=local \
  --exclude-dir=vendor \
  --exclude-dir=node_modules \
  >/dev/null

require_path docs/lts/v8-development-compatibility.md
require_grep 'unsupported_config_layout' internal/api/handlers/management/config_basic.go
require_grep 'CheckFlowControlConfig' internal/api/handlers/management/config_v8.go
require_grep 'upstream.codex.client-metadata' internal/config/config_v8.go
require_grep 'config_not_json_compatible' internal/api/handlers/management/config_v8.go
require_path internal/api/handlers/management/usage.go
require_path internal/api/handlers/management/usage_contract_test.go
require_path internal/runtime/executor/helps/usage_helpers.go
require_path docs/lts/change-control/CHG-20260722-USAGE-SCHEMA-V2.md
require_path internal/registry/models/codex_client_models.json
require_path internal/managementasset/updater.go
require_path internal/config/config.go
require_path internal/redisqueue
require_path config.example.yaml
require_path docs/lts/codex-429-resilience.md
require_path docs/lts/codex-outbound.md
require_path docs/lts/daybreak-usage.md
require_path docs/lts/flow-control-v2.md
require_path docs/lts/flow-control-v3.md
require_path docs/lts/oauth-model-policy.md
require_path docs/lts/pat-providers.md
require_grep 'cpa-provider-copilot.so' Dockerfile.pat-providers
require_grep 'cpa-provider-copilot:' examples/plugin/pat-providers.config.yaml
require_grep 'TestCopilotEngineIdentity' internal/pluginhost/copilot_execution_identity_test.go
require_grep 'TestCopilotDelivery' scripts/patproviders/copilot_test.go
require_grep 'CPA_PAT_COPILOT_LIBRARY' .github/workflows/pat-provider-delivery.yml
require_grep 'TestCopilotPluginAccountRoutes' .github/workflows/pat-provider-delivery.yml
require_path docs/lts/payload-execution-scope.md
require_path docs/lts/responses-client-compatibility.md
require_path docs/lts/anthropic-plugin-responses.md
require_path docs/lts/plugin-management-readiness.md
require_path examples/plugin/zcode-coding-plan/SPEC.md
require_path examples/plugin/zcode-coding-plan/go/main.go
require_path examples/plugin/zcode-coding-plan/test-cpa.sh
require_grep 'examples/plugin/zcode-coding-plan' .github/workflows/pr-test-build.yml
require_grep 'examples/plugin/zcode-coding-plan' .github/workflows/pat-provider-delivery.yml
require_grep '/native/zcode-coding-plan.so' Dockerfile.pat-providers
require_grep 'zcode-coding-plan' scripts/package-pat-providers.py scripts/smoke-pat-providers.py
require_grep 'zcode-coding-plan-plugin' docs/lts/core-feature-contracts.yaml
require_grep '"/plugins/:id/readiness"' internal/api/server_management.go
require_grep 'json:"disable_redirects,omitempty"' sdk/pluginapi/types.go internal/pluginhost/host_callbacks.go
require_grep 'json:"IsCompat,omitempty"' sdk/pluginapi/types.go
require_grep 'anthropic-plugin-responses' docs/lts/core-feature-contracts.yaml
require_path .github/scripts/refresh-model-catalogs.sh

require_grep "mgmt.GET(\"/usage\"" internal/api/server_management.go
require_grep "mgmt.GET(\"/usage/export\"" internal/api/server_management.go
require_grep "mgmt.POST(\"/usage/import\"" internal/api/server_management.go
require_path internal/usage/analytics.go
require_path internal/usage/analytics_cache.go
require_path internal/usage/analytics_test.go
require_grep 'export_version' internal/usage/query.go
require_grep 'max_export_page_size' internal/usage/query.go
require_grep 'mgmt.POST("/usage/query/export"' internal/api/server_management.go
require_path internal/usage/query_export.go
require_grep 'execution_version' internal/usage/query.go
require_grep 'compaction_mode' sdk/cliproxy/usage/execution.go
require_grep 'X-CPA-Codex-Compaction' internal/api/handlers/management/config_v8.go
require_grep 'TestGeminiCompactionReplayAliases' internal/runtime/executor/gemini_executor_compaction_test.go
require_grep 'TestUsageExecutionImportValidation' internal/api/handlers/management/usage_contract_test.go
require_path scripts/test-codex-compaction.py
require_grep 'analytics_version' internal/usage/query.go
require_grep 'service_tier_version' internal/usage/query.go
require_grep 'mgmt.POST("/usage/query/analytics"' internal/api/server_management.go
require_path internal/usage/query.go
require_path internal/api/handlers/management/usage_query.go
require_path docs/lts/usage-query-v1.md
require_path internal/api/usage_compression.go
require_grep 'Accept-Encoding' internal/api/usage_compression.go
require_grep 'Content-Encoding' internal/api/usage_compression.go
require_grep "mgmt.GET(\"/usage/query/capabilities\"" internal/api/server_management.go
require_grep "mgmt.POST(\"/usage/query/summary\"" internal/api/server_management.go
require_grep "mgmt.POST(\"/usage/query/details\"" internal/api/server_management.go
require_grep "mgmt.POST(\"/usage/query/pricing\"" internal/api/server_management.go
require_grep "mgmt.GET(\"/usage-queue\"" internal/api/server_management.go
require_grep "mgmt.GET(\"/usage-statistics-enabled\"" internal/api/server_management.go
require_grep "DefaultPanelGitHubRepository" internal/config/config_defaults.go
require_grep "defaultManagementReleaseURL" internal/managementasset/updater.go
require_grep "defaultManagementFallbackURL" internal/managementasset/updater.go
require_grep "managementAssetName" internal/managementasset/updater.go
require_grep "serveManagementControlPanel" internal/api/server_management.go
require_grep "BlueSkyXN/CPA-Panel-LTS" internal/managementasset/updater.go internal/managementasset/updater_test.go internal/config/config_defaults.go
require_grep "UsageReporter" internal/runtime/executor/helps/usage_helpers.go
require_grep "codex.model-fallback" docs/lts/core-feature-contracts.yaml docs/lts/codex-429-resilience.md
require_grep "global-targets" internal/config/config.go config.example.yaml docs/lts/core-feature-contracts.yaml docs/lts/codex-429-resilience.md
require_grep "model_fallback_reason" sdk/cliproxy/auth/cooldown_state.go docs/lts/core-feature-contracts.yaml docs/lts/codex-429-resilience.md
require_grep "CodexModelFallbackSourceModelMetadataKey" sdk/cliproxy/executor/types.go sdk/cliproxy/auth/codex_model_fallback.go
# ChatGPT OAuth cache strategy is a public LTS configuration/rollback contract.
require_path docs/lts/codex-cache-affinity.md
require_grep 'yaml:"cache-affinity"' internal/config/config_types.go
require_grep 'strategy: client-aware' config.example.yaml
require_grep 'legacy | stable-id | client-aware' config.example.yaml
require_grep "codex.rate-limit-continuity" docs/lts/core-feature-contracts.yaml docs/lts/codex-429-resilience.md
require_grep "codexRateLimitContinuityStore" sdk/cliproxy/auth/codex_rate_limit_continuity.go docs/lts/core-feature-contracts.yaml
require_grep "codexRateLimitContinuityFreshBlocked" sdk/cliproxy/auth/codex_rate_limit_continuity.go
require_grep "codexRateLimitContinuityFreshBlocked" docs/lts/core-feature-contracts.yaml docs/lts/protected-deltas.yaml
require_grep "codexRateLimitContinuityConfirmedCooldown" sdk/cliproxy/auth/codex_rate_limit_continuity.go
require_grep "luna-reserve" internal/config/config_types.go config.example.yaml docs/lts/core-feature-contracts.yaml docs/lts/codex-429-resilience.md
require_grep "CodexLunaReserveModel" sdk/cliproxy/auth/codex_luna_reserve.go sdk/cliproxy/service_models.go sdk/cliproxy/auth/codex_model_fallback.go
require_grep "x-openai-codex-luna-reserve" internal/runtime/executor/codex_luna_reserve.go
require_grep "TestLunaReserveManualAndAuto" sdk/cliproxy/auth/codex_luna_reserve_test.go
require_grep "codexRateLimitCanaryEligible" sdk/cliproxy/auth/codex_rate_limit_continuity.go docs/lts/core-feature-contracts.yaml
require_grep "codexRateLimitContinuityLifecycleContextKey" sdk/cliproxy/auth/codex_rate_limit_continuity.go docs/lts/core-feature-contracts.yaml
require_grep "removeSessionPreservingKey" sdk/cliproxy/auth/codex_rate_limit_continuity.go sdk/cliproxy/auth/conductor_lts.go docs/lts/core-feature-contracts.yaml
require_grep "CodexModelFallbackContextResetReplayMetadataKey" sdk/cliproxy/executor/types.go sdk/api/handlers/openai/openai_responses_websocket.go
require_grep "ResolveCodexReasoningReplaySessionKey" internal/cache/codex_reasoning_replay_scope.go internal/runtime/executor/codex_executor_reasoning.go sdk/cliproxy/auth/codex_model_fallback.go
require_grep "ValidateCodexClientModelsLTSCompatibility" internal/registry/codex_client_models.go internal/registry/codex_client_models_test.go cmd/validate_codex_models/main.go
for catalog_workflow in \
  .github/workflows/pr-test-build.yml \
  .github/workflows/release.yaml \
  .github/workflows/docker-image.yml \
  .github/workflows/pat-provider-delivery.yml; do
  require_grep "refresh-model-catalogs.sh" "$catalog_workflow"
done
require_grep "codex_client_models.json" .github/scripts/refresh-model-catalogs.sh
require_grep "ref: \${{ env.RELEASE_TAG }}" .github/workflows/release.yaml .github/workflows/docker-image.yml
require_grep "Verify manual workflow source" .github/workflows/release.yaml .github/workflows/docker-image.yml
require_grep "Checkout current release tooling" .github/workflows/release.yaml
require_grep "RELEASE_TOOLING_REF" .github/workflows/release.yaml .github/workflows/docker-image.yml
require_grep "release_tooling_sha" .github/workflows/release.yaml
require_grep "Release source mismatch" .github/workflows/release.yaml .github/workflows/docker-image.yml
require_grep "publish-release-assets" .github/workflows/release.yaml
require_grep 'publish-lts-assets.py' .github/workflows/release.yaml
require_grep '"--draft"' .github/scripts/publish-lts-assets.py
require_grep '"--verify-tag"' .github/scripts/publish-lts-assets.py
require_grep '"--draft=false"' .github/scripts/publish-lts-assets.py
require_grep 'Existing asset differs:' .github/scripts/publish-lts-assets.py
require_grep 'test_conflicting_rebuild_makes_no_mutation' .github/scripts/test_publish_lts_assets.py
require_grep "workflow_dispatch:" .github/workflows/docker-image.yml
require_grep "update_latest:" .github/workflows/docker-image.yml
require_grep "release-artifact-provenance" docs/lts/core-feature-contracts.yaml docs/lts/protected-deltas.yaml
require_grep "read:packages" scripts/cleanup-ghcr-tls-images.sh
require_grep "delete:packages" scripts/cleanup-ghcr-tls-images.sh
if grep -Fq "ref: \${{ github.ref }}" .github/workflows/release.yaml .github/workflows/docker-image.yml; then
  echo "release workflows must not build github.ref when RELEASE_TAG can name another tag" >&2
  exit 1
fi
release_upload_count="$(grep -Fc 'python3 ../_release_tools/.github/scripts/publish-lts-assets.py' .github/workflows/release.yaml || true)"
if [[ "$release_upload_count" != "1" ]]; then
  echo "Release must invoke the non-destructive publisher exactly once" >&2
  exit 1
fi
if grep -Eq 'gh release upload|--clobber' .github/workflows/release.yaml; then
  echo "Release workflow must not bypass the non-destructive publisher" >&2
  exit 1
fi
require_grep "responsesWebsocketCanAttestContextReset" sdk/api/handlers/openai/openai_responses_websocket.go sdk/api/handlers/openai/openai_responses_websocket_test.go
require_grep "ModelFallbackZeroDispatch" sdk/cliproxy/auth/codex_model_fallback.go docs/lts/core-feature-contracts.yaml
require_grep "auth_index" internal/usage internal/api/handlers/management internal/runtime/executor/helps internal/redisqueue
require_grep "ttfb_ms" internal/usage internal/api/handlers/management
require_grep "output_timing" internal/usage internal/api/handlers/management internal/redisqueue
require_grep "token_breakdown" internal/usage internal/api/handlers/management internal/redisqueue
require_grep "timing_version" internal/usage internal/api/handlers/management internal/redisqueue
require_grep "ttft_ms" internal/usage internal/api/handlers/management internal/redisqueue
require_grep "ttfa_ms" internal/usage internal/api/handlers/management internal/redisqueue
require_grep "RequestSizeVersionV1" sdk/cliproxy/usage internal/usage
require_grep 'json:"size_version,omitempty"' internal/usage internal/redisqueue
require_grep 'json:"trace_id,omitempty"' internal/usage internal/redisqueue
require_grep 'json:"upstream_transport,omitempty"' internal/usage internal/redisqueue
for usage_sink in internal/usage/logger_plugin.go internal/redisqueue/plugin.go; do
  require_grep 'json:"upstream_origin,omitempty"' "$usage_sink"
  require_grep 'json:"upstream_endpoint,omitempty"' "$usage_sink"
done
require_grep 'json:"upstream_target_version"' internal/usage/query.go
require_grep 'json:"upstream_request_bytes,omitempty"' internal/usage internal/redisqueue
require_grep 'json:"upstream_request_wire_bytes,omitempty"' internal/usage internal/redisqueue
require_grep 'json:"upstream_response_bytes,omitempty"' internal/usage internal/redisqueue
require_grep 'json:"request_size_version"' internal/usage
require_grep "UserEndpoint" internal/auth/xai/types.go internal/auth/xai/xai.go docs/lts/core-feature-contracts.yaml
require_grep "UserEndpointUserAgent" internal/auth/xai/types.go internal/auth/xai/xai.go docs/lts/core-feature-contracts.yaml
require_grep 'case "amd64"' internal/auth/xai/types.go
require_grep 'archName = "x86_64"' internal/auth/xai/types.go
require_grep 'entry\["user_id"\]' internal/api/handlers/management/auth_files.go
require_grep 'metadata\["user_id"\]' internal/api/handlers/management/auth_files_provider_oauth.go internal/runtime/executor/xai_executor_auth.go sdk/auth/xai.go
require_grep "latency_ms" internal/usage internal/redisqueue internal/tui
require_grep 'json:"reasoning_effort,omitempty"' internal/usage
require_grep 'json:"service_tier,omitempty"' internal/usage
require_grep 'json:"request_service_tier,omitempty"' internal/usage
require_grep 'json:"upstream_model,omitempty"' internal/usage internal/redisqueue
require_grep 'json:"outbound_service_tier,omitempty"' internal/usage internal/redisqueue
require_grep 'json:"response_service_tier,omitempty"' internal/usage
require_grep 'json:"effective_service_tier,omitempty"' internal/usage internal/redisqueue
require_grep 'json:"response_cyber_program,omitempty"' internal/usage internal/redisqueue
require_grep 'json:"ResponseCyberProgram,omitempty"' sdk/pluginapi/types.go
forbid_grep 'BillingBasis|billing_basis' sdk/cliproxy/usage internal/runtime/executor/helps/usage_helpers.go internal/usage/logger_plugin.go internal/redisqueue/plugin.go internal/pluginhost sdk/pluginapi
require_grep 'json:"EffectiveServiceTier,omitempty"' sdk/pluginapi/types.go
require_grep 'json:"RequestServiceTier,omitempty"' sdk/pluginapi/types.go
require_grep 'json:"OutboundServiceTier,omitempty"' sdk/pluginapi/types.go
require_grep 'json:"ResponseServiceTier,omitempty"' sdk/pluginapi/types.go
require_grep 'json:"generate"' internal/usage internal/redisqueue
require_grep "GenerateEnabled" internal/usage internal/redisqueue sdk/cliproxy/usage
require_grep "CanonicalExportVersion" internal/usage/logger_plugin.go internal/api/handlers/management/usage.go docs/lts/core-feature-contracts.yaml docs/lts/protected-deltas.yaml
require_grep "TimingVersionV1" sdk/cliproxy/usage/manager.go internal/runtime/executor/helps/usage_timing.go docs/lts/core-feature-contracts.yaml
require_grep "uncached_input_tokens" internal/usage/logger_plugin.go internal/api/handlers/management/usage_contract_test.go docs/lts/core-feature-contracts.yaml docs/lts/protected-deltas.yaml
require_grep '"schema_version"' internal/api/handlers/management/usage.go internal/api/handlers/management/usage_contract_test.go docs/lts/change-control/CHG-20260722-USAGE-SCHEMA-V2.md
require_grep '"migrated_from_version"' internal/api/handlers/management/usage.go internal/api/handlers/management/usage_contract_test.go docs/lts/change-control/CHG-20260722-USAGE-SCHEMA-V2.md
require_grep '"migrations"' internal/api/handlers/management/usage.go internal/api/handlers/management/usage_contract_test.go docs/lts/change-control/CHG-20260902-USAGE-SCHEMA-V3.md
require_grep "v1_uncached_input_tokens_to_v2" internal/api/handlers/management/usage.go internal/api/handlers/management/usage_contract_test.go docs/lts/core-feature-contracts.yaml docs/lts/change-control/CHG-20260722-USAGE-SCHEMA-V2.md
require_grep '"code"' internal/api/handlers/management/usage.go internal/api/handlers/management/usage_contract_test.go docs/lts/change-control/CHG-20260722-USAGE-SCHEMA-V2.md
for approved_usage_code in \
  usage_version_unsupported \
  usage_shape_invalid \
  usage_v1_token_contract_invalid \
  usage_v1_cache_semantics_ambiguous \
  usage_v2_token_contract_invalid \
  usage_v1_timing_semantics_ambiguous \
  usage_v2_timing_semantics_ambiguous \
  usage_v3_token_contract_invalid \
  usage_v3_timing_contract_invalid \
  usage_aggregate_overflow; do
  require_grep "$approved_usage_code" \
    internal/api/handlers/management/usage.go \
    internal/api/handlers/management/usage_contract_test.go \
    docs/lts/core-feature-contracts.yaml \
    docs/lts/protected-deltas.yaml \
    docs/lts/change-control/CHG-20260722-USAGE-SCHEMA-V2.md
done
forbid_grep 'usage_''import_' \
  internal/api/handlers/management/usage.go \
  internal/api/handlers/management/usage_contract_test.go \
  docs/lts/core-feature-contracts.yaml \
  docs/lts/protected-deltas.yaml \
  docs/lts/change-control/CHG-20260722-USAGE-SCHEMA-V2.md
forbid_grep 'error_''code' \
  internal/api/handlers/management/usage.go \
  internal/api/handlers/management/usage_contract_test.go \
  docs/lts/core-feature-contracts.yaml \
  docs/lts/protected-deltas.yaml \
  docs/lts/change-control/CHG-20260722-USAGE-SCHEMA-V2.md
if git grep -n 'json:"thinking' -- internal/usage; then
  echo "non-canonical usage JSON field thinking found; use reasoning_effort" >&2
  exit 1
fi
require_grep "reasoning_effort" internal/api/handlers/management/usage_contract_test.go
require_grep '"thinking"' internal/api/handlers/management/usage_contract_test.go
require_grep "request_service_tier" internal/api/handlers/management/usage_contract_test.go
require_grep "outbound_service_tier" internal/api/handlers/management/usage_contract_test.go
require_grep "response_service_tier" internal/api/handlers/management/usage_contract_test.go
require_grep "effective_service_tier" internal/api/handlers/management/usage_contract_test.go
require_grep '"generate"' internal/api/handlers/management/usage_contract_test.go

# Resource authorization configuration and its local rejection code.
require_grep 'access[.]resource-allowlists' internal/config/config_v8.go
require_grep 'yaml:"upstream-api-keys' internal/config/resource_allowlists.go
require_grep 'yaml:"credential-id' internal/config/config_types.go
require_grep 'resource_access_denied' sdk/cliproxy/auth/resource_access.go
require_grep '"/resource-diagnostics"' internal/api/server_management.go
require_path sdk/cliproxy/auth/resource_routes_types.go

# Optional local admission surface; behavior is exercised by Flow tests.
require_path sdk/cliproxy/flowcontrol
require_path docs/lts/flow-control.md
require_grep 'yaml:"flow-control' internal/config/config.go
require_grep '"/flow-control"' internal/api/server_management.go
require_grep 'local_flow_control' sdk/cliproxy/flowcontrol/engine.go
require_grep 'joint-first-admission' internal/api/handlers/management/flow_control.go
require_grep 'on-demand-grouped-summary' internal/api/handlers/management/flow_control.go
require_grep 'json:"breakdown,omitempty"' sdk/cliproxy/flowcontrol/summary.go
require_grep 'last-good-policy' internal/api/handlers/management/flow_control.go
require_grep 'resolved-model-options' internal/api/handlers/management/flow_control.go
require_grep 'configuration-failure' internal/api/handlers/management/flow_control.go
require_grep 'legacy-policy' internal/api/handlers/management/flow_control.go

# Live observations have a separate local endpoint. Keep v8 counts compatible.
require_path sdk/cliproxy/auth/live_requests.go
require_path internal/api/handlers/management/live_requests.go
require_path docs/lts/live-requests.md
require_grep '"/live-requests"' internal/api/server_management.go
require_grep '"/observability/requests/in-flight"' internal/api/server_management_v8.go

# Bounded cache evidence remains additive to full usage and management auth.
require_path sdk/cliproxy/diagnostics
require_path docs/lts/cache-diagnostics.md
require_grep 'json:"cache_observation,omitempty"' internal/usage/logger_plugin.go internal/redisqueue/plugin.go
require_grep 'json:"diagnostics_instance_id,omitempty"' internal/usage/logger_plugin.go
require_grep '"/cache-diagnostics/session"' internal/api/server_management.go
require_grep '"/cache-diagnostics/traces"' internal/api/server_management.go
require_grep '"/cache-diagnostics/inventory"' internal/api/server_management.go
require_grep 'json:"cache_route,omitempty"' sdk/cliproxy/diagnostics/lookup.go

go test ./scripts/ltsregistry -count=1

validator_args=(--root .)
if [ -n "${GITHUB_BASE_REF:-}" ]; then
  base_remote_ref="refs/remotes/origin/${GITHUB_BASE_REF}"
  if ! git rev-parse --verify --quiet "${base_remote_ref}^{commit}" >/dev/null; then
    git fetch --no-tags --depth=1 origin "${GITHUB_BASE_REF}:$base_remote_ref"
  fi
  validator_args+=(--base-ref "$base_remote_ref")
fi
go run ./scripts/ltsregistry "${validator_args[@]}"

echo "CPA-Core-LTS protected contract sentinels passed."
