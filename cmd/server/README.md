# Gin + Eino + AG-UI 线程示例

这个目录是独立的 Go 模块，`go.mod` 通过 `replace github.com/xu756/einoai => ../..` 引用本地库。示例只提供下列六个业务接口和 `GET /ping` 健康检查。

| 前端回调 | HTTP 请求 | 行为 |
| --- | --- | --- |
| `stream` | `POST /api/agent/run` | 启动 Agent 或提交 `resume[]`，返回 AG-UI SSE |
| `getThread` | `GET /api/agent/threads/:threadId` | 活动时返回 SSE，已结束返回 JSON |
| `listThreads` | `GET /api/agent/threads?q=天气` | 返回 `AIThreadSummary[]`，可选关键词 |
| `updateThread` | `PATCH /api/agent/threads/:threadId` | 提交 `{"title":"销售分析"}`，手动重命名 |
| `cancelRun` | `POST /api/agent/threads/:threadId/cancel` | 中止当前任务，保留已提交的消息 |
| `clearThread` | `DELETE /api/agent/threads/:threadId` | 删除该线程的 Redis 数据和 SQLite 历史 |

[前端组件与人工审批](../../docs/frontend.md) · [HTTP 契约](../../docs/api.md) · [可运行的集成测试](history_test.go)

## 启动

需要 Go 1.25 及以上、可用的 C 编译器、开启 CGO、Redis 和支持工具调用的模型。从仓库根目录执行以下命令。

```sh
cd cmd/server
cp .env.example .env
# 编辑 .env 填入模型地址、模型名称及密钥，检查 Redis 配置
go run .
```

| 配置 | 默认值或用途 |
| --- | --- |
| `HTTP_ADDR` | `127.0.0.1:8080` |
| `SQLITE_PATH` | `threads.db`，相对当前工作目录，首次启动自动建表 |
| `OPENAI_API_KEY`、`OPENAI_BASE_URL`、`MODEL_NAME` | 上游模型密钥、API 基址和模型名 |
| `OPENAI_PROTOCOL` | `chat` 或 `responses`，仅影响 Eino 模型适配器 |
| `TITLE_MODEL_NAME` | 留空仅截取首条消息。设置为轻量模型名称后启用 Eino ChatModel 异步命名 |
| `TITLE_API_KEY`、`TITLE_BASE_URL` | 默认使用 `OPENAI_API_KEY`、`OPENAI_BASE_URL`。标题模型需要支持 Chat Completions，即使主模型选择了 `responses` |
| `TITLE_TIMEOUT` | 生成及保存合计默认 `5s` |
| `ENABLE_OPENUI` | `true`，注册 `render_ui` 和生成式 UI 提示词。设为 `false` 时保留普通查询和 Markdown |
| `ENABLE_CONFIRM_TOOL` | `true`，启用 `confirm_action` 和任务创建、删除工具 |
| `REDIS_ADDR`、`REDIS_PASSWORD`、`REDIS_DB` | 默认连接 `127.0.0.1:6379` 的 DB 1 |
| `RUN_TIMEOUT`、`INTERRUPT_TTL`、`REDIS_TTL` | 分别为 `10m`、`24h`、`1h` |

## 试用自动标题与重命名

配置标题模型后，首条用户消息的文本会另发给标题模型一次。启动服务后在 Playground 发送第一条消息，查看左侧列表。模型返回较晚时可以刷新列表。侧栏菜单可直接重命名，也可以使用下列命令，把 `demo` 替换为已有线程 ID。

```sh
curl -X PATCH http://127.0.0.1:8080/api/agent/threads/demo \
  -H 'Content-Type: application/json' -d '{"title":"我的订单跟进"}'
```

旧库迁移时将已有标题按手动命名保护。`title_job_id` 记录首条消息对应的内部任务，后续对话不会替换该字段。自动标题写入不会把旧对话移到列表顶部。见 [并发与重连测试](title_test.go)。

## OpenUI

在 [Playground](../../docs/frontend.md) 进入 `/ai`。这个电商值班台使用固定的 shadcn Chat 和可选的 OpenUI 卡片，不增加 HTTP 路由。先试“服务器资源看板”，再试“生成交接简报”和“填表查订单”。

| 请求 | 数据来源 | 交互 |
| --- | --- | --- |
| 巡检 web-01 或 db-01 | `get_server_metrics` 返回最近六个时点的模拟数据，不连接真实服务器 | 指标、双折线图和追问按钮 |
| 生成订单交接简报 | `build_report` 按状态汇总订单，只统计当前对话的跟进任务 | Activity 进度和 OpenUI 表格 |
| 填表查订单 | OpenUI `Form` 将订单号作为一条普通用户消息提交 | `lookup_order` 查库，固定组件展示结果 |

[Agent 初始化](main.go) 把 `einoai.OpenUITool[M]()` 加入工具列表，`M` 与当前 Eino 模型一致。模型根据查询结果生成 `render_ui(source, fallback)`。完整参数抵达后，工具发送 `activityType=openui` 的 `ACTIVITY_SNAPSHOT`，原始调用不进入公开工具列表。`source` 是 OpenUI Lang，`fallback` 是渲染失败时的替代文字。自定义流式 Agent 可以先发送 `einoai.OpenUIContent.Snapshot(id)`，再用 `Delta(id)` 替换累计源码和摘要。相同 ID 合并为一张历史卡片。没有单独的 OpenUI 服务或 Go 解析器。

[openui.txt](openui.txt) 来自前端实际注册的组件。更新组件签名时，从同级的 `ui` 仓库根目录执行以下命令，随后重新构建 Gin 服务。

