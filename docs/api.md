# HTTP API

[Gin 示例服务](../cmd/server/README.md)的前缀是 `/api`。**发消息、刷新恢复和继续阅读都用原来的 POST 地址。** 页面只需从路由或业务数据中拿到会话 ID。原请求体、运行 ID 和 SSE 帧号都可以丢失。

## 统一的 Eino 执行流程

每次生成都会调用 `CreateRun` 和 Eino ADK Runner。每个入口只负责把请求转换为 Eino 消息和模型选项，再把同一套运行事件编码为对应协议。重连订阅已有事件，完成后的历史回退直接读取结果，两者都不会再次执行 Agent。

| 客户端 | 输入 | 输出 |
| --- | --- | --- |
| AI SDK 默认 transport | `id`、`messages[].parts`、`trigger`、`messageId` | UI Message Stream v1，包含工具、补充 UI 部件和可选的 `data-interrupt` |
| Chat Completions | `messages`、`tools`、`response_format` 等 | `chat.completion` 或带 `delta` 的 chunk，以 `[DONE]` 结束 |
| Responses | `input`、`instructions`、`tools`、`text.format` 等 | `response` 对象或具名事件，包含 `sequence_number` 和终态 Response |

只需配置 `httpapi.Config{Agent: agent}` 或 `httpapi.Config{AgenticAgent: typedAgent}`。示例的 `OPENAI_PROTOCOL` 仅决定创建哪个 Eino 模型。客户端可在同一个部署上选用任一入口。业务可在 `Configure` 中读取原始请求，修改 `req.Messages`、`req.RunOptions` 或设置钩子。

客户端仅需设置 SDK 的服务地址以及**业务身份凭据**。使用 OpenAI JavaScript SDK 时，普通调用可以这样写。

```js
import OpenAI from "openai"

const client = new OpenAI({
  baseURL: "http://localhost:8080/api/v1",
  apiKey: process.env.APP_TOKEN,
})
const reply = await client.chat.completions.create({
  model: "gpt-4o",
  messages: [{ role: "user", content: "用 JSON 给出一个颜色" }],
  response_format: { type: "json_object" },
})
console.log(reply.choices[0].message.content)

const stream = await client.responses.create({
  model: "gpt-4o", input: "写一句问候", stream: true,
}, { headers: { "X-Session-ID": "example" } })
for await (const event of stream) {
  if (event.type === "response.output_text.delta") process.stdout.write(event.delta)
}
```

`X-Session-ID` 可选，只用于定位本包的执行与回放。仅当 Eino Responses 模型支持时才使用 `previous_response_id`。多租户共用上游账户时，在 `Configure` 中校验模型、函数、文件和前序响应的归属。客户端传入的工具定义只提供模型参数描述，可执行函数及审批策略由项目自己的 ADK Agent 管理。

### 参数和能力边界

- 两个 OpenAI 入口均支持单个候选、采样参数、函数工具和文本结构化输出。Chat 的 `response_format` 与 Responses 的 `text.format` 会转换成相应 Eino 模型选项。服务端已执行的工具、原始思考和中断状态不会混入 OpenAI 成功正文。为区分服务端已执行的调用，客户端工具参数分片在 ADK 确认最终调用后发出。
- Eino 的 Chat 模型支持停止词、频率和存在惩罚、`seed`、`logit_bias` 等。使用 typed Responses 模型时，Responses 入口还支持 `store:true` 和 `previous_response_id`。模型返回的 ID 保存在 `RunResult.ModelResponseID`。应用生成的本地 ID 不能充当上游存储 ID。模型实际支持的选项由具体 Eino 适配器决定。
- `n>1`、`background:true`、`logprobs:true`、OpenAI 托管工具等超出当前映射范围，返回 HTTP 400 和 `error.type=invalid_request_error`。本包提供三个生成入口，不提供上游账户的完整资源管理 API。完整列表见 [Chat](../openai/README.md) 和 [Responses](../responses/README.md)。

### AI SDK 默认重连

```js
import { DefaultChatTransport } from "ai"
import { useChat } from "@ai-sdk/react"

const { messages, sendMessage } = useChat({
  id: sessionId,
  resume: true,
  transport: new DefaultChatTransport({ api: "/api/usechat/completions" }),
})
```

