# HTTP API

`cmd/server` 使用 `/api` 前缀。三种协议只在创建时选择，后续操作使用响应头 `Location` 中的路径。`GET /ping` 是示例服务的健康检查。

## 发起请求

```sh
base=http://localhost:8080/api

curl -iN "$base/usechat/completions" -H 'Content-Type: application/json' \
  -d '{"id":"demo","messages":[{"role":"user","parts":[{"type":"text","text":"你好"}]}]}'

curl -iN "$base/v1/chat/completions" -H 'Content-Type: application/json' \
  -d '{"messages":[{"role":"user","content":"你好"}],"stream":true,"stream_options":{"include_usage":true}}'

curl -i "$base/v1/responses" -H 'Content-Type: application/json' \
  -d '{"instructions":"回答尽量简短","input":"你好"}'
```

| 入口 | 同步默认值 | 流式结束方式 |
| --- | --- | --- |
| `POST /api/usechat/completions` | UI Message Stream v1 | finish、abort 或 error，随后 `[DONE]` |
| `POST /api/v1/chat/completions` | Chat Completion JSON | `stream:true` 返回 SSE，最后是 `[DONE]` |
| `POST /api/v1/responses` | Response JSON | `stream:true` 返回具名 SSE 事件，以终态对象结束 |

会话 ID 按 `X-Session-ID`、查询参数 `sessionId`、AI SDK 顶层 `id` 的优先级选择。均未提供时生成独立的临时 ID。每次请求应携带完整输入历史。复用会话 ID 可以互斥和查询当前运行，不会自动补充历史。

请求体只接受一个 JSON 对象。默认上限为 16 MiB，可通过 `Config.MaxBodyBytes` 调整。会话 ID 不能含斜线、反斜线、控制字符或首尾空白，也不能是 `.` 或 `..`。允许使用 `tenant:session` 这类带冒号的会话 ID。查询参数 `async`、`stream`、`result` 分别只接受一个 `true` 或 `false` 值。

创建成功会设置 `X-Session-ID`、`X-Run-ID` 和 `Location`。跨域应用需要在自己的 CORS 中间件中暴露这三个响应头。`Location` 是相对于站点根目录的路径，包含服务配置的前缀。Responses 的 `resp_…` 是协议对象 ID，管理接口使用 `Location` 中的 run ID。

## 异步运行和重连

在任一创建入口加 `?async=true`，请求体格式不变。返回 `202` 和 `{"run":{"session_id":"demo","run_id":"…","status":"queued",…}}`。不要重复提交创建请求来重连。

```sh
origin=http://localhost:8080
headers=$(mktemp)
curl -sS -D "$headers" "$origin/api/v1/responses?async=true" \
  -H 'Content-Type: application/json' -H 'X-Session-ID: demo' \
  -d '{"input":"写三行诗"}'
location=$(awk 'tolower($1)=="location:" {print $2}' "$headers" | tr -d '\r')
rm "$headers"

curl "$origin$location"
# Chat 和 Responses 可以直接获取 JSON
curl "$origin$location?result=true"
curl -N "$origin$location?stream=true"
# 假设最后完整接收的帧是 id: 3
curl -N -H 'Last-Event-ID: 3' "$origin$location"
```

- `GET {Location}` 默认返回 `{"run":…}`，包含运行状态和协议设置。`GET /api/sessions/{session}` 返回当前活动 run，没有时返回 `{"run":null}`。
- `GET {Location}?result=true` 适用于 Chat 和 Responses。排队、运行或中断时返回 `202` 和当前 run，成功时返回 `200` 和原协议 JSON。重复获取复用同一响应 ID 和创建时间。失败返回 `500`，取消状态以 `GET {Location}` 为准。不能与流式参数或游标组合。AI SDK 请用 SSE。
- `?stream=true` 或 `Accept: text/event-stream` 让 GET 从头重放并跟随实时事件。带 `Last-Event-ID` 或 `?starting_after=3` 时自动进入流模式，返回指定帧之后的内容。请求头优先。
- SSE 帧编号从 0 开始。Responses 的 `sequence_number` 与帧号一致。使用支持 SSE 字段的解析器，只在接收完整帧后推进游标。Chat 和 UI 的 `[DONE]` 也占一帧。
- 服务分批重读 Redis 事件，重建协议状态后跳过已发帧。重连不调用模型或工具，但读取成本随已有事件数增加。Go 接口 `SubscribeRequest.AfterEventID` 使用 Redis Stream ID，两套游标不可混用。
- `DELETE {Location}` 取消指定 run。`DELETE /api/sessions/{session}` 删除该会话的运行数据。两者成功返回 `202 {"ok":true}`。取消后的 run 为终态，仍可重放，不能继续执行。

