# CodeBuddy / Copilot / Ollama Cloud / Qoder / Coding Plan 完整插件发行版

本发行版保持认证文件登记和动态插件架构：CodeBuddy/Qoder 走 PAT，Copilot 走 GitHub 设备授权或自备 `github_token`，Ollama Cloud 使用账号 API Key，Coding Plan 自 0.4.0 起使用单文件内联账号，不再读取旧的 `config_file` 引用。沿用 `pat-providers` 镜像/tag/workflow 名称以保持现有部署兼容；标准 Dockerfile、标准镜像和默认插件源不变。
这是独立的部署组合，不是对现有容器的自动升级脚本。不要将示例配置覆盖到已有生产配置。

## 提供什么

- 同一 Core 源码版本构建的 Core、CodeBuddy/Copilot/Ollama Cloud/Qoder/Coding Plan 五个 Linux 动态库，覆盖 amd64/arm64。
- [Ollama Cloud](ollama-cloud/README.md) 使用账号 API Key，支持模型发现、Chat 推理和账号额度查询。
- Coding Plan 库名/插件 ID 保持 `zcode-coding-plan.so` / `zcode-coding-plan`，不改成 `cpa-provider-*` 身份。镜像内使用说明和占位配置位于 `/opt/cpa-plugin-examples/zcode-coding-plan/`，不含真实个人值。
- 镜像不含 Node、Qoder CLI、Qoder SDK 或 runner；插件为原生 Go 动态库。
- Qoder 默认原生 `direct_openai` 并内置中国区 endpoints：不安装 Qoder CLI、不启动原生 Agent 工具、不在模式之间自动兜底；国际区实例显式覆盖 endpoint。
- 镜像内 `/opt/cpa-pat-plugins/bundle.json` 记录 Core SHA 与插件版本及平台（`runner=null`、`node_major=null`）。
- PAT、配置、日志通过挂载保存；镜像中没有账号或管理凭据。

## 使用

1. 使用 `examples/plugin/pat-providers.config.yaml` 作为新部署的配置起点，设置自己的
   `remote-management.secret-key` 和客户端 `api-keys`，通过 `CLI_PROXY_CONFIG_PATH` 指向该文件。
   示例使用兼容旧布局的字段名；已有 v8 配置保留 `management.secret-key` 和 `access.api-keys`，只合并所需的 `plugins` 设置。不要用旧布局覆盖 [v8 管理配置](../../docs/management-api-v8.md)或现有 provider、统计及访问控制设置。
2. Qoder 最小配置只需启用插件与 `auth-read` 权限：中国区 endpoints 与原生 `direct_openai` 均为内置默认值，
   模型目录按账号自动发现。上线前需要验证目标区域的 PAT、准确模型 ID、Chat/tools 及 Responses 行为。
   国际区需显式覆盖 `direct_endpoint` / `direct_models_endpoint` / `openapi_endpoint`。区域是实例级设置，PAT 表单不会写入虚构的每账号区域字段。
3. Copilot 最小配置同样只需启用插件与 `auth-read` 权限。账号登记两种方式：`github_token` 模式直接放置
   `type: copilot` 的 auth 文件，或 OAuth device 登录后由插件写入；登录状态经 Management 路由
   `/v0/management/plugins/copilot/login-info` 查询。配套 Panel `v1-lts-0.2.14` 的 OAuth 登录页已提供 Copilot 设备授权入口；自备 Token 不走设备授权。GHES 实例用
   `enterprise_domain` 或 `github_api_endpoint` 覆盖默认 github.com 端点。
4. 已正式发布扩展镜像时，设置 `CPA_PAT_IMAGE` 为相应的固定版本
   `ghcr.io/blueskyxn/cpa-core-lts:<Core-tag>-pat-providers`，执行：

   ```sh
   docker compose -f docker-compose.pat-providers.yml pull
   docker compose -f docker-compose.pat-providers.yml up -d --no-build
   ```

   首次发布前可从仓库构建，不能把尚未发布的标签当成可下载镜像：

   ```sh
   export VERSION=dev COMMIT="$(git rev-parse HEAD)"
   docker compose -f docker-compose.pat-providers.yml build
   docker compose -f docker-compose.pat-providers.yml up -d --no-build
   ```

5. Compose 默认只绑定主机 `127.0.0.1:8317`。远程使用通过 SSH 转发或已有的受保护入口访问；
   `CPA_BIND_ADDRESS` 可显式改变绑定地址，不自动开放公网管理端口。
6. 配套 Panel 必须包含 `pat_accounts` 功能。在认证文件页选择“添加 PAT 账号”，填写名称和 PAT，
   保存后按插件能力通过账号卡片获取模型、查询额度。CodeBuddy 支持流式和非流式调用。Copilot 按第 3 步登记，不使用该 PAT 表单。
   保存成功只代表认证文件登记完成，不代表供应商验证通过。已有 JSON 上传方式继续可用。
