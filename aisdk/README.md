# einoai/aisdk

`POST /api/usechat/completions` 接收 AI SDK UIMessage，输出 UI Message Stream v1。支持文本、原生推理、多模态输入、服务端工具调用和结束时的用量。HTTP 使用方式见[统一接口](../docs/api.md)。

自行编写 handler 时，先调用 `DecodeCreateRunRequest` 和 `ToSchemaMessages`，将消息传给 `svc.CreateRun`，再订阅原始事件。以下代码使用已打开的 `stream`。

```go
defer stream.Close()
aisdk.SetEventStreamHeaders(w.Header())
result, err := aisdk.WriteEventStreamTo(ctx, w, flush, stream)
```

`result.Output` 包含 Eino 消息，`result.Usage` 是累计用量。若客户端提前离开，通过创建请求的 `OnTerminated` 取得最终结果。工具由服务端执行，UI 可根据 `providerExecuted` 避免重复执行。收到 `data-interrupt` 时，从 `data.id` 和 `data.targets` 构造恢复请求。

独立 writer 输出 `data:` 帧和 `[DONE]`。需要带帧号的续读时使用 `httpapi.New`。原始事件游标仅供 `SubscribeRequest.AfterEventID` 使用。
