# Qoder / CodeBuddy / Copilot / Ollama Cloud / Coding Plan 原生插件

三家保持原有 Provider 身份 `qoder`、`codebuddy`、`copilot`，通过 CPA 的账号选择、模型注册、协议转换和 usage 链路执行。CodeBuddy（`0.2.6`）已经是原生 Go HTTP Provider；Qoder（`0.3.5`）从插件 0.3.0 起只支持 PAT 认证和原生 Go HTTP，不再包含 runner、Node、Qoder CLI/SDK 或 `sdk_cli` 兼容路径。中国区默认使用 COSY 签名推理；显式配置的 OpenAI 兼容 `direct_endpoint` 保留原有 Bearer 请求格式。Copilot（`0.3.5`）支持 GitHub OAuth device 登录与自备 `github_token` 两种认证，同为纯 Go 原生动态库。

[Ollama Cloud](../../examples/plugin/ollama-cloud/README.md) 使用独立账号凭据和 Core 的 OpenAI 兼容执行器。插件从 `0.1.3` 起按 `oauth` 参与路由，支持渠道别名 `oauth.model-alias.ollama-cloud` 和账号别名 `model_aliases`。已有账号继续使用原文件中的 `api_key`。升级时请检查按 `auth-kind: apikey` 筛选该渠道的流控和 Payload 规则。

## 配置与兼容

使用 `examples/plugin/pat-providers.config.yaml` 作为新部署示例，合并所需插件字段到现有配置，不覆盖已有 API key、auth、流控或 usage 配置。`Dockerfile.pat-providers` 的完整运行镜像包含 Core 和五家原生动态库，不包含 Node、厂商 CLI、Qoder SDK 或 runner。原生插件与 Core 由同一份源码构建。Coding Plan 沿用 `zcode-coding-plan` 插件/账号身份，账号为单文件内联凭据，无需额外的私有凭据挂载；容器重建仍需保留 Core 配置和 auth 目录。既有镜像/tag/workflow 名称不改，详见[完整插件版部署说明](../../examples/plugin/PAT_DOCKER.md)。

Qoder 插件 0.3.1 的中国区原生默认值：`transport` 固定为 `direct_openai` 兼容名称，`direct_endpoint` 默认指向 `/algo/api/v2/service/pro/sse/agent_chat_generation`，`direct_models_endpoint` / `openapi_endpoint` / `direct_catalog_format=qoder` 也有默认值，最小启用配置只需 `enabled` 与 `auth-read` 权限。auth 或配置中的 `transport` 仅作为兼容字段：`direct_openai` 等价无操作，`sdk_cli` 明确拒绝。认证只接受 `pat`（legacy `access_token` 继续作为旧 PAT 文件的读取别名）；`local_cli` 已移除并明确报错。国际区或私有网关实例需显式覆盖并验证相应 endpoint，显式覆盖永远优先于默认值。已有显式 `/model/v1/chat/completions` 覆盖仍按 OpenAI wire 发送；若要使用已验证的中国区 COSY 推理，需移除该覆盖或改为上述 COSY endpoint。

Qoder 目录有两种使用方式：

- 精确手动名单：继续配置 `direct_models`，它优先于动态 endpoint，不自动增加模型。
- 自动发现：移除手动名单，设置 `direct_models_endpoint` 和 `direct_catalog_format`。`openai` 保持 Bearer + OpenAI 数组解析；`qoder` 使用 COSY 获取启用的 `chat` 模型。CN 示例使用 `https://gateway.qoder.com.cn/algo/api/v2/model/list`，签名内部添加 `Encode=1`。

地区不能从 PAT 前缀判断。OpenAPI、catalog 和 inference 必须来自对应部署的已知地区配置。COSY 目录报告可用模型不等于所有模型已通过推理验收；新增模型保留上游 key 和显示名，真实调用由管理员按需验证。中国区默认 COSY 推理已用一份真实 PAT 验证 `qfmodel` 文本 Chat 的流式和非流式响应；其他模型与图片、工具仍需单独验收。当前 COSY 路径对图片和客户端工具明确返回 `unsupported_input`，目录只向客户端声明文本输入。

显示名使用上游名称，缺失时使用内置映射，再缺失使用原始 ID。显示名不改变路由 ID；自定义可执行别名沿用 CPA 原有 alias 配置。目录按凭证、端点和配置代次隔离；并发获取合并；失败不伪造静态成功目录。`enable:false` 模型不发布，也不自动提升上下文计费档位。

