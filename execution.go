package einoai

import (
	"context"
	"errors"
	"io"

	"github.com/cloudwego/eino/adk"
)

func (s *service) runAgent(ctx context.Context, b *runEventBuilder, req CreateRunRequest) error {
	if req.Protocol != nil {
		return b.runProtocol(ctx, req)
	}
	if req.AgenticAgent != nil {
		messages, err := agenticInput(req.Messages)
		if err != nil {
			return err
		}
		return runTyped(ctx, s, b, req.AgenticAgent, messages, b.writeAgentic, req.RunOptions)
	}
	return runTyped(ctx, s, b, req.Agent, req.Messages, b.writeMessage, req.RunOptions)
}

// Both Eino message types share a single run, including across ADK checkpoints.
func runTyped[M adk.MessageType](ctx context.Context, s *service, b *runEventBuilder, agent adk.TypedAgent[M], messages []M, write func(context.Context, M) error, options []adk.AgentRunOption) error {
	runner := adk.NewTypedRunner(adk.TypedRunnerConfig[M]{
		Agent: agent, EnableStreaming: true, CheckPointStore: &checkpointStore{},
	})
	opts := append(options, adk.WithCheckPointID(b.runID))
	iter := runner.Run(ctx, messages, opts...)
	for {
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
				if chunk, ok := event.Output.CustomizedOutput.(UIMessageChunk); ok {
					if err := b.writeUIChunk(ctx, chunk); err != nil {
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
		if ctx.Err() != nil || interrupted == nil {
			return ctx.Err()
		}
		targets, err := s.awaitResume(ctx, b.sessionID, b.runID, interrupted)
		if err != nil {
			return err
		}
		iter, err = runner.ResumeWithParams(ctx, b.runID, &adk.ResumeParams{Targets: targets}, opts...)
		if err != nil {
			return err
		}
	}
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
