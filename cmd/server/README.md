# 用 Gin 挂载 AG-UI

这个目录是独立的 Go 模块。`go.mod` 用 `replace github.com/xu756/einoai => ../..` 联调本地源码。根模块无需引入 Gin 或指定模型厂商。

## 启动

从仓库根目录运行以下命令。

```sh
cd cmd/server
cp .env.example .env
# 编辑 .env 后启动
go run .
```

| 配置 | 默认值或用途 |
| --- | --- |
| `HTTP_ADDR` | `127.0.0.1:8080` |
| `OPENAI_API_KEY`、`OPENAI_BASE_URL`、`MODEL_NAME` | 模型服务密钥、API 基址和模型名。在 `.env` 填写 |
| `OPENAI_PROTOCOL` | `chat` 使用 Eino ChatModel，`responses` 使用 Eino Agentic Responses 模型 |
| `ENABLE_CONFIRM_TOOL` | `false`，改为 `true` 注册演示审批的 `confirm` 工具 |
| `REDIS_ADDR`、`REDIS_PASSWORD`、`REDIS_DB` | 默认连接 `127.0.0.1:6379` 的 DB 1 |
| `RUN_TIMEOUT` | `10m`，每段 Agent 的执行上限 |
| `INTERRUPT_TTL` | `24h`，待审批状态及检查点保留时间 |
| `REDIS_TTL` | `1h`，运行数据的常规保留时间 |

`OPENAI_PROTOCOL` 只决定 [main.go](main.go) 如何构造 Eino Agent。前端始终调用 `/api/agent`。使用自建 Agent 的项目可直接传入 `httpapi.Config{Agent: myAgent}`，无需复制模型初始化代码。

## 试一次审批

打开 `ENABLE_CONFIRM_TOOL=true`，在另一个终端执行以下命令。

```sh
curl http://127.0.0.1:8080/ping
url=http://127.0.0.1:8080/api/agent
curl -N "$url" -H 'Content-Type: application/json' \
  -d '{"threadId":"approval-demo","runId":"r1","messages":[{"id":"q","role":"user","content":"请调用 confirm 工具询问我是否继续，收到确认后再回答。"}]}'
```

模型调用 `confirm` 时，[tool.go](tool.go) 中的工具会触发 Eino 中断。读取最后的 `RUN_FINISHED.outcome.interrupts[0].id`。此时可以重启服务，只需保持 Redis、模型配置和工具定义一致。

```sh
# 模拟刷新，恢复审批框
curl -N -X POST "$url" -H 'X-Session-ID: approval-demo'

# 将值换成刚才的中断 ID
interrupt_id='替换为中断ID'
curl -N "$url" -H 'Content-Type: application/json' \
  -d '{"threadId":"approval-demo","runId":"r2","messages":[],"resume":[{"interruptId":"'"$interrupt_id"'","status":"resolved","payload":true}]}'
```

工具通过 `tool.GetResumeContext[bool]` 获取答复。`true` 表示同意，`false` 表示拒绝。示例只返回决定，不产生外部业务副作用。是否真的进入审批取决于模型是否发起工具调用。可用 `go test -run TestConfirmationToolRoundTrip -v .` 在本地确定性地验证中断和恢复。

## 加到已有 Gin 项目

[router.go](router.go) 的 `mountEino` 接收现有路由组、一个共享的 `ResumableService` 和业务配置。`gin.WrapH` 保留完整 URL 路径和响应刷新能力，其他业务接口可以继续使用同一个路由组。

```go
svc := einoai.NewService(db)
group := router.Group("/api", authMiddleware)
mountEino(group, svc, httpapi.Config{
    Agent: agent,
    Authorize: checkThreadOwner,
    Configure: bindBusinessHooks,
    LoadLatest: loadLatestCompleted,
    AfterStop: removeStoppedTurn,
    AfterDelete: removeConversation,
})
```

示例中的认证和业务回调由主项目提供，签名见 [httpapi.Config](../../httpapi/handler.go)。在 Gin 中间件把已认证身份写入 `c.Request.Context()`，异步回调应使用已提取的值，避免持有会被复用的 `*gin.Context`。

演示服务默认只监听本机，未接入业务鉴权和历史数据库。对外部署前配置认证、会话归属校验和 Redis 访问控制。更多示例见[接口文档](../../docs/api.md)。
