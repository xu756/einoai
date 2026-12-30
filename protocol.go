package einoai

import (
	"context"
	"errors"
)

// ProtocolRunner is an alternative to an ADK agent for a protocol-native
// provider. Emit frames serially, before returning. The worker owns the
// context and persists each frame before it becomes visible to subscribers.
// A StreamResult may supply a best-effort projection for application hooks.
type ProtocolRunner func(ctx context.Context, emit func(ProtocolFrame) error) (*StreamResult, error)

// ProtocolFrame stores a JSON response (Status != 0) or one SSE payload.
// Data is a string to keep JSON numbers, nulls and union members lossless
// through Redis and application databases. Terminal frames are released
// only after the session lock has been cleared by the terminal transaction.
type ProtocolFrame struct {
	Status   int    `json:"status,omitempty"`
	Event    string `json:"event,omitempty"`
	Data     string `json:"data"`
	Terminal bool   `json:"terminal,omitempty"`
}

func (b *runEventBuilder) runProtocol(ctx context.Context, req CreateRunRequest) error {
	ended := false
	result, err := req.Protocol(ctx, func(frame ProtocolFrame) error {
		if ended {
			return errors.New("frame after protocol end")
		}
		if _, e := b.sink.appendEvent(ctx, b.sessionID, b.runID, EventProtocol, frame); e != nil {
			return e
		}
		if req.OnCompleted != nil || req.OnTerminated != nil {
			b.frames = append(b.frames, frame)
		}
		ended = frame.Terminal
		return nil
	})
	if result != nil {
		b.outputMessages, b.stepUsage = cloneMessages(result.Output), cloneTokenUsage(result.Usage)
		assignSessionMessageIDs(b.outputMessages, b.runID, "output")
		// A client tool call ends a provider request. Only ADK tool calls
		// represent intermediate steps of a running agent.
		b.providerReason = result.FinishReason
		if !IsToolStep(result.FinishReason) {
			b.pendingFinish = result.FinishReason
		}
	}
	if err == nil && !ended {
		return errors.New("missing terminal protocol frame")
	}
	return err
}
