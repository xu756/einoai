# einoai

三个 HTTP 入口共用同一个 Eino ADK Agent。AI SDK、OpenAI Chat Completions 和 OpenAI Responses 各自解析标准请求、编码 JSON 或 SSE。每次新生成都经过 Eino，统一使用业务配置、工具、人工审批和 Redis 会话。标准 SDK 可以直接创建请求，无需添加自定义请求头。

**刷新页面只需要会话 ID。** 首次请求向对应协议的地址发送标准请求体。刷新后向原地址发空 POST，传入相同的 `X-Session-ID`。无需找回请求体、响应头或前面收到的文本。

```sh
url=http://localhost:8080/api/v1/responses

# 首次发送
curl -N "$url" -H 'Content-Type: application/json' -H 'X-Session-ID: demo' \
  -d '{"input":"用一句话解释 Redis Stream","stream":true}'

# 刷新后恢复，正常结束后也可重读
curl -N -X POST "$url" -H 'X-Session-ID: demo'
```

- 正在生成时，从第一帧重放并接上实时输出。发送带正文的请求也会接回当前轮。
- 已经结束时，空 POST 获取最近一轮，带标准请求体的 POST 发起下一轮。没有记录的空请求返回 404。
- AI SDK 固定返回 SSE。Chat 和 Responses 按请求体的 `stream` 字段输出，恢复时沿用原格式。数据库回退不改变协议。
- 停止当前轮用原地址 DELETE，带 `X-Session-ID`。删除整个会话使用 `DELETE /api/sessions/{session}`。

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
    cfg := httpapi.Config{Prefix: "/api", Model: "gpt-4o", Agent: agent}
    return httpapi.New(svc, cfg)
}
```

接入时只需交给包一个 Agent。以 Responses 客户端为例，HTTP 层将 `input` 和 `instructions` 转成 Eino 消息，将采样、函数定义和结构化输出转成模型选项。ADK Runner 执行后，HTTP 层把 Eino 事件编码为 Response 对象或具名 SSE 事件。同一个 Agent 也接收 Chat Completions 和 useChat 请求。详见[接入示例](docs/api.md)。

返回值是标准 `http.Handler`。可以直接挂到 `http.ServeMux`，也可以用 `gin.WrapH` 接入 Gin。已有 Gin 项目可直接参考 [路由分组示例](cmd/server/router.go) 和 [接入步骤](cmd/server/README.md)。使用 Eino 新的 typed agent 时，把 `Agent` 换成 `AgenticAgent`。两者只填一个。请求的 `model` 优先，省略时采用 `Config.Model`。两者都会作为 Eino 模型选项传入。都为空时使用 Agent 自身配置，响应不会猜测模型名。

### 对接主项目的数据库

以下字段可选，`repo` 代表项目自己的存储实现。`OnStarted` 可在模型调用前保存用户提问，刷新时从项目历史恢复用户气泡。`OnCompleted` 保存这一轮的助手输出。Redis 未命中时才读取数据库。

```go
Configure: func(r *http.Request, req *einoai.CreateRunRequest) error {
    req.OnStarted = repo.SaveInput     // func(context.Context, *einoai.RunInfo, []*schema.Message) error
    req.OnCompleted = repo.SaveResult  // func(context.Context, *einoai.RunResult) error
    return nil
},
LoadLatest:  repo.LoadLatest,  // func(context.Context, string) (*einoai.RunResult, error)
AfterStop:   repo.DeleteTurn,  // func(context.Context, string, string) error
AfterDelete: repo.DeleteChat,  // func(context.Context, string) error
```

`SaveResult` 建议保留 `Run`（含 `Metadata`）、`Output`、`Usage`、`FinishReason`，以及存在时的 `UIChunks` 和 `ModelResponseID`。只返回最近完成的一轮，查无记录返回 `nil, nil`。停止与删除都会先清 Redis，再调用对应业务回调。详见 [HTTP API](docs/api.md)。

示例服务没有内置租户鉴权。生产项目应先在中间件中验证调用者身份，再用 `Config.Authorize` 校验会话归属和操作权限。这个回调默认关闭。创建、查询、重连、提交答案、取消和删除都经过它。创建时先校验解析出的会话 ID，若 `Configure` 改写了 ID，还会校验新值。由服务端生成临时 ID 时，业务也要处理首次授权。

```go
Authorize: func(r *http.Request, sessionID string) error {
    return sessions.CheckAccess(r.Context(), sessionID, r.Method)
},
```

`Configure` 仅在创建时运行，适合限制模型和绑定业务回调。它返回的校验错误对客户端可见。`X-Session-ID` 和 `X-Run-ID` 是定位信息，不能代替鉴权。请求体默认上限为 16 MiB，包含图片等内联数据。可用 `Config.MaxBodyBytes` 调整。

## 运行 Gin 示例

[cmd/server](cmd/server/README.md) 拥有独立的 `go.mod` 和 `go.sum`，通过 `replace` 使用仓库中的主模块。Gin 和 godotenv 仅供示例使用。准备好 Redis 后，从仓库根目录执行以下命令。

```sh
cd cmd/server
cp .env.example .env
# 编辑 .env，填写 OPENAI_API_KEY、OPENAI_BASE_URL、MODEL_NAME 以及 Redis 连接信息
go run .
```

`OPENAI_PROTOCOL` 只选择示例服务中 Eino 连接模型的方式。三个客户端入口始终同时可用。已经有 Agent 的项目可以直接使用上面的 Go 示例，无需设置这些示例环境变量。

ADK 的 `OPENAI_PROTOCOL=chat`（默认）使用 Eino 的 Chat Completions 模型。`OPENAI_PROTOCOL=responses` 使用 `agenticopenai.NewResponsesModel` 和 typed agent。两种配置都提供全部三个客户端入口。`OPENAI_BASE_URL` 填基础地址，如 `https://api.openai.com/v1`。`ENABLE_CONFIRM_TOOL=true` 启用示例确认工具。

