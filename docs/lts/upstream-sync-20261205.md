# 上游 v8.1.15 整库同步审查

LTS 起点为 `v1-lts-0.2.12`（`5d2f9769c99551a92e8665675aae982e427a1c93`）。本次将 `router-for-me/CLIProxyAPI` 的上游基线从 `v8.1.8`（`dbe641f286a489ecb39e3c041c554371e6add864`）推进到 `v8.1.15`（`720de54a1f26acd9dc50b08ae7132ba5ba2fbc80`）。GitHub 的正式 release 和同名标签指向已核对。[上游发布](https://github.com/router-for-me/CLIProxyAPI/releases/tag/v8.1.15) · [上游差异](https://github.com/router-for-me/CLIProxyAPI/compare/v8.1.8...v8.1.15)

| 上游段末版本 | 上游第二父提交 | LTS merge commit | 新纳入提交 | 冲突路径数 |
| --- | --- | --- | ---: | ---: |
| `v8.1.11` | `52532d8f3d082d21360a192c6d76c8783847de97` | `bb5fdfb1a` | 50 | 43 |
| `v8.1.13` | `2609fdf2c93df26c4178528166f14f9248c4f1b2` | `5000884d7` | 56 | 17 |
| `v8.1.15` | `720de54a1f26acd9dc50b08ae7132ba5ba2fbc80` | `7474ae4f6` | 55 | 15 |

三段沿上游 first-parent 合入，共 161 个提交。冲突涉及 57 个不同路径，部分文件在多段都出现过冲突。功能变更包括 Antigravity Hub 2.36 与 AICode、Claude 缓存与请求身份、Gemini 工具与签名转换、Decisions、Codex 过载重试、流式终态、插件账号原子更新及模型目录刷新。

## Protected delta review

| 保护面 | 同步结果 |
| --- | --- |
| 完整 usage、Management 与 Panel | 内置统计、启停开关、导入导出、usage queue 以及 `BlueSkyXN/CPA-Panel-LTS` 面板来源保留。流式首字节、首推理和首回答分别计时。上游合并分片中的有效事件仍可触发计时。 |
| 插件流式交付 | 宿主按最终交付结果结算一次，保留截断时的部分用量及已收到的工具参数。下游可以先观察到 EOF，再确认写入结果。 |
| Copilot 账号和模型 | 普通服务只发布执行插件的账号目录，现有 auth 文件、裸模型 ID、OAuth 别名及 embeddings 继续使用。Fusion 按账号发现，Decisions 由路由所有者声明。SDK 调用者显式注册的原生执行器保留独立目录检查。 |
| Copilot 执行与回放 | 插件通过宿主 HTTP 回调完成 Standard 选模、High/Max 计划和实际推理。多阶段 token 由宿主归入一次账号请求。Grok Responses 工具转换复用上游实现。续接限定原账号、调用方、工作区和会话，清理或重配后必须重新提供历史。路由票据交换的正文及会话票据头在日志中脱敏。 |
| 凭据、Home 与 Flow V3 | 合入 Antigravity 同凭据刷新、Home 路由释放及已提交续接的错误处理，保留 LTS provider/代际校验、请求与执行尝试联合准入、排队取消和生产端结束释放。 |
| Codex 容错 | 吸收 overload 的 Retry-After 和 WebSocket 失败处理。LTS 的模型回退、限流连续性、异常推理重试和跨尝试用量仍各自保有触发条件。 |
| 目录、配置和展示资产 | 目录元数据 GET 每个来源尝试有 30 秒超时，支持代理和切换镜像，配置热更新按代际发布。推理长流沿用原超时策略。多语言 README、默认面板来源和下游发布流程保留。 |

## 下游补丁

根据本轮上游范围、目标源码、LTS 差异和登记的退休条件核对了 87 项。75 项继续维护，9 项沿用既有 `removable` 基线，3 项已经退休。回归名用于定位登记中的测试。[补丁登记](downstream-patches.yaml)

| 补丁 | 审查结论 | 本轮保留的行为或历史依据 |
| --- | --- | --- |
| `reasoning-effort-policy` | patch-still-required | 最终 payload 的 follow/default/force 及插件的 effort 用量归属由 LTS 处理。 |
| `responses-effort-summary-independence` | patch-still-required | Antigravity 继续区分 reasoning effort、显式 summary 与 null。 |
| `codex-model-fallback` | patch-still-required | 上游改进过载重试与 WebSocket 切换，LTS 继续按错误类型和候选顺序切换模型、处理推理状态和输出提交边界。 |
| `codex-rate-limit-continuity` | patch-still-required | 既有会话的 429 保护、单次恢复探测和 quota 确认仍由 LTS 执行。 |
| `codex-interactions-service-tier-response` | patch-still-required | Interactions 的流式、非流式及 DONE 回退继续保留实际服务档位。 |
| `codex-image-generation-tool-dedup` | retired | 沿用既有退休记录 `087804e59`。 |
| `plugin-configured-enable-default` | patch-still-required | 配置解析及运行时对已配置插件的启用默认值由 LTS 维护。 |
| `home-plugin-sync-cancellation` | retired | 沿用既有退休记录 `5384ca6dd`。 |
| `codex-gpt56-ultra-level` | patch-still-required | 模型目录、suffix、最终请求的 Ultra 值及统计归属继续联动。 |
| `codex-client-media-model-visibility` | retired | 沿用既有退休记录 `e0b9f08cf`。 |
| `codex-model-header-provider-snapshot` | patch-still-required | Codex HTTP 和 WebSocket 握手继续使用单一、按 provider 所有的模型头快照。 |
| `codex-oauth-client-identity-finalization` | patch-still-required | OAuth 请求在自定义头和模型覆盖之后统一确定客户端身份。 |
| `codex-client-metadata-privacy` | patch-still-required | 会话选择、工作区元数据策略、出站头和日志脱敏继续使用 LTS 的规范化元数据。 |
| `codex-model-not-found-request-scope` | patch-still-required | 仅特定模型 404 作为请求级错误，其他 404 保留原冷却规则。 |
| `codex-websocket-reader-generation` | patch-still-required | 上游改进背压及终态关闭，LTS 仍保护连接代际、reader 所有权与排队消息。 |
| `codex-spark-reasoning-summary-compat` | patch-still-required | Spark 最终 payload 去除 summary，同时保留 reasoning effort。 |
| `xai-explicit-tool-choice-none` | patch-still-required | 原生搜索的授权范围及孤立 tool_choice 的处理由 LTS 维护。 |
| `kimi-claude-delegated-auth-immutability` | patch-still-required | Claude 委派请求仍使用独立凭据视图。 |
| `request-body-panic-tempfile-cleanup` | patch-still-required | 大请求分配优化已吸收，异常退出时的有界日志与资源清理由 LTS 维护。 |
| `api-request-body-size-limit` | patch-still-required | 各协议入口、解码中间层与配置上限仍执行 LTS 的 413 契约。 |
| `object-store-auth-path-containment` | patch-still-required | 上游文件名修复已吸收，存储仍校验固定根目录及真实文件身份。 |
| `auth-token-private-file-permissions` | patch-still-required | 各凭据写入端保留对新文件及已存在文件的权限约束。 |
| `auth-store-list-error-propagation` | patch-still-required | File/Git 列表错误及插件多账号加载继续传递到 Manager。 |
| `auth-store-metadata-hydration` | patch-still-required | watcher、各 store 与 Management 热更新继续补全一致的前缀和账号元数据。 |
| `panel-release-token-isolation` | patch-still-required | 面板专用 release 凭据及精确 GitHub 域名限制保留。 |
| `gemini-unknown-method-not-found` | patch-still-required | Gemini 未知方法在读取请求体前返回兼容的 404。 |
| `count-tokens-not-found-no-cooldown` | patch-still-required | count_tokens 通用 404 记录失败并允许后续凭据尝试。 |
| `management-logs-bounded-response` | patch-still-required | 保留 Panel 与 TUI 的列表上限和游标翻页语义。 |
| `transient-eof-cooldown` | patch-still-required | EOF 与已知 HTTP 状态、主动取消继续分别分类。 |
| `expired-availability-pruning` | patch-still-required | 仅清除已到期且可重置的 auth/model 状态，同时同步注册表和调度。 |
| `responses-chat-tool-call-turn-grouping` | patch-still-required | 跨 reasoning 或 assistant 文本的并行工具调用继续按原始回合分组。 |
| `codex-desktop-tool-overlay` | patch-still-required | 非 GPT Direct 模型对 Codex 桌面子工具的投影仍受 LTS 规则控制。 |
| `codex-multi-agent-plaintext-contract` | patch-still-required | 明文 agent_message 转换继续校验来源和工具定义。 |
| `xai-multi-agent-plaintext-provenance` | patch-still-required | xAI 继续按实际发生的 schema 改写恢复多代理工具。 |
| `provider-runtime-state-isolation` | patch-still-required | 已吸收共享 cooldown 更新，LTS 仍保留 provider 切换清理和 quota 与瞬时失败的分离。 |
| `auth-provider-generation-fence` | patch-still-required | 上游支持同一凭据刷新后获取实时状态，LTS 还在 execute、stream、refresh、回调及持久化时校验 provider 和凭据代际。 |
| `codex-live-bootstrap-accounting-and-egress` | patch-still-required | Live 建联仍记录执行账号、零 token 尝试和代理结果，SDP 正文不进入日志。 |
| `xai-implicit-responses-message-token-accounting` | patch-still-required | 省略 type 的 Responses 消息仍计入 xAI 用量。 |
| `xai-websocket-saturated-reader-invalidation` | patch-still-required | xAI reader 失效时唤醒终态发送方并保留已排队消息。 |
| `xai-model-bad-credentials-auth-normalization` | patch-still-required | xAI 的模型级和账号级凭据错误继续归一为 unauthorized。 |
| `dynamic-custom-header-transport-coverage` | patch-still-required | Claude 自有请求与 Codex 图片路径继续解析配置引用的下游头。 |
| `astra-native-responses-controls` | patch-still-required | 原生 Responses 保留 reasoning 的位置和串行工具意图。 |
| `astra-async-guidance-hotfix` | patch-still-required | Astra 目录中的异步提问工具提示继续由 LTS 补全。 |
| `local-flow-control` | patch-still-required | 本地联合准入、队列、流式释放和独立 Management 配置仍属于 LTS。 |
| `openai-claude-cache-write-accounting` | upstream-equivalent | 已登记可移除，等价上游提交为 `883660fb8`。 |
| `plugin-stream-history-capability-negotiation` | patch-still-required | LTS schema 5 的历史分片由显式能力协商，旧插件继续接收历史。 |
| `wsrelay-terminal-frame-preservation` | upstream-equivalent | 已登记可移除，等价上游提交为 `7871a5a97`。 |
| `codex-dotted-collaboration-tool-restoration` | upstream-equivalent | 已登记可移除，等价上游提交为 `82f4f370d`。 |
| `session-dispatch-context-after-selection` | patch-still-required | 选定账号后继续传递 canonical 和 parent session，包含拒绝后刷新与 Home 路径。 |
| `antigravity-compaction-completion-validation` | patch-still-required | 上游候选终态检查已合入，LTS 压缩还验证转换前结束原因与非空摘要。 |
| `gemini-explicit-text-signature-carriers` | patch-still-required | 签名和并行工具顺序的上游修复已合入，跨缓存保留签名的显式载体仍依赖 LTS。 |
| `antigravity-pool-settings-cache-key` | upstream-equivalent | 已登记可移除，等价上游提交为 `68dd99d56`。 |
| `claude-missing-tool-schema-default` | upstream-equivalent | 已登记可移除，等价上游提交为 `6e1f9ec4e`。 |
| `amp-session-extraction-priority` | patch-still-required | 共享 session 提取器更新后继续保留 Amp 身份和专用优先级。 |
| `antigravity-response-json-schema-dialect-preservation` | patch-still-required | 上游修复 null 分支，仍会将 JSON Schema 改名为 responseSchema，LTS 继续保留调用者的 schema 方言。 |
| `management-auth-refresh-status-redaction` | patch-still-required | 单次和批量刷新仍只向 Management 返回固定、有限的状态摘要。 |
| `responses-stream-error-flat-compatibility` | patch-still-required | Responses 错误继续保留面向原客户端的扁平字段。 |
| `responses-tool-output-item-id-disambiguation` | upstream-equivalent | 已登记可移除，等价上游提交为 `5a07045e6`。 |
| `bounded-forced-auth-refresh` | upstream-equivalent | 已登记可移除，等价上游提交为 `6dce78673`。 |
| `antigravity-empty-text-stream-block-lifetime` | upstream-equivalent | 已登记可移除，等价上游提交为 `fd3e66237`。 |
| `responses-same-chunk-reasoning-order` | upstream-equivalent | 已登记可移除，等价上游提交为 `c8ecb4f3c`。 |
| `usage-base-url-credential-redaction` | patch-still-required | reporter 和插件回调继续清理 endpoint 中的凭据并保留普通路径。 |
| `claude-legacy-credential-identity-preservation` | patch-still-required | 刷新与 Management 编辑继续识别旧 Claude 账号身份。 |
| `codex-compat-unknown-signature-rejection` | patch-still-required | 空 thinking 兼容模式保留对未知非空签名的校验。 |
| `text-only-relayed-tool-image-guard` | patch-still-required | 文本模型继续接收工具历史图片的省略标记。 |
| `gemini-server-tool-signature-validation` | patch-still-required | 上游检查数组和对象形状，LTS 继续校验 server-tool 签名的 provider 归属。 |
| `model-list-response-boundary` | patch-still-required | 模型列表沿用响应头过滤与写入结果回调。 |
| `codex-outbound-strategy` | patch-still-required | Codex 的 HTTP 传输选择与请求压缩策略仍由 LTS 提供。 |
| `management-proxy-url-probe` | patch-still-required | 代理可用性检测保留独立 Management 路由和脱敏输出。 |
| `credential-change-unauthorized-recovery` | patch-still-required | 更换凭据只清理 401 相关状态，保留独立 quota 状态。 |
| `management-auth-sync-error-redaction` | patch-still-required | Management 同步错误仍过滤回调载荷。 |
| `claude-setup-token-metadata-lock` | patch-still-required | setup-token 标志读取继续与设备元数据写入共用锁。 |
| `daybreak-blue-catalog-guard` | patch-still-required | 目标提交的嵌入目录仍需要 LTS 的 Daybreak 发布与刷新保护。 |
| `daybreak-blue-access-program-errors` | patch-still-required | 专项访问错误保留请求错误、换凭据及终态三种处理。 |
| `v8-plugin-config-opaque-yaml` | patch-still-required | 插件配置保持不透明，键合并继续区分 YAML 类型。 |
| `translation-failure-request-scoped` | patch-still-required | 本地协议转换错误仍作为请求级错误处理。 |
| `openai-compat-image-status-errors` | patch-still-required | 图片端点非 2xx 继续携带可分类的 provider HTTP 状态。 |
| `v8-turn-credential-ambiguity` | patch-still-required | 相同 URL 列表的 TURN 凭据恢复仍执行歧义检查。 |
| `interceptor-path-override-validation` | patch-still-required | 拦截器改写请求路径仍须与目标操作一致。 |
| `apply-patch-final-snapshot-consistency` | patch-still-required | 两条协议转换路径继续检查最终补丁快照的一致性。 |
| `terminal-unauthorized-same-credential-update` | patch-still-required | 同凭据更新保留终态 401，更换凭据才解除。 |
| `usage-queue-record-outcome` | patch-still-required | 队列事件继续采用每条 usage 记录自己的成功或失败状态。 |
| `v8-yaml-replace-document-comments` | patch-still-required | 整份 YAML 替换继续保留文档头尾注释。 |
| `codex-empty-incomplete-failure-usage` | patch-still-required | 空 incomplete 回包仍记录已消耗的输入、缓存 token 与返回档位。 |
| `openai-compat-complete-sse-usage` | patch-still-required | OpenAI 兼容流按完整 SSE 事件采集用量，失败前保留已观察的计数。 |
| `usage-request-size-fields` | patch-still-required | 每次请求的大小、传输字段与 Management 导入导出继续由 LTS 保留。 |
| `codex-permanent-refresh-failure` | patch-still-required | 上游改善发送前失败的重调度，LTS 继续识别永久刷新失败并向 Management 提供重新登录信号。 |

## 验证范围

- Core 构建、全仓 Go 测试、禁用测试结果缓存的全仓执行、结构化 registry 对照原 LTS 基线、contract guard、Usage/Management 及 Responses 完整包验证。
- Copilot 子模块执行普通测试、race 与 vet。当前宿主加载当前动态库，以及用历史发布源码构建的 0.1.4 和 0.2.1 动态库。新能力使用回环 HTTP fixture，覆盖三个 Fusion 档位、Decisions、自定义工具、流式用量、拒绝续接及凭据刷新。
- 对插件宿主、auth conductor 和 Flow engine 执行 race 测试。已发布的 Panel `v1-lts-0.2.10` 和本次配套 Panel 分别执行 `validate:lts`，浏览器连接以隔离配置启动的真实 Core，检查 Flow 保存与回读、插件页及 usage 的账号归属。
- 本次配套 Panel 增加会话绑定清理、Claude 缓存时长，以及 Gemini / Interactions 分组和凭据的 Vertex 签名设置。动态插件测试通过真实宿主和回环上游覆盖账号与别名续接、阶段规则、停止换号及部分用量、冷计数、Home 短时票据和过期目录。目录测试覆盖临时失败、明确撤权和过期。
- GitHub Copilot 真实账号推理、跨节点 Home、HF Space 与生产环境未做运行态验收。
