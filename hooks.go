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
		s.invokeCompletionHook(ctx, sessionID, runID, OnRunCompleted(onTerminated), result)
	}
	if result.Run.Status == RunStatusCompleted {
		s.invokeCompletionHook(ctx, sessionID, runID, onCompleted, result)
	}
}
