# AG-UI HTTP 接口

前端调用示例与 [ai-chat-config.ts](https://github.com/xu756/ui/blob/main/apps/playground/src/lib/ai-chat-config.ts) 对齐。`httpapi.Config{Prefix: "/api"}` 对应下表路径。`stream` 遵循 [AG-UI HTTP/SSE](https://docs.ag-ui.com/spec/1.0/basic/transports/http-sse) 和 [Interrupt / Resume](https://docs.ag-ui.com/spec/1.0/basic/patterns/interrupt-resume)。线程查询、列表、重命名、取消和删除是宿主应用的 HTTP 接口，采用 AG-UI 的消息和状态结构。

| 操作 | 请求 | 成功时 |
| --- | --- | --- |
| `stream` | `POST /api/agent/run`，提交 `RunAgentInput` | `text/event-stream` |
| `getThread` | `GET /api/agent/threads/{threadId}` | 活动或中断返回 SSE，已结束返回 JSON |
| `updateThread` | `PATCH /api/agent/threads/{threadId}` | 提交 `{"title":"销售分析"}`，手动重命名 |
| `cancelRun` | `POST /api/agent/threads/{threadId}/cancel` | `202 {"ok":true}` |
| `clearThread` | `DELETE /api/agent/threads/{threadId}` | `202 {"ok":true}` |
| `listThreads` | `GET /api/agent/threads?q=关键词` | `200`，线程摘要数组，可省略 `q` |

## 会话标题

Gin 示例在详情和列表 JSON 中返回 `title` 与 `titleSource`。`default` 表示暂无可用文本，`fallback` 取首条用户消息的前 20 个字符，`auto` 由生成器写入，`manual` 为手动命名。首条消息与兜底标题在同一事务中保存，重连、重试、后续轮次和人工恢复都不会再次发起生成。

标题写入成功时，仍在运行的原始流可以收到以下 AG-UI 事件。`thread.title.updated` 是应用约定的名称。

```json
{"type":"CUSTOM","name":"thread.title.updated","value":{"threadId":"thread-42","title":"近三个月销售统计"}}
```

已结束或已中断的流不会追加通知，下一次 `listThreads` 或已完成线程的 `getThread` 会返回数据库中的标题。客户端应按 `threadId` 更新并保护 `manual` 标题，避免重放时被覆盖。

配置 `httpapi.Config.UpdateThread` 后启用手动改名，沿用 `Authorize` 鉴权。PATCH 只接受 `title`，去除首尾空白后须为 1 至 100 个字符的单行文本。成功返回 `200 {"threadId":"thread-42","title":"销售分析","titleSource":"manual"}`，参数错误返回 400，线程不存在返回 404。生成器只能更新归属原任务的兜底标题。

## 创建与重试

```json
{
  "protocolVersion": "1.0",
  "threadId": "thread-42",
  "runId": "run-a",
  "messages": [{"id":"msg-1","role":"user","content":"查一下东京天气"}],
  "state": {"city":"Tokyo"},
  "context": [{"description":"locale","value":"zh-CN"}],
  "tools": [],
  "forwardedProps": {}
}
```

`threadId`、`runId`、`messages` 必填。默认请求上限 16 MiB，可通过 `MaxBodyBytes` 修改。普通请求需包含可用输入。`messages` 可传对话历史。用户和工具消息支持文本或内容分段，媒体可用 `image`、`audio`、`video`、`document`，能否处理相应内容取决于模型。

- `threadId` 是前端唯一的线程标识。创建与恢复放在 JSON 请求体中，其他单线程操作放在路径中。路径段用 `encodeURIComponent(threadId)` 编码，ID 不能有路径分隔符、控制字符或首尾空白。
- `runId` 对应 `RunInfo.ExchangeID`，每次新运行和人工恢复都使用唯一值。`RunInfo.RunID` 是服务端内部任务 ID，跨多次人工恢复保持不变，用于检查点和业务关联。
- 同一个会话只能有一个执行中或等待输入的任务。重试最新的同一 `runId` 可以重读该段输出。运行中带另一个 `runId` 新建任务会返回 409。客户端仍应对有副作用的业务操作做持久化幂等处理。
- `context` 按用户数据传递。后端可通过 ADK 会话键 `agui.thread_id` 读取当前对话编号。`state` 可在 ADK 会话键 `agui.state` 中读取，其值为 JSON 字符串。`forwardedProps` 供 `Configure` 读取。`parentRunId` 可标识父运行。
- `tools` 声明前端动作的名称、描述和参数 schema，由模型选项传入。后端工具继续在 Eino 注册。前端传入的工具声明不会自动注册可执行的 Go 工具。Gin 示例按名称过滤声明，通过 `agui.FrontendTools` 中间件让模型选择浏览器工具。详见[前端接入](frontend.md)。

## SSE 事件

成功响应为 `text/event-stream`，携带 `X-Run-ID`。每帧 `data` 对应一个 JSON 事件，以空行分隔。下例表示一段正常文本。

```text
id: 0
data: {"type":"RUN_STARTED","protocolVersion":"1.0","threadId":"thread-42","runId":"run-a"}

id: 1
data: {"type":"MESSAGES_SNAPSHOT","messages":[{"id":"msg-1","role":"user","content":"你好"}]}

id: 2
data: {"type":"TEXT_MESSAGE_START","messageId":"text_1","role":"assistant"}

id: 3
data: {"type":"TEXT_MESSAGE_CONTENT","messageId":"text_1","delta":"你好！"}

id: 4
data: {"type":"TEXT_MESSAGE_END","messageId":"text_1"}

id: 5
data: {"type":"RUN_FINISHED","threadId":"thread-42","runId":"run-a","outcome":{"type":"success"}}

```

| 事件 | 前端处理 |
| --- | --- |
| `RUN_STARTED` | 记录本次 `threadId` 与 `runId` |
| `MESSAGES_SNAPSHOT`、`STATE_SNAPSHOT` | 替换对应本地数据，避免把已有消息追加两次 |
| `TEXT_MESSAGE_START / CONTENT / END` | 按 `messageId` 拼接 `delta` |
| `TOOL_CALL_START / ARGS / END / RESULT` | 按 `toolCallId` 拼接参数，在调用结束后解析完整 JSON |
| `ACTIVITY_SNAPSHOT / DELTA` | 按 `messageId` 建立快照，用 `patch` 更新卡片 |
| `STEP_STARTED / STEP_FINISHED`、`STATE_DELTA`、`CUSTOM` | 更新步骤、应用 JSON Patch 或处理业务事件 |
| `RUN_FINISHED` | 检查 `outcome.type`。可能为 `success`、`interrupt`、`cancelled`。有统计时包含本段 `usage` |
| `RUN_ERROR` | 显示错误并停止等待本段输出 |

默认仅公开最终仍待前端处理、且在请求中声明的工具调用，ID 在 `outcome.pendingToolCallIds` 中。执行前核对授权，按 `toolCallId` 去重。前端处理完的结果作为 `role: "tool"`、带 `toolCallId` 的消息随下一次运行发回。人工中断则使用下节的 `resume`。

只有在确认可以向用户公开参数和结果时，才通过 `Visibility.Tool` 放行指定服务端工具。`Visibility.Reasoning` 默认关闭，启用后将结构化推理转换为 `REASONING_MESSAGE_*`。普通文本原样输出。原始 ADK 错误和检查点不会出现在事件中。

## 人工恢复

Agent 可通过 `adk.StatefulInterrupt` 暂停，工具可通过 `tool.Interrupt` 暂停。用于展示的信息可使用 `agui.Prompt`，私有状态放入 Eino 的中断状态参数。`RUN_FINISHED` 到达后本次 SSE 结束，Redis 保留待处理任务。

```json
{
  "type": "RUN_FINISHED",
  "threadId": "thread-42",
  "runId": "run-a",
  "outcome": {
    "type": "interrupt",
    "interrupts": [{
      "id": "example_0",
      "reason": "approval",
      "message": "确认提交吗？",
      "responseSchema": {"type":"boolean"}
    }]
  }
}
```

保留 `threadId`，新建 `runId`，把返回的 `interrupts[].id` 原样用作 `interruptId`。按协议带上当前累计消息和共享状态。Eino 使用 Redis 的检查点恢复执行。

```json
{
  "threadId": "thread-42",
  "runId": "run-b",
  "messages": [
    {"id":"msg-1","role":"user","content":"查一下东京天气"},
    {"id":"text_1","role":"assistant","content":"已生成报告，准备提交。"}
  ],
  "state":{"city":"Tokyo"},
  "resume": [{"interruptId":"example_0","status":"resolved","payload":false}]
}
```

- `false` 表示用户明确拒绝，Agent 仍能处理这个决定。`status: "cancelled"` 省略 `payload`，会取消整个任务并保留取消事件。
- 一次有多个中断时，`resume` 必须恰好覆盖全部 ID。任一项为 `cancelled` 则取消任务。布尔审批要求 JSON 布尔值，复杂表单由应用验证。中断 ID 只适用于对应的一次等待。
- 恢复请求仅返回新一段的事件。重复提交同一份请求只会有一个实例获得执行权。再次遇到中断时继续使用新的 ID 和 `runId`。

## 刷新与续读

```sh
base=http://127.0.0.1:8080/api/agent/threads
curl -N "$base/thread-42"
curl -N "$base/thread-42" -H 'X-Run-ID: run-b' -H 'Last-Event-ID: 8'
curl -G "$base" --data-urlencode 'q=东京'
```

- 执行中返回 SSE，先回放再接实时流。等待人工输入时，SSE 回放到 `RUN_FINISHED.outcome.interrupts` 后结束。经历过多次中断时，前面的运行合并为消息及状态快照，只有当前运行的审批可交互。
- 页面全部状态丢失时直接 GET。保留页面状态时可带最近收到的 SSE `id` 作为 `Last-Event-ID`，并使用相同的 `X-Run-ID`，避免跨运行误用游标。帧序号可能跳号，请始终使用实际收到的值。
- 运行已结束时返回完整 JSON，客户端应替换当前视图。示例通过 `LoadThread` 读取 SQLite。若服务在 Redis 发布终态后、数据库更新前退出，示例会尝试在下次读取时从仍保留的 Redis 事件修复记录。线程不存在时返回 404。GET 从不重新执行模型或工具。

已结束线程示例

```json
{
  "threadId": "thread-42",
  "title": "东京天气",
  "status": "completed",
  "state": {"city":"Tokyo"},
  "messages": [
    {"id":"u1","role":"user","content":"东京天气"},
    {"id":"a1","role":"assistant","content":"示例天气为晴。"}
  ]
}
```

列表直接返回 `AIThreadSummary[]`。匹配标题、预览、用户或助手的消息文本，`q` 中的百分号和下划线按字面匹配。`updatedAt` 使用带时区的时间字符串，`status` 为 `idle` 或 `streaming`。没有结果时返回 `[]`。如果发送了 `forwardedProps.modelId` 或 `forwardedProps.reasoningEffort`，示例会记住这两个界面选项。模型仍由服务端配置。

```json
[{"id":"thread-42","title":"东京天气","updatedAt":"2026-12-30T10:00:00Z","preview":"示例天气为晴。","status":"idle"}]
```

## 卡片与状态

后端工具可以查询数据库或天气接口。由 Agent 提取允许公开的字段，通过 `CustomizedOutput` 发送 AG-UI 活动消息，前端按 `activityType` 选择本地组件。示例中的 `gen` 是 Eino 事件生成器。

```go
gen.Send(&adk.AgentEvent{Output: &adk.AgentOutput{
    CustomizedOutput: einoai.UIEvent{
        "type": "ACTIVITY_SNAPSHOT", "messageId": "weather-42",
        "activityType": "weather_card",
        "content": map[string]any{"city": "Tokyo", "temperature": 23},
    },
}})
```

用同一个 `messageId` 发 `ACTIVITY_DELTA` 可更新该卡片。`STATE_SNAPSHOT` 和 `STATE_DELTA` 用于共享状态。也可发送步骤、自定义及子 Agent 事件。[前端接入文档](frontend.md) 说明如何注册业务组件和审批按钮。业务方需要保证事件字段符合相应的 AG-UI schema。运行、文本和工具生命周期事件由框架生成。只有显式的 `einoai.UIEvent` 才会公开，普通 `CustomizedOutput` 不会透传。

## 停止与删除

```sh
curl -X POST http://127.0.0.1:8080/api/agent/threads/thread-42/cancel
curl -X DELETE http://127.0.0.1:8080/api/agent/threads/thread-42
```

取消会移除当前活动任务、回放和检查点，保留 SQLite 中已经提交的消息，线程回到 `idle`，无活动任务时返回 404。可以附带 `X-Run-ID` 防止旧页面停止别的运行。删除则清除该线程全部 Redis 数据和 SQLite 记录。Redis 先清理，成功后调用 `AfterStop` 或 `AfterDelete`。回调失败返回 500，应用需要幂等处理和补偿。

## 业务接入与错误

- `Authorize` 在创建、恢复、重读、停止和删除前检查会话权限。部署在浏览器可访问的域名时，按业务需要配置认证、CORS 及请求头暴露，关闭 SSE 代理缓冲。
- `Configure` 在创建和恢复时绑定 Agent、运行选项及回调。并发请求可能多次进入配置函数，请在 `OnStarted` 做首次执行才需要的写操作。来自浏览器的角色、工具结果和状态都应按不可信输入处理。可在 `Configure` 检查或替换 `req.Messages`，服务端私有提示词留在 Agent 中。
- `OnCompleted` 接收成功结果，`OnTerminated` 接收成功、失败或取消结果。等待输入时不会触发完成回调。落库可按内部任务 ID 做幂等保存。`LoadLatest` 需返回同一会话的已完成结果，保留 `Run` 及其 `Metadata`、`Output`、`UIEvents`、`Usage` 和 `FinishReason`。找不到时返回 `nil, nil`。
- SSE 开始前返回 JSON 格式的 `{"error":"..."}`。400 表示请求无效，403 表示无访问权限，404 表示目标不存在或运行已变化，409 表示会话忙、审批已失效、检查点不匹配，413 表示正文过大，500 表示内部错误。SSE 开始后使用 `RUN_ERROR`。
