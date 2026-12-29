# einoai

在 Go 项目里把一个 Eino ADK Agent 接到 AI SDK、OpenAI Chat Completions 和 OpenAI Responses。三个入口共用同一套 Redis 运行状态、工具调用、取消和恢复逻辑。

- 只需要对话时，向对应协议的入口发一次 POST。
- 要断线续读时，保存响应头里的 `Location` 和最近收到的 SSE `id`。
- 等待人工确认时，向同一个 `Location` 提交答案。Chat 和 Responses 的同步请求会先返回 202，之后可用 `GET {Location}?result=true` 取最终 JSON。
- 要持久化会话时，在 `OnTerminated` 中保存输入、输出和累计用量。会话历史由业务方管理。

**从旧版本升级**请先看[迁移表](REFACTOR_NOTES.md)。旧版按协议重复的 sessions 路由已合并。Chat Completions 需要流式输出时，请显式传 `"stream": true`。

## 接到现有项目

要求 Go 1.25+、Redis 和 Eino。模块使用 Eino v0.9.24，支持 `adk.Agent` 和 `adk.TypedAgent[*schema.AgenticMessage]`。

```go
package chat

import (
    "net/http"

    "github.com/cloudwego/eino/adk"
    "github.com/redis/go-redis/v9"
    "github.com/xu756/einoai"
    "github.com/xu756/einoai/httpapi"
)

func Handler(db *redis.Client, agent adk.Agent) http.Handler {
    svc := einoai.NewService(db)
    return httpapi.New(svc, httpapi.Config{
        Prefix: "/api",
        Model:  "gpt-4o",
        Agent:  agent,
    })
}
```

返回值是标准 `http.Handler`。可以直接挂到 `http.ServeMux`，也可以用 `gin.WrapH` 接入 Gin。使用 Eino 新的 typed agent 时，把 `Agent` 换成 `AgenticAgent`。两者只填一个。请求的 `model` 优先，省略时采用 `Config.Model`。两者都会作为 Eino 模型选项传入。都为空时使用 Agent 自身配置，响应不会猜测模型名。

`httpapi.Config.Configure` 在创建 run 前执行，可按请求选择 agent、校验模型或设置回调。例如在上面的配置中加入以下字段。

```go
Configure: func(r *http.Request, req *einoai.CreateRunRequest) error {
    req.OnTerminated = func(ctx context.Context, result *einoai.RunResult) error {
        return historyRepo.Replace(ctx, result.Run.SessionID, result.Messages)
    }
    return nil
},
```

示例服务没有内置租户鉴权。生产项目应先在中间件中验证调用者身份，再用 `Config.Authorize` 校验会话归属和操作权限。这个回调默认关闭。创建、查询、重连、提交答案、取消和删除都经过它。创建时先校验解析出的会话 ID，若 `Configure` 改写了 ID，还会校验新值。由服务端生成临时 ID 时，业务也要处理首次授权。

```go
Authorize: func(r *http.Request, sessionID string) error {
    return sessions.CheckAccess(r.Context(), sessionID, r.Method)
},
```

`Configure` 仅在创建时运行，适合限制模型和绑定业务回调。它返回的校验错误对客户端可见。`X-Session-ID` 和 `Location` 是定位信息，不能代替鉴权。请求体默认上限为 16 MiB，包含图片等内联数据。可用 `Config.MaxBodyBytes` 调整。

## 本地运行

在仓库根目录执行，先准备 Redis 和自己的模型配置。

```sh
cp cmd/server/.env.example .env
# 编辑 .env，填写 OPENAI_API_KEY、OPENAI_BASE_URL、MODEL_NAME 以及 Redis 连接信息
go run ./cmd/server
```

`OPENAI_PROTOCOL=chat`（默认）使用 Eino 的 Chat Completions 模型。`OPENAI_PROTOCOL=responses` 使用 `agenticopenai.NewResponsesModel` 和 typed agent。两种配置都提供全部三个客户端入口。`OPENAI_BASE_URL` 填基础地址，如 `https://api.openai.com/v1`。`ENABLE_CONFIRM_TOOL=true` 启用示例确认工具。

