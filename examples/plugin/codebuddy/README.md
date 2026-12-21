# CodeBuddy Provider Plugin

`cpa-provider-codebuddy` is a native Go dynamic plugin for the CodeBuddy and
WorkBuddy-compatible direct HTTPS Chat Completions lane. `workbuddy` is not a
separate CPA Provider: the selected CodeBuddy CLI PAT/API key is the only
credential passed to the vendor service.

从 0.2.0 起支持流式 SSE 和普通 JSON 响应；非流式通过同一次上游 SSE 聚合完成，
不额外生成或重放请求。插件保留直接模型调用边界，不声明原生 session、workspace
tools、`codebuddy --serve`、ACP 或 execution-session closer 能力。

## Auth file

The recommended credential format is:

```json
{
  "type": "codebuddy",
  "auth_mode": "pat",
  "pat": "[REDACTED_SECRET]",
  "label": "CodeBuddy 主账号"
}
```

The existing API-key format remains accepted:

```json
{
  "type": "codebuddy",
  "auth_mode": "api_key",
  "api_key": "[REDACTED_SECRET]",
  "label": "CodeBuddy Legacy"
}
```

The selected credential is sent to Chat as both `Authorization: Bearer` and
`X-API-Key`. Catalog and billing calls use the vendor-required `X-API-Key`,
`X-Product: SaaS`, and catalog User-Agent headers. Credential values remain in
provider-owned `StorageJSON` and are never returned by readiness or Summary.

## Build

Run from this directory:

```bash
cd go
go test -count=1 ./...
go test -race -count=1 ./...
go build -buildmode=c-shared -o /tmp/cpa-provider-codebuddy.dylib .
rm -f /tmp/cpa-provider-codebuddy.h
```

Use `.so` on Linux and `.dll` on Windows. The installed dynamic-library
basename must be `cpa-provider-codebuddy` so it matches the plugin key.

## Configuration

```yaml
plugins:
  enabled: true
  dir: "plugins"
  configs:
    cpa-provider-codebuddy:
      enabled: true
      priority: 100
      permissions:
        auth-read: true # required by the read-only Summary route
      endpoint: https://copilot.tencent.com/v2/chat/completions
      catalog_endpoint: https://copilot.tencent.com/v3/config
      catalog_user_agent: CLI/2.161.0 WorkBuddy/5.8.2
      billing_endpoint: https://copilot.tencent.com/v2/billing/meter/get-user-resource
      enterprise_usage_endpoint: https://copilot.tencent.com/v2/billing/meter/get-enterprise-user-usage
      account_endpoint: https://copilot.tencent.com/v2/accounts
      payment_type_endpoint: https://copilot.tencent.com/v2/billing/meter/get-payment-type
```

`endpoint`, `catalog_endpoint`, and `billing_endpoint` are validated as
absolute HTTPS URLs. Plain HTTP is accepted only for loopback test fixtures.
`enterprise_usage_endpoint`, `account_endpoint`, and `payment_type_endpoint`
may be set to an empty string to disable that part of the Summary.

默认客户端标识按 WorkBuddy 5.8.2 内置 CLI（`@tencent-ai/codebuddy-code`
2.161.0）的 `buildUserAgent` 逆向：平台段在前、应用段在后。旧默认值
`WorkBuddy/5.3.14 WorkBuddy/5.3.14 CLI/2.115.0` 是日志合并产物的手抄串，
形状错误且版本过旧；升级时如仍配置了旧 `catalog_user_agent` 覆盖，需管理员
主动更新。已有显式 `user_agent` / `catalog_user_agent` 配置继续优先。

## Dynamic catalog

`ModelsForAuth` fetches the catalog for each credential. 厂商会按完整
User-Agent 返回不同场景；默认使用经目录接口核查的完整 WorkBuddy/CLI 标识，
不要求安装 WorkBuddy 或 CLI。已有显式 `user_agent` / `catalog_user_agent` 配置
继续优先，不会被升级覆盖。The parser prefers `cli` when
present and otherwise requires `craft`; it does not expose completion, rewrite,
image, or other task-specific entries merely because they appear in
`data.models`.

Model IDs are preserved exactly as returned. Display names are not executable
IDs, and no alias or fallback is guessed. Model metadata such as image,
reasoning, context, and output limits is advertised only when explicitly
reported by the selected catalog. 目录按凭证、endpoint、客户端标识和配置代次缓存
一分钟，并合并并发刷新。短暂网络、429、5xx 故障最多使用五分钟内的旧目录，
Summary 明确标记 `stale`；明确拒绝或空场景不会使用旧目录掩盖。

