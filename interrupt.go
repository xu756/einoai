package einoai

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"time"

	"github.com/cloudwego/eino/adk"
	"github.com/cloudwego/eino/schema"
	"github.com/redis/go-redis/v9"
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
	ErrCheckpoint     = errors.New("einoai: missing or incompatible checkpoint")
	ErrNotInterrupted = errors.New("einoai: run is not waiting for this interrupt")
	ErrInvalidTarget  = errors.New("einoai: unknown interrupt target")
)

// Interrupt identifies a single pause. Only Targets is intended for presentation.
type Interrupt struct {
	ID       string             `json:"id"`
	Targets  map[string]any     `json:"targets"`
	Usage    *schema.TokenUsage `json:"usage,omitempty"`
	snapshot []byte
	ttl      int64
}

// ResumeRequest binds a fresh agent and hooks on the receiving instance.
// Input messages and accumulated output always come from the stored snapshot.
type ResumeRequest struct {
	InterruptID string
	Targets     map[string]any
	Cancelled   bool
	Execution   CreateRunRequest
}

type pendingInterrupt struct{ info *adk.InterruptInfo }

func (*pendingInterrupt) Error() string { return "waiting for input" }

// Each Eino checkpoint key is a private field of the owning run hash. The
// original reservation, stop/delete and TTL therefore cover every ADK key.
type checkpointStore struct {
	db  *redis.Client
	key string
}

func (s checkpointStore) Get(ctx context.Context, id string) ([]byte, bool, error) {
	data, err := s.db.HGet(ctx, s.key, "cp:"+id).Bytes()
	if err == redis.Nil {
		return nil, false, nil
	}
	return data, err == nil, err
}

func (s checkpointStore) Set(ctx context.Context, id string, data []byte) error {
	const write = `
if redis.call("HGET",KEYS[1],"status") ~= "running" then return 0 end
redis.call("HSET",KEYS[1],ARGV[1],ARGV[2])
return 1`
	n, err := s.db.Eval(ctx, write, []string{s.key}, "cp:"+id, data).Int()
	if err == nil && n == 0 {
		return ErrRunNotFound
	}
	return err
}
func (s checkpointStore) Delete(ctx context.Context, id string) error {
	return s.db.HDel(ctx, s.key, "cp:"+id).Err()
}

// The SDK checkpoint restores the agent. This companion document restores
// the library's message and usage aggregation, not executable Go callbacks.
type continuation struct {
	Agent         string
	Step          int
	Input, Output []*schema.Message
	UIEvents      []UIRecord
	Usage         *schema.TokenUsage
	targets       map[string]any
	cancelled     bool
}

func agentIdentity(ctx context.Context, req CreateRunRequest) string {
	if req.Agent != nil && req.AgenticAgent == nil {
		return "message:" + req.Agent.Name(ctx)
	}
	if req.AgenticAgent != nil && req.Agent == nil {
		return "agentic:" + req.AgenticAgent.Name(ctx)
	}
	return ""
}

func (s *service) pause(ctx context.Context, run *RunInfo, req CreateRunRequest, b *runEventBuilder, info *adk.InterruptInfo) (err error) {
	// Agent.Name and application-defined interrupt serializers can panic.
	defer func() {
		if p := recover(); p != nil {
			err = fmt.Errorf("checkpoint panic: %v", p)
		}
	}()
	if err := b.closeOpenBlocks(ctx); err != nil {
		return err
	}
	if err := b.commitAssistantMessage(); err != nil {
		return err
	}
	p := Interrupt{ID: newRunID(), Targets: map[string]any{}}
	if s.interruptTTL > 0 {
		p.ttl = max(int64(1), s.interruptTTL.Milliseconds())
	}
	for _, ic := range info.InterruptContexts {
		if ic != nil && ic.IsRootCause {
			p.Targets[ic.ID] = ic.Info
		}
	}
	if len(p.Targets) == 0 {
		return errors.New("interrupt has no root target")
	}
	p.Usage = addTokenUsage(cloneTokenUsage(b.usage), b.stepUsage)
	p.snapshot, err = json.Marshal(continuation{
		Agent: agentIdentity(ctx, req), Step: b.stepIndex + 1, Input: req.Messages, Output: b.outputMessages,
		UIEvents: b.uiEvents, Usage: p.Usage,
	})
	if err != nil {
		return err
	}
	_, err = s.appendEvent(ctx, run.SessionID, run.RunID, EventInterrupted, p)
	return err
}

