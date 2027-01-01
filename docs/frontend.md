# 在 Playground 体验 AG-UI

按 [Gin 示例](../cmd/server/README.md) 启动服务。在 [ui](https://github.com/xu756/ui) 仓库根目录运行 `bun install --frozen-lockfile`、`bun run build:packages` 和 `bun run dev`，打开 [完整对话页](http://localhost:3000/ai)。开发代理默认连接 `http://localhost:8080`。可在 `apps/playground/.env` 里用 `VITE_API_PROXY_TARGET` 指定后端。

`@xu756/ai` 内置处理 [会话标题事件](api.md#会话标题)，自动同步当前标题和侧栏。配置 `TITLE_MODEL_NAME` 后可体验模型命名。重命名使用 `updateThread`，只在用户手动修改时调用。

新建对话后任选一张起始卡片。卡片会发送示例提示词，是否调用工具由所选模型决定。请使用支持工具调用的模型。

| 起始卡片 | Eino 与 Gin | 前端 |
| --- | --- | --- |
| 服务器资源看板 | `get_server_metrics` 查询模拟数据，`render_ui` 发送 OpenUI Lang | `@xu756/ai/generative` 显示指标、趋势和追问 |
| 生成交接简报 | `build_report` 按状态统计订单及本对话任务，`render_ui` 生成表格 | `report_progress` 更新进度，`openui` 显示结果 |
| 填表查订单 | `render_ui` 提供查询条件表单，`lookup_order` 核实订单 | 点击提交后才发送普通用户消息 |
| 跟进异常订单 | 查单后由 `ask_user` 收集意向，`create_task` 内部请求批准 | 选择事项，再确认创建 |
| 查看跟进任务 | `list_tasks` 查询当前对话中的记录 | 从任务列表申请删除，再核对内容并确认 |
| 选择跟进方案 | `ask_user` 只收集答案，允许填写其他内容 | `resume` 提交字符串或取消运行 |
| 天气卡片 | `get_weather` 返回模拟天气 | `toolRenderers.get_weather` 显示温度、湿度和风速 |
| 订单查询 | `lookup_order` 按订单号查 SQLite，默认有 `A1001` 至 `A1005` | `toolRenderers.lookup_order` 展示商品和状态 |
| 人工确认 | `confirm_action` 中断，检查点保存在 Redis | 包内置确认组件，用 `resume` 提交布尔值 |
| 浏览器时区 | 模型选择 `get_browser_timezone` | `frontendTools` 的 `handler` 读取 IANA 时区并回传 |
| 浏览器定位 | 模型选择 `get_browser_location` | 用户点击后才请求权限，卡片调用 `respondTool` |
| 通知与刷新 | `notify_threads` 依次发送两个 CUSTOM 事件 | `onCustomEvent` 弹出通知并调用 `refreshThreads` |
| 断线续读 | 服务端继续运行，保留事件和历史 | 刷新后按 `threadId` 加载已有结果或继续读流 |

前端入口见 [配置](https://github.com/xu756/ui/blob/main/apps/playground/src/lib/ai-chat-config.ts)、[任务列表](https://github.com/xu756/ui/blob/main/apps/playground/src/components/task-list.tsx)、[内置交互表单](https://github.com/xu756/ui/blob/main/packages/ai/src/elements/interrupt.tsx)、[天气](https://github.com/xu756/ui/blob/main/apps/playground/src/components/generative-ui.tsx) 和 [订单、浏览器工具与进度](https://github.com/xu756/ui/blob/main/apps/playground/src/components/agent-examples.tsx)。服务端见 [公共工具](../interaction.go)、[任务工具](../cmd/server/tasks.go) 和 [demo.go](../cmd/server/demo.go)。

## 接入 OpenUI

前端显式从 `@xu756/ai/generative` 导入 `renderOpenUIActivity` 并配置 `activityRenderers: { openui: renderOpenUIActivity }`。详见 [前端插件接入](https://github.com/xu756/ui/blob/main/packages/ai/README.md) 和 [Eino 接入](../cmd/server/README.md#openui)。OpenUI 只接收指定类型的 Activity，当前 Agent 不解析普通聊天文本。不要在 `frontendTools` 中重复声明 `render_ui`。用户通过卡片发送查询，人工审批仍由后端中断和 `resume` 完成。

## 浏览器工具需要两端各写一遍吗？

参数 schema、描述和实现只写在前端。AG-UI 的 `RunAgentInput.tools` 传递声明，函数留在浏览器里。示例后端的 `browserTools` 只列允许的名称。添加新能力时，在前端配置 `frontendTools`，在后端允许该名称，避免与 Go 工具重名。

1. [Gin 配置](../cmd/server/handler.go) 过滤客户端声明，再用 `in.Options()` 更新运行选项。不要把浏览器的声明、消息或工具结果当作权限凭据。
2. [Eino 中间件](../agui/frontend.go) 在模型调用前合并本地和浏览器工具。模型选择浏览器工具时，保留原始调用事件并结束当前模型步骤，交给客户端执行。示例要求模型把服务端工具和浏览器工具分步调用，同一步混用会报错。
3. 客户端收到 `RUN_FINISHED.outcome.pendingToolCallIds`，按 `toolCallId` 回填 `role: "tool"` 消息，以同一 `threadId`、新的 `runId` 再次 POST。GET 恢复历史不会自动执行工具。尚未回传的时区和定位可以在卡片上手动完成。

定位需要浏览器允许访问，开发时建议使用 localhost 或 HTTPS。点击分享后，经纬度保留两位小数，发送给后端和模型，随消息存储。选择不分享或无法定位时只提交 `denied` 或 `unavailable` 状态。生产环境请按业务需求限制采集、访问和保留时间。

## 如何选择审批和通知

- 注册 `einoai.AskUserTool()` 和 `einoai.ConfirmActionTool()` 后，前端无需重复注册这两个工具。`ask_user` 将选项和说明写入 `responseSchema.anyOf`，固定选项同时用 `enum` 限制答复。`confirm_action` 只询问用户并返回决定。两个组件都只在等待回答时显示，点击后立即隐藏。提交前失败可重试，服务端已开始继续运行后不会再显示旧操作入口。
- 业务工具通过 `einoai.Confirm(ctx, message, state)` 请求明确批准。使用 `interrupt.id` 和 `resume` 传递布尔值。拒绝时提交 `false`。私有目标保存在服务端检查点，实际写操作由业务方校验并执行。详见[人工恢复](api.md#人工恢复)。
- 需要在历史中看到最终状态时，使用 `ACTIVITY_SNAPSHOT.content` 和同一 `messageId` 的 `ACTIVITY_DELTA.patch`。SDK 和 SQLite 投影都会合并 JSON Patch。`STATE_DELTA` 使用 `delta` 字段。
- 一次性副作用使用 `CUSTOM`。示例只在主动运行时处理 `toast` 与 `refresh_threads`，整个 GET 续读流都会忽略这两种通知，避免重复触发。若需要断线期间的通知也可靠送达，请使用业务事件 ID 去重。
