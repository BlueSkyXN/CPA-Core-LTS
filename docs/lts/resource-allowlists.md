# 按客户端 API key 授权上游凭据和模型

在独立运行的 CPA-Core-LTS 实例中，可以用 `access.resource-allowlists` 将认证文件、单条上游 API key 或模型保留给指定的客户端 key。每个资源可以列出一把或多把客户端 key。

## 配置

1. 在 `access.api-keys` 中配置客户端 key，或沿用已有的 key。
2. 用 Management Key 读取 `GET /v0/management/flow-control`，从 `keys` 中取得对应 key 的 `ref`。界面标签 `API Key 1`、`API Key 2` 按 `access.api-keys` 的顺序编号。关闭流控时也能读取这些引用。
3. 将规则合并到现有配置。给需要授权的上游 API key 条目设置 `credential-id`，在 `upstream-api-keys` 下引用这个名称。把示例中的引用换成实际的 `ref`。

```yaml
api-keys:
  codex:
    - name: example-codex
      base-url: https://upstream.example/v1
      keys:
        - api-key: "replace-with-your-upstream-api-key"
          credential-id: codex-team

access:
  resource-allowlists:
    auth-files:
      team.json:
        - "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
    upstream-api-keys:
      codex-team:
        - "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
        - "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"
    models:
      gpt-5.5:
        - "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
        - "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"
```

