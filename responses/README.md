# einoai/responses

`POST /api/v1/responses` 可通过 [httpapi](../docs/api.md) 挂载。

## 原生 Responses

`cfg.UseOpenAI(baseURL, key)` 或 `cfg.Responses` 启用原生上游。原始请求保留输入项、托管提示词、`previous_response_id`、`conversation`、`store`、`background`、工具、`reasoning` 和 `text.format` 等选项。标准能力取决于提供商和模型。保留各类 output item、引用、拒答、推理摘要、函数参数、托管工具事件及其序号，终态不会追加 Chat 的 `[DONE]`。

通过 `DecodeNativeRequest(r)` 可取得 SDK 的 `NativeRequest`、stream 开关和错误。`NativeResponse` 和 `NativeEvent` 对应 Go SDK 的 Response 对象与事件联合类型。SDK 版本之外的字段仍保留在原生帧里。

## Eino Agent

以下是无状态 ADK 路由支持的输入示例。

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
- 不支持 `store:true`、`previous_response_id`、`background:true`、客户端动态工具和 OpenAI 托管资源。暂不支持的请求选项会报错。多轮对话请提交完整历史。刷新时向原地址发空 POST，停止时发 DELETE，均携带 `X-Session-ID`。详见[重连和停止](../docs/api.md)。

## 独立使用

用 `DecodeRequest` 和 `ToSchemaMessages` 解析请求并创建 run。打开事件订阅后选择 `Collect(ctx, req, stream)` 获取 JSON 对象及 `StreamResult`，或先设置 `SetStreamHeaders(w.Header())` 再调用 `WriteStreamTo(ctx, w, flush, req, stream)`。调用方负责关闭订阅。

上游模型可独立配置。示例代码见 [cmd/server](../cmd/server/main.go)，使用 `OPENAI_PROTOCOL=responses` 时通过 Eino `agenticopenai` 调用上游 Responses 端点。
