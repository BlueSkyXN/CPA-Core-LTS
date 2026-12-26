# Usage 按量查询 v1

## 兼容边界

默认保留全部明细。查询使用同一内存记录源，不消费队列，不引入数据库。接口均沿用 Management 鉴权和可用性中间件。

### 限制内存中的用量明细

```yaml
observability:
  usage:
    usage-statistics-enabled: true
    usage-detail-max-records: 0
```

上限按整个实例计算，而非按 API Key 或模型计算。设为正整数后，超出上限就淘汰最早**写入**的明细，与请求时间及采集器是否已消费无关。降低上限会在热重载时立即裁剪；改回 0 只停止后续淘汰，不会找回已删明细。它不改变队列保留时间，也不是整个进程的内存上限。

- `/usage` 中全局、API、模型和日/小时累计值保留；`details` 和按量查询只能看到仍在内存中的行。发生淘汰后，旧查询边界失效，客户端需重新获取边界。
- `/usage/export` 输出 canonical v3 快照：明细和汇总均以保留行计算。如果发生过淘汰，外层 `evicted_details` 指明未包含的明细数。需要完整备份时，应在首次启用或降低上限前导出，或另行持续归档。
- `/usage/import` 仍按原身份去重。启用上限时，按请求时间顺序录入同一批新行。已淘汰历史的身份不再驻留内存；若未匹配的导入行时间不晚于最晚淘汰的请求，无法证明它不是重复行，整批返回 HTTP 409（`usage_detail_history_overlap`），不会重复累计。完整历史请恢复到新的不限量实例。

## 接口

路径均相对于 `/v0/management`：

| 方法与路径 | 行为 |
| --- | --- |
| `GET /usage/query/capabilities` | `version: 1`、不透明 `bound`、`now_ms`、模型目录、`max_page_size: 200`、`export_version: 1`、`max_export_page_size: 1000`、可选 `analytics_version: 1` 与 `max_analytics_rows`、`request_size_version: 1`（见 [usage-request-size.md](usage-request-size.md)） |
| `POST /usage/query/summary` | 当前范围的 totals 和按 modules 选择的分组，不包含请求明细 |
| `POST /usage/query/export` | 同一筛选与排序的分批导出；只返回 bound、items、total、next_cursor，不重复计算 metrics/options |
| `POST /usage/query/details` | 时间倒序、内部序号倒序的当前页；完整筛选结果的 total 和 metrics |
| `POST /usage/query/pricing` | 与摘要相同的查询，加上按模型、tier 证据和上下文档位分类的计价事实汇总 |

POST JSON 公共字段：`bound`、`now_ms`、`from_ms`、`to_ms`、`timezone`、`filter`。时间使用 JavaScript 毫秒精度，起止均包含；省略时间边界表示不限制。`timezone` 是 IANA 时区。`now_ms` 固定速率、健康网格和相对时间桶的参考时刻。

摘要 `modules`：`models`、`api_models`、`credentials`、`hours`、`days`、`minutes`、`rates`、`status`、`health`。`hours` 默认最近 24 小时，可用 `hour_from_ms` 扩展；`days` 保留实际存在的日期；`minutes` 为最后 60 分钟；`rates` 为最后 30 分钟；`status` 为 20 个十分钟块。`health` 保留页面独立的最近七天全局健康窗口，不受概览时间过滤影响。

每次摘要只遍历一次记录，同时累计选定模块。扫描以 256 条为一块，短读锁复制有限工作缓冲，锁外累计；不会先构造完整 Snapshot。第一版扫描仍与记录数相关，并不承诺常数时间。最多 100,000 个分组，超出时明确报错，不静默截断。

## 分页、筛选与失效

