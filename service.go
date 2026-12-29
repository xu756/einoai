package einoai

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"slices"
	"sync"
	"time"

	"github.com/cloudwego/eino/schema"
	"github.com/redis/go-redis/v9"
)

var errSessionDeleted = errors.New("session deleted")

const (
	sessionLockShards        = 64
	runLifecyclePollInterval = time.Second
)

type service struct {
	store               *redisStore
	runTimeout          time.Duration
	completionErrorHook CompletionErrorHandler

	runMu       sync.Mutex
	runCancels  map[string]context.CancelFunc
	deletedRuns map[string]struct{}

	sessionLocks [sessionLockShards]sync.Mutex
}

var (
	_ Service          = (*service)(nil)
	_ RunLookupService = (*service)(nil)
)

func newService(db *redis.Client, opts serviceOptions) *service {
	return &service{
		store:               newRedisStore(db, opts.redisTTL),
		runTimeout:          opts.runTimeout,
		completionErrorHook: opts.completionErrorHook,
		runCancels:          make(map[string]context.CancelFunc),
		deletedRuns:         make(map[string]struct{}),
	}
}

func (s *service) CreateRun(ctx context.Context, req CreateRunRequest) (*RunInfo, error) {
	if req.SessionID == "" {
		return nil, errors.New("sessionID is required")
	}
	if req.Agent == nil && req.AgenticAgent == nil {
		return nil, errors.New("agent is required")
	}

	if req.Agent != nil && req.AgenticAgent != nil {
		return nil, errors.New("specify only one agent")
	}
	snapshotMessages, err := requestSnapshotMessages(req.Messages)
	if err != nil {
		return nil, err
	}

	lock := s.sessionLock(req.SessionID)
	lock.Lock()
	defer lock.Unlock()

	currentRun, err := s.store.getCurrentRun(ctx, req.SessionID)
	if err != nil {
		return nil, err
	}
	if currentRun != nil && !isTerminalRunStatus(currentRun.Status) {
		return nil, fmt.Errorf("%w: run %s for session %s", ErrRunActive, currentRun.RunID, req.SessionID)
	}
	if currentRun != nil {
		if err := s.store.clearCurrentRunIfMatches(ctx, req.SessionID, currentRun.RunID); err != nil {
			return nil, err
		}
	}

	run := &RunInfo{
		SessionID: req.SessionID,
		RunID:     newRunID(),
		Status:    RunStatusQueued,
		Metadata:  cloneAnyMap(req.Metadata),
	}
	assignSessionMessageIDs(snapshotMessages, run.RunID, "input")

	if err := s.store.initRun(ctx, run); err != nil {
		if errors.Is(err, ErrRunActive) {
			if active, getErr := s.store.getCurrentRun(ctx, req.SessionID); getErr == nil && active != nil {
				return nil, fmt.Errorf("%w: run %s for session %s", ErrRunActive, active.RunID, req.SessionID)
			}
		}
		return nil, err
	}
	model, _ := run.Metadata["model"].(string)
	if _, err := s.appendEvent(detachContext(ctx), run.SessionID, run.RunID, EventRunCreated, RunCreatedData{Model: model}); err != nil {
		_ = s.store.deleteRun(context.Background(), run.SessionID, run.RunID)
		return nil, err
	}

	runCtx, cancel := s.newRunContext(ctx)
	s.registerRunCancel(run.RunID, cancel)
	req.Messages = snapshotMessages
	req.RunOptions = slices.Clone(req.RunOptions)
	go s.executeRun(runCtx, cancel, cloneRunInfo(run), req)

	return cloneRunInfo(run), nil
}

// GetRun returns the current non-terminal run for a session.
func (s *service) GetRun(ctx context.Context, sessionID string) (*RunInfo, error) {
	if sessionID == "" {
		return nil, errors.New("sessionID is required")
	}
	run, err := s.store.getCurrentRun(ctx, sessionID)
	if err != nil {
		return nil, err
	}
	if run == nil {
		return nil, nil
	}
	if isTerminalRunStatus(run.Status) {
		_ = s.store.clearCurrentRunIfMatches(ctx, sessionID, run.RunID)
		return nil, nil
	}
	return run, nil
}

// GetRunByID returns persisted metadata for a specific run, including terminal runs.
func (s *service) GetRunByID(ctx context.Context, sessionID string, runID string) (*RunInfo, error) {
	if sessionID == "" {
		return nil, errors.New("sessionID is required")
	}
	if runID == "" {
		return nil, errors.New("runID is required")
	}
	run, err := s.store.getRun(ctx, sessionID, runID)
	if err != nil {
		return nil, err
	}
	if run == nil {
		return nil, fmt.Errorf("%w: run %s for session %s", ErrRunNotFound, runID, sessionID)
	}
	return run, nil
}

