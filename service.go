package einoai

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"log"
	"slices"
	"strings"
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
	interruptTTL        time.Duration
	titleGenerator      TitleGenerator
	titleTimeout        time.Duration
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
		titleGenerator:      opts.titleGenerator,
		titleTimeout:        opts.titleTimeout,
		store:               newRedisStore(db, opts.redisTTL),
		runTimeout:          opts.runTimeout,
		interruptTTL:        opts.interruptTTL,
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
		SessionID:  req.SessionID,
		RunID:      newRunID(),
		ExchangeID: req.ExchangeID,
		Status:     RunStatusQueued,
		Metadata:   cloneAnyMap(req.Metadata),
	}
	if run.ExchangeID == "" {
		run.ExchangeID = run.RunID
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
	// Use the exact same origin timestamp for Redis and database replays.
	if _, err := s.store.appendEvent(detachContext(ctx), RunEvent{
		SessionID: run.SessionID, RunID: run.RunID, Type: EventRunCreated,
		Data: RunCreatedData{Model: model, ExchangeID: run.ExchangeID}, CreatedAt: run.CreatedAt,
	}); err != nil {
		_ = s.store.deleteRun(context.Background(), run.SessionID, run.RunID)
		return nil, err
	}

	runCtx, cancel := s.newRunContext(ctx)
	s.registerRunCancel(run.RunID, cancel)
	req.Messages = snapshotMessages
	req.RunOptions = slices.Clone(req.RunOptions)
	events := make([]UIEvent, len(req.InitialEvents))
	for i, e := range req.InitialEvents {
		events[i] = cloneAnyMap(e)
	}
	req.InitialEvents = events
	go s.executeRun(runCtx, cancel, cloneRunInfo(run), req, nil)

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

func (s *service) LatestRun(ctx context.Context, sessionID string) (*RunInfo, error) {
	if sessionID == "" {
		return nil, errors.New("sessionID is required")
	}
	return s.store.latestRun(ctx, sessionID)
}

func (s *service) StopRun(ctx context.Context, sessionID, runID string) error {
	if sessionID == "" || runID == "" || strings.Contains(runID, ":") {
		return ErrRunNotFound
	}
	if err := s.store.stopRun(ctx, sessionID, runID); err != nil {
		return err
	}
	s.markRunDeleted(runID)
	s.cancelActiveRun(runID)
	return nil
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
		if err := s.StopRun(ctx, sessionID, run.RunID); err != nil && !errors.Is(err, ErrRunNotFound) {
			return err
		}
	}
	return s.store.deleteSession(ctx, sessionID)
}

func (s *service) CancelRun(ctx context.Context, sessionID string, runID string) error {
	run, err := s.GetRunByID(ctx, sessionID, runID)
	if err != nil {
		return err
	}
	if isTerminalRunStatus(run.Status) {
		return nil
	}
	// Let the local worker persist partial output where possible. For a
	// paused run, close the Redis pause before another instance can resume it.
	if run.Status == RunStatusRunning && s.cancelActiveRun(runID) {
		return nil
	}
	err = s.appendFinish(ctx, sessionID, runID, "cancelled", nil, nil)
	if errors.Is(err, errRunTerminal) {
		return nil
	}
	if err == nil {
		s.cancelActiveRun(runID)
	}
	return err
}

func (s *service) SubscribeEvents(ctx context.Context, req SubscribeRequest) (EventStream, error) {
	run, err := s.GetRunByID(ctx, req.SessionID, req.RunID)
	if err != nil {
		return nil, err
	}
	stream := newRedisEventStream(s.store, req.SessionID, req.RunID, req.AfterEventID)
	stream.terminal = isTerminalRunStatus(run.Status)
	return stream, nil
}

func (s *service) executeRun(ctx context.Context, cancel context.CancelFunc, run *RunInfo, req CreateRunRequest, continuation *continuation) {
	defer cancel()
	unregister := sync.OnceFunc(func() { s.unregisterRunCancel(run.RunID) })
	defer unregister()

	sessionID, runID := run.SessionID, run.RunID
	persistCtx := detachContext(ctx)

	state := newRunEventBuilder(s, sessionID, runID)
	if continuation != nil {
		state.outputMessages = continuation.Output
		state.uiEvents = continuation.UIEvents
		state.usage = continuation.Usage
		state.stepIndex = continuation.Step
		state.resetIDs()
	}
	err := s.startWorker(ctx, persistCtx, run, req, state, cancel, continuation)
	var waiting *pendingInterrupt
	if errors.As(err, &waiting) {
		// Release local ownership before a different request can claim the pause.
		unregister()
		err = s.pause(persistCtx, run, req, state, waiting.info)
		if err == nil {
			return
		}
	}
	if errors.Is(err, errSessionDeleted) || s.isRunDeleted(runID) {
		return
	}

	// A provider can report an unsuccessful finish without returning a Go
	// error. Treat those reasons the same as an explicit failure/cancellation.
	if err == nil {
		switch state.pendingFinish {
		case "cancelled", "canceled":
			err = context.Canceled
		case "error", "failed":
			err = errors.New("agent reported an unsuccessful finish")
		}
	}
	if err == nil {
		reason := state.pendingFinish
		if reason == "" {
			reason = "stop"
		}
		err = state.writeFinish(persistCtx, reason, state.stepUsage)
	}

	switch {
	case err == nil:
		run.Status = RunStatusCompleted
	case errors.Is(err, errRunTerminal):
		// A remote cancellation already closed the stream.
	case errors.Is(err, context.Canceled):
		run.Status = RunStatusCancelled
		err = s.finishCancelled(persistCtx, state, sessionID, runID)
	default:
		run.Status, run.Error = RunStatusFailed, err.Error()
		err = s.finishFailed(persistCtx, state, sessionID, runID, err)
	}
	if errors.Is(err, ErrRunNotFound) || errors.Is(err, errSessionDeleted) || s.isRunDeleted(runID) {
		return
	}
	if err != nil && !errors.Is(err, errRunTerminal) {
		log.Printf("einoai: could not persist terminal state for run %s: %v", runID, err)
		return
	}
	if req.OnTerminated == nil && req.OnCompleted == nil {
		return
	}
	if errors.Is(err, errRunTerminal) {
		stored, getErr := s.store.getRun(persistCtx, sessionID, runID)
		if getErr != nil || stored == nil || stored.Status != RunStatusCancelled {
			return
		}
		if state.finishReason != "cancelled" {
			state.collectPartial(persistCtx, "cancelled")
		}
		run = stored
	} else {
		run.UpdatedAt = time.Now()
	}
	s.invokeRunHooks(persistCtx, req.OnCompleted, req.OnTerminated, newRunResult(run, req.Messages, state))
}

