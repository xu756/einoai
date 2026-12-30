# HTTP API

示例服务的前缀是 `/api`。**发消息、刷新恢复和继续阅读都用原来的 POST 地址。** 页面只需从路由或业务数据中拿到会话 ID。原请求体、运行 ID 和 SSE 帧号都可以丢失。

## 按协议选择执行方式

| 入口 | 原生配置 | 留空时 |
| --- | --- | --- |
| Chat Completions | `cfg.ChatCompletions` | ADK 生成单个文本候选 |
| Responses | `cfg.Responses` | ADK 生成无状态 Response |
| AI SDK UI | `cfg.UseChat` | ADK 输出 UI Message Stream v1，支持工具暂停 |

`cfg.UseOpenAI("https://api.openai.com/v1", key)` 一次配置前两项。单独配置时传 `&httpapi.Endpoint{URL: 完整地址, APIKey: 服务端密钥}`。原生请求在同一个后台 worker 中执行，应用的 `Authorize`、`Configure`、运行钩子、Redis、停止和断线续读都有效。原生入口直接调用协议上游，不执行本地 ADK 工具或人工确认。必须由 ADK 审批的入口请保留 Agent 路由。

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

`X-Session-ID` 可选，指定它就能在刷新时定位该轮。会话 ID 只控制本包的执行与重放，OpenAI 的 `previous_response_id` 和 `conversation` 由原生上游处理。请求中省略模型时，可使用服务端默认模型。使用托管提示词或已有上下文时保留上游的模型选择。原生请求的模型参数及工具组合由上游验证，支持的字段和事件可随上游扩展。

原生模式只向配置好的地址发送 POST，不复制客户端的 Authorization、Cookie、会话头或查询串，也不跟随重定向。配置 `Endpoint.Transport` 可接入自己的认证和网络策略。多租户共用提供商密钥时，业务需要在 `Configure` 中校验模型、工具、文件、会话和前序响应等资源的归属。此时 `r.Body` 可读取原始请求。调整 `req.Messages` 只影响 Eino 投影，不能改写原生请求。提供商返回的有效请求错误保留状态和错误对象，密钥验证错误与内部故障会脱敏。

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

ADK 模式每次生成仍应提供所需的完整历史。会话 ID 用于定位一次执行，不会自动把数据库历史拼入模型输入。回复只含助手的输出。原问题和更早的对话由业务历史负责恢复。数据库可能已经包含当前助手消息，前端应按响应头 `X-Run-ID` 更新同一条消息，避免重复追加。

## 格式选择

| POST 入口 | 新请求 | 空 POST 恢复 |
| --- | --- | --- |
| `/api/usechat/completions` | AI SDK UI Message Stream v1 | 始终 SSE |
| `/api/v1/chat/completions` | 省略 `stream` 返回 Chat Completion JSON，`stream:true` 返回 SSE | 默认沿用原格式 |
| `/api/v1/responses` | 省略 `stream` 返回 Response JSON，`stream:true` 返回 SSE | 默认沿用原格式 |

Chat 和 Responses 空 POST 时可用 `Accept: application/json` 或 `Accept: text/event-stream` 显式选择。请求 JSON 时会等待执行结束，已结束的流也能按 SSE 重放。Chat 和 UI 流以 `[DONE]` 结尾，Responses 使用具名终态事件。原生模式默认保留上游原始 JSON 或每条 SSE 的事件名和负载，仅为传输分配新的数字帧号。显式要求切换格式时会转换已保存的结果，例如将 Responses 终态中的 `response` 提取为 JSON。由 JSON 生成的流无法还原原始分词和工具执行过程。需要精确重放请沿用原格式。恢复必须使用原协议，避免把服务端工具和推理事件暴露给其他入口。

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
- Redis 保留原始事件，重放成本随已生成的事件数增长。Redis 未命中时，`Config.LoadLatest(ctx, sessionID)` 应返回该会话最后一条已完成的 `*einoai.RunResult`，无记录返回 `nil, nil`。保存 `Run`（含原始 `Metadata`、ID、时间和状态）、`Output`、`Usage` 和 `FinishReason`，同时保留非空的 `Frames` 与 `UIChunks`。无需回传 `Input` 或整段 `Messages`。原生帧可能包含工具输出、文件、指令和上游生成的推理数据，请按业务隐私与保留策略管理。
- 原生 `Frames` 保存了准确边界，数据库重放也接受旧帧号。只保留消息的 ADK 快照会重新分片，带旧帧号时返回 409，请去掉帧号重读。Redis 连接故障返回 500，不会把服务故障当成缓存未命中。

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

原生模式结束的是这次 HTTP 调用。若上游接受 `background:true` 并返回排队结果，回放会读到该结果。查询、取消上游后台任务及删除托管资源需要调用上游自己的接口。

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
