# 在 Gin 中接入 einoai

这个示例是独立 Go 模块。Gin 负责路由和中间件，`httpapi.New` 负责协议解析、SSE 输出和会话管理，三个入口共用同一个 Eino Agent 和 Redis 服务。主模块不依赖 Gin。

## 本地运行

准备 Go 1.25+ 和 Redis，在仓库根目录执行以下命令。

```sh
cd cmd/server
cp .env.example .env
# 在 .env 中填写 OPENAI_API_KEY、OPENAI_BASE_URL、MODEL_NAME 和 Redis 配置
go run .
```

`OPENAI_PROTOCOL=chat` 和 `OPENAI_PROTOCOL=responses` 分别选择 Eino 的两种上游模型适配器。两种配置都会注册 useChat、Chat Completions 和 Responses。示例未启用身份认证，请在本地运行。

另开一个终端验证服务。首个请求只检查 Gin，第二个请求会调用配置的模型。

```sh
curl http://localhost:8080/ping

url=http://localhost:8080/api/v1/responses
curl -N "$url" -H 'Content-Type: application/json' -H 'X-Session-ID: demo' \
  -d '{"input":"介绍一下 Gin","stream":true}'

# 中途按 Ctrl+C 关闭订阅后，用相同会话重新订阅
curl -N -X POST "$url" -H 'X-Session-ID: demo'
```

## 接入已有项目

将 [router.go](router.go) 的 `mountEino` 函数复制到项目的路由包，使用项目已有的 Gin 分组、Redis 客户端和 Eino Agent。下面的 `api` 可以是已经挂载身份认证中间件的 `router.Group("/api")`。

```go
func registerAI(api *gin.RouterGroup, db *redis.Client, agent adk.Agent) {
    svc := einoai.NewService(db)
    mountEino(api, svc, httpapi.Config{Agent: agent})
}
```

- 在应用启动时创建一次服务。使用 typed agent 时改填 `AgenticAgent`。完整的模型和工具初始化见 [main.go](main.go) 与 [tool.go](tool.go)。
- `mountEino` 用 `api.BasePath()` 设置前缀，只挂载需要的路径，保留同组其他业务路由。直接用 `gin.WrapH` 传递原始请求，避免提前读取请求体或缓存 SSE。
- 多用户项目可在 Gin 中间件中将已验证的身份写入 `c.Request.Context()`，再由 `Config.Authorize` 检查会话归属。见[分组与权限测试](router_test.go)。后台运行可能持续到 HTTP 连接关闭之后，回调中不要持有 `*gin.Context`。
- `go.mod` 中的 `replace github.com/xu756/einoai => ../..` 用于本仓库联调。独立项目在自己的模块里引用包含这些接口的 einoai 版本即可。

## 人工确认和恢复

设置 `ENABLE_CONFIRM_TOOL=true` 后，Agent 可调用 `confirm` 工具。同步 OpenAI 请求遇到暂停会返回 HTTP 409 和 `run_interrupted`。用 `GET /api/sessions/{session}` 读取 `run.interrupt`，在用户作出决定后向同一地址 POST `interrupt_id` 和 `targets`，再向原协议地址发空 POST 读取结果。示例工具的目标值为布尔值。完整请求和各协议的流式行为见 [HTTP API](../../docs/api.md)。

## 验证

在 `cmd/server` 目录执行 `go test ./...`。测试通过本地模型模拟服务和内存 Redis 运行，无需 API 密钥。覆盖三种入口、SDK 流式调用、人工确认、会话回放与删除。仓库根目录的 `go test ./...` 只测试主模块。