解析 `reasoning.supportedEfforts`、`defaultEffort`、`canDisableThinking`，
同时兼容旧 `reasoning.effort`。`contextWindow.defaultLength` 是默认窗口，
不会因为存在更大窗口而自动升档。相同显示名（如 `hy3` / `hy3-x`）保持不同 ID。
上游原始 `credits` 保存在 Summary 的 `catalog.hints[ID].credits_hint`，
它只是供应商提示，不是金额、每请求账单或已验证计费权限。

The selected exact ID is checked again by the executor against that
credential's last successful catalog before the Chat request is opened. A
catalog outage never substitutes the static `hy3` or
`hy3-preview-agent` list.

## Read-only account and quota Summary

Starting with 0.2.6, the plugin supports the standard read-only quota API.
Use the credential's `quota_plugin_id` for `POST /v8/management/plugins/{id}/quota`
and pass its `auth_index` in the JSON body. The response includes the plan,
total, used and remaining credits, and package balances as fractions. A
missing package or incomplete total is distinct from zero remaining credits.
The standard route shares a one-minute billing cache with Summary. Only
Summary loads account identity and catalog details.

The plugin registers:

```text
GET /v0/management/plugins/codebuddy/summary?auth_index=<AUTH_INDEX>
```

The route is protected by CPA Management authentication. It uses the existing
`host.auth.get`/`host.auth.get_runtime` callbacks, so the plugin instance must
grant `permissions.auth-read: true`.

The response contains the selected `auth_index`, file name, label, a short
credential fingerprint, account identity, payment-type plan, quota status, and
a catalog snapshot. Quota packages retain exact decimal strings and also
expose convenient numeric values; real zero is distinct from `unsupported`,
`not_configured`, or `auth_rejected`。

2026-11-14 用真实 PAT 对 `copilot.tencent.com` 实测后的额度与身份模型：

- **企业成员额度**（`get-enterprise-user-usage`）是 PAT 可访问的主额度来源，
  返回 `credit`（已用）、`limitNum`（上限）、周期与重置时间；服务端按凭据解析
  成员身份，无需额外身份头。企业凭据的 `quota.scope=enterprise_member`。
- **个人资源包**（`get-user-resource`）查 `p_tcaca` 资源包；无包凭据恒返回
  空而不报错，`unsupported / no_personal_resources` 表示"没有个人资源包"，
  不是数值零。企业额度可用时个人资源包与之一并列出，单位一致才合并总量。
- **账号身份**（`/v2/accounts`）列出同一 uid 的全部身份（企业
  `ultimate`/`pro` 与 `personal`），`lastLogin` 标当前活跃身份；`nickname`、
  `enterpriseName`、`enterpriseUserName` 为厂商返回的展示信息。凭据无企业
  身份时 `account.scope=personal`。
- **计费形态**（`get-payment-type`）作为 `plan.name` 线索（如 `free`）；
  `free` 不等于"个人免费账号"，订阅身份以 `/v2/accounts` 为准。
- 旧 `account_endpoint` 默认 `/v2/plugin/accounts` 属 OAuth 会话族，PAT 恒
  401；保留为显式覆盖形态，兼容单账号对象响应。

按 100 条/页查询有效个人资源，最多 10 页；分页不完整、重复或超限标记
`partial`，不发布错误合计。周期 `CycleCapacity*` 优先于终身 `Capacity*`；
保留 `basis` 和周期边界。`TotalDosage` 不是已使用量，不用于凑合计。
Account lookup is best-effort; if the configured account route rejects the
PAT, Summary still identifies the selected auth file and reports the safe
fingerprint fallback.

流内 usage 帧的 `usage.credit`（本请求消耗）与 `usage.quota`（模型配额水位
`percent`/`reset_at`）经 Core usage 管道透传；本插件不在 Summary 中另记会话
级账本。The response never contains a PAT, Job Token, Refresh Token, raw
upstream body, or auth-file path.

## Upstream risk-control fingerprints (verified 2026-11-15)

`copilot.tencent.com` 的 chat 通道对 system/developer 消息做内容风控（HTTP
400 / code 11128）。用真实 PAT 逐条二分实测：

