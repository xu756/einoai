# 从旧版迁移

## 路由替换

原来的 `/api/usechat` 和 `/api/v1` 各维护一组 sessions 路由，现已合并。页面只需记住会话 ID 和使用的协议。以下 `{旧前缀}` 表示这两个旧前缀之一。

| 原调用 | 新调用 |
| --- | --- |
| `POST /api/usechat/completions` | 路径不变，支持 UI 的 `id` 作为会话 ID |
| `POST /api/chat/completions` | `POST /api/v1/chat/completions` |
| `POST /api/v1/chat/completions` | 路径不变。需要 SSE 时传 `"stream":true` |
| `POST {旧前缀}/sessions/{s}` | 直接向协议入口 POST 标准请求体，传 `X-Session-ID: {s}` |
| `GET / DELETE {旧前缀}/sessions/{s}` | `GET / DELETE /api/sessions/{s}` |
| `GET {旧前缀}/sessions/{s}/runs/{r}` | `GET /api/sessions/{s}` 查询活动或最近一轮 |
| `POST {旧前缀}/sessions/{s}/runs/{r}` 订阅 | 向原协议地址发送空 POST，传 `X-Session-ID: {s}` |
| `POST {旧前缀}/sessions/{s}/runs/{r}/cancel` | 向原协议地址发送 DELETE，传 `X-Session-ID: {s}` |

新入口 `POST /api/v1/responses` 使用 `input`。`POST /api/sessions/{s}` 专用于提交 ADK 中断答案。详情见 [HTTP 文档](docs/api.md)。

## 统一使用 Eino

- 升级本 PR 的中间版本时，删除 `OPENAI_MODE` 和 `cfg.UseOpenAI(...)` 等直接转发配置。三个入口共用一个 `Agent` 或 `AgenticAgent`。示例只需在 `OPENAI_PROTOCOL` 指定 Eino 采用的上游接口。
- 原先直接转发的运行记录无法重建 Eino 事件。升级前请让旧任务执行完毕并切换到新记录。新建的会话使用相同的业务钩子保存结果，回退到数据库时保存 `Run`、`Output`、`Usage`、`FinishReason`、`UIChunks` 和 `ModelResponseID`。旧版的转发帧字段已删除。
- SDK 普通调用保持原来的三个生成路径。AI SDK 默认 GET 重连仅返回活动流，空 POST 也能读取已完成的一轮。应用负责验证调用者、模型、工具以及上游存储 ID 的归属。
- 标准协议中的提供商特有能力受 Eino 模型限制。多个候选、后台任务、托管工具等请求会明确报错，不会切换到绕过 Agent 的执行路径。

## 影响已有项目的变化

- [Gin 示例](cmd/server/README.md) 已拆成独立 Go 模块。原来放在仓库根目录的示例配置请移到 `cmd/server/.env`。从根目录使用 `go -C cmd/server run .` 启动，使用 `go -C cmd/server test ./...` 测试。现有 Gin 项目可复用 [mountEino](cmd/server/router.go) 挂载到业务路由分组。确认工具按需开启。
- 协议入口成功时只返回对应的协议数据。会话和运行 ID 通过 `X-Session-ID`、`X-Run-ID` 响应头提供。流开始前的错误改用 HTTP JSON。HTTP SSE 新增从 0 开始的 `id:` 行。直接使用协议 writer 时仍然不输出该行。
- 开始运行时持久化协议名、模型和输出选项。升级前的 run 没有这些设置，仍可按 ID 查询和通过 Go 原始事件接口读取。建议先排空旧 run 再切换路由，避免混用不同版本的帧序。
- 不再解析 `<think>…</think>`。正文原样到达客户端和业务回调，包含在标签里的文本也可见。原生结构化推理仍走独立事件。两个 OpenAI 入口输出可见文本及客户端待执行的函数调用。
- `Service` 和 `RunLookupService` 方法集保持不变。`NewService` 的静态返回类型扩展为 `ResumableService`。自行实现的 `ResumableService` 需提供 `ResumeRun`、`LatestRun` 和 `StopRun`。若将构造函数作为函数值保存，需同步更新签名。新增 `interrupted` 状态属于非终态。
- `CreateRunRequest` 支持 `AgenticAgent` 和 `RunOptions`。原有 `Agent` 可继续使用。结构体字面量请按字段名初始化。
- 输入历史仍由应用维护。每一步在读取完模型消息后结算 usage，包含可能晚于结束原因到达的用量分片。

## 业务接入检查

- 删除原先依赖运行地址和查询参数的重连逻辑。空 POST 恢复，带正文且上一轮已结束时会发起下一轮。使用相同的协议路径，恢复时可用 `Accept` 指定 SSE 或 JSON。
- 同步 Chat 和 Responses 遇到人工确认时返回 409 和 `error.code = "run_interrupted"`。向会话管理地址 GET 查询中断，再 POST 答案，最后从原协议地址空 POST 读取结果。
- 在 `OnStarted` 中保存用户提问，在 `OnCompleted` 中保存完成结果。使用 `LoadLatest` 接入数据库回退。HTTP 停止会移除活动轮，`AfterStop` 只清理对应记录。删除会话会调用 `AfterDelete`。
- `Config.Model` 会实际传入模型。检查允许使用的模型和[支持的 Chat 参数](openai/README.md)。HTTP 层会检查角色、采样值和已知的能力限制。内联大文件可能需要调高 `Config.MaxBodyBytes`。
- 多租户项目可配置 `Config.Authorize`。HTTP 查询仅返回协议相关 metadata，内部错误详情留给 Go 调用方。需要业务字段时使用 `GetRunByID` 或终态回调。
- `CancelRun` 在目标不存在时返回 `ErrRunNotFound`。重复取消仍在保留期内的终态 run 继续成功。模型主动报告取消或失败时，`OnCompleted` 不再执行。
