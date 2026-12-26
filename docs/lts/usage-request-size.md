# Usage 请求体积与上游目标

每条 usage detail 可选记录本次请求的入站、出站体积和上游传输方式，用来定位与请求体大小相关的上游失败（例如某些上游区域对约 1MB 以上 HTTP 请求体返回 Envoy `upstream connect error ... remote connection failure`，而 websocket 正常）。

在 Panel 的请求明细中展开一条记录，可以查看 Core 观测到的上游地址和路径。例如，客户端请求 `POST /v1/chat/completions`，Core 转换协议后实际发往 `https://gateway.example` 的 `POST /v1/responses`。上游目标描述最后一次发送，不能据此判断请求是否已被接收。体积和目标字段均不保存请求或响应正文。

## 字段

全部为可选字段，未测量时省略（0 和空字符串不输出）。

| 字段 | 含义 |
|---|---|
| `trace_id` | 入站请求 ID，与 request log 文件名后缀一致，可用 `GET /v0/management/request-log-by-id/<trace_id>` 定位日志 |
| `size_version` | 体积字段语义版本；当前为 `1`，没有任何体积字段被测量时省略 |
| `client_request_bytes` | 客户端请求体字节数（按 `Content-Length`，解码 `Content-Encoding` 之前）；chunked 请求和 websocket 下游不测量 |
| `client_request_encoding` | 客户端请求 `Content-Encoding`，如 `zstd` |
| `upstream_transport` | 最终一次上游尝试的传输方式，取值为 `http`、`websocket` 或 `websocket_relay` |
| `upstream_origin` | 观测到的协议、主机与可选端口。省略账号信息、查询参数和片段 |
| `upstream_endpoint` | HTTP 和中继记录方法及路径，原生 WebSocket 只记录连接路径 |
| `upstream_request_bytes` | 最终一次上游请求的 payload 字节数（应用 `Content-Encoding` 之前） |
| `upstream_request_wire_bytes` | 最终一次上游请求写入连接的字节数（应用 `Content-Encoding` 之后） |
| `upstream_request_encoding` | 最终一次上游请求的 `Content-Encoding` |
| `upstream_response_bytes` | 从上游响应体或 websocket 消息读取的字节数（传输层解码之后） |

说明：

- 每次执行尝试独立记录目标，HTTP 重定向使用最后一跳，SSE 归入 HTTP。`websocket_relay` 记录的是中继消息指定的 HTTP 目标，Core 看不到中继端随后实际连接的地址。
- 无法观测、最后一跳含敏感路径或缺少有效目标时，省略地址和路径。旧记录可仅有传输方式。不会用配置的 `base_url`、入站路径或前一次尝试补齐。地址和路径可能涉及内部服务，分享导出文件前请检查。
- HTTP 路径在传输层统一测量，覆盖所有使用 usage reporter 跟踪 HTTP client 的 executor。请求体带 `Content-Encoding` 时，传输层只能看到线上字节；由 CPA 自己压缩的请求（如 Codex 出站 zstd）会在压缩点通过 `helps.WithUpstreamPayloadBytes` 登记原文大小，`upstream_request_bytes` 与 `upstream_request_wire_bytes` 同时可用。其他带编码的请求 `upstream_request_bytes` 可能缺失，此时以 `upstream_request_wire_bytes` 为准。
- 插件 executor 通过 host HTTP 出站时，selected-auth 路由与直接插件路由都使用当前执行的 usage reporter，记录 `http` 和体积。每次实际 HTTP 发送（包括重定向）替换上一次尝试；响应字节只归属各自尝试。ZCode 的签名握手会被随后的模型请求覆盖，握手阶段失败则保留该次握手的测量值。连接失败也保留已知的请求体长度；这些长度不证明请求已被上游接收。
- ZCode 插件向上游发送 HTTP 请求，SSE 流式响应仍记录 `http`；客户端通过 websocket 连接 Core 也不改变这个出站标记。此处未增加插件 websocket 出站能力或更改现有 timing/token 统计。
- Codex websocket 路径记录发送的 `response.create` 消息字节数；出站消息不压缩，payload 与线上字节相同。启用 response steering 的双工会话中，后续轮次的大小字段只记录传输方式和响应字节。`execution.inference_requests` 单独统计可识别的请求次数，不能据此推断未测量的请求字节数。
- 图片等附加模型的 usage 记录不重复携带体积，避免重复计数。

## 兼容性

- 字段为 canonical v3 export 的增量可选字段，不改变 `CanonicalExportVersion`；旧导出可直接导入，旧 Core 导入新导出时忽略这些字段。
- 导入时仅识别 `size_version: 1` 的体积字段。负数清零，编码值统一小写，含路径分隔符或过长的 `trace_id` 被清除。地址和路径需要通过与采集时一致的校验，缺失或无效时仍保留已有的有效体积。仅测得传输方式也可标记版本，不补写字节数。
- 体积、目标和 `trace_id` 不参与去重、Token 汇总或计价。
- `/v0/management/usage-queue` 事件携带同名字段（同样省略未测量值）。

## 查询与分析

- `GET /v0/management/usage/query/capabilities` 通过 `request_size_version: 1` 声明体积字段，通过 `upstream_target_version: 1` 声明目标字段和中继筛选。中继与原生 WebSocket 可分别筛选，在体积分布中都计入 WebSocket，未测得字节数时只计入未测量数。
- `POST /v0/management/usage/query/analytics` 的 `data.requestSize` 按上游请求体积分桶（下界：0、64 KiB、256 KiB、512 KiB、768 KiB、1 MiB、2 MiB），给出每桶请求数、失败数，以及 websocket 请求数和失败数；`sampleCount` 是有体积测量的请求数，`unmeasured` 是没有测量的请求数。范围内没有任何测量记录时省略该字段。

## 日志

`upstream execution failed` warn 日志在 `auth=` 之后追加最终尝试的体积，例如：

```
503 | 1.2s | upstream execution failed: provider=codex model=gpt-5.6 auth=... transport=http req_bytes=1050000 resp_bytes=91 err=...
```

`wire_bytes` 仅在与 `req_bytes` 不同时输出；`encoding` 仅在请求体有编码时输出。

## 验证

- `go test ./sdk/cliproxy/usage -run 'RequestSize|ContentEncoding'`
- `go test ./internal/runtime/executor/helps -run RequestSize`
- `go test ./internal/runtime/executor -run 'RecordsHTTPRequestSize|RecordsWebsocketRequestSize'`
- `go test ./internal/usage -run 'RequestSize|AnalyticsOmitsRequestSize'`
- `go test ./internal/redisqueue -run RequestSize`
- `go test ./internal/logging -run UpstreamRequestSize`
- `go test ./sdk/cliproxy/auth -run WarnLogUpstreamFailureIncludesUpstreamRequestSize`