func (s *service) DeleteSession(ctx context.Context, sessionID string) error {
	if sessionID == "" {
		return errors.New("sessionID is required")
	}

	lock := s.sessionLock(sessionID)
	lock.Lock()
	defer lock.Unlock()

	run, err := s.store.getCurrentRun(ctx, sessionID)
	if err != nil {
		return err
	}
	if run != nil && !isTerminalRunStatus(run.Status) {
		s.markRunDeleted(run.RunID)
		_ = s.cancelActiveRun(run.RunID)
	}
	return s.store.deleteSession(ctx, sessionID)
}

func (s *service) CancelRun(ctx context.Context, sessionID string, runID string) error {
	if sessionID == "" {
		return errors.New("sessionID is required")
	}
	if runID == "" {
		return errors.New("runID is required")
	}
	run, err := s.store.getRun(ctx, sessionID, runID)
	if err != nil {
		return err
	}
	if run == nil || isTerminalRunStatus(run.Status) {
		return nil
	}
	if s.cancelActiveRun(runID) {
		return nil
	}
	if err := s.appendFinish(ctx, sessionID, runID, "cancelled", nil, nil); err != nil {
		return err
	}
	return nil
}

func (s *service) SubscribeEvents(ctx context.Context, req SubscribeRequest) (EventStream, error) {
	if req.SessionID == "" {
		return nil, errors.New("sessionID is required")
	}
	if req.RunID == "" {
		return nil, errors.New("runID is required")
	}
	run, err := s.store.getRun(ctx, req.SessionID, req.RunID)
	if err != nil {
		return nil, err
	}
	if run == nil {
		return nil, fmt.Errorf("%w: run %s for session %s", ErrRunNotFound, req.RunID, req.SessionID)
	}
	return newRedisEventStream(s.store, req.SessionID, req.RunID, req.AfterEventID), nil
}

func (s *service) executeRun(ctx context.Context, cancel context.CancelFunc, run *RunInfo, req CreateRunRequest) {
	defer cancel()
	defer s.unregisterRunCancel(run.RunID)

	sessionID, runID := run.SessionID, run.RunID
	persistCtx := detachContext(ctx)

	if s.isRunDeleted(runID) {
		return
	}
	if err := s.store.setRunStatus(persistCtx, sessionID, runID, RunStatusRunning, ""); err != nil {
		return
	}
	if s.isRunDeleted(runID) {
		return
	}
	if _, err := s.appendEvent(persistCtx, sessionID, runID, EventRunStarted, nil); err != nil {
		return
	}

	watchCtx, stopWatch := context.WithCancel(context.Background())
	defer stopWatch()
	go s.watchRunLifecycle(watchCtx, sessionID, runID, cancel)

	state := newRunEventBuilder(s, sessionID, runID)
	err := state.runAgent(ctx, req)
	if errors.Is(err, errSessionDeleted) || s.isRunDeleted(runID) {
		return
	}
	if err == nil {
		reason := state.pendingFinish
		if reason == "" {
			reason = "stop"
		}
		err = state.writeFinish(persistCtx, reason, state.stepUsage)
	}
	switch {
	case errors.Is(err, errRunTerminal):
		// Another instance may have cancelled the run while we were writing.
		stored, getErr := s.store.getRun(persistCtx, sessionID, runID)
		if getErr != nil || stored == nil || stored.Status != RunStatusCancelled {
			return
		}
		state.collectPartial(persistCtx, "cancelled")
		run = stored
	case errors.Is(err, context.Canceled):
		s.finishCancelled(persistCtx, state, sessionID, runID)
		run.Status = RunStatusCancelled
	case err != nil:
		s.finishFailed(persistCtx, state, sessionID, runID, err)
		run.Status, run.Error = RunStatusFailed, err.Error()
	default:
		run.Status = RunStatusCompleted
	}
	if s.isRunDeleted(runID) {
		return
	}
	run.UpdatedAt = time.Now()
	s.invokeRunHooks(persistCtx, req.OnCompleted, req.OnTerminated, newRunResult(run, req.Messages, state))
}

func newRunResult(run *RunInfo, input []*schema.Message, state *runEventBuilder) *RunResult {
	var output []*schema.Message
	var usage *schema.TokenUsage
	var finishReason string
	if state != nil {
		output = state.outputMessages
		usage = state.usage
		finishReason = state.finishReason
	}
	return &RunResult{
		Run:          cloneRunInfo(run),
		Input:        cloneMessages(input),
		Output:       cloneMessages(output),
		Messages:     cloneMessages(append(append([]*schema.Message{}, input...), output...)),
		Usage:        cloneTokenUsage(usage),
		FinishReason: finishReason,
	}
}

func (s *service) watchRunLifecycle(ctx context.Context, sessionID, runID string, cancel context.CancelFunc) {
	ticker := time.NewTicker(runLifecyclePollInterval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			run, err := s.store.getRun(ctx, sessionID, runID)
			if err != nil {
				continue
			}
			if shouldCancelWatchedRun(run) {
				cancel()
				return
			}
		}
	}
}

func shouldCancelWatchedRun(run *RunInfo) bool {
	return run == nil || run.Status == RunStatusCancelled
}