## HTTP 入口

示例服务使用 `/api` 前缀。省略 `Config.Prefix` 可直接提供 `/v1/responses` 等路径。

| 用途 | 路径 | 方法 |
| --- | --- | --- |
| AI SDK UI Message Stream | `/api/usechat/completions` | POST、DELETE |
| OpenAI Chat Completions | `/api/v1/chat/completions` | POST、DELETE |
| OpenAI Responses | `/api/v1/responses` | POST、DELETE |
| AI SDK 默认的活动流探测 | `/api/usechat/completions/{session}/stream` | GET |
| 查看状态、提交人工确认、删除会话 | `/api/sessions/{session}` | GET、POST、DELETE |

协议格式和模型能力分别处理。例如，客户端声明的函数会通过 Eino 模型选项传入。ADK 已执行的工具保留在服务端，需要客户端执行的最终调用按各自协议返回。单次执行只生成一个候选，暂不提供后台任务、托管工具和 OpenAI 资源管理接口。各入口选项与限制见 [HTTP 文档](docs/api.md)。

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

`GetRun` 仅查询当前非终态 run，`LatestRun` 优先返回活动轮，否则返回最近终态。`GetRunByID` 能读到 TTL 内的指定运行。`ResumeRun` 只接受正在等待的中断，`CancelRun` 结束执行并保留取消记录，`StopRun` 移除指定的活动轮。`DeleteSession` 清理运行数据，不会删除业务历史。各协议也可以单独使用 [aisdk](aisdk/README.md)、[openai](openai/README.md) 或 [responses](responses/README.md)。

## 生命周期与存储

- 同一个 session 最多一个活动 run，包括等待确认的 run。HTTP 自动接回活动轮。直接调用 Go 核心时，冲突可用 `errors.Is(err, einoai.ErrRunActive)` 判断。
- 请求断开只关闭订阅。run 保留请求 context 的值，受 `WithRunTimeout` 限制，默认 10 分钟，包含等待确认的时间。传非正数可关闭超时。
- Redis 保存 run 元数据、当前和最近结束的运行指针以及事件流。流中包含工具事件与结束时的完整或部分输出。`WithRedisTTL` 默认 1 小时，非正数表示不过期。执行进程会在等待模型或人工确认期间续期，结束后按 TTL 保留。TTL 要为 Redis 延迟和进程调度留出余量。
- Eino 检查点保存在执行进程内。其他实例可通过 Redis 递交恢复数据。执行进程退出后，仍可读取留存的事件，无法接管未完成的执行。遇到失去执行进程的 run，可取消或等待 TTL。
- `OnCompleted` 仅成功时调用。`OnTerminated` 用于完成、失败和取消，可获得部分输出。删除仍在执行的会话不会触发新的历史写入回调。已执行的写入由业务自行管理。回调在执行进程内运行，错误交给 `WithCompletionErrorHandler`。业务写入请按 run ID 做幂等。
- 文本中的 `<think>` 原样传递，不解析也不删除。推理事件来自模型的结构化字段。旧模型若把私密推理写进正文，须在上游关闭这种输出或自行过滤。

## 验证

主模块和 Gin 示例分别测试。以下命令在仓库根目录执行。

```sh
go test ./...
go test -race ./...
go vet ./...

go -C cmd/server test ./...
go -C cmd/server test -race ./...
go -C cmd/server vet ./...
```

默认测试使用 miniredis、真实 Eino Agent、OpenAI Go SDK 及本地模拟的模型 HTTP 服务，不需要外部 API 密钥。还可以针对独立的本地测试 Redis 验证长时间暂停、会话独占和跨实例恢复。

```sh
EINOAI_TEST_REDIS_ADDR=127.0.0.1:6379 go test -count=1 -run TestRedisPauseAcrossInstances .
```

可选的 JavaScript 联调使用 Node.js 22+，只请求本地测试服务，依赖版本由锁文件固定。

```sh
npm ci --prefix integration/sdk --ignore-scripts
EINOAI_TEST_SDK=1 go test -count=1 -run TestJavaScriptSDKs ./httpapi
```
