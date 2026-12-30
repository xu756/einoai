package einoai

import (
	"context"
	"errors"
	"io"

	"github.com/cloudwego/eino/adk"
)

func (s *service) runAgent(ctx context.Context, b *runEventBuilder, req CreateRunRequest, next *continuation) error {
	if req.AgenticAgent != nil {
		messages, err := agenticInput(req.Messages)
		if err != nil {
			return err
		}
		return runTyped(ctx, s, b, req.AgenticAgent, messages, b.writeAgentic, req.RunOptions, next)
	}
	return runTyped(ctx, s, b, req.Agent, req.Messages, b.writeMessage, req.RunOptions, next)
}

// Both Eino message types share a single run, including across ADK checkpoints.
func runTyped[M adk.MessageType](ctx context.Context, s *service, b *runEventBuilder, agent adk.TypedAgent[M], messages []M, write func(context.Context, M) error, options []adk.AgentRunOption, next *continuation) error {
	runner := adk.NewTypedRunner(adk.TypedRunnerConfig[M]{
		Agent: agent, EnableStreaming: true, CheckPointStore: checkpointStore{db: s.store.rdb, key: runMetaKey(b.sessionID, b.runID)},
	})
	opts := append(options, adk.WithCheckPointID(b.runID))
	var iter *adk.AsyncIterator[*adk.TypedAgentEvent[M]]
	if next != nil {
		var err error
		iter, err = runner.ResumeWithParams(ctx, b.runID, &adk.ResumeParams{Targets: next.targets}, opts...)
		if err != nil {
			return err
		}
	} else {
		iter = runner.Run(ctx, messages, opts...)
	}
	var interrupted *adk.InterruptInfo
	for event, ok := iter.Next(); ok; event, ok = iter.Next() {
		if err := ctx.Err(); err != nil {
			return err
		}
		if event == nil {
			continue
		}
		if event.Err != nil {
			return event.Err
		}
		if event.Output != nil {
			if chunk, ok := event.Output.CustomizedOutput.(UIEvent); ok {
				if err := b.writeUIEvent(ctx, chunk); err != nil {
					return err
				}
			}
		}
		if event.Output != nil && event.Output.MessageOutput != nil {
			if err := consumeMessage(ctx, event.Output.MessageOutput, write); err != nil {
				return err
			}
			if err := b.endMessage(ctx); err != nil {
				return err
			}
		}
		if event.Action != nil && event.Action.Interrupted != nil {
			interrupted = event.Action.Interrupted
		}
	}
	if interrupted != nil {
		return &pendingInterrupt{interrupted}
	}
	return ctx.Err()
}

func consumeMessage[M adk.MessageType](ctx context.Context, v *adk.TypedMessageVariant[M], write func(context.Context, M) error) error {
	if !v.IsStreaming {
		return write(ctx, v.Message)
	}
	if v.MessageStream == nil {
		return errors.New("einoai: missing agent message stream")
	}
	defer v.MessageStream.Close()
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		msg, err := v.MessageStream.Recv()
		if err == io.EOF {
			return nil
		}
		if err != nil {
			return err
		}
		if err := write(ctx, msg); err != nil {
			return err
		}
	}
}
