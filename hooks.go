package einoai

import (
	"context"
	"fmt"
)

func (s *service) invokeCompletionHook(ctx context.Context, sessionID, runID string, hook OnRunCompleted, result *RunResult) {
	if hook == nil {
		return
	}
	var hookErr error
	func() {
		defer func() {
			if recovered := recover(); recovered != nil {
				hookErr = fmt.Errorf("completion hook panic: %v", recovered)
			}
		}()
		hookErr = hook(ctx, result)
	}()
	if hookErr != nil && s.completionErrorHook != nil {
		s.completionErrorHook(ctx, sessionID, runID, hookErr)
	}
}

func (s *service) invokeRunHooks(ctx context.Context, onCompleted OnRunCompleted, onTerminated OnRunTerminated, result *RunResult) {
	if result == nil || result.Run == nil {
		return
	}
	sessionID, runID := result.Run.SessionID, result.Run.RunID
	if onTerminated != nil {
		terminal := result
		if result.Run.Status == RunStatusCompleted && onCompleted != nil {
			// A business hook can redact or mutate its copy before saving.
			terminal = &RunResult{
				Run: cloneRunInfo(result.Run), Input: cloneMessages(result.Input),
				Output: cloneMessages(result.Output), Messages: cloneMessages(result.Messages),
				UIChunks: append([]UIChunkData(nil), result.UIChunks...),
				Frames:   append([]ProtocolFrame(nil), result.Frames...),
				Usage:    cloneTokenUsage(result.Usage), FinishReason: result.FinishReason,
			}
		}
		s.invokeCompletionHook(ctx, sessionID, runID, OnRunCompleted(onTerminated), terminal)
	}
	if result.Run.Status == RunStatusCompleted {
		s.invokeCompletionHook(ctx, sessionID, runID, onCompleted, result)
	}
}