- `limit` 默认 100，最大 200；`cursor` 使用上页返回的 `next_cursor`。
- 首次 `include_options: true` 返回仅受时间范围限制的模型、API、来源/凭据身份、effort 和字段可用性；翻页与其他筛选不必重复读取选项。
- `filter` 支持 `model`、`api`、`auth_index`、来源与凭据配对的 `identities`、`tier`、`tier_flow`、`effort`、`failed`、`cached`，以及 token `metric` 的 `minimum`/`maximum`。metric 对齐 Panel 现有八种数值筛选。
- 能力响应声明 `service_tier_version: 2`。查询显式传入同名字段及版本后，客户端请求 `ultrafast` 的明细按 UF 统计，可用 `tier` 或 `tier_flow` 筛选 `ultrafast`。价格分组返回 `tier: "ultrafast"`、`evidence: "request"`。优先读取 `request_service_tier`，缺失时读取旧字段 `service_tier`。出站、响应和生效档位继续记录原始证据。未指定版本的调用使用原有分类和价格分组。
- 双工 WebSocket 的显式 create / append 分别记录各自的请求档位，省略时记为 `auto`。上游自动续轮沿用父轮的请求档位。历史快照只有生效字段为 `ultrafast` 时，Fast / Std 分组继续依据响应、出站和请求字段判断。
- 对于生效档位为 `ultrafast` 的记录，未指定服务层级版本或指定版本 1 的 `/usage/query/details` 和 `/usage/query/export` 省略 `effective_service_tier`，使旧 Panel 的逐条估价与同一查询的价格分组一致。版本 2 明细和完整备份保留该字段。导入时会保留快照中非空的未知生效档位，Fast / Std 分类将其计为 `std / assumed`。
- 对其他请求，`tier` 保留按最终解析档位筛选的既有 `fast/std` 语义。`tier_flow` 为互斥的 `fast`、`std`、`fast_to_std`、`std_to_fast`：转换方向取客户端请求档位到现有证据链解析出的生效档位，转换请求不再计入单独的 `fast/std`。请求档位缺失或无法识别时，归入解析后的单一档位；生效证据缺失/未知时仍遵循原有 Std 兼容推定，分类不新增实际降级的证据。
- `effort` 按去空白、不区分大小写的原始强度匹配；空字符串专门匹配缺失/空值，省略表示不限制。未知自定义强度保留，不根据模型名称推断。
- `tier_flow` 是新增的查询字段；旧 Core 会明确拒绝，不应删除条件重试或显示未筛选结果。该筛选需要 Core 与 Panel 配套更新，旧 `tier` 调用继续兼容。
- bound 固定实例代次、已记录序号上界和当时的明细淘汰计数。cursor 另绑定时间范围、筛选及排序位置。同一会话的摘要、费用和明细传递同一 bound。
- 晚完成请求、历史导入只在下次建立 bound 后出现；重复导入不获得新序号。内部序号不进入旧快照或导出格式。
- 非法查询返回 400；实例或上界失效返回 409；15 秒查询预算或请求取消返回 408。单个请求体上限 2 MiB。
- 新 Panel 只在能力端点 404 且同前缀旧管理接口正常时进入旧版模式。网络、5xx、解析失败不得触发全量 fallback。失效 bound 通过刷新会话恢复，不能拼接两代页面。

## 分批导出 v1

只有能力响应声明 `export_version: 1` 时，Panel 才可调用 `/usage/query/export`；未声明能力的 Core 继续使用原 `/usage/query/details` 路径。查询 `version` 与 canonical export/import 版本均不变。

新端点接受相同的 bound、毫秒时间范围、filter、cursor，保留时间倒序和内部序号倒序。limit 默认及上限为 1,000；旧 details 上限仍是 200。新端点拒绝 include_options、modules、rules 和 hour_from_ms。响应包含 `version: 1`、`bound`、`items`、`total`、可选 `next_cursor`，不包含 metrics/options。筛选结果导出不等同于 `/usage/export` 完整备份。

首次扫描按保留明细的位置建立排序索引，后续页通过二分定位游标，只复制当前批次。索引键包含 bound、时间范围和全部 filter。同一 bound 有效期间，后写入的记录只对新查询可见，旧索引过期后可以重建。若明细已被淘汰，旧 bound 返回 409，客户端须重新开始分页。

每项最多 100,000 条索引；每个统计实例最多 4 项、合计 200,000 个索引槽位，TTL 4 分钟并按最近使用淘汰；同时最多两个索引构建任务，超出返回 429 `usage_export_busy`。超过单项容量时记住超限状态，后续用有界堆扫描，保留完整 total、所有记录和同一游标顺序，不截断结果。该路径不承诺单次扫描或常数耗时。原有 400/409/408 错误、15 秒预算、鉴权、响应压缩和 2 MiB 请求限制沿用。