```sh
bun install --frozen-lockfile
bun run build:packages
cp packages/ai/dist/generative/openui.txt ../einoai/cmd/server/openui.txt
```

未配置前端插件时，在 Gin 设置 `ENABLE_OPENUI=false`。通用包只有显式注册工具时才启用此能力。卡片内容由模型组织，精确数值请以工具返回和数据库为准。不要把选择、表单、卡片追问或模型输出作为写操作的授权凭据。

## 小满 · 异常订单跟进

点击“跟进异常订单”，或发送“查询 A1002，先让我选跟进内容，再确认是否创建”。示例默认开启 `ENABLE_CONFIRM_TOOL`，关闭后不注册写入工具。

| 目的 | 后端工具 | 结果 |
| --- | --- | --- |
| 查看订单和任务 | `lookup_order`、`list_tasks` | 直接查询，可按订单号过滤 |
| 选择方案 | `ask_user` | 单选或自填，返回字符串，不修改数据库 |
| 普通确认 | `confirm_action` | 只返回决定，无数据库操作 |
| 新建任务 | `create_task`，参数为 `orderId`、`title` | 核实订单，批准后返回任务编号 |
| 删除任务 | `delete_task`，参数为 `taskId` | 查出待删行并展示，批准后仅删除核对过的记录 |

[任务实现](tasks.go) 使用 GORM 自动创建 `follow_up_tasks`。同一对话、订单、标题的任务不会重复创建。任务数据与对话历史分开，清空聊天不删除任务，使用相同 `threadId` 可再次查询。历史查询卡片是快照，操作后可重新查询。此例不联系外部物流。生产环境请使用登录用户或租户隔离数据，`threadId` 仅表示对话范围。

[流程测试](tasks_test.go) 覆盖选项校验、重载检查点、重复提交、跨对话访问、拒绝及确认删除。可在 `cmd/server` 运行 `go test -run TestTaskWorkflow -v`，无需外部模型密钥。

## Playground 联调

按[前端接入指南](../../docs/frontend.md)打开 `/ai`，在新对话中选择天气、订单、审批、时区、定位、动态报告或通知。订单查询会读取 SQLite 自动创建的 `demo_orders` 表和示例记录 `A1001` 至 `A1005`，重启时不覆盖已有订单。通知只刷新界面，不删除或修改对话。

浏览器声明 `get_browser_timezone`、`get_browser_location`。Gin 按 [browserTools](demo.go) 放行名称，Eino 通过 [FrontendTools](../../agui/frontend.go) 将调用交回客户端。下面的 curl 只用服务端天气工具，所以可以省略浏览器声明。


```sh
base=http://127.0.0.1:8080/api/agent
curl -N "$base/run" -H 'Content-Type: application/json' \
  -d '{"threadId":"demo","runId":"r1","messages":[{"id":"u1","role":"user","content":"请用 get_weather 查询上海天气"}],"tools":[],"context":[],"state":{}}'
curl -N "$base/threads/demo"
curl -G "$base/threads" --data-urlencode 'q=天气'

# 在独立线程中触发确认
curl -N "$base/run" -H 'Content-Type: application/json' \
  -d '{"threadId":"approval","runId":"a1","messages":[{"id":"q","role":"user","content":"请调用 confirm_action 询问是否批准演示发布"}],"tools":[],"context":[],"state":{}}'
curl -N "$base/threads/approval"
```

[demo.go](demo.go) 直接注册根包的 `einoai.AskUserTool()` 和 `einoai.ConfirmActionTool()`。两个交互组件只在等待答复时显示，点击提交后立即消失，重放历史也不会出现旧按钮。业务工具在 [tasks.go](tasks.go) 里调用 `einoai.Confirm` 绑定核验过的操作和记录，创建或删除前无需再单独调用 `confirm_action`。请求示例见[人工恢复](../../docs/api.md#人工恢复)。

是否发起工具调用取决于模型。可以执行 `go test -v ./...` 用本地模拟模型验证工具回传、卡片、通知、审批、断线、取消和历史存取，无需模型密钥。

## 接入已有项目

- [router.go](router.go) 通过 `gin.WrapH` 挂载到已有路由组，保持请求路径和 SSE 刷新行为。
- [handler.go](handler.go) 绑定运行回调。`OnStarted` 保存当前输入，`OnTerminated` 将终态保存为可供 UI 读取的消息和状态，浏览器断线不会影响这项工作。重新加载会核对 Redis，修复尚未写回的终态。
- [history.go](history.go) 用 GORM 自动创建 `threads` 和 `messages`。前者记录标题、预览、状态和当前任务，后者按线程及序号存储 AG-UI 消息。每轮使用完整快照替换，避免重复追加前端回传的历史。终态更新校验任务 ID，迟到的旧任务不会覆盖新任务或重建已删除的线程。
- Redis 负责运行状态、SSE 和 Eino 检查点。长对话的历史由 SQLite 保存。中断后重启服务时应保留相同的 Redis、SQLite 文件、Agent 和工具配置。

```go
history, err := openHistory("threads.db")
if err != nil {
    return err
}
defer history.Close()
svc := einoai.NewService(db)
cfg := withHistory(svc, history, httpapi.Config{Agent: agent})
mountEino(router.Group("/api"), svc, cfg)
// 在 history.Close() 前保持服务运行
```

示例默认单用户、本机运行。生产项目应接入业务认证，按用户隔离线程和列表查询，在 `Authorize` 中核验归属，并在后端校验业务操作及审批权限。模型列表、上传、导出和分享均由宿主项目实现。
