# 上游 v8.1.27 整库同步审查

LTS 起点为 `v1-lts-0.2.13`（`13a4a4ced71105bfea5845b31083f702c6f2e2cb`）。本次将 `router-for-me/CLIProxyAPI` 的上游基线从 `v8.1.15`（`720de54a1f26acd9dc50b08ae7132ba5ba2fbc80`）推进到 `v8.1.27`（`466d4c96b57575601b078317a09e5ee12a142f54`），并在该版本冻结本轮同步目标。GitHub 的正式 release 和同名标签指向已核对。[上游发布](https://github.com/router-for-me/CLIProxyAPI/releases/tag/v8.1.27) · [上游差异](https://github.com/router-for-me/CLIProxyAPI/compare/v8.1.15...v8.1.27)

| 阶段 | 上游段末版本 | 上游第二父提交 | LTS merge commit | 新纳入提交 | 冲突路径数 |
| --- | --- | --- | --- | ---: | ---: |
| S1 | `v8.1.17` | `b2e9927fc1f8be7e4c801f1bec58a8fe6c2a3f00` | `f8e3a3d25` | 55 | 39 |
| S2 | `v8.1.23` | `60c4f9a7395c20c140d244740a766158137efbae` | `9d0918887` | 46 | 36 |
| S3 | `v8.1.25` | `4481f79016da72643d06e06989b570cef92de95e` | `c5d18bb7d` | 43 | 33 |
| S4 | `v8.1.26` | `99df9c6de86e1124c7f413e164c179088a7a6f3e` | `0fd89a44f` | 9 | 9 |
| S5 | `v8.1.27` | `466d4c96b57575601b078317a09e5ee12a142f54` | `81ef55d1f` | 2 | 1 |

五段沿上游 first-parent 合入，共 155 个唯一提交（122 个 first-parent 提交），全部采用 `git merge --no-ff --log` 保留上游合并祖先（`git merge-base --is-ancestor 466d4c96b57575601b078317a09e5ee12a142f54 HEAD` 通过）。

S1–S3（`v8.1.15..v8.1.25`）主要吸收 Google AI Ultra OAuth、Codex WebSockets persistent/ultra 与 HTTP-to-WebSocket（`#9049`）、Codex 共享配额作用域、共享凭据规则与 SDK 对齐（`#9050`/`#9064`）、凭据模型别名严格校验（`#9052`）、Claude 上游请求可选 gzip 压缩（`57bf18124`）、显式 `auth_kind` 保留（`4481f7901`）、Antigravity 403 validation-required 请求级 continue 规则、插件响应拦截器请求体省略标志与 Meta WebSocket 关闭后成功用量保留。

S4–S5（`v8.1.25..v8.1.27`）主要吸收：
- 配置管理：`#9067`（`26179c491`）避免拒绝与 YAML 键名或注释子串重合的 management secret；
- Claude 缓存：`ce9abb592` 保持 Chat Completions 会话中途 `system`/`developer` 消息原位以保护 prompt cache（合并保留 LTS `modelInfo` 与 `IsCompat` 元数据）；
- Antigravity：`99df9c6de` 支持裸 Gemini 系列模型 ID 与 `thinkingLevel` 路由（合并修复 `antigravity_models.go` 避免在 `EvaluateModelPolicy` 前后重复执行 `applyOAuthModelAliasForAuth`）；
- 模型与工具：`1d54b2d58` 区分原生 OpenAI grammar custom tools 与桥接的 `apply_patch`；
- 认证与调度：`47db84b61` 改进混合 `503 auth_unavailable` 的阻塞原因归集、`5a7c4a436` 处理 Codex 刷新仅执行权限祖先目录、`f087ce0c8` 映射 Devin content-policy 403 为 `unauthorized_client`、`#9089`（`4c365e1bd`）导出共享 SDK 凭据与探测 helper。

## Protected delta review

| 保护面 | 同步结果 |
| --- | --- |
| 完整 usage、Management 与 Panel | 内置统计（`internal/usage/`）、`/v0/management/usage*`、`/v0/management/usage-queue`、`/v0/management/usage-statistics-enabled`、`BlueSkyXN/CPA-Panel-LTS` 面板源与商业中立三语 README 完整保留；不采纳上游面向 2027-01-01 下线 `/v0/management` 的文档声明。语义 TTFB/TTFT 分离（`MarkFirstResponseByte` 不误置 `ttftSet`）与 `redisqueue` 的 `internalusage.StatisticsEnabled()` 门控完整保留。 |
| 插件 ABI、拦截器与执行器适配 | 保留 LTS `StreamChunkHistoryOmitted` 显式能力协商，不按上游 schema 5 编号隐式推导；同时吸收 `ResponseInterceptorOmitRequestBodies` 与 `StreamChunkOmitRequestBodiesOnHeaderInit`。`adapters_executors.go` 保持 Home 授权校验、host responses compaction 与 `executePreparedWithAttribution` 单次归因，Copilot 插件适配 `ContinuationAuth(ctx, ...)` 新签名。 |
| Copilot 插件所有权与兼容 | Copilot 保持同仓动态插件形态，未迁回内置执行器；`nativeCopilotCatalogEnabled()` 守卫继续防止普通服务绕过插件注册内置目录，同时保留现有 auth 文件、裸模型 ID、OAuth 别名、embeddings 与 Fusion 发现契约。 |
| 凭据校验、元数据与持久化安全 | 吸收 `#9050`/`#9052`/`#9064`/`#9089` 共享凭据与探测 helper、以及 `#9067` 管理密钥匹配优化；保留 LTS `config_v8.go` 中的 `next.Home` 保护、`ValidateResourceAllowlists()`、`CheckFlowControlConfig`/`ValidateFlowControl`、强制强 ETag `If-Match`（`config_stream_safety_test.go` 保持 `revisionServe`）、`LoadConfig` 不向磁盘写入临时 `server-id`（`config_load.go` 与 `config_load_test.go`、`config_upload_test.go` 保留 `TestConfigSaveRetainsCandidateForSubsequentUpload`）、`model_policy`、`request_retry`、`prefix` 及 `ObjectTokenStore` 路径 containment。 |
| Auth 生命周期、冷却与刷新 | 合入上游 `applyCredentialResult`、`ApplyCredentialRefreshFailure`、`reconcileAggregatedAuthState` 及 S4/S5 混合 503 阻塞归集与共享 `credential_rules.go`；保留 `ReconcileRegistryModelStates` 在无模型状态时不抹除账号级冷却、`codexRateLimitContinuityRecordOnly/ObserveOnly`、`modelFallbackReason`、Codex 瞬时 429 冷却保护、Codex 永久刷新失败退避（区别于 Claude `refresh_token_expired` 停刷），以及 xAI `unauthenticated:bad-credentials` 的 `unauthorized` 归一化。 |
| Codex / Claude / Gemini / Antigravity 协议与路由 | 保留 `standalone-auto-model` 默认关闭及 `ConfiguredAlias` 约束；`selector.go` 保持显式 `Session-Id` 优先于 `ExecutionSessionMetadataKey` 且 `codexCanonicalSessionMetadataKey` 最高优先级；`claude/openai/chat-completions` 合并吸收 `ctx` 级 `WithTopLevelSystemItems` 与 `ConvertOpenAIRequestEnvelopeToClaude`，同时保留 `modelInfo` 与 `IsCompat`；`antigravity_models.go` 接入 `synthesizeAntigravityBareGeminiFamilyModels` 并保持 `applyOAuthModelAliasForAuth` 仅在 `EvaluateModelPolicy` 后执行一次。 |
| 目录、配置与 Flow V3 | 保留 `config.example.yaml` 唯一键与 LTS `plugins:` / `# flow-control:` / `codex.*` 映射，吸收 `upstream.claude.upstream-request-compression` 与 `oauth.request-scoped-errors`；`config_v8.go` 保留 `resource-allowlists`、`reasoning-effort`、`oauth-model-policy` 及上游新导出 `CredentialKeyFamilies()` / `CredentialConfigPaths()`。 |

## 下游补丁审查（87 项）

依据本轮上游范围 `v8.1.15..v8.1.27`、实际冲突与 `docs/lts/downstream-patches.yaml` 登记的退休条件逐项复核 87 项补丁（S4–S5 新增 11 个提交未提供任何既有 `required` 补丁的等价替代）：

- **75 项维持 `required`**：包括 `reasoning-effort-policy`、`codex-model-fallback`、`codex-rate-limit-continuity`、`codex-outbound-strategy`、`codex-permanent-refresh-failure`、`local-flow-control`、`plugin-stream-history-capability-negotiation`、`object-store-auth-path-containment`、`xai-model-bad-credentials-auth-normalization`、`astra-native-responses-controls`、`usage-request-size-fields` 等；全部在 `v8.1.27` 基线上保留并通过回归验证。
- **9 项沿用既有 `removable` 基线**：遵循基线核对原则，本轮不直接跳过为 `retired`。
- **3 项保持 `retired`**：`codex-image-generation-tool-dedup`、`home-plugin-sync-cancellation`、`codex-client-media-model-visibility`。

## 验证范围

- `go build ./cmd/server`、`git diff --check`、全仓 `go test -count=1 ./...`（将在最终同步与集成提交上完成本地与云端 Actions 双重验证）。
- `scripts/check-lts-contract.sh` 与 `go run ./scripts/ltsregistry --root .`（含 `remerge-diff test guard`）通过。
- `go test ./internal/translator/openai/openai/responses`、`go test ./internal/translator/claude/openai/...`、`go test ./internal/api/handlers/management`、`go test ./internal/config`、`go test ./sdk/cliproxy/...`、`go test ./sdk/auth` 通过。
- 未运行项边界：正式 Release、生产修改/升级与真实计费调用不在本同步 PR 验证范围内。
