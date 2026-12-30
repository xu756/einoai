package agui

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"slices"

	"github.com/cloudwego/eino/schema"
	"github.com/xu756/einoai"
	"github.com/xu756/einoai/internal/sse"
)

// Visibility is an explicit allowlist for private ADK events. Frontend calls
// are announced separately, only when the agent left them unanswered.
type Visibility struct {
	Reasoning bool
	Tool      func(name string) bool
}

type event = map[string]any
type encoder struct {
	write        func(any, bool) error
	run          *einoai.RunInfo
	visibility   Visibility
	current      string
	tools        []string
	open         []string
	visibleCalls map[string]bool
	previous     einoai.NormalizedTokenUsage
}

func (w *encoder) emit(e event) error {
	return w.write(e, w.current == w.run.ExchangeID)
}

// WriteStream emits exactly one AG-UI run. A reconnect after an approval
// starts with snapshots of earlier exchanges, never with old interrupts.
func WriteStream(ctx context.Context, rw http.ResponseWriter, run *einoai.RunInfo, stream einoai.EventStream, after int64, history bool, visibility Visibility) error {
	out := sse.New(rw, after)
	var prior *projection
	started := false
	return encode(ctx, run, stream, visibility, func(v any, current bool) error {
		if history && !current {
			if prior == nil {
				prior = newProjection(&Thread{})
			}
			if err := prior.apply(v); err != nil {
				return err
			}
		}
		if err := out.Write(v, current); err != nil {
			return err
		}
		e, ok := v.(event)
		if !ok || e["type"] != "RUN_STARTED" {
			return nil
		}
		if !started {
			started = true
			return nil
		}
		// Reserve both cursor positions on POST as well as GET, even when
		// the requesting client already has the baseline in memory.
		if !current || prior == nil {
			_ = out.Write(nil, false)
			return out.Write(nil, false)
		}
		prior.flush()
		t := prior.thread
		if err := out.Write(event{"type": "STATE_SNAPSHOT", "snapshot": t.State}, t.State != nil); err != nil {
			return err
		}
		return out.Write(event{"type": "MESSAGES_SNAPSHOT", "messages": t.Messages}, len(t.Messages) > 0)
	})
}

func encode(ctx context.Context, run *einoai.RunInfo, stream einoai.EventStream, visibility Visibility, write func(any, bool) error) error {
	w := encoder{write: write, run: run, visibility: visibility, visibleCalls: map[string]bool{}}
	if names, ok := run.Metadata["frontend_tools"].(string); ok {
		_ = json.Unmarshal([]byte(names), &w.tools)
	}
	for {
		ev, err := stream.Next(ctx)
		if err != nil {
			if ctx.Err() != nil {
				return ctx.Err()
			}
			if w.current == "" {
				// The stream can disappear before the first read.
				w.current = run.ExchangeID
				_ = w.fail()
				return err
			}
			if errors.Is(err, einoai.ErrRunNotFound) {
				return w.finish(event{"type": "cancelled"}, nil)
			}
			if err == io.EOF {
				err = io.ErrUnexpectedEOF
			}
			_ = w.fail()
			return err
		}
		if ev == nil {
			continue
		}
		done, err := w.consume(ev)
		if err != nil || done {
			return err
		}
	}
}

func (w *encoder) fail() error {
	return w.emit(event{"type": "RUN_ERROR", "message": "agent execution failed", "code": "agent_error"})
}