保持 `id` 与业务会话一致。默认 transport 调用 `GET /api/usechat/completions/{session}/stream`。存在活动 UI 流时从头接回，无活动流时返回 204。这个入口与空 POST 共用鉴权，空 POST 还可以读取已结束的回答。关闭客户端连接只会断开订阅，要停止后台执行仍需发送 DELETE。

## 一次请求恢复页面

建议在首次发送前由业务生成会话 ID，放在页面 URL 中。这样即使首个响应头还没到达页面就被刷新，仍然知道要恢复哪个会话。业务鉴权头、Cookie 等照常发送。

```js
// 页面刷新后，只知道当前会话 ID 和使用的协议
const response = await fetch("/api/v1/responses", {
  method: "POST",
  headers: { "X-Session-ID": sessionId },
})
if (response.status === 404) {
  // 没有可恢复的回答。显示已有历史，等待用户输入。
} else if (!response.ok) {
  const { error } = await response.json()
  // run_interrupted 表示需要人工确认
  console.error(error)
} else if (response.headers.get("Content-Type")?.startsWith("text/event-stream")) {
  // 交给项目原有的 Responses SSE 解析器，替换当前助手气泡
  await readResponseStream(response.body)
} else {
  renderResponse(await response.json())
}
```

刷新时请省略 `body`。不要发送 `{}`、`null` 或重新构造上一轮问题。空 POST 是 einoai 的恢复扩展，可用原生 HTTP 调用，标准 SDK 的创建方法可能要求提供输入。无论数据来自 Redis 还是数据库，成功响应都使用对应协议的输出格式，不套 `run` 对象。

| 请求 | 行为 |
| --- | --- |
| 标准请求体，未提供 ID | 生成独立 ID 并创建新一轮。AI SDK 提供了顶层 `id` 时用该值 |
| 标准请求体，带 `X-Session-ID`，没有活动任务 | 创建会话的首轮或下一轮 |
| 标准请求体，带 `X-Session-ID`，已有活动任务 | 接回正在执行的任务。新正文不会排队，也不会再次执行模型 |
| 空 POST，带 `X-Session-ID`，任务仍在执行 | 从头重放已生成的内容，再跟随新内容 |
| 空 POST，带 `X-Session-ID`，任务已结束 | 返回最近一轮结果，Redis 未命中时调用 `LoadLatest` |
| 空 POST，没有 ID 或没有可恢复记录 | 缺 ID 返回 400，查无记录返回 404。两种情况都不调用模型 |

通常每次生成都应提供所需的完整历史。会话 ID 不会自动把数据库历史拼入模型输入。原问题和更早的对话由业务历史恢复。前端可按响应头 `X-Run-ID` 更新同一条助手消息，避免重复追加。

## 格式选择

| POST 入口 | 新请求 | 空 POST 恢复 |
| --- | --- | --- |
| `/api/usechat/completions` | AI SDK UI Message Stream v1 | 始终 SSE |
| `/api/v1/chat/completions` | 省略 `stream` 返回 Chat Completion JSON，`stream:true` 返回 SSE | 默认沿用原格式 |
| `/api/v1/responses` | 省略 `stream` 返回 Response JSON，`stream:true` 返回 SSE | 默认沿用原格式 |

Chat 和 Responses 空 POST 时可用 `Accept: application/json` 或 `Accept: text/event-stream` 显式选择格式。请求 JSON 时会等待执行结束，已结束的流也能按 SSE 重放。Chat 和 UI 流以 `[DONE]` 结尾，Responses 使用具名终态事件。恢复必须使用原协议，避免其他入口读到 UI 工具或推理事件。

```sh
base=http://localhost:8080/api

# 三种协议的首次请求
curl -iN "$base/usechat/completions" -H 'Content-Type: application/json' -H 'X-Session-ID: ui-1' \
  -d '{"messages":[{"role":"user","parts":[{"type":"text","text":"你好"}]}]}'

curl -iN "$base/v1/chat/completions" -H 'Content-Type: application/json' -H 'X-Session-ID: chat-1' \
  -d '{"model":"gpt-4o","messages":[{"role":"user","content":"你好"}],"stream":true,"stream_options":{"include_usage":true}}'

curl -iN "$base/v1/responses" -H 'Content-Type: application/json' -H 'X-Session-ID: demo' \
  -d '{"model":"gpt-4o","input":"写三行诗","stream":true}'

# 页面刷新，原请求体和所有已渲染文本都没了
curl -iN -X POST "$base/v1/responses" -H 'X-Session-ID: demo'

# 已完成的结果也能一次读成 JSON
curl -i -X POST "$base/v1/responses" -H 'X-Session-ID: demo' -H 'Accept: application/json'
```

