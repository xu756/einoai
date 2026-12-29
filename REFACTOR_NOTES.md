# 从旧版迁移

## 路由替换

原来的 `/api/usechat` 和 `/api/v1` 各维护一组 sessions 路由，现已合并。推荐把响应头 `Location` 原样保存为运行地址。以下 `{旧前缀}` 表示这两个旧前缀之一。

| 原调用 | 新调用 |
| --- | --- |
| `POST /api/usechat/completions` | 路径不变，支持 UI 的 `id` 作为会话 ID |
| `POST /api/chat/completions` | `POST /api/v1/chat/completions` |
| `POST /api/v1/chat/completions` | 路径不变。需要 SSE 时传 `"stream":true` |
| `POST {旧前缀}/sessions/{s}` | 向相应对话入口加 `?async=true`，传 `X-Session-ID: {s}` |
| `GET / DELETE {旧前缀}/sessions/{s}` | `GET / DELETE /api/sessions/{s}` |
| `GET {旧前缀}/sessions/{s}/runs/{r}` | `GET {Location}` |
| `POST {旧前缀}/sessions/{s}/runs/{r}` 订阅 | `GET {Location}?stream=true` |
| `POST {旧前缀}/sessions/{s}/runs/{r}/cancel` | `DELETE {Location}` |

新入口 `POST /api/v1/responses` 使用 `input`。`POST {Location}` 专用于提交 ADK 中断答案。详情见 [HTTP 文档](docs/api.md)。

## 影响已有项目的变化

- 示例 HTTP 服务从 Gin 切换为可复用的 `httpapi.New`，原 Gin 应用可用 `router.Any("/api/*path", gin.WrapH(handler))`，handler 配置 `Prefix: "/api"`。示例不再默认挂载返回固定结果的天气和计算工具，确认工具按需开启。
- 异步创建返回 `{"run":…}`，会话和运行字段为 `run.session_id` 和 `run.run_id`。流开始前的错误改用 HTTP JSON。HTTP SSE 新增从 0 开始的 `id:` 行。直接使用协议 writer 时仍然不输出该行。
- 开始运行时持久化协议名、模型和输出选项。升级前的 run 没有这些设置，仍可按 ID 查询和通过 Go 原始事件接口读取。建议先排空旧 run 再切换路由，避免混用不同版本的帧序。
- 不再解析 `<think>…</think>`。正文原样到达客户端和业务回调，包含在标签里的文本也可见。原生结构化推理仍走独立事件。Chat Completions 和 Responses 默认只输出可见文本。
- `Service` 和 `RunLookupService` 方法集保持不变。`NewService` 的静态返回类型扩展为 `ResumableService`。直接接收返回值即可调用 `ResumeRun`。若将构造函数作为函数值保存，需同步更新签名。新增 `interrupted` 状态属于非终态。
- `CreateRunRequest` 支持 `AgenticAgent` 和 `RunOptions`。原有 `Agent` 可继续使用。结构体字面量请按字段名初始化。
- 输入历史仍由应用维护。每一步在读取完模型消息后结算 usage，包含可能晚于结束原因到达的用量分片。

## 业务接入检查

- 同步 Chat 和 Responses 请处理 HTTP 202。需要确认时，读取 `run.interrupt`，向 `Location` 提交答案，再用 `GET {Location}?result=true` 获取最终 JSON。保留原地址，避免重新调用模型。
- `Config.Model` 会实际传入模型。检查允许使用的模型和[支持的 Chat 参数](openai/README.md)。非法角色、无效采样值和尾随 JSON 会在创建运行前返回 400。内联大文件可能需要调高 `Config.MaxBodyBytes`。
- 多租户项目可配置 `Config.Authorize`。HTTP 查询仅返回协议相关 metadata，内部错误详情留给 Go 调用方。需要业务字段时使用 `GetRunByID` 或终态回调。
- `CancelRun` 在目标不存在时返回 `ErrRunNotFound`。重复取消仍在保留期内的终态 run 继续成功。模型主动报告取消或失败时，`OnCompleted` 不再执行。
