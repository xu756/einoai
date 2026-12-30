# einoai/openai

`POST /api/v1/chat/completions` 接收 Chat Completions 请求。`stream:true` 返回 SSE，省略或为 false 时返回 JSON。`stream_options.include_usage:true` 在 SSE 的最后一个 chunk 中附带累计用量。Responses 协议使用独立的 [responses 包](../responses/README.md)。

## Eino 适配

`DecodeChatCompletionsRequest` 和 `ToSchemaMessages` 转换文本、多模态消息及工具调用历史。`DecodeSDKRequest(r)` 返回官方 Go SDK 参数、stream 开关和错误。`SDKRequest`、`SDKResponse`、`SDKChunk` 可用于业务校验。HTTP 入口统一经过 Eino ADK。

- 支持一个候选、`model`、`temperature`、`top_p`、`max_tokens` 或 `max_completion_tokens`。同一请求只传一个 token 上限。使用 Eino Chat 模型时可以设置停止词、`seed`、`logit_bias` 和惩罚参数。
- `response_format` 支持 `text`、`json_object` 和 `json_schema`。`reasoning_effort` 由模型适配器处理。具体模型需支持请求的能力。
- `tools` 支持 function 类型，配合 `tool_choice` 和 `parallel_tool_calls`。当最终助手消息包含待执行的客户端函数调用时，JSON 的 `message.tool_calls` 和流的 `delta.tool_calls` 使用标准格式，`finish_reason` 为 `tool_calls`。这些声明不会给服务器注册可执行函数。服务端工具由 Agent 执行，内部步骤只进入 Eino 事件及业务回调。
- `n` 非 1、`logprobs`、音频输出等暂未映射的选项会返回 400。多轮输入支持将返回的 assistant 消息连同对应 tool 结果一起提交。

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