## 局部断线与历史回退

- 页面还保留前半段时，可选传 `Last-Event-ID`，从下一帧开始接收 SSE。帧号从 0 开始，只在解析完一个完整帧后记录。建议同时携带 `X-Run-ID` 防止误用另一轮的游标。两个头任意一个存在时只恢复，不创建任务。指定的运行 ID 必须仍是该会话当前或最近的一轮。
- 页面内容已丢失时，省略帧号，清空当前助手气泡再从头渲染。HTTP 帧号与 Go 的 `SubscribeRequest.AfterEventID` 使用的 Redis Stream ID 不同。
- Redis 保留 Eino 运行事件，重放成本随已生成的事件数增长。Redis 未命中时，`Config.LoadLatest(ctx, sessionID)` 返回最近完成的 `*einoai.RunResult`，没有记录则返回 `nil, nil`。保存 `Run`（含原始 `Metadata`）、`Output`、`Usage`、`FinishReason`，以及存在时的 `UIChunks` 和 `ModelResponseID`。无需回传 `Input` 或整段 `Messages`。内部输出、工具定义和 UI 事件可能包含业务数据，请按权限管理。
- 数据库里的完整消息不保留原始 token 边界。带旧帧号时返回 409，去掉 `Last-Event-ID` 即可完整重读。Redis 故障返回 500，不会被当成缓存未命中。

## 停止、删除与人工确认

| 操作 | 调用 | 效果 |
| --- | --- | --- |
| 停止当前轮 | 对原协议地址发送 DELETE，带 `X-Session-ID` | 只移除活动轮。可带 `X-Run-ID` 防止误停下一轮 |
| 删除会话 | `DELETE /api/sessions/{session}` | 删除该会话全部 Redis 运行记录和事件 |
| 查询状态 | `GET /api/sessions/{session}` | 返回 Redis 活动轮或最近终态的 `{"run":…}`，没有时为 `{"run":null}` |
| 提交人工确认 | `POST /api/sessions/{session}` | 仅用于明确的 ADK 中断。普通断线和刷新不需要 |

```sh
# 只停止当前轮
curl -X DELETE "$base/v1/responses" -H 'X-Session-ID: demo'

# 确认要清理整个会话时才执行
curl -X DELETE "$base/sessions/demo"
```

停止和删除都先清理 Redis，成功后同步调用主项目配置的 `AfterStop(ctx, sessionID, runID)` 或 `AfterDelete(ctx, sessionID)`。未配置时仅清理 Redis。回调失败返回 500，Redis 不会自动回滚。业务操作应幂等，并为失败准备重试或补偿。已停止的一轮不会再次触发保存历史的终态回调。仅关闭浏览器连接会保留任务。

ADK 需要人工确认时，AI SDK 收到 `data-interrupt`，OpenAI 流保持连接。同步 Chat 和 Responses 返回 409 和 `error.code = "run_interrupted"`。通过状态接口读取 `run.interrupt.id` 及 `run.interrupt.targets`，再提交答案。

```sh
curl "$base/sessions/demo"
curl -X POST "$base/sessions/demo" -H 'Content-Type: application/json' \
  -d '{"interrupt_id":"本次暂停的ID","targets":{"Eino目标ID":true}}'
```

提交成功返回 202。继续读取原 SSE，或向原协议入口空 POST。重复或过期的答案返回 409。共享 Redis 的其他实例可以提交答案。检查点仍在原执行进程，进程退出后无法从数据库重启未结束的任务。

## 接入约束

- 先认证身份，再配置 `Authorize` 校验会话和操作权限。会话 ID 不是身份凭据。跨域时允许自定义请求头，并暴露 `X-Session-ID` 和 `X-Run-ID`。反向代理应关闭 SSE 缓冲。
- 会话 ID 不接受首尾空白、斜线、反斜线、控制字符、`.` 和 `..`。支持带冒号的 ID。创建与确认请求只接受一个 JSON 对象，默认上限 16 MiB，超过返回 413。
- 无效请求返回 400，授权拒绝返回 403，运行不存在返回 404，协议不匹配返回 409。上游和 Redis 错误详情不会作为正常回复发给客户端。开始输出后请检查协议错误帧。
- 示例服务另提供 `GET /ping` 用于健康检查。
