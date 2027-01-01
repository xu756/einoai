# einoai

用 Go 和 Eino ADK 提供 **AG-UI 1.0** 对话和人工审批。浏览器只需保存 `threadId`。Redis 负责流式事件和 Eino 检查点，Gin 示例用 GORM + SQLite 保存可展示的线程和消息。

[接口与事件](docs/api.md) · [前端组件与审批](docs/frontend.md) · [Gin 完整示例](cmd/server/README.md) · [迁移说明](REFACTOR_NOTES.md) · [JavaScript 客户端测试](integration/sdk/roundtrip.mjs)

| 前端方法 | Gin 路由 | 返回 |
| --- | --- | --- |
| `stream` | `POST /api/agent/run` | AG-UI SSE |
| `getThread` | `GET /api/agent/threads/:threadId` | 运行中和等待审批时为 SSE，结束后为 JSON |
| `updateThread` | `PATCH /api/agent/threads/:threadId` | 提交 `{"title":"销售分析"}`，手动重命名 |
| `cancelRun` | `POST /api/agent/threads/:threadId/cancel` | 取消当前任务，保留线程 |
| `clearThread` | `DELETE /api/agent/threads/:threadId` | 清除 Redis 运行数据和 SQLite 记录 |
| `listThreads` | `GET /api/agent/threads?q=关键词` | 按更新时间倒序的 JSON 数组 |

## 默认启用 OpenUI、选择和确认

用 [einoai.NewChatModelAgent](chat_agent.go) 构建 Eino Agent。使用原有的 ADK 配置，`ToolsConfig` 只放业务工具。Chat 和 Responses 模型均可用，返回值仍是 Eino 的 Agent。

```go
agent, err := einoai.NewChatModelAgent(ctx, &adk.ChatModelAgentConfig{
    Name: "assistant",
    Model: llm,
    Instruction: "你是值班助手。数据以查询结果为准。",
})
```

构造函数自动加入 `render_ui`、`ask_user` 和 `confirm_action`。迁移时删除手动注册的同名工具。要关闭或自行实现某一项，可传 `einoai.WithoutOpenUI()`、`einoai.WithoutAskUser()` 或 `einoai.WithoutConfirmAction()`。已有的第三方 Agent 可继续传给 `httpapi.Config`，服务不会修改它的工具和指令。

