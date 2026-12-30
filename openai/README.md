# einoai/openai

`POST /api/v1/chat/completions` 接收 Chat Completions 请求。`stream:true` 返回 SSE，省略或为 false 时返回 JSON。`stream_options.include_usage:true` 在 SSE 的最后一个 chunk 中附带累计用量。Responses 协议使用独立的 [responses 包](../responses/README.md)。

## 原生 Chat

`cfg.UseOpenAI(baseURL, key)` 或 `cfg.ChatCompletions` 启用同协议上游。标准正文和结果无需映射为 Eino 消息。可使用多个候选、`tools`、`tool_choice`、结构化输出、音频、`logprobs` 等模型支持的选项。每个 choice 的 `delta`、工具参数片段、拒答、结束原因与 usage 块均按上游返回的形式保存。Chat 流以 `[DONE]` 结束。

`DecodeNativeRequest(r)` 返回 Go SDK 的 `NativeRequest`、stream 开关和错误。`NativeResponse` 与 `NativeChunk` 分别对应官方完整对象与流式块。额外字段以保存的 `RunResult.Frames` 为准。

## Eino Agent

`DecodeChatCompletionsRequest` 和 `ToSchemaMessages` 转换文本、多模态消息、工具调用历史及结构化推理。Eino Agent 负责执行工具。公开输出只含可见文字、终止原因与用量。完整 Eino 消息留在 Go 返回值和生命周期回调中。

ADK 路由生成一个候选。支持 `model`、`temperature`、`top_p`、`max_tokens` 或 `max_completion_tokens`。同一请求只传一个 token 上限。`stop` 接受一个字符串或最多四个非空字符串，由 Eino 的模型适配器处理。示例的 Responses 上游不支持停止词，使用该上游时请省略 `stop`。

`n` 非 1、客户端工具配置、`response_format`、`logit_bias` 和惩罚参数会返回 400。历史里的 assistant 工具调用和 tool 结果仍然支持。独立转换器可供自己实现这些选项的项目使用。

自行实现 handler 时，对同一条订阅只选择一种消费方式。

```go
defer stream.Close()
if req.Stream {
    openai.SetChatCompletionStreamHeaders(w.Header())
    result, err := openai.WriteChatCompletionStreamTo(ctx, w, flush, req, stream)
    // 处理 result 和 err
} else {
    body, output, err := openai.CollectChatCompletion(ctx, req, stream)
    // body 为协议对象，output 为 Eino 消息
}
```

`WriteChatCompletionStreamTo` 始终写 SSE。独立 writer 保持纯 `data:` 行和 `[DONE]` 结尾。`httpapi.New` 提供带帧号的断线续读。详见 [HTTP API](../docs/api.md)。
