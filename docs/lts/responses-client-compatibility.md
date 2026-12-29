# Responses 客户端与多代理委派兼容

CPA 根据入口协议和实际选中的 provider 转换请求。Codex、ZCode 等客户端可以使用同一个 Responses 入口；Claude Code 的 Messages 入口继续使用对应的协议转换。客户端名称和出站 provider 是两个独立维度。

[OpenAI 公开 Responses 协议](https://developers.openai.com/api/reference/resources/responses/methods/create)包含 `tool_search`、`tool_search_call`、`tool_search_output` 和 `additional_tools`。[Responses Multi-agent Beta](https://developers.openai.com/api/docs/guides/responses-multi-agent)还公开了 `agent_message`、`multi_agent_call` 和 `multi_agent_call_output`。目标 provider 需要明确支持相应能力，或者由 CPA 转换；公开 Beta 的服务端托管多代理与 Codex 客户端的跨模型委派仍有各自的执行流程。

| 路径 | 委派消息处理 |
|---|---|
| 原生 Codex | 保留原始 `agent_message` 和加密内容，由原生路径处理。 |
| Codex → xAI/Grok、Kimi Responses | 开启下述客户端适配后，将完整明文任务转换为 `user/input_text`。仍未转换的消息在本地返回 HTTP 400。 |
| Codex → 配置了 `is-compat` 的 Codex API-key 模型 | 沿用本次已选模型的兼容设置，将符合条件的明文任务转换成普通用户消息；无法表示的委派消息返回 HTTP 400。 |
| Responses → Claude、Gemini、Chat Completions | 保留已转换任务的用户轮次。目标转换仍遇到 `agent_message` 时返回 HTTP 400，避免遗漏任务后生成成功响应。 |
| ZCode 等客户端的普通 Responses 请求 | 继续按目标协议处理消息和工具；不因工具名字类似协作工具而修改其参数加密信息。 |
| Claude Code 的 Messages 请求 | 沿用 Messages 转换路径；本功能不引入新的 Codex 委派消息。 |

Codex 多代理适配使用现有配置，默认值保持关闭：

```yaml
client:
  codex:
    optimize-multi-agent-v2: true
```

开启后，从父会话创建不携带旧加密任务历史的新子会话。适配会对已确认的协作工具声明请求明文参数，并在返回客户端时补齐本次调用的明文参数标记。HTTP、SSE 使用各自请求的证据；WebSocket 在历史拼接前捕获本轮声明，明确替换声明时重新校验。普通原生 WebSocket 按 `previous_response_id` 选择对应来源，省略父 ID 的 `response.append` 续接当前上游的最近响应；各凭据的来源独立保存，上游连接丢失时清理。启用 response steering 的双向 WebSocket 会按具体响应保留来源，使排队请求和自动后续响应使用各自的工具声明。已有加密标记、调用 ID、参数正文和无关工具保持原样。

如果返回 `agent_message cannot be sent to this provider`：

1. 确认父会话和子会话请求经过启用了上述配置的 CPA 实例。
2. 创建新子会话，让父会话重新发送明文任务。检查覆盖整个输入历史；在含有无法转换消息的原子会话中追加明文，仍可能被拒绝。
3. 需要继续使用原有加密历史时，保留其原生 Codex 路径。此开关不能解密旧任务。

这个错误属于当前请求，不能通过切换同一 provider 的账号解决。CPA 在出站前拒绝无法传达的委派，避免让上游产生无法理解任务的回复，或把本地转换问题当成凭据故障。

只在每个内容块都是非空 `input_text` 时才将委派视为可转换的明文。`encrypted_content` 也可能包装了被客户端误标的明文；字段名本身不能证明字节已经加密。CPA 仍要求明确的明文来源，因此会拒绝部分实际可读但来源无法确认的历史消息。原生 Codex 的加密历史继续保留。

## 流式 Responses 的事件边界

通过 HTTP 向 `POST /v1/responses` 返回原生 `openai-response` 流的插件，请在每个 SSE 字段后保留换行，在每个事件末尾再写一个空行。可以使用 LF、CRLF 或 CR。一次回调可以发送多个事件，也可以在字段名、UTF-8 字符或 JSON 值中间切块。Core 收到完整终帧就能结束交付，无需等插件关闭连接。

例如，以下三块拼接后是一条完整事件：

```json
["event: response.completed\n", "da", "ta: {\"type\":\"response.completed\",\"response\":{\"id\":\"resp_1\",\"status\":\"completed\",\"output\":[]}}\n\n"]
```

**旧插件升级时请检查换行。** 如果分两次发送 `event: response.completed` 和 `data: …`，中间没有换行，后者仍是事件名的一部分。Core 不再把回调边界当作换行。这类流可能没有可交付的终帧，也读不到其中的用量。内置逐行执行器会在已知行边界处还原分隔符。原生 WebSocket 继续使用消息边界。

只在流首识别一个 UTF-8 BOM。字段名从行首开始，冒号后只去掉一个 ASCII 空格。例如 `event:  response.failed` 的事件名以空格开头。多行 `data` 按顺序合并，同一事件最后一个 `event` 字段生效。真实的 `response.failed`、`response.error` 或 `error` 事件头优先于成功终帧，正文中的明确错误仍按失败处理。

当 `response.done` 正文的 `response.status` 为 `completed` 且输出为空时，交付层可以从先前的 `response.output_item.done` 恢复工具调用。已有输出保持原样。插件用量从拦截器改写前的原始数据中读取，控制字段或注释中的示例不会计入。

## 推理回放缓存的自愈重试

Claude→Codex 的推理回放缓存由 CPA 注入。上游以 `thinking_signature_invalid`（含 `invalid_encrypted_content`）拒绝请求、且该次尝试确实注入过缓存条目时，CPA 清除对应缓存，并用不注入缓存的原始客户端历史在同凭据上重试一次。判定条件全部满足才重试：失败分类命中、缓存注入成立、流式请求尚未向客户端交付任何内容（重试只发生在响应状态码检查和流交付前的缓冲扫描阶段）。重试仍失败则按原错误返回，不再重试、不换凭据、不跨模型。

客户端自带的密文不在此机制范围内：没有注入就没有可移除的 CPA 自有内容，签名错误按请求级错误原样返回。该行为不引入配置项，也不改变本文件的委派拒绝语义。

工具搜索与此开关分别控制不同能力。Claude 的工具搜索使用 `upstream.claude.tool-search` 和实际凭据能力；自定义 Claude 网关还需符合 `native-tool-search` 条件。Grok、Kimi 的能力声明继续沿用各自已有边界，开启多代理适配不会给它们声明完整的原生工具搜索支持。

已有的并行工具轮次分组、Desktop 工具补入、订阅插件转换和网页结果回放继续独立生效。Desktop 工具补入仍只作用于满足条件的主会话；它不负责恢复子代理的任务正文。声明 Claude 或 Chat Completions 输入的订阅插件使用共享请求转换与错误传播规则。声明直接接收 Responses 的插件保留自己的透传协议，宿主不根据插件名称推断它是否支持 Codex 扩展。

ZCode Coding Plan 插件声明 Claude 输入，因此 Codex 或 ZCode 的 Responses 请求先经过共享转换，再进入订阅插件。xAI/Grok 的订阅路径由内建 xAI executor 处理，在共用的 Responses 请求准备阶段完成委派检查。适配依据实际协议路径生效，订阅鉴权和客户端协议分别保留各自的处理方式。

升级后可用简单任务验收：让父代理分别创建 Grok 和 GLM 新子会话，要求原样返回 `CPA-DELEGATE-7319` 并计算 `17 + 25`。检查每个子代理收到完整任务、返回标识与 `42`，且父代理收到对应结果；启用 response steering 时还需覆盖同一连接的后续委派。

## 压缩后的历史回放

Codex 的 `compaction_trigger` 请求一次压缩，历史中的 `compaction` 本身只表示已有检查点。输入别名 `compaction_summary` 按标准项读取。`context_compaction` 有独立语义，可以没有密文，不能据此推断出现了新摘要或将其充当 V2 压缩输出。

CPA 仅解封具有自身封装格式的历史。相同胶囊在同一输入数组只展开一次，保留不同胶囊的顺序和开发者上下文角色。损坏的 CPA 数据或只有 CPA 标识却没有可用密文时返回 400。原生 Responses 路径保留原生状态，xAI 按 Grok 协议过滤，无法表示的目标丢弃外来状态。CPA 无法把原生密文还原成可携带的明文摘要。已有插件接管、展开和封包接口保持不变。

CPA 在本地生成摘要前检查可用历史。请提供完整输入，省略 `previous_response_id`。只有控制项、无法解析的引用、空媒体声明或过滤后没有可用内容的请求会返回 400。插件可接管压缩或提供自己的完整摘要请求。原生压缩沿用上游协议。

普通续聊可以在当前 WebSocket 上引用本连接仍可恢复的压缩响应。改用 HTTP、SSE 或其他连接时，请将返回的完整压缩项连同后续消息放入 `input`，去掉 `previous_response_id`。`resp_ag_compact_*` 只标识本地响应，上游无法凭该 ID 找回历史。

默认 `client.codex.compaction.prompt-profile` 为 `codex`，也可用 `legacy`。可单独设置多行 `summary-prompt` 与 `summary-prefix`。v8 管理配置读取返回 `X-CPA-Codex-Compaction: 1` 供面板判断支持状态。客户端的 `remote_compaction` 仍由客户端管理。

### 本地回归

在已安装 Codex CLI 的 macOS 或 Linux 主机上，使用空临时目录和同仓 Copilot 动态库运行以下命令。脚本使用回环模拟上游、独立 HOME 和临时 CODEX_HOME，校验工具结果、两次手动压缩、换模型、模拟阈值自动压缩、HTTP SSE 与拒绝 POST 回退的 WebSocket。模拟 Token 仅用于触发客户端行为。

```sh
export Q="$(mktemp -d)"
mkdir -p "$Q/release"
ext=so
if [ "$(uname -s)" = Darwin ]; then ext=dylib; fi
go build -o "$Q/core" ./cmd/server
go -C examples/plugin/copilot/go build -buildmode=c-shared -o "$Q/release/cpa-provider-copilot.$ext" .
for mode in default legacy custom; do
  AUDIT_MODE="$mode" python3 -B scripts/test-codex-compaction.py || exit 1
done
```
