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
await agent.runAgent({ runId: 'two', resume: [
  { interruptId: pause.id, status: 'resolved', payload: false },
] })
assert.equal(agent.pendingInterrupts.length, 0)
assert.equal(agent.messages.at(-1).content, 'reply false')
const replay = await fetch(url, { method: 'POST', headers: { 'X-Session-ID': threadId } })
assert.equal(replay.status, 200)
const events = (await replay.text()).split('\n')
  .filter(line => line.startsWith('data: '))
  .map(line => EventSchemas.parse(JSON.parse(line.slice(6))))
assert.deepEqual(events.filter(e => e.type === 'RUN_STARTED').map(e => e.runId), ['one', 'two'])
assert.equal(events.at(-1).outcome.type, 'success')
assert.equal(events.filter(e => e.type === 'ACTIVITY_SNAPSHOT').length, 1)