```sh
curl -iN http://localhost:8080/api/v1/responses \
  -H 'Content-Type: application/json' -H 'X-Session-ID: demo' \
  -d '{"input":"用一句话解释 Redis Stream","stream":true}'
```

## HTTP 入口

示例服务使用 `/api` 前缀。省略 `Config.Prefix` 可直接提供 `/v1/responses` 等路径。

| 用途 | 路径 | 方法 |
| --- | --- | --- |
| AI SDK UI Message Stream | `/api/usechat/completions` | POST |
| OpenAI Chat Completions | `/api/v1/chat/completions` | POST |
| OpenAI Responses | `/api/v1/responses` | POST |
| 当前运行、清理会话 | `/api/sessions/{session}` | GET、DELETE |
| 查询或续读、提交中断答案、取消 | `/api/sessions/{session}/runs/{run}` | GET、POST、DELETE |

三个创建入口都支持 `?async=true`，返回 HTTP 202。完整示例见 [HTTP API](docs/api.md)。Responses 当前支持无状态请求、文本输出、图片和文件输入、服务端工具执行和用量统计。传入完整历史，不提供 OpenAI 托管会话或客户端自定义工具执行。

## 直接使用 Go 核心

```go
run, err := svc.CreateRun(ctx, einoai.CreateRunRequest{
    SessionID: sessionID,
    Messages:  messages, // 本次请求的完整 []*schema.Message 快照
    Agent:     agent,
})
if err != nil { return err }
events, err := svc.SubscribeEvents(ctx, einoai.SubscribeRequest{
    SessionID: run.SessionID, RunID: run.RunID,
})
if err != nil { return err }
defer events.Close()
```

`GetRun` 查询当前非终态 run，`GetRunByID` 能读到 TTL 内的终态。`ResumeRun` 只接受正在等待的中断，`CancelRun` 结束执行。`DeleteSession` 清理运行数据，不会删除业务历史。各协议也可以单独使用 [aisdk](aisdk/README.md)、[openai](openai/README.md) 或 [responses](responses/README.md)。

## 生命周期与存储

- 同一个 session 最多一个活动 run，包括等待确认的 run。Redis 原子占位，冲突可用 `errors.Is(err, einoai.ErrRunActive)` 判断。
- 请求断开只关闭订阅。run 保留请求 context 的值，受 `WithRunTimeout` 限制，默认 10 分钟，包含等待确认的时间。传非正数可关闭超时。
- Redis 保存 run 元数据、当前运行指针和事件流。流中包含工具事件与结束时的完整或部分输出。`WithRedisTTL` 默认 1 小时，非正数表示不过期。执行进程会在等待模型或人工确认期间续期，结束后按 TTL 保留。TTL 要为 Redis 延迟和进程调度留出余量。
- Eino 检查点保存在执行进程内。其他实例可通过 Redis 递交恢复数据。执行进程退出后，仍可读取留存的事件，无法接管未完成的执行。遇到失去执行进程的 run，可取消或等待 TTL。
- `OnCompleted` 仅成功时调用。`OnTerminated` 用于完成、失败和取消，可获得部分输出。删除仍在执行的会话不会触发新的历史写入回调。已执行的写入由业务自行管理。回调在执行进程内运行，错误交给 `WithCompletionErrorHandler`。业务写入请按 run ID 做幂等。
- 文本中的 `<think>` 原样传递，不解析也不删除。推理事件来自模型的结构化字段。旧模型若把私密推理写进正文，须在上游关闭这种输出或自行过滤。

## 验证

```sh
go test ./...
go test -race ./...
go vet ./...
```

默认测试使用 miniredis、真实 Eino Agent、OpenAI Go SDK 及本地模拟的模型 HTTP 服务，不需要外部 API 密钥。还可以针对独立的本地测试 Redis 验证长时间暂停、会话独占和跨实例恢复。

```sh
EINOAI_TEST_REDIS_ADDR=127.0.0.1:6379 go test -count=1 -run TestRedisPauseAcrossInstances .
```