本地性能对照可运行 `go test ./internal/usage -run '^$' -bench BenchmarkUsageFullExport -benchmem -benchtime=1x`，对比旧 details、冷索引和热索引的完整导出，输出耗时、累计分配与扫描次数。累计分配不等于进程峰值内存。

## 精确看板分析 v1

`POST /usage/query/analytics` 使用公共时间、快照与筛选字段，以及 `include_options`；拒绝分页 cursor、summary modules 和 pricing rules。能力通过 `analytics_version: 1` 声明，不改变 query/export 版本。

聚合响应的 `options.efforts` 返回当前时间窗口内全部强度（含空字符串），不受模型、来源、层级或 effort 筛选缩窄。旧聚合响应缺少此字段时，Panel 可通过同一 bound/time window 的 `/usage/query/details` 读取已有 effort 目录，无需下载完整明细。

一次分块遍历生成 `data.timings`、`histogram`、`cache`、`errors`、`hour/day` 两套趋势，以及存在体积测量时的 `requestSize` 分桶。`total` 是匹配请求数，`analyzed` 是有效正时间戳记录数。延迟与语义时间分位数仅使用成功请求，采用精确 nearest-rank；缺失测量返回 null，显式零值按 timing presence 判定。缓存率为总 cache-read / 总 input；cachedRequests 仅计 cache-read > 0。`hour/day.throughput` 逐桶累计与 `QueryMetrics` 相同的分子分母：输出 TPS 优先使用 `output_timing` 的同次上游观测窗口，历史记录才使用首包之后的估算时长，平均与可见 TPS 用总耗时，失败请求同样计入；分母为零表示该桶没有可测样本。速率为分子 / 分母 × 1000（token/秒）。起止毫秒均包含，本地日历桶保留 Panel 的 DST 行为。附带 options 仅受时间范围影响。

第一版容量上限：250,000 条匹配记录，每个粒度最多 4,096 个实际桶，模型、身份和 effort 选项合计最多 8,192 项，错误原因最多 8,192 种。完整响应上限 4 MiB；超出返回 422 `usage_analytics_too_large`，不抽样、不截断。最多两个不同聚合任务并发，超过返回 429 `usage_analytics_busy`；同键请求共享计算，最后一个等待者退出后取消工作，15 秒预算继续生效。

每个统计实例最多缓存 8 项 / 16 MiB 完整响应，TTL 4 分钟，按最近使用淘汰。缓存键包括 bound、时间、时区、筛选、参考时刻与 options；先验证 bound 再查缓存。新增/导入不改变旧快照，不清空其缓存；刷新建立新 bound。缓存不复制或持久化请求明细，不改变导入导出和 usage 记录路径。

## 动态计价

Panel 规范化当前价格配置一次，并解析每个模型。`rules[model].long_threshold` 只表达本次有效长上下文阈值；关闭 GPT long band 或未匹配模型不发送阈值。Core 先逐条归一化 token、判断 tier/证据和上下文类别，再累计 prompt/cache-read/cache-write/output、请求数与总 token。

Panel 对每类使用原价格算法选取 status、单价和警告，再计算金额及加权覆盖率。单价和历史金额不写入 Core。费用是独立加载状态，不阻塞概览和第一页；金额最终显示前须完成该查询范围的分类汇总。汇总改变浮点求和顺序，应以数值容差及实际金额展示核对，不提前舍入。

## HTTP 响应压缩

包括 analytics 在内的 usage JSON 路由在鉴权之后按 `Accept-Encoding` 协商压缩：同权重时优先 Brotli level 4、Zstandard level 1、gzip level 3。显式 `q=0` 不会被通配符覆盖；显式更高权重的 `identity` 优先。没有可接受编码时返回 406，导入 handler 不会执行。

客户端允许 identity 时，小于 1024 bytes 的响应不压缩；禁止 identity 时，小 JSON 也使用允许的编码。压缩层只保留不足 1024 bytes 的前置缓冲，超过阈值直接写入压缩器，不再复制完整快照。响应携带 `Vary: Accept-Encoding`，压缩后删除旧 `Content-Length`，已编码响应不重复压缩。JSON、状态码、POST 请求体和统计 schema 不变。

