# einoai/aisdk

`POST /api/usechat/completions` 接收 AI SDK UIMessage，输出 UI Message Stream v1。支持文本、原生推理、多模态输入、服务端工具调用和结束时的用量。HTTP 使用方式见[统一接口](../docs/api.md)。

默认 transport 提交的 `id`、`messages`、`trigger`、`messageId` 可通过 `DecodeCompletionsRequest` 读取。UI 历史支持动态工具、审批和拒绝、来源、文件、自定义数据与 provider metadata。默认重连地址是 `GET /api/usechat/completions/{session}/stream`，完整示例见 [HTTP 文档](../docs/api.md)。

ADK 可以显式追加 UI 事件。框架负责 start、finish、abort、error 和结束标记。其他事件使用 AI SDK UIMessageChunk 的字段与顺序。仅显式的 `aisdk.Chunk` 会作为补充事件公开给 UI。

```go
gen.Send(&adk.AgentEvent{Output: &adk.AgentOutput{
    CustomizedOutput: aisdk.Chunk{
        "type": "source-url", "sourceId": "doc-1", "url": "https://example.com",
    },
}})
```

已有实现完整 UI Message Stream 的服务可以设置 `cfg.UseChat = &httpapi.Endpoint{URL: uiURL}`。这样会保留该服务的原生正文及全部 UI 流事件，仍由本包管理订阅和重放。

自行编写 handler 时，先调用 `DecodeCreateRunRequest` 和 `ToSchemaMessages`，将消息传给 `svc.CreateRun`，再订阅原始事件。以下代码使用已打开的 `stream`。

```go
defer stream.Close()
aisdk.SetEventStreamHeaders(w.Header())
result, err := aisdk.WriteEventStreamTo(ctx, w, flush, stream)
```

`result.Output` 包含 Eino 消息，`result.Usage` 是累计用量。若客户端提前离开，通过创建请求的 `OnTerminated` 取得最终结果。工具由服务端执行，UI 可根据 `providerExecuted` 避免重复执行。收到 `data-interrupt` 时，从 `data.id` 和 `data.targets` 构造恢复请求。

独立 writer 输出 `data:` 帧和 `[DONE]`。需要带帧号的续读时使用 `httpapi.New`。原始事件游标仅供 `SubscribeRequest.AfterEventID` 使用。
