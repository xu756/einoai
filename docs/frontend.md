# 接入 @xu756/ai

以 [playground 的配置](https://github.com/xu756/ui/blob/main/apps/playground/src/lib/ai-chat-config.ts) 和 [现有渲染组件](https://github.com/xu756/ui/blob/main/apps/playground/src/components/generative-ui.tsx) 为例。五个请求的地址和方法可以直接沿用。下文是前端修改建议，示例后端不提供模型列表、重命名、上传、分享或导出接口。

## 两类业务组件

| 场景 | 后端发什么 | 前端如何处理 |
| --- | --- | --- |
| 服务端查询后展示结果 | `get_weather` 的 `TOOL_CALL_START / ARGS / END / RESULT` | 保留 `toolRenderers.get_weather`。从 `input` 读取城市，从 `output` 读取结果 |
| 业务卡片和进度 | `ACTIVITY_SNAPSHOT` 和同一 `messageId` 的 `ACTIVITY_DELTA` | 保留 `activityRenderers.weather_card`，以 `content` 渲染 |
| Eino 暂停，用户决定后继续 | `RUN_FINISHED.outcome.type === 'interrupt'` | 按 `interrupt.toolCallId` 关联工具卡片，用 `resume[]` 回答每个 `interrupt.id` |
| 真正在浏览器执行的工具 | 成功结束且 `outcome.pendingToolCallIds` 中有对应调用 | 使用现有 `respondTool` 将 `role: 'tool'` 的消息放入下一次请求 |

Gin 示例的天气工具返回模拟数据，字段有 `city`、`temperature`、`condition`、`humidity`、`wind`。直接使用现有天气工具渲染器即可。换成自有业务组件时，由后端选择公开哪些结构化字段，前端把稳定的工具名或 `activityType` 映射到本地 React 组件。只需展示查询结果时，任选工具卡片或 Activity 卡片，避免重复渲染。

## Eino 人工确认

示例把 `confirm_action` 注册为 Eino 服务端工具，等待用户决定时写 Redis 检查点。保留 `toolRenderers.confirm_action`，从 `frontendTools` 移除同名声明。按钮暂时禁用，直到收到 `RUN_FINISHED` 的待回答问题。用户的同意和拒绝都需要恢复 Agent。

### 1. 扩展消息类型和状态

在 [types.ts](https://github.com/xu756/ui/blob/main/packages/ai/src/types.ts) 的 `AgUiRunAgentInput` 增加 `resume?: ResumeEntry[]`，给 `RUN_FINISHED` 分支增加 `outcome?: RunFinishedOutcome`。可复用 `@ag-ui/core` 1.0 的类型。工具渲染上下文增加当前问题和提交答复的方法。

```ts
import type { Interrupt, ResumeEntry, RunFinishedOutcome } from '@ag-ui/core'

type ApprovalProps = {
  interrupt?: Interrupt
  resolveInterrupt: (id: string, answer: unknown) => Promise<void>
}
```

在 [use-ai-chat.ts](https://github.com/xu756/ui/blob/main/packages/ai/src/use-ai-chat.ts) 消费事件的循环里处理结束事件。普通发送和刷新续读都会经过这个循环。切换线程时清除旧线程的待答状态。若一次出现多个问题，先在前端收集每项答复，再合并提交。

```ts
if (event.type === 'RUN_FINISHED') {
  const outcome = event.outcome
  setPendingInterrupts(outcome?.type === 'interrupt' ? outcome.interrupts : [])
}
```

`RUN_FINISHED` 为中断时不要启动普通前端工具的自动执行逻辑。对每张工具卡片，使用 `pendingInterrupts.find(i => i.toolCallId === toolCallId)`。没有 `toolCallId` 的问题可以在输入框上方统一展示。表单类型从 `responseSchema` 获取。

### 2. 复用 stream 发送回答

在现有 hook 内复用 `buildStreamRequestParams`、`config.stream` 和 `consumeStream`。下面的 `base` 为当前完整的请求参数，包含累计消息、工具、上下文和最新状态。调用方在点击时构建它，为本次请求传入新的 AbortSignal，并复用现有的 loading、错误和取消逻辑。

```ts
import type { AIChatStreamRequestParams } from '@xu756/ai'
import type { Interrupt, ResumeEntry } from '@ag-ui/core'

function buildResume(
  base: AIChatStreamRequestParams,
  pending: Interrupt[],
  answers: Map<string, unknown>,
): AIChatStreamRequestParams {
  if (pending.length === 0) throw new Error('当前没有待回答的问题')
  const resume: ResumeEntry[] = pending.map(item => {
    if (!answers.has(item.id)) throw new Error('请先回答所有问题')
    return { interruptId: item.id, status: 'resolved', payload: answers.get(item.id) }
  })
  const runId = crypto.randomUUID()
  return {
    ...base,
    runId,
    runAgentInput: { ...base.runAgentInput, runId, resume },
  }
}
```

```ts
const next = buildResume(base, pendingInterrupts, answers)
const stream = await configRef.current.stream(next)
await consumeStream(stream, next.threadId, controller)
```

`base.threadId` 保持不变。一次提交生成一个新 `runId`，网络重试复用同一个请求。提交失败时保留问题和已选答案。标准客户端也可以直接使用 `HttpAgent.pendingInterrupts` 和 `agent.runAgent({ runId, resume })`，参见[可运行的 SDK 测试](../integration/sdk/roundtrip.mjs)。

### 3. 修改审批卡片的按钮行为

在 `ApprovalCard` 中将当前的 `respondTool({approved, ...})` 改为交给 `resolveInterrupt`，它负责收集答案并调用上面的流程。

```tsx
<Button disabled={!interrupt || submitting}
  onClick={() => interrupt && resolveInterrupt(interrupt.id, true)}>
  批准
</Button>
<Button disabled={!interrupt || submitting}
  onClick={() => interrupt && resolveInterrupt(interrupt.id, false)}>
  拒绝
</Button>
```

`payload` 由 `responseSchema` 决定。示例要求布尔值。`false` 表示拒绝并继续执行，`status: 'cancelled'` 且省略 `payload` 表示放弃本次等待。服务端执行回来后会发送 `TOOL_CALL_RESULT`，其内容为 `{"approved":true}` 或 `{"approved":false}`。前端用真实结果更新卡片。不要在收到服务端结果前伪造一条成功的工具消息。

[AG-UI 中断与恢复](https://docs.ag-ui.com/spec/1.0/basic/patterns/interrupt-resume) · [接口示例](api.md)