// Keep startup errors on the same terminal path as execution errors.
func (s *service) startWorker(ctx, persistCtx context.Context, run *RunInfo, req CreateRunRequest, state *runEventBuilder, cancel context.CancelFunc, continuation *continuation) (err error) {
	defer func() {
		if p := recover(); p != nil {
			err = fmt.Errorf("agent panic: %v", p)
		}
	}()
	if continuation == nil {
		if err = s.store.setRunStatus(persistCtx, run.SessionID, run.RunID, RunStatusRunning, ""); err != nil {
			return err
		}
		if _, err = s.appendEvent(persistCtx, run.SessionID, run.RunID, EventRunStarted, nil); err != nil {
			return err
		}
	}
	if ctx.Err() != nil {
		return ctx.Err()
	}
	watchCtx, stopWatch := context.WithCancel(ctx)
	defer stopWatch()
	go s.watchRunLifecycle(watchCtx, run.SessionID, run.RunID, cancel)
	if continuation == nil {
		for _, e := range req.InitialEvents {
			if err := state.writeUIEvent(ctx, e); err != nil {
				return err
			}
		}
	}
	if continuation == nil && req.OnStarted != nil {
		started := cloneRunInfo(run)
		started.Status, started.UpdatedAt = RunStatusRunning, time.Now()
		if err := req.OnStarted(ctx, started, cloneMessages(req.Messages)); err != nil {
			return err
		}
		s.startTitle(ctx, started, req.AutoTitle)
		if err := ctx.Err(); err != nil {
			return err
		}
	}
	if continuation != nil && continuation.cancelled {
		return context.Canceled
	}
	err = s.runAgent(ctx, state, req, continuation)
	if ctx.Err() != nil {
		return ctx.Err()
	}
	return err
}

func newRunResult(run *RunInfo, input []*schema.Message, state *runEventBuilder) *RunResult {
	var output []*schema.Message
	var usage *schema.TokenUsage
	var finishReason string
	var uiEvents []UIRecord
	var modelResponseID string
	if state != nil {
		uiEvents = state.uiEvents
		modelResponseID = state.modelResponseID
		output = state.outputMessages
		usage = state.usage
		finishReason = state.finishReason
	}
	return &RunResult{
		Run:             cloneRunInfo(run),
		Input:           cloneMessages(input),
		Output:          cloneMessages(output),
		Messages:        cloneMessages(append(append([]*schema.Message{}, input...), output...)),
		Usage:           cloneTokenUsage(usage),
		FinishReason:    finishReason,
		ModelResponseID: modelResponseID,
		UIEvents:        uiEvents,
	}
}

func (s *service) watchRunLifecycle(ctx context.Context, sessionID, runID string, cancel context.CancelFunc) {
	interval := runLifecyclePollInterval
	if ttl := s.store.ttl; ttl > 0 {
		interval = min(interval, max(time.Millisecond, ttl/3))
	}
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			run, err := s.store.heartbeat(ctx, sessionID, runID)
			if err != nil {
				continue
			}
			if shouldCancelWatchedRun(run) {
				// A remote stop/delete already removed the Redis keys. Don't
				// attempt to publish a cancellation or run persistence hooks.
				if run == nil {
					s.markRunDeleted(runID)
				}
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

func (s *service) finishCancelled(ctx context.Context, state *runEventBuilder, sessionID, runID string) error {
	state.collectPartial(ctx, "cancelled")
	return s.appendFinish(ctx, sessionID, runID, "cancelled", state.usage, state.outputMessages)
}

func (s *service) finishFailed(ctx context.Context, state *runEventBuilder, sessionID, runID string, runErr error) error {
	if runErr == nil {
		return nil
	}
	state.collectPartial(ctx, "error")
	return s.appendTerminalFinish(ctx, sessionID, runID, "error", state.usage, state.outputMessages, RunStatusFailed, runErr.Error())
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
	if IsToolStep(reason) {
		_, err := s.appendEvent(ctx, sessionID, runID, EventFinish, FinishData{
			FinishReason: reason, Usage: usage, Output: output,
		})
		return err
	}
	status := RunStatusCompleted
	switch reason {
	case "cancelled", "canceled":
		status = RunStatusCancelled
	case "error", "failed":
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
	if s.runCancels[runID] != nil {
		s.deletedRuns[runID] = struct{}{}
	}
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
