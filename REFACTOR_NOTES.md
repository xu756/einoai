# 迁移到 AG-UI

这个分支包含破坏性接口变更。前端统一使用 AG-UI，后端统一使用 Eino ADK。原来的 AI SDK、Chat Completions、Responses 对外适配包、请求模型和路由已移除。模型提供商的 SDK 不再作为根模块的直接依赖。

## 应用代码如何迁移

| 旧用法 | 新用法 |
| --- | --- |
| 各协议的生成入口 | `POST /api/agent/run`，提交 `RunAgentInput`，用 `@ag-ui/client` 或 SSE 消费事件 |
| 刷新后重新提交 POST | `GET /api/agent/threads/{threadId}`，按 `Content-Type` 消费 SSE 或完整 JSON |
| 自定义会话头 | 请求体的 `threadId` 或路径中的 `threadId` |
| 获取对话列表 | `GET /api/agent/threads?q=关键词` |
| 按提供商协议选后端模式 | 传 `httpapi.Config.Agent` 或 `AgenticAgent`，由业务构建模型和工具 |
| 进程内等待审批，持有内存检查点 | 使用 Eino 中断，等待时释放执行协程，Redis 保存检查点和可恢复状态 |
| 用私有请求体提交审批 | 原 `threadId`、新 `runId` 和 `resume[]`，用事件里返回的中断 ID |
| `UIMessageChunk`、`RunResult.UIChunks` | `einoai.UIEvent`、`RunResult.UIEvents`，显式发布可见状态和卡片 |
| 停止或删除 | `POST /api/agent/threads/{threadId}/cancel`、`DELETE /api/agent/threads/{threadId}` |

原有的 OpenAI 客户端和 useChat 传输层需要切换到 AG-UI。Gin 示例中的 `OPENAI_PROTOCOL` 仅配置 Eino 下游模型。完整用法见 [README](README.md) 和 [API 文档](docs/api.md)。

## 检查点和并发

- 新任务获得会话占用权。各段使用同一个内部任务 ID 作为 Eino 检查点 ID。当前 AG-UI `runId` 另存为 `ExchangeID`。
- Eino 把检查点写入所属任务的 Redis Hash。库将累计消息、用量、UI 事件和执行进度保存为配套快照。Redis Lua 脚本同时发布中断事件、切换运行状态并应用等待期限。
- 恢复请求重新绑定 Agent 和回调，校验中断、任务状态和检查点，原子取得恢复权。获得执行权的实例调用 `ResumeWithParams`。回放路径只读取已存事件或已完成结果。
- 完成、取消、失败会清理检查点及配套快照。停止删除当前任务，删除会话移除该会话所有运行。Redis 过期后无法从已完成结果反推出待处理的检查点。
- 等待人工输入和执行时长分别计时。Redis 是等待恢复所需的存储，部署时要按业务要求配置持久化、内存淘汰策略和访问控制。检查点可能包含对话、工具信息和私有状态。

## 上线前检查

1. 新版本使用 `agui:sessions:` 键前缀。让旧服务处理完仍在执行或等待人工输入的任务，再切换对应会话。旧版事件和检查点不会自动转换。旧数据库结果需按新结构转换后才能交给 `LoadLatest`。
2. 各实例使用兼容的 Agent 类型、名称、编排和工具定义。检查点中使用的自定义类型需在各实例启动时按 Eino 要求调用 `schema.RegisterName[T]`。库会校验 Agent 类型类别和名称，业务仍需保证版本兼容。
3. `Configure` 在发起和恢复时都会执行。模型、运行选项和 Go 回调需重新绑定。业务状态使用数据库、元数据或 Eino 中断状态保存。保留应用侧幂等约束，特别是涉及扣款、写入和发送通知的工具。
4. 在前端区分重连与人工恢复。重连用 GET 查询线程。人工恢复明确提交答复。仅关闭连接会保留后台执行，用户主动停止才调用 DELETE。
5. 反向代理应允许流式刷新和足够长的读取超时。跨域前端需放行所用的 HTTP 方法和自定义请求头，按需暴露 `X-Run-ID`。同一任务的各实例使用一致的事件可见性配置，确保续读游标一致。