不覆盖 `usage-queue`、普通日志、SSE 或 WebSocket。Panel 使用浏览器原生解压，无需选择算法。Nginx wrapper 必须透传 `Accept-Encoding` 和 `Content-Encoding`；旧 Core 可以由 wrapper gzip 兜底。

## 备份与恢复核验

以下路径相对于 `/v0/management`。用 `GET /usage/export` 保存快照，不要把带筛选和分页的 `POST /usage/query/export` 当作全量备份。`POST /usage/import` **按明细合并，不是覆盖恢复**。HTTP 200 表示合并请求已处理：

- `added` 和 `skipped` 是本次新增和去重跳过的明细数；`total_requests`、`failed_requests` 是目标实例合并后的累计值，不是本次导入的行数。只有汇总、明细为空时，可能返回 `added=0`、`skipped=0`；不会按汇总补造明细。
- [去重身份](../../internal/usage/logger_plugin.go)按 API、模型、时间戳（含纳秒）、来源、账号索引、失败标记及原因和状态、Token 各分项与总量判断，不含 `request_id` 和 `execution`。与已有行或同一批较早行身份相同的记录会跳过；即使请求 ID 不同也可能合并。先导入旧记录再补导同身份的新记录，不会补齐缺失的执行字段。

v1、v2、v3 明细均可省略 `cache_observation`。存在观测对象时，导入会在去重前校验版本、读写状态和值的关系。显式观测到 0 和未提供读数分别保留。供应商计量无效可用不带值的 `invalid` 状态表示。字段名大小写不匹配返回 `usage_shape_invalid`，观测语义错误按归档版本返回 `usage_v1_token_contract_invalid`、`usage_v2_token_contract_invalid` 或 `usage_v3_token_contract_invalid`。整批校验通过后才合并。明细数组按实际读取的记录扩容，汇总中的 `total_requests` 不参与容量分配。

### 推理强度与推理 Token

当 `reasoning_observation_version: 1` 可用时，明细、队列和 v3 归档可带 `reasoning_observation`。例如 `{"version":1,"effort":"absent","tokens":"present"}` 表示最终请求没有指定强度，且上游报告了推理计数。两个维度可独立省略，至少保留一个。缺失维度表示没有可靠观测。

- `effort: present` 对应非空的 `reasoning_effort`，记录最终请求指定的强度；`absent` 表示已识别的请求由上游决定。两者均无法证明模型实际采用了哪个档位。
- `tokens: present` 对应上游报告且与归一化结果一致的 `tokens.reasoning_tokens`，包含明确的 0。`absent` 表示没有上报可识别的计数，`invalid` 表示读数无效或无法与计量结果核对。这两种状态保留兼容数值 0。无观测的历史正数仍可用，历史零值未知。推理文本不用于估算 Token。
- `options.has_default_effort` 提示存在上游默认记录。`filter.effort_default=true` 选择这些记录；`effort=""` 配合 `effort_default=false` 选择未知强度。省略新条件时，空字符串仍匹配所有未指定强度的记录。
- 推理计数未知时不参与推理 Token 和可见输出 Token 的数值区间筛选、推理占比或可见 TPS。总输出、全程 TPS、费用输入、原始 Token 合计、去重身份保持原有口径。旧 Core 不支持新筛选字段，旧版导入器也可能丢弃新增观测。

### 归档恢复核对

需要验证无损恢复时：

1. 将原始文件、校验和、源版本及时间范围保存在实例之外，按敏感数据保护。检查归档内各 API、模型的汇总与明细是否相符。`evicted_details` 大于零表示有未导出的历史；仅靠这份快照无法还原全部记录。即使未报告淘汰，也要核对源端范围。
2. 在没有其他流量的空实例上将 `observability.usage.usage-detail-max-records` 设为 0，导入后重新导出。按版本迁移规则核对成功/失败数和 Token 分项，逐行比较字段及相同记录的出现次数，特别检查 `request_id`、`execution` 和计时信息。保留原件，不能用旧 Core 重新导出的文件替代新版本原档。
3. 如有未解释的空明细、跳过、字段缺失或数量差异，先查归档与去重冲突，不把本次合并标成完整恢复。遇到 `usage_detail_history_overlap` 时停止向原实例重试，按上文在新实例核验。