func (state *runEventBuilder) collectPartial(ctx context.Context, reason string) {
	_ = state.closeOpenBlocks(ctx)
	_ = state.commitAssistantMessage()
	state.usage = addTokenUsage(state.usage, state.stepUsage)
	state.stepUsage = nil
	state.finishReason = reason
}

func (s *service) finishCancelled(ctx context.Context, state *runEventBuilder, sessionID, runID string) {
	state.collectPartial(ctx, "cancelled")
	_ = s.appendFinish(ctx, sessionID, runID, "cancelled", state.usage, cloneMessages(state.outputMessages))
}

func (s *service) finishFailed(ctx context.Context, state *runEventBuilder, sessionID, runID string, runErr error) {
	if runErr == nil {
		return
	}
	state.collectPartial(ctx, "error")
	_, _ = s.appendEvent(ctx, sessionID, runID, EventError, ErrorData{Message: runErr.Error()})
	_ = s.appendTerminalFinish(ctx, sessionID, runID, "error", state.usage, cloneMessages(state.outputMessages), RunStatusFailed, runErr.Error())
}

func (s *service) appendEvent(ctx context.Context, sessionID, runID string, typ EventType, data any) (*RunEvent, error) {
	if s.isRunDeleted(runID) {
		return nil, errSessionDeleted
	}
	ev, err := s.store.appendEvent(ctx, RunEvent{
		SessionID: sessionID,
		RunID:     runID,
		Type:      typ,
		Data:      data,
	})
	if errors.Is(err, ErrRunNotFound) && s.isRunDeleted(runID) {
		return nil, errSessionDeleted
	}
	return ev, err
}

func (s *service) appendFinish(ctx context.Context, sessionID, runID string, reason string, usage *schema.TokenUsage, output []*schema.Message) error {
	event := RunEvent{
		SessionID: sessionID,
		RunID:     runID,
		Type:      EventFinish,
		Data: FinishData{
			FinishReason: reason,
			Usage:        usage,
			Output:       output,
		},
	}
	if IsToolStep(reason) {
		_, err := s.appendEvent(ctx, sessionID, runID, event.Type, event.Data)
		return err
	}
	status := RunStatusCompleted
	switch reason {
	case "cancelled", "canceled":
		status = RunStatusCancelled
	case "error":
		status = RunStatusFailed
	}
	return s.appendTerminalFinish(ctx, sessionID, runID, reason, usage, output, status, "")

}

func (s *service) appendTerminalFinish(ctx context.Context, sessionID, runID, reason string, usage *schema.TokenUsage, output []*schema.Message, status RunStatus, errText string) error {
	_, err := s.store.finishRun(ctx, RunEvent{
		SessionID: sessionID,
		RunID:     runID,
		Type:      EventFinish,
		Data: FinishData{
			FinishReason: reason,
			Usage:        usage,
			Output:       output,
		},
	}, status, errText)
	return err
}

func (s *service) newRunContext(ctx context.Context) (context.Context, context.CancelFunc) {
	base := detachContext(ctx)
	if s.runTimeout <= 0 {
		return context.WithCancel(base)
	}
	return context.WithTimeout(base, s.runTimeout)
}

func detachContext(ctx context.Context) context.Context {
	if ctx == nil {
		return context.Background()
	}
	return context.WithoutCancel(ctx)
}

func (s *service) sessionLock(sessionID string) *sync.Mutex {
	var hash uint32 = 2166136261
	for i := 0; i < len(sessionID); i++ {
		hash ^= uint32(sessionID[i])
		hash *= 16777619
	}
	return &s.sessionLocks[hash%sessionLockShards]
}

func (s *service) registerRunCancel(runID string, cancel context.CancelFunc) {
	s.runMu.Lock()
	defer s.runMu.Unlock()
	if s.runCancels == nil {
		s.runCancels = make(map[string]context.CancelFunc)
	}
	if s.deletedRuns == nil {
		s.deletedRuns = make(map[string]struct{})
	}
	delete(s.deletedRuns, runID)
	s.runCancels[runID] = cancel
}

func (s *service) unregisterRunCancel(runID string) {
	s.runMu.Lock()
	defer s.runMu.Unlock()
	delete(s.runCancels, runID)
	delete(s.deletedRuns, runID)
}

func (s *service) cancelActiveRun(runID string) bool {
	s.runMu.Lock()
	cancel := s.runCancels[runID]
	s.runMu.Unlock()
	if cancel == nil {
		return false
	}
	cancel()
	return true
}

func (s *service) markRunDeleted(runID string) {
	s.runMu.Lock()
	defer s.runMu.Unlock()
	if s.deletedRuns == nil {
		s.deletedRuns = make(map[string]struct{})
	}
	s.deletedRuns[runID] = struct{}{}
}

func (s *service) isRunDeleted(runID string) bool {
	s.runMu.Lock()
	defer s.runMu.Unlock()
	_, ok := s.deletedRuns[runID]
	return ok
}

func newRunID() string {
	b := make([]byte, 16)
	if _, err := rand.Read(b); err != nil {
		return fmt.Sprintf("%d", time.Now().UnixNano())
	}
	return hex.EncodeToString(b)
}