## Eino 中断与恢复

连接断开时无需调用恢复接口。仅当 Agent 调用 `adk.Interrupt`、`adk.StatefulInterrupt` 或工具调用 `tool.Interrupt` 等明确暂停时，才需要提交答案。示例可开启 `ENABLE_CONFIRM_TOOL=true`。Chat 和 Responses 的同步 JSON 请求遇到中断时会返回 `202`、`Location` 和 `{"run":…}`。这是本包的扩展。使用只识别标准成功对象的 SDK 时，建议从 HTTP 层处理 `202`，或通过异步创建和共享接口管理确认。

1. 用 `GET {Location}` 查询。等待中的 `run.status` 为 `interrupted`。AI SDK 也会收到 `data-interrupt` 自定义数据帧，两个 OpenAI 协议用共享状态接口查询。
2. 读取 `run.interrupt.id` 和 `run.interrupt.targets`。后者的键是 Eino 返回的目标 ID，值是该目标公开的提示信息。
3. 向同一地址 POST 答案。下面的 ID 需要替换成实际值。`targets` 值按 JSON 解码，示例确认工具需要布尔值。自定义工具可用 `tool.GetResumeContext[bool]` 等读取。空 targets 使用 Eino 的隐式恢复语义。
4. 用 `GET {Location}?result=true` 轮询 JSON，或继续读取原有 SSE、带帧号重连。恢复请求本身仅返回 `202 {"ok":true}`。如果 Agent 再次暂停，使用新的中断 ID。

```sh
curl -X POST "$origin$location" -H 'Content-Type: application/json' \
  -d '{"interrupt_id":"本次暂停的ID","targets":{"Eino目标ID":true}}'
```

同一次暂停只能接受一次答案。确认可提交到共享 Redis 的任一实例，执行仍由原 worker 完成。执行进程退出后无法从内存检查点重启。超时、显式取消和断线续读都不会创建新的 run。

## 错误与数据边界

| 状态 | 含义 |
| --- | --- |
| 400 | 请求不合法、未知中断目标、无效游标或不支持的 Responses 字段 |
| 403 | 会话授权回调拒绝访问 |
| 404 | 指定的 run 不存在或已经过期，取消时同样检查 |
| 409 | 会话已有活动 run，或提交了过期、重复的中断答案 |
| 413 | 创建或恢复的请求体超过限制 |
| 500 | 流建立之前的服务错误或同步生成失败 |

开始输出流之前，错误使用 `{"error":{"type":"…","message":"…"}}`。流开始后按协议输出错误。模型侧失败对应 Responses 的 `response.failed`，长度或内容过滤对应 `response.incomplete`。本地取消也用 `response.incomplete` 收尾，对象状态为 `cancelled`。断开客户端只关闭本次订阅。

HTTP 查询只公开协议设置和客户端提交的 Responses metadata。上游和 Redis 的内部错误详情不会写入 HTTP 错误或 SSE，业务可通过 Go 接口查看运行失败原因。缺少终态事件的流会报告错误，客户端应检查协议错误帧。

Redis 保存临时事件和运行状态，其中可能含敏感输出、工具数据、暂停提示和业务 metadata。应用负责保护访问权限，避免把密钥放进 metadata。没有历史查询路由。