- **放行**：ZCode、Qoder、Codex CLI、WorkBuddy 自身的真实系统提示词首句
  均通过；黑名单是窄名单，不是竞品全量。
- **拦截**：Claude Code 身份句（system 开头）、`Main branch (you will
  usually use this for PRs)` 与 Claude Code 反馈指引（任意位置）、
  `x-anthropic-billing-header:` 文本（任意位置）、DeepSeek Harness 身份句
  （system 开头）。user 消息中的同串放行。
- **角色闸门**：`developer` 角色本身即被拒（中性内容同样 11128），与内容
  风控无关；插件在出站前做 developer→system 映射（内容逐字保留）。

插件对 system/developer 消息做**精确字面量**指纹清洗：命中表内已知指纹时
做最小中性化替换（如 `Main branch` → `Default branch`），未命中的文本原样
透传——不报错、不拦截、不使用泛化正则或词表。新指纹会以 11128 错误浮出
（`upstream_channel_rejected`，错误信息含自助修法），按实测补充表项即可。
指纹清单与验证记录见 `request_fingerprint.go`。

## Supported behavior

- Input/output boundary: OpenAI Chat Completions.
- Dynamic per-auth model catalog with exact ID forwarding.
- Text, image, tools, and reasoning capabilities follow the selected vendor catalog and live capability checks.
- The complete client-supplied `messages` array is preserved, including system and prior-turn context.
- 支持 `stream=true` 和 `stream=false`；均使用一次上游 SSE，保留工具片段、reasoning 和成功响应的最终 usage。两种模式都要求各 choice 有 finish reason 及 `[DONE]`；非流式聚合上限为 4 MiB。
- SSE 按完整事件解析，支持分片、多行 `data:`、LF/CRLF/CR 和 UTF-8 BOM；单行上限 1 MiB、事件上限 4 MiB。
- `event:error`、业务错误码和 `finish_reason: error` 返回结构化失败。error finish 没有 usage 时继续读取尾帧；流式路径在关闭错误流前保留已取得的 usage。插件不重放生成请求。
- HTTP 401/403 直接关闭上游连接并返回鉴权失败。其余非 2xx 和非 SSE 响应最多读取 64 KiB 错误体，仅向 Core 返回错误类别与数值码。`6000–6008` / `14003` 为 429，额度或 Token 预算耗尽为 402，许可过期或未激活为 403，`11115` 为 400。
- 模型显式 `compat.maxTokensField` 优先；缺失时沿用 WorkBuddy 的旧 OpenAI 模型前缀规则选择 `max_completion_tokens`。未知模型保留客户端字段，显式同时提供两个上限时保持原请求。
- Upstream SSE must terminate with `data: [DONE]`.
- Downstream disconnect and explicit execution cancellation close the host-owned upstream stream.
- OpenAI Responses clients use CPA's existing Responses-to-Chat translation; the plugin itself remains a Chat provider.

CLI-native workspace sessions, skill discovery, MCP configuration, and native
Agent tool execution remain outside this direct plugin boundary.

## 协议参考与诊断

0.2.1 的主要协议依据是 WorkBuddy 5.8.2 随附 CLI（product commit
`b8f6c953610cb16e2bd275c003ded4bc315ec528`）的 ModelProvider、错误枚举和
MaxTokensFieldRule。API Key 推理同时携带 `X-API-Key` 与 Bearer，与该客户端一致。
客户端身份和 endpoint 继续由插件配置指定；模型名单仍按所选 Key 的 `cli` / `craft`
目录隔离。消息角色、提示词和模型 ID 按原请求保留。

readiness 检查本地配置和凭据格式；远端目录可通过刷新模型查询验证。真实推理、缓存
命中和企业扣费需分别验收。非流式执行若返回错误，现有错误 RPC 只能报告失败与账号
归属，usage 标记为 `unavailable`；流式错误之前已收到的 usage 仍由 Core 记录。

## 企业账号与后续 OAuth

PAT/API Key 可查询供应商授权的企业成员额度。查询使用所选账号，不切换推理凭证或计费身份。企业成员额度与公司总池的范围不同。原生 OAuth 登录尚未实现。
实现范围和验收条件见 [PAT Provider 指南](../../../docs/lts/pat-providers.md)。

本地动态库到 Core 的统计回归：在仓库根运行
`go test -count=1 ./test -run TestCodeBuddyDynamic`（需要 Unix + CGO；不与 race 动态加载混跑）。