7. 更新 PAT 通过账号卡片操作；保留原文件名及无关配置。套餐查询和模型调用是独立状态，
   额度查询失败不表示余额为零；一分钟内刷新可能返回带原始数据时间的服务器缓存。

## Coding Plan 的账号配置

单文件内联账号，无需额外的私有凭据挂载或环境变量；仍需保留正常的 Core 配置与 auth 目录持久化。在 Panel 添加账号表单直接提交，或在 Auth Files 上传：

```json
{"type":"zcode-coding-plan","label":"Coding Plan","api_key":"<key>","device_id":"<device-id>","request_retry":0}
```

凭据随 auth 文件保存。默认模型为 `glm-5.3`、`glm-5.3-flash` 和 `glm-5.4`，使用 1M 上下文、128k 输出及 low/high/max 思考档。`glm-5.3` 使用 `gateway_vision` 网关识图，Flash 和 5.4 接收原生图片。通过账号 `exmodel` 或全局 `models` 显式启用 `glm-5.3-flashx`。上传前在 **Plugins → Edit config** 把 `host_logging_disabled` 设为 true（日志审计确认；请先确认宿主与外部代理已关闭原始请求/错误体日志。撤销或清除后，成功热重载会阻止后续调用）。可选 `upstream: zai` 切国际区端点。之后 Check readiness 选择账号做本地诊断；容器重建后账号随 auth 目录持久化。0.3.x 的 `config_file` 引用和 `docker-compose.coding-plan.yml` 已移除；旧账号引用与旧插件配置字段会得到明确报错。新版 Panel 要求插件 ≥0.4.0，编辑账号会移除旧引用；管理员还需清理插件配置中的旧字段。同一账号可更新 key/device ID，删除旧账号并完成请求清理后可添加替代账号。

### 从本机 ZCode 获取凭据（macOS）

在**安装了 ZCode 的 Mac 终端**执行，不是在 Core 服务器或容器里执行。下面的命令使用 macOS 自带的 `plutil`、`tee`、`pbcopy`，读取默认 `~/.zcode/v2/` 数据目录，无需 Python、jq 或其他安装。

**API key（国内 bigmodel）：**

```sh
(v=$(plutil -extract provider.builtin:bigmodel-coding-plan.options.apiKey raw -expect string "$HOME/.zcode/v2/config.json") && [ -n "$v" ] && [ "${v#enc:}" = "$v" ] && printf '%s\n' "$v" | tee /dev/tty | pbcopy)
```

国际区 z.ai 用户将 `builtin:bigmodel-coding-plan` 换成 `builtin:zai-coding-plan`；账号区域须与插件 `upstream` 的 `bigmodel` / `zai` 一致。切换命令不会修改服务器配置。

**设备标识（device ID）：**

```sh
(v=$(plutil -extract deviceMid raw -expect string "$HOME/.zcode/v2/telemetry-state.json") && [ -n "$v" ] && [ "${v#enc:}" = "$v" ] && printf '%s\n' "$v" | tee /dev/tty | pbcopy)
```

先运行 API key 命令并粘贴到表单，再运行设备标识命令，避免剪贴板被覆盖。**成功时会在终端显示完整值并复制到剪贴板，请勿录屏、截图外发或在共享终端执行。** 命令只读取文件，不修改 ZCode 配置、不上传凭据。

文件或字段不存在、不是字符串、为空或以 `enc:` 开头时，命令会在显示和复制之前停止；空值/加密检查静默停止，读取失败可能显示本地错误。不要把错误信息当作 key。请核对客户端数据目录、账号区域和已保存的账号；不同客户端版本或自定义目录不保证提供这些字段。这里读取的是已保存的 API key，不是 OAuth token，也不做解密；提取成功和 Check readiness 均不代表真实上游验证或套餐权益有效。

配套 Panel 的 Coding Plan 添加/编辑账号表单提供“从本机 ZCode 获取（macOS）”帮助区和两个“复制命令”按钮。识别浏览器为 Mac 时默认展开，其他设备仍可手动查看；识别的是浏览器设备，不是 Core 服务器。Panel 不读取本机文件、不自动执行命令，也不自动读取剪贴板中的凭据。

## Panel 配套与升级

Core 保持从 CPA-Panel-LTS 下载 `management.html` 的既有机制。发布这套功能时需要先准备包含 PAT UI 和通用插件就绪诊断（Panel PR #95）及 Coding Plan 表单（Panel PR #96）的 Panel Release，并记录验证过的 Panel tag/SHA；不能把旧 Panel 当作完整验收。
本地联调可将该 Panel 的 `dist/index.html` 作为 `management.html` 挂到 `/CLIProxyAPI/static/management.html`，
并在专用测试配置中设置 `management.disable-auto-update-panel: true`（v8）；不要改变正式实例的更新策略。

