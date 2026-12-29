# Ollama Cloud 模型别名、推理强度和用量明细

以下示例使用 Ollama Cloud 插件 `0.1.3` 和 V8 配置。

## 客户端接口与工具续接

Core 根据客户端接口选择 Ollama Cloud 的上游路径。通过插件导入的 `ollama-cloud` 账号自动启用这条路径。手动配置的同名 OpenAI 兼容渠道保留原有行为。

| 客户端入口 | 默认上游路径 | Payload 的目标 `protocol` |
| --- | --- | --- |
| Chat Completions | `/v1/chat/completions` | `openai` |
| Responses | `/v1/responses` | `openai-response` |
| Anthropic Messages | `/v1/messages` | `claude` |

如果原先用 `protocol: openai` 统一修改请求，升级后请按表核对 Responses 和 Messages 的规则及字段名。可以在请求明细中查看实际的上游路径。模型别名、认证索引和推理强度沿用原有配置。

**工具续接**时，客户端要把上一轮工具调用和执行结果一起发回，并保持调用 ID 一致。Responses 使用完整的 `input` 历史，Messages 在助手消息中放入 `tool_use`，在用户消息中放入 `tool_result`。仅提供 `previous_response_id` 或 `conversation` 无法让 Ollama Cloud 找回历史。Core 在本地无法补齐上下文时会要求客户端重发完整历史。请使用同步工具，并把推理强度放在请求级字段中。

客户端声明自定义 `apply_patch` 时，Core 把声明、工具选择和历史转换为函数格式，再把上游返回的补丁和流式事件还原成 `custom_tool_call`。普通同名函数保留函数格式。客户端执行的 `tool_search`、`additional_tools`、`shell` 和其他自定义工具使用现有 Chat 转换器。该路径只回放历史中实际提供的推理，缺失时省略，不补 `[reasoning unavailable]`，也不借用上一轮的推理。

协议选择在请求发出前完成。上游报错、流中断或补丁解析失败时，执行器不会换接口再发一遍。`/v1/responses/compact` 和 `compaction_trigger` 默认由 Core 通过 Chat 生成摘要，后续请求可携带返回的压缩项继续对话。

## 1. 让 OAuth 模型别名生效

旧版插件把账号登记为普通 API Key，Core 在选择 OAuth 模型别名时会跳过它。新版插件让 `ollama-cloud` 账号参与 OAuth 路由。访问 Ollama Cloud 仍使用原有 API Key，无需重新添加账号或进行网页登录。按 `auth-kind: apikey` 筛选过该渠道的流控和 Payload 规则，请检查是否需要改为 `oauth`。

在管理面板的「认证文件」中打开「OAuth 模型别名」，选择 `ollama-cloud`。复制该账号模型列表中的完整 ID，填写客户端要使用的别名。以下 V8 配置让客户端可以使用 `flash`，也保留原模型名。把示例合并到现有配置的同名节点，避免覆盖其他渠道。

```yaml
config-version: 8
oauth:
  model-alias:
    ollama-cloud:
      - name: "deepseek-v4.1-flash:1214"
        alias: "flash"
        fork: true
        force-mapping: true
```

- `fork: true` 同时列出原名和别名。只想展示别名时可关闭。
- `force-mapping: true` 让响应的模型字段使用客户端别名。发给上游的请求仍使用原模型 ID。
- 单个账号可在认证文件中配置 `model_aliases`。对于同一客户端别名，所选账号的配置优先于渠道配置。
- 账号配置了 [`model_policy`](oauth-model-policy.md) 时，Core 在注册别名前按上游原名筛选模型。首次启动和热更新都适用。

保存后刷新模型列表，确认 `flash` 和原模型 ID 同时可见。使用别名调用后，可在请求明细核对请求模型、上游模型和认证索引。

升级前请保留现有配置、认证文件、插件和[完整用量备份](usage-query-v1.md#备份与恢复核验)。使用旧版 Schema 14 宿主时，请先升级到支持 Schema 16 的 Core，再加载同一发行版的插件，或直接切换到配套的 [PAT 镜像](../../examples/plugin/PAT_DOCKER.md)。

## 2. 为什么会看到“历史 / 未知”和推理 Token 为 0

旧版插件注册动态模型时缺少推理能力信息，部分请求中的强度会被 Core 移除。旧统计也会把未上报的推理 Token 写成 0。升级后，面板分别展示最终请求采用的强度设置和上游报告的计数。

| 可核对的信息 | 推理强度 | 推理 Token |
| --- | --- | --- |
| 最终请求未指定强度，上游没有报告计数 | 上游默认 | 未上报 |
| 最终请求指定 `xhigh`，上游明确报告 0 | xhigh | 0 |
| 最终请求指定 `max`，上游报告 37 | max | 37 |
| 最终请求指定 `high`，计数字段无效 | high | 计量无效 |
| 旧记录没有强度和计量证据，只存了 0 | 历史 / 未知 | 历史 / 未知 |

历史记录已有的强度和正数计数继续显示。缺少原始证据的旧零值无法追溯。看到推理文本也不能据此推算推理 Token。

## 3. 为全部动态模型指定 xhigh 或 max

Ollama Cloud 动态发现的模型都可以通过 CPA 请求 `xhigh` 和 `max`，无需逐个添加白名单。客户端可直接使用 `flash(xhigh)` 或 `flash(max)`，也可以按接口传参。

| 客户端接口 | 请求中的强度字段 |
| --- | --- |
| Chat Completions | `"reasoning_effort": "xhigh"` |
| Responses | `"reasoning": {"effort": "max"}` |
| Claude Messages | `"output_config": {"effort": "max"}` |

流式和非流式请求沿用同一规则。模型名后缀优先于请求体中的等级。面板显示 CPA 最终发出的设置，模型实际采用的计算量和档位由上游决定。

## 4. 设置默认或强制档位，核对统计

打开「配置编辑器」的 Payload 分组，选择「推理强度」。规则匹配客户端看到的名称，忽略强度后缀，最后一条匹配规则生效。启用 `fork` 后，若两个名称都要使用同一策略，请同时列出它们。

```yaml
requests:
  reasoning-effort:
    - models: ["flash", "deepseek-v4.1-flash:1214"]
      mode: default
      effort: xhigh
```

| 策略 | 客户端未指定 | 客户端请求 low | 客户端请求 flash(xhigh) |
| --- | --- | --- | --- |
| `follow` | 上游默认 | low | xhigh |
| `default`，缺省值为 `xhigh` | xhigh | low | xhigh |
| `force`，强制为 `max` | max | max | max |

打开「请求明细」分别筛选“上游默认”和“历史 / 未知”。把推理 Token 范围设为 0 到 0 时，只应匹配明确报告 0 的记录。计数未知的记录不参与推理占比、可见输出 Token 和可见 TPS 的计算。全程 TPS、原始用量合计和费用口径不变。

筛选结果可导出 CSV 或 JSON。迁移实例请使用完整统计备份，保留原始 v3 归档，避免旧版导入器丢失新字段。详见[推理强度策略](reasoning-effort-policy.md)和[统计查询与导出](usage-query-v1.md)。