大快照请保留原始导出顺序。[导入解析器](../../internal/api/handlers/management/usage_stream.go)在 `usage` 先于 `version` 时会暂存该对象；去重表与待合并记录也占内存。流式解析不等于固定内存开销。

## 发布与回滚门槛

先验证临时实例上的旧导出/新导入往返与新旧版本组合，再发布；本地构建或测试不能代表已经部署。

任何 Core 重启或 wrapper 重建前，都要确认统计保存位置在被重建实例之外。若要求升级零缺失，应在维护窗口暂停新流量、等待在途请求和 usage 分发排空、最终导出并校验，再重启、导入、对账及恢复流量。导出后到停止前的新增请求不能由旧备份恢复；不能仅以定时备份代替最终导出。现有自动保存流程只有经核对覆盖这个尾部窗口才可替代维护步骤。

Core、Panel、HFS wrapper 可分批回滚。旧接口和导出版本未改变，因此旧 Panel 可连接新 Core，新 Panel 也保留明确的旧 Core 兼容路径。回滚或发布不授权删除历史、改 Secrets 或擅自重建生产 Space。


## 输出窗口测量

Canonical v3 明细新增可选 `output_timing`，不改变 `timing_version: 1` 或旧 timing/token 字段的含义：

```json
{"output_timing":{"version":1,"streamed":true,"duration_ms":800}}
```

- `streamed` 表示观测器识别到上游 SSE 或消息流；`duration_ms` 仅在同一次上游尝试至少有两次有效载荷观测、且首包时间已测得时提供，窗口为首包到最后一次有效载荷观测。单次整包读取、无起点的自动续接、前置失败等不伪造窗口。
- `duration_ms` 为非负整数，不能超过 `latency_ms - ttfb_ms`；小于一毫秒的窗口可记录为零，但不计算 TPS。没有测到时省略 duration，不能当作零耗时。
- 新 Core reporter 始终提供该元数据。对象存在时，无可用正窗口就不计输出 TPS；只有对象完全缺失的历史记录沿用 `latency_ms - ttfb_ms` 估算。明细、QueryMetrics、服务端趋势和 Panel 本地趋势使用相同资格规则。平均 TPS 仍使用 reporter 总耗时。
- HTTP 与新建 WebSocket 的尝试计时从连接建立前开始；复用 WebSocket 不重复计入旧握手。重试使用新的尝试窗口，前置处理和前次失败不进入首包后窗口。
- 这是 Core 观测的输出速率，仍受网络缓冲与下游反压影响，不是模型内部解码速度或完整客户端端到端速率。旧样本的估算偏差不能从现有数据补回；混合历史的汇总仍标为估算。
- 字段随 Management 查询、export/import、SDK/plugin usage 和 usage queue 传递。Import 保持原子校验与原有去重身份；v1/v2 payload 不能携带这个新扩展。旧 Core/Panel 可忽略可选对象，但重新导出会丢失其测量信息。

## 性能指标的 token 口径

Canonical v3 可选 `token_breakdown` 复用 SDK 的 accounting schema 2（`schema_version`、`quality`、`total_tokens`、`input`、`output`、`unclassified_tokens`）。生产者提供的 accounting 通过校验后传递；非法或与原始计数矛盾的对象降为未分类，不回退旧估算。没有 accounting 的旧 SDK 记录保持缺失。原始 `tokens`、总请求/总 token 聚合、价格输入和去重身份不变。