func (w *encoder) consume(ev *einoai.RunEvent) (bool, error) {
	switch ev.Type {
	case einoai.EventRunCreated, einoai.EventRunStarted:
		start, ok := einoai.DecodeEventData[einoai.RunCreatedData](ev)
		if !ok && ev.Type == einoai.EventRunStarted {
			return false, nil
		}
		w.current = start.ExchangeID
		if w.current == "" {
			w.current = w.run.ExchangeID
		}
		e := event{"type": "RUN_STARTED", "protocolVersion": "1.0", "threadId": w.run.SessionID, "runId": w.current}
		if ev.Type == einoai.EventRunCreated {
			if parent, _ := w.run.Metadata["parent_run_id"].(string); parent != "" {
				e["parentRunId"] = parent
			}
		}
		return false, w.emit(e)
	case einoai.EventTextStart, einoai.EventTextDelta, einoai.EventTextEnd:
		d, ok := einoai.DecodeEventData[einoai.TextData](ev)
		if !ok {
			return true, w.fail()
		}
		return false, w.message(ev.Type, d.ID, d.Delta, false)
	case einoai.EventReasoningStart, einoai.EventReasoningDelta, einoai.EventReasoningEnd:
		if !w.visibility.Reasoning {
			return false, nil
		}
		d, ok := einoai.DecodeEventData[einoai.ReasoningData](ev)
		if !ok {
			return true, w.fail()
		}
		return false, w.message(ev.Type, d.ID, d.Delta, true)
	case einoai.EventUI:
		d, ok := einoai.DecodeEventData[einoai.UIRecord](ev)
		if !ok || !json.Valid([]byte(d.Data)) {
			return true, w.fail()
		}
		return false, w.emitRaw(d.Data)
	case einoai.EventToolCall:
		d, ok := einoai.DecodeEventData[einoai.ToolCallData](ev)
		if !ok {
			return true, w.fail()
		}
		if w.visibility.Tool != nil && w.visibility.Tool(d.Name) {
			return false, w.call(d.ID, d.Name, d.Arguments)
		}
	case einoai.EventToolResult:
		d, ok := einoai.DecodeEventData[einoai.ToolResultData](ev)
		if !ok {
			return true, w.fail()
		}
		if !w.visibleCalls[d.ToolCallID] {
			return false, nil
		}
		content, ok := d.Content.(string)
		if !ok {
			b, _ := json.Marshal(d.Content)
			content = string(b)
		}
		return false, w.emit(event{"type": "TOOL_CALL_RESULT", "toolCallId": d.ToolCallID, "messageId": "result_" + d.ToolCallID, "role": "tool", "content": content})
	case einoai.EventInterrupted:
		p, ok := einoai.DecodeEventData[einoai.Interrupt](ev)
		if !ok {
			return true, w.fail()
		}
		if w.current == w.run.ExchangeID && w.run.Status == einoai.RunStatusCancelled {
			return false, nil
		}
		items, _ := interrupts(p)
		return w.current == w.run.ExchangeID, w.finish(event{"type": "interrupt", "interrupts": items}, p.Usage)
	case einoai.EventError:
		return true, w.fail()
	case einoai.EventFinish:
		d, ok := einoai.DecodeEventData[einoai.FinishData](ev)
		if !ok {
			return true, w.fail()
		}
		if err := w.closeTools(); err != nil {
			return true, err
		}
		if einoai.IsToolStep(d.FinishReason) {
			return false, nil
		}
		switch d.FinishReason {
		case "failed", "error":
			return true, w.fail()
		case "cancelled", "canceled":
			return true, w.finish(event{"type": "cancelled"}, d.Usage)
		}
		outcome := event{"type": "success"}
		// Only the final assistant's unconsumed client calls cross the boundary.
		if d.FinishReason == "stop" && len(d.Output) > 0 {
			last := d.Output[len(d.Output)-1]
			var pending []string
			if last != nil && last.Role == schema.Assistant {
				for _, tc := range last.ToolCalls {
					if !slices.Contains(w.tools, tc.Function.Name) {
						continue
					}
					if !w.visibleCalls[tc.ID] {
						if err := w.call(tc.ID, tc.Function.Name, tc.Function.Arguments); err != nil {
							return true, err
						}
					}
					pending = append(pending, tc.ID)
				}
			}
			if len(pending) > 0 {
				outcome["pendingToolCallIds"] = pending
			}
		}
		return true, w.finish(outcome, d.Usage)
	}
	return false, nil
}

func (w *encoder) emitRaw(data string) error {
	return w.write(json.RawMessage(data), w.current == w.run.ExchangeID)
}

func (w *encoder) message(kind einoai.EventType, id, delta string, reasoning bool) error {
	prefix, role := "TEXT_MESSAGE_", "assistant"
	if reasoning {
		prefix, role = "REASONING_MESSAGE_", "reasoning"
	}
	e := event{"messageId": id}
	switch kind {
	case einoai.EventTextStart, einoai.EventReasoningStart:
		e["type"], e["role"] = prefix+"START", role
	case einoai.EventTextDelta, einoai.EventReasoningDelta:
		e["type"], e["delta"] = prefix+"CONTENT", delta
	default:
		e["type"] = prefix + "END"
	}
	return w.emit(e)
}

func (w *encoder) call(id, name, args string) error {
	if !w.visibleCalls[id] {
		if err := w.emit(event{"type": "TOOL_CALL_START", "toolCallId": id, "toolCallName": name}); err != nil {
			return err
		}
		w.visibleCalls[id] = true
		w.open = append(w.open, id)
	}
	if args != "" {
		return w.emit(event{"type": "TOOL_CALL_ARGS", "toolCallId": id, "delta": args})
	}
	return nil
}
func (w *encoder) closeTools() error {
	for _, id := range w.open {
		if err := w.emit(event{"type": "TOOL_CALL_END", "toolCallId": id}); err != nil {
			return err
		}
	}
	w.open = nil
	return nil
}

func (w *encoder) finish(outcome event, usage *schema.TokenUsage) error {
	if err := w.closeTools(); err != nil {
		return err
	}
	e := event{"type": "RUN_FINISHED", "threadId": w.run.SessionID, "runId": w.current, "outcome": outcome}
	if u := einoai.NormalizeTokenUsage(usage); u != nil {
		e["usage"] = []event{{
			"inputTokens":       max(0, u.InputTokens-w.previous.InputTokens),
			"outputTokens":      max(0, u.OutputTokens-w.previous.OutputTokens),
			"totalTokens":       max(0, u.TotalTokens-w.previous.TotalTokens),
			"cachedInputTokens": max(0, u.CachedInputTokens-w.previous.CachedInputTokens),
			"reasoningTokens":   max(0, u.ReasoningTokens-w.previous.ReasoningTokens),
		}}
		w.previous = *u
	}
	return w.emit(e)
}
