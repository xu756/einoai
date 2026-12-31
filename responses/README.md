# einoai/responses

`POST /api/v1/responses` 可通过 [httpapi](../docs/api.md) 挂载。

## Eino 适配

`DecodeSDKRequest(r)` 可取得官方 Go SDK 的 `SDKRequest`、stream 开关和错误。`SDKResponse` 和 `SDKEvent` 对应 Response 对象和事件联合类型。HTTP 入口使用下方的 Eino 消息和选项映射。

```json
{
  "model": "gpt-4o",
  "instructions": "简短回答",
  "input": [
    {"role":"user","content":[
      {"type":"input_text","text":"图里有什么？"},
      {"type":"input_image","image_url":"https://example.org/photo.png"}
    ]}
  ],
  "stream": true
}
```

- `input` 支持字符串或消息列表。`developer` 映射为 Eino system。支持 `input_text`、历史 `output_text`、用户 `input_image` 和 `input_file`。文件和图片来源还取决于实际模型能力。
- `function_call` 和文字型 `function_call_output` 可作为历史输入。并行调用合并到同一条助手消息。工具由服务端 Agent 注册和执行，内部工具步骤与原始推理不写入 Responses 正文。
- `httpapi` 将 `model`、`temperature`、`top_p` 和 `max_output_tokens` 传给 Eino。`metadata` 随对象返回。`stream` 默认 false，返回 `object: "response"` 和 `output[].content[].text`。
- 流式响应包含 `response.created`、`response.in_progress`、消息和内容的 added/done 事件、`response.output_text.delta` 以及终态 `response.completed`、`response.incomplete` 或 `response.failed`。序号从 0 递增，没有 `[DONE]`。
- 支持 `text.format`、`reasoning.effort` 和客户端 function 定义。最终的客户端调用编码为 `function_call` 项及 `response.function_call_arguments.delta`、`response.function_call_arguments.done`。ADK 负责实际执行服务端工具。
- Eino 的 typed Responses 适配器支持 `previous_response_id`、`store:true` 和推理选项。只有上游已存储的 ID 才能用于托管续接，多步 Agent 任务建议由业务保存完整历史。原始推理不写入 OpenAI 结果。默认不要求上游存储。清理 Redis 不会删除上游托管数据。
- 暂不支持 `background:true` 和托管工具。断线后向原地址发空 POST，停止时发 DELETE，均携带 `X-Session-ID`。详见[重连和停止](../docs/api.md)。

## 独立使用

用 `DecodeRequest` 和 `ToSchemaMessages` 解析请求并创建 run。打开事件订阅后选择 `Collect(ctx, req, stream)` 获取 JSON 对象及 `StreamResult`，或先设置 `SetStreamHeaders(w.Header())` 再调用 `WriteStreamTo(ctx, w, flush, req, stream)`。调用方负责关闭订阅。

上游模型可独立配置。示例代码见 [cmd/server](../cmd/server/main.go)，使用 `OPENAI_PROTOCOL=responses` 时通过 Eino `agenticopenai` 调用上游 Responses 端点。
