package einoai

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sync"
	"time"

	"github.com/cloudwego/eino/adk"
)

// ResumableService also supports explicit Eino ADK interrupts. Closing an SSE
// subscriber does not interrupt the agent and does not require ResumeRun.
type ResumableService interface {
	RunLookupService
	// LatestRun returns the active run, otherwise the most recent retained terminal run.
	LatestRun(ctx context.Context, sessionID string) (*RunInfo, error)
	// StopRun removes one active execution and its replay data. CancelRun keeps its result.
	StopRun(ctx context.Context, sessionID, runID string) error
	ResumeRun(ctx context.Context, sessionID, runID string, req ResumeRequest) error
}

var (
	ErrNotInterrupted = errors.New("einoai: run is not waiting for this interrupt")
	ErrInvalidTarget  = errors.New("einoai: unknown interrupt target")
)

// Interrupt identifies one pause, even if the agent pauses at the same node twice.
type Interrupt struct {
	ID      string         `json:"id"`
	Targets map[string]any `json:"targets"`
}

// ResumeRequest supplies JSON-compatible values keyed by Eino interrupt target ID.
// An empty Targets map uses Eino's implicit resume-all behavior.
type ResumeRequest struct {
	InterruptID string         `json:"interrupt_id"`
	Targets     map[string]any `json:"targets,omitempty"`
}

// Checkpoints can contain the entire prompt and private agent state. Keep them
// inside their owning worker, never in the public run metadata or event stream.
type checkpointStore struct{ data sync.Map }

func (c *checkpointStore) Get(_ context.Context, id string) ([]byte, bool, error) {
	value, ok := c.data.Load(id)
	if !ok {
		return nil, false, nil
	}
	return value.([]byte), true, nil
}
func (c *checkpointStore) Set(_ context.Context, id string, data []byte) error {
	c.data.Store(id, data)
	return nil
}
func (c *checkpointStore) Delete(_ context.Context, id string) error { c.data.Delete(id); return nil }

func (s *service) ResumeRun(ctx context.Context, sessionID, runID string, req ResumeRequest) error {
	run, err := s.GetRunByID(ctx, sessionID, runID)
	if err != nil {
		return err
	}
	if run.Interrupt == nil || run.Interrupt.ID != req.InterruptID {
		return ErrNotInterrupted
	}
	for id := range req.Targets {
		if _, ok := run.Interrupt.Targets[id]; !ok {
			return fmt.Errorf("%w: %s", ErrInvalidTarget, id)
		}
	}
	data, err := json.Marshal(req.Targets)
	if err != nil {
		return err
	}
	// Only the first answer for this exact pause may wake the owning worker.
	const claim = `
if redis.call("HGET",KEYS[1],"status") ~= "interrupted" or redis.call("HGET",KEYS[1],"pause_id") ~= ARGV[1] then return 0 end
redis.call("HSET",KEYS[1],"resume",ARGV[2],"status","running","updated_at",ARGV[3])
redis.call("HDEL",KEYS[1],"interrupt","pause_id")
return 1`
	n, err := s.store.rdb.Eval(ctx, claim, []string{runMetaKey(sessionID, runID)}, req.InterruptID, data, time.Now().UnixMilli()).Int()
	if err != nil {
		return err
	}
	if n == 0 {
		return ErrNotInterrupted
	}
	return nil
}

func (s *service) awaitResume(ctx context.Context, sessionID, runID string, info *adk.InterruptInfo) (map[string]any, error) {
	pause := Interrupt{ID: newRunID(), Targets: make(map[string]any)}
	for _, target := range info.InterruptContexts {
		if target != nil && target.IsRootCause {
			pause.Targets[target.ID] = target.Info
		}
	}
	if _, err := s.appendEvent(ctx, sessionID, runID, EventInterrupted, pause); err != nil {
		return nil, err
	}
	// The reply can arrive at any instance. Waiting stays subject to the original
	// run timeout and cancellation, and never holds a Redis connection open.
	// Consume a pending answer only while this run can still continue.
	// Deletion or cancellation must win over an unconsumed answer.
	const consume = `
local status = redis.call("HGET", KEYS[1], "status")
if not status then return "__deleted__" end
if status == "interrupted" then return "" end
if status ~= "running" then return "__terminal__" end
local answer = redis.call("HGET", KEYS[1], "resume")
if not answer then return "" end
redis.call("HDEL", KEYS[1], "resume")
return answer`
	key := runMetaKey(sessionID, runID)
	ticker := time.NewTicker(150 * time.Millisecond)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-ticker.C:
			data, err := s.store.rdb.Eval(ctx, consume, []string{key}).Text()
			if err != nil {
				return nil, err
			}
			switch data {
			case "":
				continue
			case "__deleted__":
				return nil, errSessionDeleted
			case "__terminal__":
				return nil, errRunTerminal
			}
			var targets map[string]any
			if err := json.Unmarshal([]byte(data), &targets); err != nil {
				return nil, err
			}
			return targets, nil
		}
	}
}