func (s *service) ResumeRun(ctx context.Context, sid, id string, answer ResumeRequest) error {
	run, err := s.GetRunByID(ctx, sid, id)
	if err != nil {
		return err
	}
	if run.Interrupt == nil || run.Interrupt.ID != answer.InterruptID {
		return ErrNotInterrupted
	}
	if !answer.Cancelled {
		if len(answer.Targets) != len(run.Interrupt.Targets) {
			return ErrInvalidTarget
		}
		for key := range run.Interrupt.Targets {
			if answer.Targets[key] == nil {
				return fmt.Errorf("%w: %s", ErrInvalidTarget, key)
			}
		}
	}
	req := answer.Execution
	if req.ExchangeID == "" {
		req.ExchangeID = newRunID()
	}
	key := runMetaKey(sid, id)
	raw, err := s.store.rdb.HGet(ctx, key, "snapshot").Bytes()
	if err == redis.Nil {
		return ErrNotInterrupted
	}
	if err != nil {
		return err
	}
	var saved continuation
	if json.Unmarshal(raw, &saved) != nil || saved.Agent == "" || saved.Agent != agentIdentity(ctx, req) {
		return ErrCheckpoint
	}
	saved.targets = cloneAnyMap(answer.Targets)
	saved.cancelled = answer.Cancelled
	now := time.Now()
	body, err := json.Marshal(storedEvent{Type: EventRunStarted, CreatedAt: now.UnixMilli(), Data: mustExchangeData(req.ExchangeID)})
	if err != nil {
		return err
	}
	// The claim and the new public run boundary must become visible together.
	// No instance may replay an answer, or wake a deleted or superseded task.
	const claim = `
if redis.call("GET",KEYS[3])~=ARGV[1] or redis.call("HGET",KEYS[1],"status")~="interrupted" or redis.call("HGET",KEYS[1],"pause_id")~=ARGV[2] then return "" end
if redis.call("HEXISTS",KEYS[1],"used:"..ARGV[3])~=0 then return "" end
if redis.call("HEXISTS",KEYS[1],"cp:"..ARGV[1])==0 or redis.call("EXISTS",KEYS[2])==0 then return "missing" end
redis.call("XADD",KEYS[2],"*","data",ARGV[5],"ts",ARGV[4])
redis.call("HSET",KEYS[1],"exchange_id",ARGV[3],"used:"..ARGV[3],"1","status","running","updated_at",ARGV[4])
redis.call("HDEL",KEYS[1],"interrupt","pause_id","snapshot")
local ttl=tonumber(ARGV[6])
for i=1,3 do
 if ttl>0 then redis.call("PEXPIRE",KEYS[i],ttl) else redis.call("PERSIST",KEYS[i]) end
end
return "ok"`
	result, err := s.store.rdb.Eval(ctx, claim, []string{key, runEventsKey(sid, id), currentRunKey(sid)}, id, answer.InterruptID, req.ExchangeID, now.UnixMilli(), body, s.store.ttlMilliseconds()).Text()
	if err != nil {
		return err
	}
	switch result {
	case "":
		return ErrNotInterrupted
	case "missing":
		return ErrCheckpoint
	}
	run.ExchangeID, run.Interrupt, run.Status = req.ExchangeID, nil, RunStatusRunning
	req.SessionID, req.Messages = sid, saved.Input
	req.RunOptions = slices.Clone(req.RunOptions)
	runCtx, cancel := s.newRunContext(ctx)
	s.registerRunCancel(id, cancel)
	go s.executeRun(runCtx, cancel, run, req, &saved)
	return nil
}

func mustExchangeData(id string) json.RawMessage {
	b, _ := json.Marshal(RunCreatedData{ExchangeID: id})
	return b
}
