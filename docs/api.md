# AG-UI HTTP 接口

以下路径以 `httpapi.Config{Prefix: "/api"}` 为例。空前缀时直接使用 `/agent` 和 `/sessions/{session}`。协议参考 [AG-UI HTTP 与 SSE](https://docs.ag-ui.com/spec/1.0/basic/transports/http-sse) 和 [Interrupt / Resume](https://docs.ag-ui.com/spec/1.0/basic/patterns/interrupt-resume)。

| 操作 | 请求 | 成功时 |
| --- | --- | --- |
| 发起任务、回答审批 | `POST /api/agent`，JSON 格式的 `RunAgentInput` | AG-UI 事件流 |
| 页面刷新或断线续读 | `POST /api/agent`，空请求体及 `X-Session-ID` | 回放并接上实时事件 |
| 停止运行或移除待审批任务 | `DELETE /api/agent`，指定 `X-Session-ID` | `202 {"ok":true}` |
| 删除整个会话 | `DELETE /api/sessions/{session}` | `202 {"ok":true}` |

带正文的 POST 使用标准 AG-UI 字段。空 POST、会话头、SSE 游标和 DELETE 是本包的 HTTP 扩展。普通 AG-UI 客户端无需了解这些扩展。POST 不接受查询参数。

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

- `threadId` 对应 `RunInfo.SessionID`。若同时传 `X-Session-ID`，两者必须相同。会话 ID 不能有路径分隔符、控制字符或首尾空白。
- `runId` 对应 `RunInfo.ExchangeID`，每次新运行和人工恢复都使用唯一值。`RunInfo.RunID` 是服务端内部任务 ID，跨多次人工恢复保持不变，用于检查点和业务关联。
- 同一个会话只能有一个执行中或等待输入的任务。重试最新的同一 `runId` 可以重读该段输出。运行中带另一个 `runId` 新建任务会返回 409。客户端仍应对有副作用的业务操作做持久化幂等处理。
- `context` 按用户数据传递。`state` 可在 ADK 会话键 `agui.state` 中读取，其值为 JSON 字符串。`forwardedProps` 供 `Configure` 读取。`parentRunId` 可标识父运行。
- `tools` 声明前端动作的名称、描述和参数 schema，由模型选项传入。后端工具继续在 Eino 注册。前端传入的工具声明不会自动注册可执行的 Go 工具。由 Agent 决定将哪些调用留给客户端，应避免与服务端工具重名。

## SSE 事件

成功响应为 `text/event-stream`，携带 `X-Session-ID`、`X-Run-ID`。每帧 `data` 对应一个 JSON 事件，以空行分隔。下例表示一段正常文本。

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
| `ACTIVITY_SNAPSHOT / DELTA` | 按 `messageId` 更新卡片 |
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

保留 `threadId`，新建 `runId`，把返回的 `interrupts[].id` 原样用作 `interruptId`。回答时无需再次提供原始输入，`messages` 可传空数组。

```json
{
  "threadId": "thread-42",
  "runId": "run-b",
  "messages": [],
  "resume": [{"interruptId":"example_0","status":"resolved","payload":false}]
}
```

- `false` 表示用户明确拒绝，Agent 仍能处理这个决定。`status: "cancelled"` 省略 `payload`，会取消整个任务并保留取消事件。
- 一次有多个中断时，`resume` 必须恰好覆盖全部 ID。任一项为 `cancelled` 则取消任务。布尔审批要求 JSON 布尔值，复杂表单由应用验证。中断 ID 只适用于对应的一次等待。
- 恢复请求仅返回新一段的事件。重复提交同一份请求只会有一个实例获得执行权。再次遇到中断时继续使用新的 ID 和 `runId`。

## 刷新与续读

```sh
url=http://127.0.0.1:8080/api/agent

# 页面状态全部丢失
curl -N -X POST "$url" -H 'X-Session-ID: thread-42'

# 已保留页面状态，只补收游标之后的帧
curl -N -X POST "$url" -H 'X-Session-ID: thread-42' \
  -H 'X-Run-ID: run-b' -H 'Last-Event-ID: 8'
```

浏览器使用 `fetch` 发空 POST，按 SSE 逐帧消费。不要发送 `{}`。如果前端仅保存会话 ID，重建本地视图时从第一帧开始。消息快照来自本次请求中的可见消息，服务端后加的指令和私有历史不会自动公开。

1. 优先取 Redis 当前任务，否则取最近保留的终态任务。运行中会先补历史再等待新事件。等待审批时回放到中断事件，完成后回放到结束事件。
2. 完整回放可能含多组 `RUN_STARTED` 和 `RUN_FINISHED`。前端应读到连接结束，以最后一组为准，回放历史审批和工具时禁止重复触发业务动作。
3. `Last-Event-ID` 是当前任务的 SSE 帧序号，从 0 开始，跨同一任务的恢复段连续。建议和 `X-Run-ID` 一起使用，避免切到新任务后错用旧游标。若指定的运行已变化，返回 404，可用会话 ID 从头读。
4. Redis 未命中时，若配置了 `LoadLatest`，服务会尝试从业务数据库读取最近完成的 `RunResult`，重建一段 AG-UI SSE。聚合结果不保留原始 token 边界。带旧游标时返回 409，去掉游标并重建页面。Redis 连接故障与缓存未命中分别处理。

## 卡片与状态

后端工具可以查询数据库或天气接口。由 Agent 提取允许公开的字段，通过 `CustomizedOutput` 发送 AG-UI 活动消息，前端按 `activityType` 选择本地组件。示例中的 `gen` 是 Eino 事件生成器。

```go
gen.Send(&adk.AgentEvent{Output: &adk.AgentOutput{
    CustomizedOutput: einoai.UIEvent{
        "type": "ACTIVITY_SNAPSHOT", "messageId": "weather-42",
        "activityType": "weather",
        "content": map[string]any{"city": "Tokyo", "temperature": 23},
    },
}})
```

用同一个 `messageId` 发 `ACTIVITY_DELTA` 可更新该卡片。`STATE_SNAPSHOT` 和 `STATE_DELTA` 用于共享状态。也可发送步骤、自定义及子 Agent 事件。业务方需要保证事件字段符合相应的 AG-UI schema。运行、文本和工具生命周期事件由框架生成。只有显式的 `einoai.UIEvent` 才会公开，普通 `CustomizedOutput` 不会透传。

## 停止与删除

```sh
curl -X DELETE http://127.0.0.1:8080/api/agent \
  -H 'X-Session-ID: thread-42' -H 'X-Run-ID: run-b'
curl -X DELETE http://127.0.0.1:8080/api/sessions/thread-42
```

停止操作仅移除活动任务，包括等待审批的任务。可选的 `X-Run-ID` 防止旧页面停止其他运行。删除会话则清除该会话在 Redis 中的全部运行、事件及检查点。Redis 清理成功后分别调用 `AfterStop(ctx, sessionID, runID)` 或 `AfterDelete(ctx, sessionID)`。其中 `runID` 是内部任务 ID。回调失败返回 500，Redis 清理不会回滚，业务侧应支持幂等和补偿。

## 业务接入与错误

- `Authorize` 在创建、恢复、重读、停止和删除前检查会话权限。部署在浏览器可访问的域名时，按业务需要配置认证、CORS 及请求头暴露，关闭 SSE 代理缓冲。
- `Configure` 在创建和恢复时绑定 Agent、运行选项及回调。并发请求可能多次进入配置函数，请在 `OnStarted` 做首次执行才需要的写操作。来自浏览器的角色、工具结果和状态都应按不可信输入处理。可在 `Configure` 检查或替换 `req.Messages`，服务端私有提示词留在 Agent 中。
- `OnCompleted` 接收成功结果，`OnTerminated` 接收成功、失败或取消结果。等待输入时不会触发完成回调。落库可按内部任务 ID 做幂等保存。`LoadLatest` 需返回同一会话的已完成结果，保留 `Run` 及其 `Metadata`、`Output`、`UIEvents`、`Usage` 和 `FinishReason`。找不到时返回 `nil, nil`。
- SSE 开始前返回 JSON 格式的 `{"error":"..."}`。400 表示请求无效，403 表示无访问权限，404 表示目标不存在或运行已变化，409 表示会话忙、审批已失效、检查点不匹配或旧游标不可用，413 表示正文过大，500 表示内部错误。SSE 开始后使用 `RUN_ERROR`。