用现有的 YAML 配置流程保存，或通过 `/v8/management/config/access/resource-allowlists` 读写整段配置。v8 写接口使用同一次读取返回的 ETag，详见 [v8 Management API](../management-api-v8.md#revisions)。

## 规则如何生效

- `auth-files` 填 `oauth.auth-dir` 下的 JSON 文件名。一个文件生成多条账号记录时，所有记录共用该名单。文件改名时同步修改规则。其他 key 仍可用提供同一模型的其他授权账号。
- `upstream-api-keys` 填 `api-keys.<provider>[].keys[].credential-id`。ID 在实例内唯一，允许 1–64 个英文字母、数字、点、下划线或连字符，首字符为字母或数字。轮换上游密钥时保留 ID。若删除带规则的上游条目，在同一次配置更新中删除它的规则。Core 校验重复 ID 和无效引用后应用配置。
- 同一个上游密钥被写进多个 YAML 条目时，调用方必须满足它命中的每一份名单。轮换或撤销上游密钥时，一并处理仍在使用旧密钥的条目。
- `models` 填模型 ID，可填写对外模型名或上游实际模型 ID。保护上游实际模型时，其别名、前缀和附加 reasoning 后缀的请求也会检查。一个别名指向多个上游模型时，Core 从该 key 有权使用的目标中选择。
- 资源名按完整名称匹配，忽略大小写。未列出的资源共享，空数组 `[]` 拒绝所有客户端。一次调用命中多条规则时，所有名单都必须允许该 key。新发的客户端 key 自动受已有名单约束，轮换客户端 key 后应更新对应引用。
- 模型列表和详情只展示至少有一条授权的已注册路由的模型。直接请求受限模型返回 `403`（`resource_access_denied`），没有授权账号可用时返回正常的账号不可用错误。独立 Core 按下节规则解析 `auto`。

## auto 的选路顺序

1. 管理员显式将公开名 `auto` 绑定到模型时，只有发布该别名且调用方获准使用的账号可以接单。绑定账号不可用时返回该路由错误。
2. 没有显式别名时，`routing.auto-model.enabled` 缺省关闭，旧配置升级也关闭。此时按普通模型名匹配已发布的原生 `auto`。
3. 开启全局代选后，`routing.auto-model.candidates` 可填写有序公开名，例如 `[free]`。Core 选第一个有获准可用账号的候选，名单用尽即返回错误。未填或空列表时，在可用路由中按可信发布时间降序选择，无时间的模型排后，同分按公开名排序。

全局代选检查调用方、公开名、账号和实际上游模型。启用模型白名单的动态插件账号还须发布 `auto` 才能承接原始 `auto` 请求。配置式 API Key 渠道按候选公开名匹配。重试限于本次选中的公开模型及其授权账号。Home 模式由控制面选路。

## 运行范围

- 标准 HTTP、SSE 和 Responses WebSocket 逐次检查授权。重试和故障切换重新筛选候选目标，派发前复核所选账号与实际模型。启用规则时，Responses WebSocket 使用逐回合选路。配置变更前已建立的 Codex duplex 流若拒绝后续回合，重连后使用逐回合选路。
- Codex Live / Realtime、Muse Code 的原样转发和直接插件执行只向已获全部保留资源权限的调用方开放。Amp 转发到外部服务时要求调用方具备全部保留模型的权限。已经建立的 Live / Realtime 会话持续到关闭，收紧权限时应结束相关会话。
- Home 模式的账号选择由控制面负责，本地资源规则只用于独立 Core。日常配置通过 YAML 或现有 v8 配置 API 管理。需要同时更新上游条目和名单时，使用一次整份配置写入。

保存后用两个不同的客户端 key 查询 `/v1/models` 并请求同一模型。确认未授权 key 看不到受限模型，仍能使用公共模型。检查请求事件中的上游账号，确认重试只在授权账号内进行。

## 按客户端 Key 检查路由资格

在配套 Panel 的「观测 → 高级分析 → 资源与路由」查看当前独立实例。默认总体视图忽略调用方资源限制。选择客户端 Key 后可查看各模型的已授权账号数、当前符合条件的账号数，以及每个账号可用的模型数。点击模型查看各上游目标的排除原因、最早重试时间和流控匹配情况。账号停用后可能已退出模型目录，可切换到账号视图查找。

管理端通过 `POST /v0/management/resource-diagnostics` 查询。请求使用 Management 鉴权，JSON 正文上限 4 KiB，所有参数可省略。不得把客户端密钥原文放入请求。接口只检查本地状态，不发送推理请求、不刷新凭据、不推进模型池游标，也不占用流控名额。

| 请求字段 | 用法 |
| --- | --- |
| `key_ref` | 从响应的 `keys[].ref` 选择当前客户端引用。与流控和资源白名单共用同一引用。缺省或空字符串查看总体，未知引用返回 400。 |
| `model` | 缺省返回按公开模型统计的 `models`。指定模型时返回该模型的汇总和关联的 `accounts`，每个账号列出可解析的上游 `targets`。 |
| `view` | 传 `accounts` 时省略 `model`，按账号查询注册、授权和符合条件的模型数。包括没有注册模型的账号。权限编辑器单独使用 `directory` 读取配置目录，见下文。 |
| `protocol` | 默认 `any`。可选 `responses`、`chat`、`messages`、`gemini` 检查对话入口的已知限制。请求正文、实际协议转换和插件行为仍需在执行时确认。 |
| `offset`、`limit` | 从 0 开始，默认每页 100 项，上限 200。汇总按模型分页，明细和账号视图按账号分页。每次查询单独采样。 |

响应 `schema_version` 为 1，`sampled_at` 为采样时间，`credential_ids` 提供可选上游凭据名称。先用 `{}` 取得目录，再按需查询模型或账号。资源名单命中会影响 `authorized`，账号冷却或停用等条件还会影响 `eligible`。模型池按单条 Auth 去重，有一个目标符合条件即可。账号的 `reauth_required` 独立显示，刷新失败时当前访问令牌可能仍有效。

`request_flow` 和目标的 `flow` 分别显示请求、尝试两个阶段的匹配规则和阻塞规则。未指定调用方时，依赖身份的判断可能不完整。流控是瞬时观察，调度时仍需重新准入。预检不执行插件或预测轮询结果。动态调度、无法确定的 `auto`、未知协议兼容性和缺少注册路由见 `warnings`。返回 `partial: true` 时，部分资源或规则超出检查范围，不能据此断言账号或模型不存在。文件配置已保存但路由尚未应用同一版本时，预检可能返回 503，请稍后刷新。

### 为权限编辑器读取 Key 目录

用 `GET /v8/management/config/access/resource-allowlists` 的 ETag 作为 `If-Match`，向诊断接口单独提交 `{"view":"directory"}`。响应只包含 `schema_version`、`keys`、`credential_ids` 和 `partial`。编辑器核对响应的 ETag 后再展示编号。缺少版本时返回 428，文件已变更或版本不匹配时返回 412。两份目录各最多返回 4096 项。诊断仍接受未列出但已配置的 Key 引用，并在结果中保留所选项。