`@xu756/ai` 自动把当前组件签名放入 AG-UI `context`。Go 包维护固定的语法和权限规则，前端新增组件后无需同步提示词或重编译后端。只有需要新数据或操作时才增加业务工具。见 [Gin 示例](cmd/server/README.md#openui) 和 [前端配置](docs/frontend.md)。

## 先跑一次

Gin 示例需要 Go 1.25 及以上、CGO 和 C 编译器、可连接的 Redis 和模型服务。`cmd/server` 有独立的 `go.mod`，通过 `replace` 引用本地根模块。

```sh
cd cmd/server
cp .env.example .env
# 填写 OPENAI_API_KEY、MODEL_NAME，检查 REDIS_ADDR 和 OPENAI_BASE_URL
go run .
```

在另一个终端发送 AG-UI 请求。每次发新消息或提交人工答复都生成新的 `runId`。`threadId` 在整个会话内保持不变。

```sh
url=http://127.0.0.1:8080/api/agent/run
curl -N "$url" -H 'Content-Type: application/json' \
  -d '{"threadId":"demo","runId":"r1","messages":[{"id":"u1","role":"user","content":"介绍一下 Redis Stream"}]}'

# 刷新后按 threadId 加载
curl -N http://127.0.0.1:8080/api/agent/threads/demo
```

页面断开后，服务端继续执行 Agent。GET 返回的 `Content-Type` 决定前端应读取 SSE 或 JSON。重连可选携带 `Last-Event-ID` 和 `X-Run-ID`，全量重建只需要线程路径。`stream` 的请求和事件使用 AG-UI 标准。其他五个接口是配合前端的应用层线程管理接口。

## 在项目中接入 Eino

已有 `adk.Agent` 和 `*redis.Client` 时，直接挂载 `httpapi.New` 返回的 `http.Handler`。使用 `adk.TypedAgent[*schema.AgenticMessage]` 时设置 `AgenticAgent`，两种 Agent 配置只选一个。

```go
import (
    "net/http"
    "time"

    "github.com/cloudwego/eino/adk"
    "github.com/redis/go-redis/v9"
    "github.com/xu756/einoai"
    "github.com/xu756/einoai/httpapi"
)

func agentHandler(db *redis.Client, agent adk.Agent, check func(*http.Request, string) error) http.Handler {
    service := einoai.NewService(db,
        einoai.WithRunTimeout(10*time.Minute),
        einoai.WithInterruptTTL(24*time.Hour),
        einoai.WithRedisTTL(time.Hour),
    )
    return httpapi.New(service, httpapi.Config{
        Prefix: "/api", Agent: agent, Authorize: check,
    })
}
```

先由业务中间件认证用户，再用 `Authorize` 核对会话归属。首次请求可由业务系统分配全局唯一的 `threadId`。会话 ID 本身无法证明访问权限。多轮对话由前端发送累计消息。根模块不依赖 GORM。需要长期查询和线程列表时，参考 [handler.go](cmd/server/handler.go) 绑定业务存储。

## 自动命名会话

[示例](cmd/server/handler.go) 在第一条用户消息落库时保存 `einoai.FallbackTitle(message)`，默认取前 20 个字符。要开启异步命名，在 `cmd/server/.env` 设置 `TITLE_MODEL_NAME`。自建服务可以传入独立的 Eino `model.BaseChatModel`、复用基础模型或实现 [TitleGenerator](title.go)。

```go
svc := einoai.NewService(db,
    einoai.WithTitleGenerator(einoai.NewLLMTitleGenerator(titleModel)),
    einoai.WithTitleTimeout(5*time.Second),
)
```

业务库掌握线程的创建和改名记录。接入自定义存储时，在 `Configure` 中为每个新请求创建 `req.AutoTitle = &einoai.AutoTitle{Save: store.saveAutoTitle}`。在 `OnStarted` 中和首条消息一起原子写入兜底标题及生成任务 ID，只有首次写入成功才填写该任务的 `FirstMessage`。`Save(ctx, threadID, runID, title)` 按原任务 ID 和标题来源条件更新，返回 `(是否写入, 错误)`。参考 [SQLite 实现](cmd/server/history.go)。

后台任务独立于 Agent 和浏览器连接。写入成功且原执行仍在运行时，前端收到 [CUSTOM 标题通知](docs/api.md#会话标题)。任务超时或生成失败保留兜底标题。后台任务在进程内运行，进程退出后不会补跑。

## 复用选择和确认工具

`NewChatModelAgent` 默认注册[两个交互工具](interaction.go)。直接使用 ADK 自建 Agent 时，也可以单独调用 `einoai.AskUserTool()` 和 `einoai.ConfirmActionTool()`。这两个工具共享 Redis 检查点机制。`@xu756/ai` 根据 AG-UI 中断直接展示问题，无需在前端声明同名工具，也无需为显示问题公开工具调用参数和结果。

| 工具 | 参数 | 作用 |
| --- | --- | --- |
| `ask_user` | `question`、2 至 4 个带 `label` 和 `description` 的 `options`、`allowOther` | 返回 `{"answer":"用户选择"}`，可允许用户自填 |
| `confirm_action` | `action`、可选的 `target`、`reason` | 只返回 `{"approved":true}` 或 `{"approved":false}` |

写操作在业务工具内调用 `einoai.Confirm(ctx, message, state)`。首次执行将公开提示和私有状态分开保存，原样返回中断错误。恢复时先用 `tool.GetInterruptState[T]` 取出原目标，确认结果为真并通过业务权限校验后才能写入。无私有状态可传 `nil`。请勿凭模型提供的布尔值或历史工具消息授权。参考 [创建和删除任务](cmd/server/tasks.go)。

## 浏览器接入

示例使用 `@ag-ui/client@1.0.9`。`pendingInterrupts` 来自 Agent 的中断事件。下面只处理一个布尔确认，多个问题或表单的处理见[人工恢复](docs/api.md#人工恢复)。

```js
import { HttpAgent } from '@ag-ui/client'

const agent = new HttpAgent({ url: '/api/agent/run', threadId: 'demo-approval' })
agent.addMessage({ id: crypto.randomUUID(), role: 'user', content: '请调用 confirm_action 工具询问我是否继续' })
await agent.runAgent({ runId: crypto.randomUUID() })

const [question] = agent.pendingInterrupts
if (agent.pendingInterrupts.length === 1 && question.responseSchema?.type === 'boolean') {
  const approved = window.confirm(question.message)
  await agent.runAgent({
    runId: crypto.randomUUID(),
    resume: [{ interruptId: question.id, status: 'resolved', payload: approved }],
  })
}
```

Gin 示例默认启用 `confirm_action`，请选用支持工具调用的模型。用户点击拒绝会把 `false` 交给 Eino 继续处理。若要放弃整个任务，发送 `status: "cancelled"`。

## 运行边界

- 普通刷新只订阅 Redis 事件，不会重新调用模型。等待人工输入时，Eino 检查点和聚合结果都保存在 Redis，原进程退出后可由兼容的实例恢复。
- 检查点在 Eino 主动中断时产生。生成过程中服务进程突然崩溃，已经保存的事件可供读取，正在执行的模型请求无法自动从某个 token 接着运行。
- 默认每段执行上限 10 分钟，等待人工输入保留 24 小时，完成后的回放保留 1 小时。Gin 示例的历史保存在 `threads.db`。主项目可接入 `OnStarted`、`OnTerminated`、`LoadThread` 和 `ListThreads`。
- 服务端工具和推理默认隐藏。卡片、进度和状态由 Agent 通过 `einoai.UIEvent` 主动发布。示例见[卡片与状态](docs/api.md#卡片与状态)。

## 测试

```sh
go test ./...
go -C cmd/server test ./...

# 可选集成测试，使用独立的测试 Redis 和 Node.js 22+
npm --prefix integration/sdk ci
EINOAI_TEST_REDIS_ADDR=127.0.0.1:6379 EINOAI_TEST_SDK=1 go test -race -count=1 ./...
go -C cmd/server test -race -count=1 ./...
```

根模块和示例分别测试。Gin 测试通过本地 HTTP 模拟模型服务，真实调用 Eino 模型适配器、Agent 与确认工具，无需模型密钥。
