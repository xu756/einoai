// Run from Go's TestJavaScriptSDKs using loopback servers and no real keys.
import assert from 'node:assert/strict'
import OpenAI from 'openai'
import { DefaultChatTransport, readUIMessageStream } from 'ai'

const base = process.argv[2]
const openai = new OpenAI({ apiKey: 'client', baseURL: base + '/v1', maxRetries: 0 })
const chat = {
  model: 'example', messages: [{ role: 'developer', content: 'Speak plainly.' }, { role: 'user', content: 'Hi' }],
  tools: [{ type: 'function', function: { name: 'lookup', parameters: { type: 'object' } } }],
  tool_choice: 'auto', parallel_tool_calls: false,
}
const completion = await openai.chat.completions.create(chat)
assert.equal(completion.choices[0].message.tool_calls[0].function.arguments, '{"x":1}')
const streamed = await openai.chat.completions.create({
  ...chat, stream: true, stream_options: { include_usage: true },
})
let args = ''
let tokens
for await (const chunk of streamed) {
  args += chunk.choices[0]?.delta.tool_calls?.[0]?.function.arguments ?? ''
  if (chunk.usage) tokens = chunk.usage.total_tokens
}
assert.equal(args, '{"x":1}')
assert.equal(tokens, 8)

const params = {
  model: 'example', input: [{ type: 'function_call_output', call_id: 'call_1', output: 'ok' }],
  previous_response_id: 'resp_prev', reasoning: { effort: 'low', summary: 'auto' },
  text: { format: { type: 'json_object' } }, store: true,
}
const res = await openai.responses.create(params)
assert.equal(res.id, "resp_1")
assert.equal(res.previous_response_id, "resp_prev")
assert.equal(res.output_text, '{"ok":true}')
const events = await openai.responses.create({ ...params, stream: true })
const names = []
for await (const event of events) {
  assert.equal(event.sequence_number, names.length)
  names.push(event.type)
  if (event.type === 'response.completed') assert.equal(event.response.output[0].content[0].text, res.output_text)
}
assert(names.includes('response.output_text.delta'))
assert.equal(names.at(-1), 'response.completed')
const aggregate = await openai.responses.stream(params).finalResponse()
assert.equal(aggregate.output_text, res.output_text)

// Default sendMessages and reconnectToStream should work with no request
// preparer, custom SSE decoder, Location, cursor or session header.
const ui = new DefaultChatTransport({ api: base + '/usechat/completions' })
const chatId = 'ui-demo'
assert.equal(await ui.reconnectToStream({ chatId }), null)
const stream = await ui.sendMessages({
  chatId, trigger: 'submit-message', messageId: 'm1',
  messages: [{ id: 'm1', role: 'user', parts: [{ type: 'text', text: 'Hi' }] }],
})
const reader = stream.getReader()
let pause
while (!pause) {
  const { value, done } = await reader.read()
  assert.equal(done, false)
  if (value.type === 'data-interrupt') pause = value.data
}
await reader.cancel()
const resumed = await ui.reconnectToStream({ chatId })
assert(resumed)
const approval = await fetch(base + '/sessions/' + chatId, {
  method: 'POST', headers: { 'Content-Type': 'application/json' },
  body: JSON.stringify({ interrupt_id: pause.id, targets: Object.fromEntries(Object.keys(pause.targets).map(k => [k, true])) }),
})
assert.equal(approval.status, 202)
let message
for await (const snapshot of readUIMessageStream({ stream: resumed, terminateOnError: true })) message = snapshot
assert.equal(message.role, 'assistant')
assert.equal(message.parts.find(p => p.type === 'text').text, 'saved true')
assert.equal(await ui.reconnectToStream({ chatId }), null)

const rich = new DefaultChatTransport({ api: base + '/rich/usechat/completions' })
const parts = await rich.sendMessages({
  chatId: 'rich', trigger: 'submit-message',
  messages: [{ id: 'm', role: 'user', parts: [{ type: 'text', text: 'sources' }] }],
})
for await (const snapshot of readUIMessageStream({ stream: parts, terminateOnError: true })) message = snapshot
assert.equal(message.parts.find(p => p.type === 'source-url').sourceId, 'src')
assert.equal(message.parts.find(p => p.type === 'dynamic-tool').output, 'sunny')
assert.equal(message.parts.find(p => p.type === 'data-progress').data, 100)
assert.equal(message.parts.find(p => p.type === 'file').filename, 'a.txt')
console.log('OpenAI Chat + Responses, AI SDK UI, ADK interrupt + reconnect passed')