Management 的 `GET /v0/management/auth-files/models?name=...` 只读取当前 registry。若凭证暂无已注册模型，Panel 会调用 `POST /v0/management/auth-files/models/refresh?name=...` 重新发现单个凭证的目录；Core 沿原注册路径更新 registry 和 scheduler。重新发现可能触发 PAT 换票和目录 HTTP 请求，但不执行推理。成功返回 `status=ready|empty` 和 `models`；凭证不存在返回 404、已禁用返回 409、目录失败返回 502 与安全错误码、超时返回 504，不回传插件原始错误或上游响应体。旧 Core 没有此 POST 时，Panel 仍按原有空列表处理。

CodeBuddy 按 `/v3/config` 的 `cli` / `craft` 场景获取精确模型名单。默认客户端标识是 `CLI/2.161.0 WorkBuddy/5.8.2`，形状按 WorkBuddy 5.8.2 内置 CLI 的 `buildUserAgent` 逆向（平台段在前）；旧默认 `WorkBuddy/5.3.14 WorkBuddy/5.3.14 CLI/2.115.0` 为日志合并产物手抄串，已修正。此标识只用于 HTTP 请求，不安装 CLI。已有显式配置优先，升级时若仍配置了旧 `catalog_user_agent`，需要管理员主动更新或移除该覆盖项。

新的模型元数据包含可选 reasoning levels、能否关闭 thinking、默认 context tier 和原始 credits 提示；不拼接其他场景名单，不把显示名当可执行 ID，不根据 `credits` 估算真实扣费。Summary 的 `catalog` 包含来源、场景、数量、获取时间、过期状态、模型能力和提示。Core `ModelInfo` 与 ABI 不变。

