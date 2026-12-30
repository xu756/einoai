# einoai

用 Go 和 Eino ADK 为前端提供一个 **AG-UI 1.0** 接口。前端发起对话、接收卡片、回答审批和刷新续读都使用 `POST /api/agent`。模型、工具和执行流程由 Eino 管理。Redis 保存运行状态、事件流和人工中断的检查点。

[接口与事件](docs/api.md) · [Gin 完整示例](cmd/server/README.md) · [迁移说明](REFACTOR_NOTES.md) · [JavaScript 客户端测试](integration/sdk/roundtrip.mjs)

## 先跑一次

需要 Go 1.25 及以上、可连接的 Redis 和模型服务。`cmd/server` 有独立的 `go.mod`，通过 `replace` 引用本地根模块。

```sh
cd cmd/server
cp .env.example .env
# 填写 OPENAI_API_KEY、MODEL_NAME，检查 REDIS_ADDR 和 OPENAI_BASE_URL
go run .
```

在另一个终端发送 AG-UI 请求。每次发新消息或提交人工答复都生成新的 `runId`。`threadId` 在整个会话内保持不变。

```sh
url=http://127.0.0.1:8080/api/agent
curl -N "$url" -H 'Content-Type: application/json' \
  -d '{"threadId":"demo","runId":"r1","messages":[{"id":"u1","role":"user","content":"介绍一下 Redis Stream"}]}'

# 刷新后只知道会话 ID，也能恢复最近一次任务
curl -N -X POST "$url" -H 'X-Session-ID: demo'
```

页面断开后，服务端仍会执行 Agent。空 POST 从头回放最近任务，随后接上实时输出。等待用户决定时会重现审批问题。任务结束后仍以 SSE 回放。只想补收缺失的事件，可以在保留页面状态的前提下传 `Last-Event-ID` 和 `X-Run-ID`。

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

先由业务中间件认证用户，再用 `Authorize` 核对会话归属。首次请求可由业务系统分配全局唯一的 `threadId`。会话 ID 本身无法证明访问权限。多轮会话应由前端发送需要的消息历史，或由业务层在 `Configure` 中加载并去重。

## 浏览器接入

示例使用 `@ag-ui/client@1.0.9`。`pendingInterrupts` 来自 Agent 的中断事件。下面只处理一个布尔确认，多个问题或表单的处理见[人工恢复](docs/api.md#人工恢复)。

```js
import { HttpAgent } from '@ag-ui/client'

const agent = new HttpAgent({ url: '/api/agent', threadId: 'demo-approval' })
agent.addMessage({ id: crypto.randomUUID(), role: 'user', content: '请调用 confirm 工具询问我是否继续' })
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

使用 Gin 示例时设置 `ENABLE_CONFIRM_TOOL=true` 并选用支持工具调用的模型。用户点击拒绝会把 `false` 交给 Eino 继续处理。若要放弃整个任务，发送 `status: "cancelled"`。

## 运行边界

- 普通刷新只订阅 Redis 事件，不会重新调用模型。等待人工输入时，Eino 检查点和聚合结果都保存在 Redis，原进程退出后可由兼容的实例恢复。
- 检查点在 Eino 主动中断时产生。生成过程中服务进程突然崩溃，已经保存的事件可供读取，正在执行的模型请求无法自动从某个 token 接着运行。
- 默认每段执行上限 10 分钟，等待人工输入保留 24 小时，完成后的回放保留 1 小时。长期历史由业务数据库维护，接入 `OnCompleted` 和 `LoadLatest` 即可回放已完成结果。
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