- `quality: complete` 时，输出 TPS 与平均 TPS 使用 `output.total_tokens`，非推理平均 TPS 使用 `output.non_reasoning_tokens`，Reasoning 占比使用 `output.reasoning_tokens / output.total_tokens`。完整分类必须满足各分桶相加等于总数，并与原始总量、输入及缓存分桶、推理量和输出字段的包含/独立关系相符。
- Gemini 的原始输出 100、推理 40 对应规范化总输出 140、非推理输出 100；OpenAI 的原始输出 140、推理 40 也对应相同的规范化值。原始输出列继续展示上游报告的字段，不在历史记录中覆盖成另一种语义。
- 对象存在但分类不完整时，不计算相关 TPS 与 Reasoning 占比，不把未知分类猜成子集；请求数、原始 token 和价格统计仍保留。对象缺失的历史记录沿用旧估算，无法追溯补出 provider 语义。
- QueryMetrics 和小时/天吞吐趋势使用同一分子；`displayedOutputTokens` 筛选使用可证明的非推理数量。Panel 的明细、汇总和本地趋势遵循相同规则，事件分析导出额外包含 `tps_output_tokens` 与 `non_reasoning_output_tokens`。原始统计 export/import 字段保持兼容。
- 导入对扩展对象进行完整 shape、整数、分桶关系和原始计数一致性校验；拒绝时不写入。v1/v2 不能携带该扩展；旧 reader 可忽略它，但往返旧 Core 会丢失分类信息。

## 压缩与执行观测

`execution_version: 1` 表示 query 支持以下维度。原有 v3 明细及队列新增可选 `execution` 对象，旧记录保持缺失。查询的 `filter` 直接接受下表字段及已有的 `upstream_transport`，按实际值精确匹配。缺失的计数无法匹配零。

当能力响应同时包含 `upstream_target_version: 1` 时，`filter.upstream_transport` 除了 `http`、`websocket` 还接受 `websocket_relay`。明细可带有 `upstream_origin` 和 `upstream_endpoint`，含义与导出规则见[请求体积与上游目标](usage-request-size.md)。旧实例不发送中继筛选值。

| 字段 | 口径 |
| --- | --- |
| `request_kind` | `inference` 为普通请求，`compaction` 来自 Responses 显式 compact 或输入触发项。携带历史检查点的普通续写仍是普通请求。 |
| `client_transport` | `http`、`sse`（HTTP 流式入口）或 `websocket`，在内层转非流式之前确定。最终上游传输继续记录在明细原有 `upstream_transport`。 |
| `compaction_mode` | `cpa` 表示进入本地摘要流程，`native` 表示原生压缩路径。仅凭第三方插件接管或未知模型不能判定方式。 |
| `summary_model` | CPA 摘要最后观测到的请求模型，来自实际模型路径、翻译后的模型或插件宿主 HTTP 请求。缺失时可采用已观测的响应模型。虚拟模型与原始计费归属保持独立。 |
| `planning_requests` | 已识别的动态 Copilot 宿主回调中，实际发往 /auto、/model/fusion 的 POST 次数。观测到推理且无规划时为 0。 |
| `inference_requests` | 同一计量记录中可识别的 Responses、compact、Chat、Messages、Gemini 生成、Interactions HTTP 发送以及已观测的 WS create/append 尝试，包含重试和失败。模型目录、凭据交换、计数请求不计入。 |

双工 WebSocket 的后续轮次分别记录推理请求数和压缩方式。steer 控制消息不单独计为推理请求。Antigravity、Meta 和 Kimi 生成摘要后先验证结果，摘要不可用的失败明细仍保留上游已报告的 Token。

v3 导入时，`execution` 可以省略。提供时必须包含 `request_kind`，只接受上表的六个原名字段。空字符串、null、大小写别名和未知成员会使整份导入返回 `usage_shape_invalid`，避免复导时丢失字段。计数可省略，显式 0 会原样保留。读取运行态时仍可忽略新增成员。

计量单元沿用既有 Usage reporter。一次客户端操作可能有多个账号或重试明细，单条记录也可能涉及多次物理请求。副模型不重复分摊同次发送。调用计数不能证明供应商实际扣费、底层部署模型或手动、自动触发来源。未经过观测点的 SDK、外部插件、转发或提前失败路径保留未知。队列原有 `is_compaction` 是会话拓扑信息，不能用来识别本次操作。

summary 和 pricing 的 `classified` 为已分类匹配条数，缺省表示零。存在压缩记录时返回 `compaction.metrics` 和 `compaction.failures`，后者按安全原因码计数，缺失归入 unknown，超过 128 种后新类别合并为 other。复用同一查询边界、时间、筛选、Token 和价格分组，不改变去重键、历史总量或 canonical v3 版本。旧 Core 可忽略可选字段，降级后重新导出会失去观测，严格逐字段恢复校验应阻止将其作为无损恢复。
