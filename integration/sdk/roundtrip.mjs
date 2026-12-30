// Run with EINOAI_TEST_SDK=1 go test ./httpapi against the real Go bridge.
import assert from 'node:assert/strict'
import { HttpAgent } from '@ag-ui/client'
import { EventSchemas } from '@ag-ui/core/schemas'

const url = process.argv[2]
const threadId = 'integration'
const agent = new HttpAgent({ url, threadId })
agent.addMessage({ id: 'question', role: 'user', content: 'hello' })
await agent.runAgent({ runId: 'one' })
assert.equal(agent.state.progress, 50)
assert.equal(agent.messages.find(m => m.id === 'card_1')?.content.city, 'Tokyo')
assert.equal(agent.pendingInterrupts.length, 1)
const pause = agent.pendingInterrupts[0]
assert.equal(pause.message, 'Continue?')
assert.equal(pause.responseSchema.type, 'boolean')
const paused = await fetch(new URL('threads/' + threadId, url))
assert.match(paused.headers.get('content-type'), /text\/event-stream/)
const events = (await paused.text()).split('\n')
  .filter(line => line.startsWith('data: '))
  .map(line => EventSchemas.parse(JSON.parse(line.slice(6))))
assert.equal(events.at(-1).outcome.interrupts[0].id, pause.id)
await agent.runAgent({ runId: 'two', resume: [
  { interruptId: pause.id, status: 'resolved', payload: false },
] })
assert.equal(agent.pendingInterrupts.length, 0)
assert.equal(agent.messages.at(-1).content, 'reply false')
const replay = await fetch(new URL('threads/' + threadId, url))
assert.equal(replay.status, 200)
assert.match(replay.headers.get('content-type'), /application\/json/)
const thread = await replay.json()
assert.equal(thread.threadId, threadId)
assert.equal(thread.status, 'completed')
assert.equal(thread.messages.at(-1).content, 'reply false')
assert.equal(thread.messages.filter(m => m.role === 'activity').length, 1)
EventSchemas.parse({ type: 'MESSAGES_SNAPSHOT', messages: thread.messages })
