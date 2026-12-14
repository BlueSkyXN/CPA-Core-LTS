# 上游 v8.1.25 整库同步审查

LTS 起点为 `v1-lts-0.2.13`（`13a4a4ced71105bfea5845b31083f702c6f2e2cb`）。本次将 `router-for-me/CLIProxyAPI` 的上游基线从 `v8.1.15`（`720de54a1f26acd9dc50b08ae7132ba5ba2fbc80`）推进到 `v8.1.25`（`4481f79016da72643d06e06989b570cef92de95e`）。GitHub 的正式 release 和同名标签指向已核对。[上游发布](https://github.com/router-for-me/CLIProxyAPI/releases/tag/v8.1.25) · [上游差异](https://github.com/router-for-me/CLIProxyAPI/compare/v8.1.15...v8.1.25)

| 上游段末版本 | 上游第二父提交 | LTS merge commit | 新纳入提交 | 冲突路径数 |
| --- | --- | --- | ---: | ---: |
| `v8.1.17` | `b2e9927fc1f8be7e4c801f1bec58a8fe6c2a3f00` | `f8e3a3d25` | 55 | 39 |
| `v8.1.23` | `60c4f9a7395c20c140d244740a766158137efbae` | `9d0918887` | 46 | 36 |
| `v8.1.25` | `4481f79016da72643d06e06989b570cef92de95e` | `c5d18bb7d` | 43 | 33 |

三段沿上游 first-parent 合入，共 144 个提交（113 个 first-parent 提交），全部采用 `git merge --no-ff --log` 保留上游合并祖先（`git merge-base --is-ancestor 4481f79016da72643d06e06989b570cef92de95e HEAD` 通过）。功能变更包括 Google AI Ultra OAuth 接入、Codex WebSockets persistent/ultra 续接与 HTTP-to-WebSocket 转换（`#9049`）、Codex 订阅共享配额作用域、共享凭据规则与 SDK 对齐（`#9050`、`#9064`）、凭据模型别名严格校验（`#9052`）、Claude 上游请求可选 gzip 压缩（`57bf18124`）、显式 `auth_kind` 保留（`4481f7901`）、Antigravity 403 validation-required 请求级 continue 规则（`7936d66dc`）、插件响应拦截器请求体省略标志，以及 Meta WebSocket 关闭后成功用量保留（`b1230f96e`）。

## Protected delta review

| 保护面 | 同步结果 |
| --- | --- |
| 完整 usage、Management 与 Panel | 内置统计（`internal/usage/`）、`/v0/management/usage*`、`/v0/management/usage-queue`、`/v0/management/usage-statistics-enabled`、`BlueSkyXN/CPA-Panel-LTS` 面板源与商业中立三语 README 完整保留；不采纳上游面向 2027-01-01 下线 `/v0/management` 的文档声明。语义 TTFB/TTFT 分离（`MarkFirstResponseByte` 不误置 `ttftSet`）与 `redisqueue` 的 `internalusage.StatisticsEnabled()` 门控完整保留。 |
| 插件 ABI、拦截器与执行器适配 | 保留 LTS `StreamChunkHistoryOmitted` 显式能力协商，不按上游 schema 5 编号隐式推导；同时吸收 `ResponseInterceptorOmitRequestBodies` 与 `StreamChunkOmitRequestBodiesOnHeaderInit`。`adapters_executors.go` 保持 Home 授权校验、host responses compaction 与 `executePreparedWithAttribution` 单次归因，Copilot 插件适配 `ContinuationAuth(ctx, ...)` 新签名。 |
| Copilot 插件所有权与兼容 | Copilot 保持同仓动态插件形态，未迁回内置执行器；`nativeCopilotCatalogEnabled()` 守卫继续防止普通服务绕过插件注册内置目录，同时保留现有 auth 文件、裸模型 ID、OAuth 别名、embeddings 与 Fusion 发现契约。 |
| 凭据校验、元数据与持久化安全 | 吸收 `#9050`/`#9052`/`#9064` 共享凭据规则和 `auth_kind` 保留；保留 LTS `model_policy` 草案校验与属性同步、负数 `request_retry` 归一化为 `0`（禁用重试）、非插件 `prefix` 单段校验与规范化（插件允许保留多段前缀），以及 `ObjectTokenStore` 的 `authRoot` 路径 containment 校验和 `uploadAuth` 成功后才执行 `CommitCodexRefresh()`。 |
| Auth 生命周期、冷却与刷新 | 合入上游 `applyCredentialResult`、`ApplyCredentialRefreshFailure` 与 `reconcileAggregatedAuthState`；保留 `ReconcileRegistryModelStates` 在无模型状态时不抹除账号级冷却、`codexRateLimitContinuityRecordOnly/ObserveOnly`、`modelFallbackReason`、Codex 瞬时 429 冷却保护、Codex 永久刷新失败退避（区别于 Claude `refresh_token_expired` 停刷），以及 xAI `unauthenticated:bad-credentials` 的 `unauthorized` 归一化。 |
| Codex / Claude / Gemini 协议与路由 | 保留 `standalone-auto-model` 默认关闭及 `ConfiguredAlias` 约束（同时放行带后缀的精确发布模型如 `auto(medium)`）；`selector.go` 恢复显式 `Session-Id` 优先于 `ExecutionSessionMetadataKey` 以保障 WebSocket 断线重连亲和，同时保留 `codexCanonicalSessionMetadataKey` 最高优先级（含 xAI）；`InspectResponsesControls` 兼容非推理 `configuration_update`（如 `text.format`）；Codex WebSocket 保持 `Session-Id` 头名与 `codex.outbound.transport` + `http_to_websockets` 并存；Claude Responses 汇总路径同步 `resolveToolWinner` / `resolvedToolIdentity`。 |
| 目录、配置与 Flow V3 | 保留 `config.example.yaml` 唯一键与 LTS `plugins:` / `# flow-control:` / `codex.*` 映射，吸收 `upstream.claude.upstream-request-compression` 与 `oauth.request-scoped-errors`；`config_v8.go` 保留 `resource-allowlists`、`reasoning-effort`、`oauth-model-policy` 及上游新导出 `CredentialKeyFamilies()` / `CredentialConfigPaths()`。 |

## 下游补丁审查（87 项）

依据本轮上游范围 `v8.1.15..v8.1.25`、实际冲突与 `docs/lts/downstream-patches.yaml` 登记的退休条件逐项复核 87 项补丁（其中 62 项与本轮上游触碰路径存在交集）：

- **75 项维持 `required`**：包括 `reasoning-effort-policy`、`codex-model-fallback`、`codex-rate-limit-continuity`、`codex-outbound-strategy`、`codex-permanent-refresh-failure`、`local-flow-control`、`plugin-stream-history-capability-negotiation`、`object-store-auth-path-containment`、`xai-model-bad-credentials-auth-normalization`、`astra-native-responses-controls`、`usage-request-size-fields` 等；所有回归测试均在 `v8.1.25` 基线上通过，本轮上游未提供等价替代，继续保留。
- **9 项沿用既有 `removable` 基线**：`openai-claude-cache-write-accounting`、`wsrelay-terminal-frame-preservation`、`codex-dotted-collaboration-tool-restoration`、`antigravity-pool-settings-cache-key`、`claude-missing-tool-schema-default`、`responses-tool-output-item-id-disambiguation`、`bounded-forced-auth-refresh`、`antigravity-empty-text-stream-block-lifetime`、`responses-same-chunk-reasoning-order`。遵循基线核对原则，本轮不直接跳过为 `retired`。
- **3 项保持 `retired`**：`codex-image-generation-tool-dedup`、`home-plugin-sync-cancellation`、`codex-client-media-model-visibility`。

## 验证范围

- `go build ./cmd/server`、`git diff --check`、全仓 `go test -count=1 ./...`（全部包 0 失败）。
- `scripts/check-lts-contract.sh` 与 `go run ./scripts/ltsregistry --root .` 全部通过。
- 四个既有嵌套 PAT 插件模块（`examples/plugin/{copilot,codebuddy,qoder,zcode-coding-plan}/go`）`go test -count=1 ./...` 全部通过。
- 并发竞态测试：`go test -race -count=1 ./internal/pluginhost ./sdk/cliproxy/flowcontrol ./sdk/cliproxy/auth`。
- 动态插件兼容测试：使用历史提交 `3a087bbed`（`v1-lts-0.2.10`）构建 `copilot-v0.1.4` 动态库并在候选宿主上执行 `TestCopilotPluginCompat`。
- 未运行项边界：真实账号在线推理、远端 GitHub Actions、HF Space、正式 Release 及生产 VPS 部署不在本次本地合并验证范围内。