部署前按[插件版本、Schema 与升级/回滚兼容边界](../../docs/lts/pat-providers.md#插件版本schema-与升级回滚兼容边界)核对 Core、Panel 和库版本。内置插件随扩展镜像一起升级；不要在该目录使用插件商店独立覆盖升级。
标准 Compose 的 `/CLIProxyAPI/plugins` 不会遮住内置目录，但本发行版不会自动加载该标准目录中的其他插件；
需要其他插件的实例应明确整理其 `plugins.dir` 和配置，不能把本示例当作无差别替换。
回退镜像不会主动修改或删除 auth 文件。重建保留账号的前提是继续使用相同 auth 挂载。

## 独立产物与发布边界

**标签、GitHub Release、标准镜像和 PAT 扩展镜像分别核验。** Git 标签只确定源码。[标准镜像](../../.github/workflows/docker-image.yml)可在[多平台发行包](../../.github/workflows/release.yaml)之前更新 `latest`；已有 Core Release 也不能证明 PAT 附件已齐。按目标版本检查：

1. 在 [Core Releases](https://github.com/BlueSkyXN/CPA-Core-LTS/releases) 核对正式发布记录、目标平台文件、`checksums.txt` 和配套 Panel。仅有标签或 Actions 构建产物不算正式发行。
2. [PAT 工作流](../../.github/workflows/pat-provider-delivery.yml)在相关 PR 中构建、测试并生成临时产物，不发布。手动运行默认 `publish=false`；正式发布需指定已有 Core Release、显式启用 `publish`，不会移动标准 `latest`。确认 **publish 作业成功而非 skipped**。
3. 扩展镜像核对固定标签 `<Core-tag>-pat-providers` 的 manifest、目标架构和 digest；独立安装插件时核对该架构清单中的 `core_version`、`core_commit`、`platform`、插件版本和实际 ZIP 的 SHA-256。两架构分别发布，不以其中一个成功推定另一个成功。同名附件摘要不一致会停止发布，不会覆盖旧附件。

当前五插件组合在 Linux amd64、arm64 下各有五个 ZIP（合计十个），另有各自的清单和校验文件：

- `cpa-provider-<provider>_<plugin-version>_linux_<arch>.zip`：CodeBuddy、Copilot、Ollama Cloud 和 Qoder 各一个，ZIP 根目录只有 `.so`（Qoder 另含 `THIRD_PARTY_NOTICES.md`）。
- `zcode-coding-plan_<plugin-version>_linux_<arch>.zip`：根目录包含 `zcode-coding-plan.so`、README、SPEC、LICENSE 及 `auth.example.json`，没有个人配置、token、device ID 或 Node/runner。
- 清单 `transport=mixed`，`plugin_transports` 分别标明前四个插件的 `direct_openai` 兼容名称和 Coding Plan 的 `direct_anthropic`；不把所有插件误报为同一协议。
- `provider-checksums-<arch>.txt`：仅这些产物的校验值，不覆盖 Core Release 的 `checksums.txt`。
- `pat-provider-bundle-<arch>.json`：配套版本和 SHA 清单，`runner=null`、`node_major=null` 为可审计字段。

独立插件商店接入应使用 `direct` 安装计划，填写对应附件固定 URL 与 SHA-256；不要直接套用 Core 的 latest
Release 与插件版本规则。

## 验证

```sh
python3 -m unittest discover -s scripts -p 'test_*pat_providers.py'
docker build -f Dockerfile.pat-providers --build-arg COMMIT="$(git rev-parse HEAD)" -t cpa-pat:test .
python3 scripts/smoke-pat-providers.py --image cpa-pat:test
```

[容器 smoke](../../scripts/smoke-pat-providers.py)检查五个插件的注册和镜像无 Node/runner。Ollama Cloud 检查版本与认证、额度等能力声明；其余四个插件使用合成账号验证登记及重建后持久化。Coding Plan 还检查内联凭据、未选账号时不就绪、选中账号后本地就绪及诊断响应不含凭据。
容器使用 internal 网络阻止出站，Core 全局代理指向关闭的 loopback 端口，禁用远端模型目录刷新；只使用 synthetic 值，不调用供应商或证明真实模型可用。该 smoke 面向 Linux 本地 Docker daemon，直接访问检查得到的隔离网桥 IP，不依赖 internal 网络的端口发布；Docker Desktop/远端 daemon 不属于该脚本的连接方式。
真实验收另需：目标账号的模型/额度查询、实际流式调用、Responses、usage 归属、失效 PAT 提示。