CodeBuddy 同时支持流式和非流式。普通 JSON 响应由同一次上游 SSE 聚合，保留文字、reasoning、工具参数分片和成功响应的最终 usage；两种模式都要求各 choice 有 finish reason 和 `[DONE]`，聚合上限 4 MiB。0.2.1 主要参考 WorkBuddy 5.8.2 随附 CLI 的协议：按完整 SSE 事件处理错误，保留 error finish 后的流式 usage 尾帧，按业务码区分限流、额度、许可和上下文错误，并按模型 `compat.maxTokensField` 选择输出上限字段。Core 将裸 Chat JSON chunk 适配为 Claude 转换器要求的 SSE data 行，保留 `/v1/messages` 的正文与 usage。详细行为和诊断范围见 [CodeBuddy 插件说明](../../examples/plugin/codebuddy/README.md#协议参考与诊断)。

## CodeBuddy 和 Qoder 配额查询

CodeBuddy 0.2.6 和 Qoder 0.3.5 开始支持标准只读 `QuotaProvider`。升级动态库后，在 `GET /v8/management/credentials` 中核对账号的 `supports_quota` 和 `quota_plugin_id`。使用宿主选择的插件 ID 调用 `POST /v8/management/plugins/{id}/quota`，请求体只需该账号的 `auth_index`。插件不支持重置供应商额度。

标准查询返回套餐、总量、已用、剩余和可计算比例的资源包。查询失败、合计不完整、没有可用资源包与实际剩余为零分开呈现。Qoder 的历史资源包仅在详情中保留。CodeBuddy 的企业成员额度与个人资源包仅在单位一致时合计。

在 Panel 的「配额管理」按供应商筛选并刷新。需要账号身份、精确小数或到期时间时，进入「认证文件」查看账号详情。详情仍通过原有 Summary 路由和 `auth-read` 权限读取，与标准查询按凭据共享一分钟缓存。使用旧插件时，选择对应供应商并关闭「简略模式」，通过「查看账号与额度」查询。

## 认证、生命周期与统计

Qoder 推理、目录和 Summary 共用内存中的 PAT 换票和刷新缓存。到期时间优先 `expires_at`，Qoder OpenAPI 的 `expires_in` 按毫秒处理。换票与刷新并发合并，更新 PAT 或重载配置不会复用旧缓存。Core HTTP 日志对 job/device token 交换端点的双向 body 脱敏，线上发送的字节不变。

Qoder refresh 仅在明确认证失效时退回 PAT exchange；网络、限流、上游异常和无效响应不触发额外换票。刷新响应没有新 refresh token 时保留原票据。动态目录的显式 `default_context_window` / `defaultContextWindow` 优先于可选最大窗口。

中国区默认 COSY 推理映射文本 messages、模型、常用生成参数和会话标识，并对实际发送的编码体签名；不发送第三方模板的系统提示词。显式非 COSY OpenAI 兼容 endpoint 保留原始 messages、工具、图片、生成参数和会话标识；工具由客户端执行。HTTP 401 和明确 token 失效的 403 最多在输出前刷新重试一次；排队、额度和模型拒绝分别分类。流中断不在插件内自动重放生成请求。取消与关闭遵循账号、调用方和工作区身份；关闭上游后释放会话占用。

SSE 必须读到 `[DONE]`；finish 后的 usage 仍会被读取。`usage` / `raw_usage` 归一并保留 cache-read、cache-creation 和 reasoning 分项，不重复累加到总量。上游流失败时，已收到的 usage 在下游仍连接时通过 usage-only 帧交给 Core，随后报告失败，不伪造成功终结。统计由 Core 正式 Provider 路径发布，插件不另建账本。额度查询与模型请求统计互相独立。

## Copilot（GitHub Copilot provider）

Copilot 插件（`cpa-provider-copilot`，0.3.4）以 Provider 身份 `copilot` 接入，纯 Go 原生动态库，无 Node、GitHub CLI 或 runner。认证两种模式：`oauth` 走 GitHub OAuth device flow（发起后经插件 Management 路由 `GET /v0/management/plugins/copilot/login-info` 查询 user_code 与状态，`device_code` 不外发到日志或响应）；`github_token` 直接使用用户自备的 GitHub PAT。两种模式的 auth 文件 `type` 均为 `copilot`。

Core 在请求日志中隐藏以下端点的请求和响应正文。GitHub 登录使用 `POST /login/oauth/access_token` 和 `POST /login/device/code`，短时票据交换使用 `GET /copilot_internal/v2/token`，Fusion 路由票据通过 `POST /auto` 和 `POST /model/fusion` 传递。路径按后缀匹配，适用于 GHES。日志中的 `Copilot-Session-Token` 请求头也会脱敏。

端点覆盖：`github_api_endpoint` 显式覆盖 GitHub API base（token 交换、user、quota）；GHES 用 `enterprise_domain` 同时改写 `github.com`、`api.github.com` 与 Copilot API base。默认面向 github.com 云端。

插件按账号读取模型目录。模型保留原有名称和别名。除 embeddings 外，模型须声明 `supported_endpoints` 才会注册。Core 选定账号后优先使用该模型开放的 `/chat/completions`，仅开放 `/v1/messages` 或 `/responses` 时走对应协议。首次输出前换账号会重新选路。`/v1/embeddings` 继续直达插件，usage 记录实际执行账号，配额由插件查询 `copilot_internal/user`。目录声明的 `policy` 须为 `enabled`，管理员配置的排除前缀继续生效。

从 0.3.0 起，插件同时读取账号的 `/models` 和 `/meta`。账号开通的 Fusion 档位分别发布为 `copilot/fusion-standard`、`copilot/fusion-high`、`copilot/fusion-max`。Standard 经 `/auto` 选模，High 和 Max 经 `/model/fusion` 获取执行计划。多阶段用量合并到本次请求，归属实际执行账号。账号目录声明支持 Decisions 的模型可通过 `POST /v1/decisions` 发起非流式请求。Grok 4.6 和 4.7 在 Responses 路径支持工具转换。

从 0.3.1 起，Fusion 续接在轮询前定位原账号，计划与每个推理阶段分别执行宿主的 payload 规则。已产生部分用量的终止错误按原状态结算。输入 token 计数可用本地估算，冷启动计数不会发起 Fusion 计划。Home 显式指定 Copilot 插件时，插件只按该次分派的账号、域名和有效模型目录执行。账号目录刷新遇到临时 `/meta` 故障时，已发现的 Fusion 档位保留到原授权截止时间。

发行 ZIP 和 PAT 镜像使用 `cpa-provider-copilot.so`，配置键为 `plugins.configs.cpa-provider-copilot`。已有短名 `copilot.so` 继续使用 `plugins.configs.copilot`。文件名可带宿主支持的版本后缀，如 `cpa-provider-copilot-v0.3.3.so`。版本后缀不写入配置键。Home 指定插件时使用实际插件 ID，账号的 `type` 和 Provider 始终为 `copilot`。

**从 Core `v1-lts-0.2.15` 升级时**，请使用包含正式库名识别修复的 Core 和 0.3.3 或更新的 Copilot 插件。0.2.15 加载正式库名时会绕过专用执行路径，可能导致压缩使用旧模板、Fusion 额外规划和多账号续接失败。保留原库名和配置即可。

Codex Remote Compaction V2 支持非流式和 SSE 的 `compaction_trigger`，以及显式 `/v1/responses/compact`。固定 Chat、Messages、Responses 路由都由 CPA 封装摘要。Fusion 三个档位压缩时只从当前账号可用目录中选择一个模型生成摘要，跳过多阶段规划。普通续写仍使用原来的选模流程。旧版插件仍能处理原有请求。0.3.1 收到这三种压缩请求时会在规划和推理前返回 HTTP 400。

默认使用 Codex 交接模板。需要恢复旧文案时，将 `client.codex.compaction.prompt-profile` 设为 `legacy`。同一配置块中的 `summary-prompt` 和 `summary-prefix` 分别覆盖压缩提示词与回放前缀。已有 CPA 胶囊可继续回放。请将胶囊视为含有对话内容的敏感数据。

`previous_response_id` 需要原账号、原会话和 Responses 端点。切换账号、协议或丢失续接记录时，请移除该字段并重发完整历史。

### 插件版本、Schema 与升级/回滚兼容边界

以下是 Core `v1-lts-0.2.17` 源码对应的插件组合，适用于支持动态库的构建。按 Core 注释标签的 `Companion-Panel` 字段选择面板，不能按两个仓库的同号版本或各自的 Latest 猜测：

| Core | 配套 Panel | 宿主最高 RPC Schema | Copilot |
| --- | --- | ---: | --- |
| `v1-lts-0.2.15` | [v1-lts-0.2.13](https://github.com/BlueSkyXN/CPA-Panel-LTS/releases/tag/v1-lts-0.2.13) | 13 | `0.3.3`，有上文所述正式库名问题 |
| `v1-lts-0.2.16` | [v1-lts-0.2.14](https://github.com/BlueSkyXN/CPA-Panel-LTS/releases/tag/v1-lts-0.2.14) | 14 | `0.3.4`，宿主已修复正式库名识别 |
| `v1-lts-0.2.17` | [v1-lts-0.2.15](https://github.com/BlueSkyXN/CPA-Panel-LTS/releases/tag/v1-lts-0.2.15) | 16 | `0.3.5`，支持按插件实例读取登录信息 |

这是版本对应关系，不是发布或安装回执。先按[独立产物与发布边界](../../examples/plugin/PAT_DOCKER.md#独立产物与发布边界)核对所需文件和镜像；启用自动更新的实例还要核对实际加载的面板。

| 插件 | 当前源码版本 | 注册 Schema | 最低 Core 宿主要求 |
| --- | --- | ---: | --- |
| `cpa-provider-copilot` | `0.3.5` | 16 | 支持 Schema 16 的 Core |
| `cpa-provider-qoder` | `0.3.5` | 16 | 支持 Schema 16 的 Core |
| `cpa-provider-codebuddy` | `0.2.6` | 16 | 支持 Schema 16 的 Core |
| `cpa-provider-ollama-cloud` | `0.1.3` | 16 | 支持 Schema 16 的 Core |
| `zcode-coding-plan` | `0.6.4` | 6 | 支持 Schema 6 和该插件所需宿主能力的 Core |

支持动态库的 64 位宿主可加载 ABI 1 与 ABI 2，双入口插件优先使用 ABI 2。仅在入口不存在时选择 ABI 1。上述五个发行插件仍使用 ABI 1。四个随 SDK 构建的插件注册时声明 RPC Schema 16，分别更新补丁版本。ZCode 独立声明 Schema 6，沿用原版本。

Schema 14 支持会话绑定建议，Schema 15 和 16 分别加入建议结果观察与绑定恢复。仅在创建或更换原生会话绑定时咨询已声明此能力的插件，完整调度器优先。候选信息限于账号 ID、Provider 和优先级。计数、固定账号和已命中绑定跳过建议，建议不可用时仍按内置策略选取。

- 正常升级时保留原配置、账号文件及整套旧动态库，先切换宿主，再安装同一 Release 的完整插件包，也可整套切换。重启前请按 [Usage 备份与恢复核验](usage-query-v1.md#备份与恢复核验)保存原档、做恢复预演，重启后导入并对账。
- 上一版 `v1-lts-0.2.16` 的 Copilot `0.3.4`、Qoder `0.3.3`、CodeBuddy `0.2.4`、Ollama Cloud `0.1.1` 使用 Schema 14。CI 从上一版源码重建 Copilot 动态库，覆盖旧账号、登录、目录、工具续接和用量归属。验证范围不含上一版发行 ZIP 内的二进制文件。
- Schema 14 宿主无法加载 Schema 16 插件。先升级宿主，回滚时同时恢复原宿主与配套插件。混合版本集群应在所有加载节点支持 ABI 2 后再启用纯 ABI 2 工件。启动后用 [GET `/v8/management/plugins`](../management-api-v8.md) 核对宿主的 `plugin_schema_version` 和各插件的 `schema_version`，再验证实际路由；v0 列表不提供这两个字段。

Chat 路径上，上游结束或读尽但没有正文、推理或工具片段时，插件在同一账号内补试一次，两次尝试的 usage 合并到该请求。已有输出的截断流直接报错；`length` 和 `content_filter` 保留原终结语义。客户端的 `reasoning_effort` 与 `tool_choice` 沿用 Core 转换和配置规则。

工具结果续接时，插件按账号、调用方、workspace、会话、模型和工具调用内容恢复 `reasoning_opaque`，支持经过 Responses 转换后只回传标准工具字段的客户端。客户端仍需提供对话历史及稳定的会话标识；Chat 响应也保留该扩展字段供客户端回传。opaque 缓存仅在当前插件进程内有效，最多 256 条、每条 64 KiB、保留 1 小时；关闭会话、重新配置或重启插件会清除对应状态。Copilot 顶层 `reasoning_tokens` 纳入 usage，total 明确表明 reasoning 独立于 completion 时会转换为 Chat Completions 的包含关系。

**Carbon 图片预算（可选）** 在 Copilot 插件私有配置里设置 `carbon_image_budget: true`，只影响实际出站模型 `gemini-4-carbon`。默认关闭，保持全部视觉输入；若上游明确报张数超限，插件只返回张数和上限，不回显上游正文。开启后，最终 Chat 消息不超过 10 个图片块时不因预算改写；超过时仅尝试处理已闭合的工具续调。当前任务的附件、刚返回的整批图片、调用 ID、原序和工具文本保留。助手答复后还需出现下一条独立用户指令，前一段的图片才可能成为可省略的旧图。对这类可确定归属的旧图，按批次从早到晚处理，每批优先省略靠后的图片，只腾必要的名额；原位改为文字说明，不下载、不保存或移动图片。Responses / Messages 的用户直传图片不作为旧工具图淘汰；原生 Chat 缺少同等来源信息，开启本选项即允许省略已答复轮次中的用户视觉块。

超限时，插件检查触发本轮工具调用的用户指令和后续消息。纯工具续调及「继续」「执行工具」等固定指令可以省略已结束任务的旧图。使用「对照」加图片 URL 或 Markdown 链接，可以保留请求中有确切地址的旧图。自由文本指代、重复或来源不明的图片、以及保护剩余图片后仍超出 10 张的请求，会在发起推理前收到 HTTP 400。它不拆分推理，不改变其他模型的限额，也不保证上游缓存命中。

## Coding Plan（多账号 direct Anthropic）

`zcode-coding-plan` 为原生 Go/C ABI 插件，通过 Core 通用 Anthropic/Responses JSON/SSE 与 WS 适配接入。不启动 Node worker 或官方 Agent，不执行工具、不维护第二份历史。它要求现有 schema 6 及五项 host_features。账号将 `api_key` 和 `device_id` 保存在单个 auth 文件里，与 Qoder/CodeBuddy PAT 文件同模式。0.4.0 移除了 0.3.x 的私有配置文件引用链与 `docker-compose.coding-plan.yml`，无需额外凭据挂载或环境变量。没有 OAuth、账号发现或额度轮询。

默认模型为 `glm-5.3`、`glm-5.3-flash` 和 `glm-5.4`，插件采用 1M 上下文和 low/high/max 思考档。`glm-5.3` 通过默认开启的 `gateway_vision` 接收图片，`glm-5.3-flash` 和 `glm-5.4` 接收原生图片。将 `glm-5.3-flashx` 显式加入 `models` 或账号 `exmodel` 可启用 Flashx 的原生图片能力。

完整插件版包含 `zcode-coding-plan.so`，每个 Linux 架构导出 `zcode-coding-plan_<version>_linux_<arch>.zip`。版本来自插件 `types.go` 的单一 `pluginVersion`；包内只有动态库、说明、许可证和占位配置，不携带个人值。每个架构还分别打包 CodeBuddy、Copilot、Ollama Cloud 和 Qoder。bundle 清单记录五个插件的版本及 `plugin_transports`，总 `transport=mixed`，Coding Plan 为 `direct_anthropic`，其余四个为 `direct_openai`。

Panel 添加账号表单直接提交内联凭据形态；管理配置的 `host_logging_disabled` 布尔字段是日志审计确认门，`upstream`/`models`/`model_limits` 为可选覆盖。Panel 复用通用插件配置、Auth Files 上传和账号级 readiness。provider-only 不能声称账号就绪，选定账号仅验证本地配置，不调用签名握手、模型或额度。提示词固定透传，旧私有配置和提示词覆盖字段明确拒绝。日志确认改为 false 或清除并成功热重载后，缓存凭据失效且调用被阻止。从 0.5.0 源码起，同一插件支持多个 AuthID，凭据、签名缓存、关闭状态和并发计数按账号隔离，默认每账号最多 10 个在途请求。Core 继续负责账号选择、权重与 usage 归属。更新 key/device ID 只受该账号的在途请求限制；删除只取消并清理该账号，不影响其他账号，同一 AuthID 在清理后可重新添加。停用沿用 Core 的调度语义，不等于立即取消在途请求。管理设置为插件级，每个实例选择一个 upstream；现有内联 auth 文件无需迁移。Panel 表单要求插件 ≥0.4.0，按实际 upstream 显示端点，并移除旧账号的 config_file 引用。完整产品规则与限制见 `examples/plugin/zcode-coding-plan/SPEC.md` 和 README。镜像构建通过不等于真实服务/计费验收，发布仍需固定 Core tag、校验附件并配套包含通用管理能力的 Panel。

### Coding Plan 原生 Messages

0.4.3 源码允许原生 `messages[].role=system`，保留消息次序、文本、`clear_at`、消息级 `output_config` 和 `tool_addition`/`tool_removal`，不把系统消息改成 user 或移至顶层，也不引入压缩／历史引擎。内联工具定义仍复用既有工具校验，不能绕过不支持的 server-tool 限制。客户端请求的系统消息相关 beta header 按插件 README 中的明确列表合并；账号凭据、zcode 签名身份、端点和统计归属不变，不透传客户端鉴权或无关 beta。本地合成测试覆盖动态库经 `/v1/messages` 的 JSON/SSE 透传、工具历史和单次 usage；不代表已发布部署、真实 `/compact` 成功或 50% 加成权益验收。

### Coding Plan 工具能力边界

0.4.2 源码明确区分客户端执行的 function/custom/MCP 工具与 provider-native server tools：前者保留定义、schema 和成对历史。原生 `web_search_20250305` / `web_search_20260209` 经 2026-10-01 真实凭据探测确认由上游执行，插件定向放行并把回包（`web_search_prime` server_tool_use + assistant 侧按 `tool_use_id` 配对的裸 `tool_result`）折叠为单个 Responses `web_search_call`（命中载荷在 Python-repr 载体形 `[{'text': [...]}]` 与无载体的双引号 JSON 形 `[[{...}]]` 之间交替，Core 两种都接受（字符串转义取两方言并集：repr 的 \xNN/\U… 与 JSON 的 \/、成对 \uXXXX 代理对；孤立代理与未知转义仍拒绝），其余形状显式失败）；其余 provider-native 工具仍在签名握手／模型请求前明确拒绝，给它们添加 `input_schema` 也不能绕过校验。无效函数定义按 `tools[index]` 指出字段，错误不回显调用者提供的名称、类型或 schema；不伪造搜索结果。

插件模型 API 的可选 `ModelInfo.NativeCapabilities.WebSearch` 三态声明不变，ABI/schema 不变；旧插件缺省仍为未知。宿主深拷贝并保留此能力，Coding Plan 对 `glm-5.3`、`glm-5.3-flash` 和复用 Flash 模板的 `glm-5.3-flashx` 声明 `true`。`glm-5.4` 和自定义 ID 的搜索能力为未知。CPA-aware `/v1/models?client_version=cpa` 据此输出 `cpa_capabilities.web_search`。普通模型目录不会自动修改客户端本地配置。

`NativeCapabilities.WebSearchReplay` 是同层新增的可选加法字段（字符串协议判别器）：Core 的 Responses 转换器只对声明 `bigmodel` 的路由按 BigModel 协议回放搜索历史（带 `refer` 的裸结果原样回放），而同样声明 `WebSearch=true` 的原生 Anthropic 模型仍走严格 `encrypted_content` 回放契约——“支持原生搜索”不等于“采用 BigModel 回放协议”。Coding Plan 在声明 `WebSearch=true` 的 5.3 模型模板上同时声明回放协议；旧插件解码后该字段为空。

ZCode 使用当前生效数据目录下的 `.zcode/v2/provider_config.json`；手动模型规则位于 `config.modelConfigRules.manualProviderModelRules[].config`。仅合并 `properties.supportsNativeWebSearch=false`，不关闭普通 tool call、不重复添加同一 provider/model 的自动和手动规则。内置 WebSearch 实际另发 provider-native 模型请求且没有外部搜索自动 fallback；联网需求应使用独立的客户端 function/MCP 搜索工具。具体限制见插件 [README](../../examples/plugin/zcode-coding-plan/README.md#client-tools-and-native-websearch)。源码版本不是已发布产物，本地合成回归不是线上真实模型或客户端 UI 验收。

## 插件 ABI 契约与 LTS schema 语义（第三方插件作者须知）

`sdk/pluginabi` 与 `sdk/pluginapi` 是 LTS 的稳定公开契约：破坏性变更必须升级 SchemaVersion/ABIVersion，并保留旧行为分支。宿主接受 schema 低于当前的插件，缺失协商字段按 schema 1 处理。

schema 语义在 LTS 与 upstream 存在一处分叉，第三方作者必须区分：

- **LTS schema 5 = 执行生命周期**：`executor.cancel` / `executor.close_session` / `executor.readiness` 三个方法仅在插件 schema ≥ 5 且 capability 显式声明时才会被调用（双门控）。upstream 插件不会被误调。
- **upstream schema 5 = 流 chunk history 省略**：LTS 不采用该隐式语义，以显式 `StreamChunkHistoryOmitted` capability 表达；声明后才生效。
- **schema 6 双边语义相同**（raw management response）。

平台成本结论（实测）：接入一个标准 OAuth/PAT 型 provider 是纯插件工作，零 Core 改动；接入新推理形态（非 OpenAI 兼容上游）需要协商层注册格式名加 Core 入口 handler，约 40 行级。

凭据脱敏自声明：插件在注册 `Metadata` 里声明 `SensitiveEndpoints`（`Method` 为空匹配任意方法；`PathSuffix` 大小写不敏感按后缀匹配 URL 路径，兼容地区端点与企业代理）。宿主将所有已注册插件的声明并集与内置规则合并，命中即把该调用的请求/响应 body 从日志中替换为 `[REDACTED CREDENTIAL EXCHANGE]`，网络字节不变；插件卸载或重配后并集随之重建。声明是安全方向的补充：多声明只会多脱敏，不影响转发。

### Copilot 阶段回调

Copilot 插件通过 `CopilotPhaseRequest.grok_tool_names` 可选传递本轮 Grok 扁平化名称到原始工具名的映射。宿主按本轮实际选择的凭据、来源模型、User-Agent 和最终模型应用 payload 规则。映射只参与工具参数类型匹配，不改变路由、工具调用名称和用户明确写入的参数类型。

该字段沿用现有阶段回调，未提升 ABI 或 schema。旧格式请求可以省略映射。旧插件与旧宿主能否加载仍遵循原有版本检查。需要扁平化名称匹配时，插件和宿主都要包含本次改动。

## 发布前验证

1. 分别在 `examples/plugin/` 下的 `qoder/go`、`copilot/go`、`codebuddy/go`、`ollama-cloud/go`、`zcode-coding-plan/go` 运行 `go test -race -count=1 ./...`、`go vet ./...`。Coding Plan 测试用 `CP_NODE` 指向 Node 24.14.0。另在仓库根运行 `python3 examples/plugin/ollama-cloud/test_cpa.py` 和 `sh examples/plugin/zcode-coding-plan/test-cpa.sh`。
2. Qoder 与 Copilot 的非 race 测试包含动态库构建与真实 Core host 加载，使用本地假上游检查目录、流式/非流式、登录状态、usage 归属；不依赖真实凭证。
   CodeBuddy 在仓库根执行 `go test -count=1 ./test -run TestCodeBuddyDynamic`，覆盖真实动态库注册、目录、流式/非流式、截断流失败及正式 usage 归属（Unix + CGO，非 race）。
3. 仓库根执行 `python3 -m unittest discover -s scripts -p 'test_*pat_providers.py'`、`scripts/check-lts-contract.sh` 和 Core 测试。
4. 执行 `go test -count=1 -v ./sdk/cliproxy -run '^TestCopilotPluginAccountRoutes$'`，分别加载正式名和短名，检查账号续接、阶段规则、Home、压缩和统计归属。
5. 具备 Docker 环境时构建 PAT 镜像并运行 `scripts/smoke-pat-providers.py --image <image>`；检查镜像中没有 Node/CLI/runner，验证插件注册及 auth 重建持久化。
6. `pat-provider-delivery.yml` 在 Linux amd64 和 arm64 分别用本次镜像中的 Core 加载内置库和本次 ZIP 解出的同名库。容器使用 `--network none`，回环上游记录模板、工具历史、规划及推理序列。每套模板检查 18 次压缩和 6 次普通回放，并核对客户端结果和 Management Usage。
7. 在授权环境单独验收真实账号的 catalog、token 刷新、文本/图片/tools、usage、断连取消，以及所需的 Home 路径。模型请求可能消耗额度，不能用本地 fixture 代替真实验收。

本地构建、GitHub CI、正式发行包、部署版本和真实上游验收分别报告。`local_cli` / `sdk_cli` / runner 已随 Qoder 0.3.0 移除，存量部署升级前必须确认没有依赖这些路径的账号或配置；旧 `access_token` PAT 文件继续可读。插件路线稳定后再评估是否内置 Core，不改变这次的 Provider/auth/model 身份。

## 外部参考

COSY 签名参考 Sliverkiss/cpa-plugin 的 MIT QoderWork 实现，归属和许可证见 `examples/plugin/qoder/THIRD_PARTY_NOTICES.md`，并随 Qoder 插件归档和镜像分发。推理请求字段另与 [qoder2api-hub 的公开实现](https://github.com/shuishuipingan/qoder2api-hub/tree/81eee37f0b4f3d7a6382c3ff402937cba565bfd1) 对照，并通过当前 Qoder CN PAT 独立实测；没有引入第三方网关、其 baseprompt 模板或新厂商 SDK。

2026-11-15 补充实测：chat 通道对 system/developer 消息存在内容风控（11128）。
Claude Code 与 DeepSeek Harness 的身份句（system 开头）、Claude Code 的分支
提示 / 反馈指引 / 计费归因文本（任意位置）会被拦；ZCode / Qoder / Codex /
WorkBuddy 自身提示词实测放行；developer 角色本身被拒。插件层以 developer→system
角色映射（协议兼容，内容逐字保留）+ 精确字面量指纹清洗（命中才动，未命中原样
放行）应对；清单与验证记录见 `examples/plugin/codebuddy/go/request_fingerprint.go`。

## CodeBuddy 企业 / 个人账号边界与下一阶段

2026-11-14 已用真实 PAT 验证：`get-enterprise-user-usage`、`/v2/accounts`、
`get-payment-type` 均可由 Key 凭据访问（服务端按凭据解析成员身份）；仅
`/v2/plugin/account(s)` OAuth 会话族恒 401。企业额度（credit/limitNum/周期）为
Key 形态的主额度来源，`get-user-resource` 仅查个人资源包、无包时恒空。不能将
`get-payment-type` 返回的 `free` 直接解释成“个人免费账号”，也不能把个人资源
`Accounts:null/[]` 解释成企业余额为零。当前 Summary 明确输出：

- `account.scope=tenant`：catalog 提供的 enterpriseId，仅为租户线索，成员身份未验证。
- `plan.status=unknown`：尚无可证明的订阅计划。
- `quota.scope=enterprise_member`：企业成员的当前周期额度。并列的个人资源包可在 `quota.packages` 中查看。
- `quota.scope=personal_resources`：本次查询的是个人资源包；空包为 `unsupported / no_personal_resources`，不是数值零。
- 个人资源按有效状态/日期、分页读取；优先精确周期计数，缺字段、分页异常或混合单位返回 `partial`；不拿 `TotalDosage` 当消费量。

已有 PAT/API Key auth 文件继续有效。查询企业成员额度时保留所选账号和原有计费身份。原生 OAuth 登录尚未实现，真实付费扣减仍需独立验证。

### 建议的最小后续实现

1. 确需登录 Token 时，在同一 `codebuddy` Provider 下新增显式 OAuth 通道，复用 Core `AuthProvider` 的 Start/Poll/Refresh、auth storage 和 host HTTP。
2. 把 region、credential kind、成员 UID、enterpriseId、选定 billing scope 分开保存。凭据身份必须与用户选择的企业/个人身份核对；不能只比较 enterpriseId 就认为是同一成员。
3. 企业模式使用 `POST /billing/meter/get-enterprise-user-usage`，按验证后的接口契约携带身份，读取成员 `credit`（已用）、`limitNum`（上限）和周期。保持小数，不四舍五入成整数，不称为公司总池。个人模式继续 `get-user-resource`。
4. 企业 401/403 显示 `needs_login` / `forbidden`；只有厂商明确表示不支持且用户配置允许，才考虑回退查询。**查询回退不能变成推理的计费账号回退**。余额查询失败也不能直接禁用可用推理凭据。
5. 先做状态机、刷新持久化、并发和身份绑定 fixture，再由用户完成一次登录 UAT。付费闭环另需授权：固定一个非零费率模型、一次请求、无重试/回退，核对企业明细的唯一标记与实际扣费。免费模型成功仅证明调用和明细归属，不证明付费企业扣减。个人真实账号也需独立验收。

### 对比来源与取舍

- [Sliverkiss WorkBuddy](https://github.com/Sliverkiss/cpa-plugin/tree/3a039f9ddf9a7cc248f231fc5964a9f6fab3805b/workbuddy)：原生 Go OAuth、企业成员额度查询、精确 scene 是有用路线；其 enterprise credits 默认关闭，不能把源码支持当成默认已启用。不要照搬金额取整、自动签到、试用领取、auth 删除或独立账本。
- [9router CodeBuddy CN](https://github.com/decolua/9router/blob/a8c9d3802c5933500fba95416f5bf0c130581396/open-sse/services/usage/codebuddy-cn.js)：个人资源周期/赠送包区分和 SSE 聚合可参考；静态模型名单不是当前账号权限，不能合并进动态目录。
- [codebuddy2api 历史实现](https://github.com/nopperabbo/codebuddy2api/tree/18b9ba3483d7516a2144f92c0deba83908faf9d5)：该快照主线已转向 Kiro，CodeBuddy 在 legacy；旧国际版 quota API 和本地估算器不是国内企业余额证明。不跨地区发送 Key，不关闭 TLS 验证，不使用固定用户 ID 兜底。

以上第三方仅作公开源码只读对比，没有安装或执行其程序。CPA 保留自己的账号选择、usage、日志和管理契约。
