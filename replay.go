package einoai

import (
	"context"
	"errors"
	"io"
	"time"

	"github.com/cloudwego/eino/schema"
)

// Both the worker and a saved result use the same block and tool encoders.
// A saved result never has access to Redis, an agent or its tools.
type eventSink interface {
	appendEvent(context.Context, string, string, EventType, any) (*RunEvent, error)
	appendFinish(context.Context, string, string, string, *schema.TokenUsage, []*schema.Message) error
}

type resultStream struct {
	created time.Time
	events  []*RunEvent
}

// ReplayResult rebuilds a completed turn from the Run and Output saved by a
// completion hook. It never emits Input or the full Messages history. A stored
// message can span several deltas. Only native Frames retain exact offsets.
func ReplayResult(ctx context.Context, result *RunResult) (EventStream, error) {
	if result == nil || result.Run == nil || result.Run.Status != RunStatusCompleted ||
		result.Run.SessionID == "" || result.Run.RunID == "" || result.Run.CreatedAt.IsZero() {
		return nil, errors.New("missing completed run identity")
	}
	reason := result.FinishReason
	switch reason {
	case "":
		reason = "stop"
	case "tool_calls", "tool-calls":
		if len(result.Frames) == 0 {
			return nil, errors.New("incomplete agent tool step")
		}
		// EventFinish marks the run boundary. The actual finish_reason is
		// contained in the provider payload, including terminal client calls.
		reason = "stop"
	case "error", "failed", "cancelled", "canceled":
		return nil, errors.New("invalid completed run finish reason")
	}
	run := result.Run
	stream := &resultStream{created: run.CreatedAt}
	model, _ := run.Metadata["model"].(string)
	if _, err := stream.appendEvent(ctx, run.SessionID, run.RunID, EventRunCreated, RunCreatedData{Model: model}); err != nil {
		return nil, err
	}
	if len(result.Frames) > 0 {
		for i, frame := range result.Frames {
			if frame.Terminal != (i == len(result.Frames)-1) {
				return nil, errors.New("invalid saved protocol stream")
			}
			if _, err := stream.appendEvent(ctx, run.SessionID, run.RunID, EventProtocol, frame); err != nil {
				return nil, err
			}
		}
		return stream, stream.appendFinish(ctx, run.SessionID, run.RunID, reason, result.Usage, result.Output)
	}
	b := newRunEventBuilder(stream, run.SessionID, run.RunID)
	chunks := result.UIChunks
	for i := 0; i <= len(result.Output); i++ {
		for len(chunks) > 0 && chunks[0].Before == i {
			if _, err := stream.appendEvent(ctx, run.SessionID, run.RunID, EventUIChunk, chunks[0]); err != nil {
				return nil, err
			}
			chunks = chunks[1:]
		}
		if i == len(result.Output) {
			break
		}
		msg := result.Output[i]
		if msg == nil || (msg.Role != schema.Assistant && msg.Role != schema.Tool) {
			return nil, errors.New("saved output must contain only assistant and tool messages")
		}
		if err := b.writeMessage(ctx, cloneMessage(msg)); err != nil {
			return nil, err
		}
		if err := b.endMessage(ctx); err != nil {
			return nil, err
		}
	}
	if len(chunks) > 0 {
		return nil, errors.New("invalid saved UI chunk offset")
	}
	if err := b.closeOpenBlocks(ctx); err != nil {
		return nil, err
	}
	if err := stream.appendFinish(ctx, run.SessionID, run.RunID, reason, result.Usage, result.Output); err != nil {
		return nil, err
	}
	return stream, nil
}

func (s *resultStream) appendEvent(ctx context.Context, sessionID, runID string, kind EventType, data any) (*RunEvent, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	ev := &RunEvent{SessionID: sessionID, RunID: runID, Type: kind, Data: data, CreatedAt: s.created}
	s.events = append(s.events, ev)
	return ev, nil
}

func (s *resultStream) appendFinish(ctx context.Context, sessionID, runID, reason string, usage *schema.TokenUsage, output []*schema.Message) error {
	_, err := s.appendEvent(ctx, sessionID, runID, EventFinish, FinishData{FinishReason: reason, Usage: usage, Output: output})
	return err
}

func (s *resultStream) Next(ctx context.Context) (*RunEvent, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if len(s.events) == 0 {
		return nil, io.EOF
	}
	ev := s.events[0]
	s.events = s.events[1:]
	return ev, nil
}

func (s *resultStream) Close() error { s.events = nil; return nil }
