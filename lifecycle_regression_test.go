package einoai

import (
	"context"
	"errors"
	"fmt"
	"os"
	"testing"
	"time"

	"github.com/cloudwego/eino/adk"
	"github.com/cloudwego/eino/schema"
	"github.com/redis/go-redis/v9"
)

type lifecycleAgent struct {
	reason string
	paused bool
}

func (a lifecycleAgent) Name(context.Context) string        { return "lifecycle" }
func (a lifecycleAgent) Description(context.Context) string { return "lifecycle test" }
func (a lifecycleAgent) Run(ctx context.Context, _ *adk.AgentInput, _ ...adk.AgentRunOption) *adk.AsyncIterator[*adk.AgentEvent] {
	iter, gen := adk.NewAsyncIteratorPair[*adk.AgentEvent]()
	defer gen.Close()
	if a.paused {
		gen.Send(adk.Interrupt(ctx, "continue?"))
		return iter
	}
	msg := schema.AssistantMessage("partial", nil)
	msg.ResponseMeta = &schema.ResponseMeta{FinishReason: a.reason}
	gen.Send(adk.EventFromMessage(msg, nil, schema.Assistant, ""))
	return iter
}

func (a lifecycleAgent) Resume(ctx context.Context, info *adk.ResumeInfo, _ ...adk.AgentRunOption) *adk.AsyncIterator[*adk.AgentEvent] {
	iter, gen := adk.NewAsyncIteratorPair[*adk.AgentEvent]()
	defer gen.Close()
	gen.Send(adk.EventFromMessage(schema.AssistantMessage(fmt.Sprint(info.ResumeData), nil), nil, schema.Assistant, ""))
	return iter
}

func TestFinishReasonAndHooksAgree(t *testing.T) {
	for _, tc := range []struct {
		reason string
		status RunStatus
	}{
		{"error", RunStatusFailed}, {"cancelled", RunStatusCancelled}, {"length", RunStatusCompleted},
	} {
		t.Run(tc.reason, func(t *testing.T) {
			store, cleanup := newTestRedisStore(t)
			defer cleanup()
			svc := NewService(store.rdb)
			results := make(chan *RunResult, 1)
			run, err := svc.CreateRun(t.Context(), CreateRunRequest{
				SessionID: "s", Agent: lifecycleAgent{reason: tc.reason},
				Messages:     []*schema.Message{schema.UserMessage("hi")},
				OnTerminated: func(_ context.Context, r *RunResult) error { results <- r; return nil },
			})
			if err != nil {
				t.Fatal(err)
			}
			select {
			case got := <-results:
				stored, err := svc.GetRunByID(t.Context(), "s", run.RunID)
				if err != nil {
					t.Fatal(err)
				}
				if got.Run.Status != tc.status || got.Run.Status != stored.Status || got.FinishReason != tc.reason {
					t.Fatalf("hook status %s reason %s, persisted %s", got.Run.Status, got.FinishReason, stored.Status)
				}
			case <-time.After(2 * time.Second):
				t.Fatal("missing terminal hook")
			}
		})
	}
}

func TestHooksReceiveIndependentData(t *testing.T) {
	svc := &service{}
	result := newRunResult(&RunInfo{RunID: "r", Status: RunStatusCompleted}, []*schema.Message{schema.UserMessage("original")}, nil)
	completed := false
	svc.invokeRunHooks(t.Context(), func(_ context.Context, r *RunResult) error {
		completed = true
		if r.Input[0].Content != "original" || r.Run.Status != RunStatusCompleted {
			t.Error("hook input was overwritten")
		}
		return nil
	}, func(_ context.Context, r *RunResult) error {
		r.Input[0].Content = "modified"
		r.Run.Status = RunStatusCancelled
		return nil
	}, result)
	if !completed {
		t.Fatal("OnTerminated suppressed OnCompleted")
	}
}

func TestRemoteDeleteDoesNotPersistHistory(t *testing.T) {
	store, cleanup := newTestRedisStore(t)
	defer cleanup()
	worker := NewService(store.rdb).(*service)
	other := NewService(store.rdb).(*service)
	hooks := make(chan struct{}, 1)
	ctx, cancel := context.WithTimeout(t.Context(), 4*time.Second)
	defer cancel()
	run, err := worker.CreateRun(ctx, CreateRunRequest{
		SessionID: "s", Agent: lifecycleAgent{paused: true},
		Messages:     []*schema.Message{schema.UserMessage("hi")},
		OnTerminated: func(context.Context, *RunResult) error { hooks <- struct{}{}; return nil },
	})
	if err != nil {
		t.Fatal(err)
	}
	stream, err := worker.SubscribeEvents(ctx, SubscribeRequest{SessionID: "s", RunID: run.RunID})
	if err != nil {
		t.Fatal(err)
	}
	defer stream.Close()
	for {
		ev, err := stream.Next(ctx)
		if err != nil {
			t.Fatal(err)
		}
		if ev.Type == EventInterrupted {
			break
		}
	}
	if err := other.DeleteSession(ctx, "s"); err != nil {
		t.Fatal(err)
	}
	for {
		worker.runMu.Lock()
		_, running := worker.runCancels[run.RunID]
		worker.runMu.Unlock()
		if !running {
			break
		}
		select {
		case <-ctx.Done():
			t.Fatal("worker did not exit")
		case <-time.After(10 * time.Millisecond):
		}
	}
	if len(hooks) != 0 {
		t.Error("deleted run triggered history hook")
	}
	if _, err := other.GetRunByID(ctx, "s", run.RunID); !errors.Is(err, ErrRunNotFound) {
		t.Fatal(err)
	}
}

func TestRunIDCannotAddressAnotherSession(t *testing.T) {
	store, cleanup := newTestRedisStore(t)
	defer cleanup()
	svc := NewService(store.rdb)
	ctx := t.Context()
	if err := store.initRun(ctx, &RunInfo{SessionID: "workspace:runs:child", RunID: "abc", Status: RunStatusRunning}); err != nil {
		t.Fatal(err)
	}
	id := "child:runs:abc"
	if _, err := svc.GetRunByID(ctx, "workspace", id); !errors.Is(err, ErrRunNotFound) {
		t.Errorf("unexpected lookup error %v", err)
	}
	if err := svc.CancelRun(ctx, "workspace", id); !errors.Is(err, ErrRunNotFound) {
		t.Errorf("unexpected cancellation error %v", err)
	}
	if err := svc.CancelRun(ctx, "workspace", "missing"); !errors.Is(err, ErrRunNotFound) {
		t.Errorf("missing run cancel: %v", err)
	}
	run, err := svc.GetRunByID(ctx, "workspace:runs:child", "abc")
	if err != nil || run.Status != RunStatusRunning {
		t.Fatal(fmt.Sprint(run, err))
	}
}

func TestHeartbeatOnlyRenewsActiveKeys(t *testing.T) {
	const ttl = time.Minute
	store, cleanup, db := newTestRedisStoreWithServer(t, ttl)
	defer cleanup()
	ctx := t.Context()
	if err := store.initRun(ctx, &RunInfo{SessionID: "s", RunID: "r", Status: RunStatusRunning}); err != nil {
		t.Fatal(err)
	}
	if _, err := store.appendEvent(ctx, RunEvent{SessionID: "s", RunID: "r", Type: EventRunStarted}); err != nil {
		t.Fatal(err)
	}
	db.FastForward(40 * time.Second)
	if _, err := store.heartbeat(ctx, "s", "r"); err != nil {
		t.Fatal(err)
	}
	db.FastForward(40 * time.Second)
	for _, key := range []string{runMetaKey("s", "r"), runEventsKey("s", "r"), currentRunKey("s")} {
		if !db.Exists(key) {
			t.Fatalf("quiet run lost %s", key)
		}
	}
	if _, err := store.finishRun(ctx, RunEvent{SessionID: "s", RunID: "r", Type: EventFinish, Data: FinishData{FinishReason: "stop"}}, RunStatusCompleted, ""); err != nil {
		t.Fatal(err)
	}
	db.FastForward(40 * time.Second)
	if _, err := store.heartbeat(ctx, "s", "r"); err != nil {
		t.Fatal(err)
	}
	db.FastForward(21 * time.Second)
	if db.Exists(runMetaKey("s", "r")) || db.Exists(runEventsKey("s", "r")) || db.Exists(currentRunKey("s")) || db.Exists(latestRunKey("s")) {
		t.Fatal("heartbeat retained a terminal run")
	}
}

// Exercise real XREAD blocking and expiration, using two independent clients.
// Set EINOAI_TEST_REDIS_ADDR to a disposable Redis TCP address to enable.
func TestRedisPauseAcrossInstances(t *testing.T) {
	addr := os.Getenv("EINOAI_TEST_REDIS_ADDR")
	if addr == "" {
		t.Skip("set EINOAI_TEST_REDIS_ADDR for an integration test")
	}
	const ttl = 600 * time.Millisecond
	ctx, cancel := context.WithTimeout(t.Context(), 8*time.Second)
	defer cancel()
	client := func() *redis.Client {
		db := redis.NewClient(&redis.Options{Addr: addr})
		t.Cleanup(func() { db.Close() })
		return db
	}
	db := client()
	worker := NewService(db, WithRedisTTL(ttl), WithRunTimeout(5*time.Second))
	other := NewService(client(), WithRedisTTL(ttl))
	sid := "integration:" + newRunID()
	req := CreateRunRequest{SessionID: sid, Agent: lifecycleAgent{paused: true}, Messages: []*schema.Message{schema.UserMessage("hi")}}
	run, err := worker.CreateRun(ctx, req)
	if err != nil {
		t.Fatal(err)
	}
	defer newRedisStore(db, ttl).deleteRun(context.Background(), sid, run.RunID)
	events, err := other.SubscribeEvents(ctx, SubscribeRequest{SessionID: sid, RunID: run.RunID})
	if err != nil {
		t.Fatal(err)
	}
	defer events.Close()
	for {
		ev, err := events.Next(ctx)
		if err != nil {
			t.Fatal(err)
		}
		if ev.Type == EventInterrupted {
			break
		}
	}
	time.Sleep(2 * ttl)
	if _, err := other.CreateRun(ctx, req); !errors.Is(err, ErrRunActive) {
		t.Fatalf("lost session ownership: %v", err)
	}
	current, err := other.LatestRun(ctx, sid)
	if err != nil || current == nil || current.Interrupt == nil {
		t.Fatalf("missing interrupt: %v %v", current, err)
	}
	answer := ResumeRequest{InterruptID: current.Interrupt.ID, Targets: map[string]any{}, Execution: req}
	for id := range current.Interrupt.Targets {
		answer.Targets[id] = true
	}
	if err := other.ResumeRun(ctx, sid, run.RunID, answer); err != nil {
		t.Fatal(err)
	}
	if err := worker.ResumeRun(ctx, sid, run.RunID, answer); !errors.Is(err, ErrNotInterrupted) {
		t.Fatalf("duplicate answer: %v", err)
	}
	for {
		ev, err := events.Next(ctx)
		if err != nil {
			t.Fatal(err)
		}
		if ev.Type == EventFinish {
			d, ok := DecodeEventData[FinishData](ev)
			if !ok || d.FinishReason != "stop" || len(d.Output) != 1 || d.Output[0].Content != "true" {
				t.Fatalf("bad finish %+v", d)
			}
			break
		}
	}
	if last, err := other.LatestRun(ctx, sid); err != nil || last == nil || last.RunID != run.RunID || last.Status != RunStatusCompleted {
		t.Fatalf("missing completed turn: %v %v", last, err)
	}
	if current, err := worker.GetRun(ctx, sid); err != nil || current != nil {
		t.Fatalf("session still occupied: %v %v", current, err)
	}
}

func TestFailureAlwaysReleasesSession(t *testing.T) {
	store, cleanup := newTestRedisStore(t)
	defer cleanup()
	ctx := t.Context()
	if err := store.initRun(ctx, &RunInfo{SessionID: "s", RunID: "r", Status: RunStatusRunning}); err != nil {
		t.Fatal(err)
	}
	svc := NewService(store.rdb).(*service)
	state := newRunEventBuilder(svc, "s", "r")
	state.outputMessages = []*schema.Message{{Role: schema.Assistant, Content: "partial", Extra: map[string]any{"unsupported": make(chan int)}}}
	if err := svc.finishFailed(ctx, state, "s", "r", errors.New("failure")); err != nil {
		t.Fatal(err)
	}
	if current, err := svc.GetRun(ctx, "s"); err != nil || current != nil {
		t.Fatalf("session busy %v %v", current, err)
	}
	events, err := store.readAfter(ctx, "s", "r", "", -1, 10)
	if err != nil || len(events) != 2 || events[0].Type != EventError || events[1].Type != EventFinish {
		t.Fatalf("missing error or finish %v %v", events, err)
	}
	if len(state.outputMessages) != 1 || state.outputMessages[0].Content != "partial" {
		t.Fatal("lost local partial output")
	}
}

func TestTerminalRacePublishesOneOutcome(t *testing.T) {
	store, cleanup := newTestRedisStore(t)
	defer cleanup()
	ctx := t.Context()
	if err := store.initRun(ctx, &RunInfo{SessionID: "s", RunID: "r", Status: RunStatusRunning}); err != nil {
		t.Fatal(err)
	}
	svc := NewService(store.rdb).(*service)
	start := make(chan struct{})
	const writers = 8
	results := make(chan error, writers)
	for i := range writers {
		go func() {
			<-start
			if i%2 == 0 {
				results <- svc.appendTerminalFinish(ctx, "s", "r", "error", nil, nil, RunStatusFailed, "diagnostic")
			} else {
				results <- svc.appendFinish(ctx, "s", "r", "cancelled", nil, nil)
			}
		}()
	}
	close(start)
	winners := 0
	for range writers {
		if err := <-results; err == nil {
			winners++
		} else if !errors.Is(err, errRunTerminal) {
			t.Error(err)
		}
	}
	if winners != 1 {
		t.Fatalf("got %d terminal writes", winners)
	}
	stored, err := svc.GetRunByID(ctx, "s", "r")
	if err != nil {
		t.Fatal(err)
	}
	events, err := store.readAfter(ctx, "s", "r", "", -1, 20)
	if err != nil || len(events) == 0 {
		t.Fatal(events, err)
	}
	last := events[len(events)-1]
	finish, ok := DecodeEventData[FinishData](last)
	if last.Type != EventFinish || !ok {
		t.Fatal(last)
	}
	switch stored.Status {
	case RunStatusFailed:
		if finish.FinishReason != "error" || len(events) != 2 || events[0].Type != EventError {
			t.Fatal(events)
		}
	case RunStatusCancelled:
		if finish.FinishReason != "cancelled" || len(events) != 1 {
			t.Fatalf("cancel included a stray error: %v", events)
		}
	default:
		t.Fatal(stored.Status)
	}
}

func TestPauseReleasesWorkerAndSurvivesRunTimeout(t *testing.T) {
	store, cleanup := newTestRedisStore(t)
	defer cleanup()
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	worker := newService(store.rdb, serviceOptions{runTimeout: 350 * time.Millisecond, interruptTTL: time.Hour})
	req := CreateRunRequest{SessionID: "s", Agent: lifecycleAgent{paused: true}, Messages: []*schema.Message{schema.UserMessage("hi")}}
	run, err := worker.CreateRun(ctx, req)
	if err != nil {
		t.Fatal(err)
	}
	events, err := worker.SubscribeEvents(ctx, SubscribeRequest{SessionID: "s", RunID: run.RunID})
	if err != nil {
		t.Fatal(err)
	}
	defer events.Close()
	for {
		ev, err := events.Next(ctx)
		if err != nil {
			t.Fatal(err)
		}
		if ev.Type == EventInterrupted {
			break
		}
	}
	worker.runMu.Lock()
	n := len(worker.runCancels)
	worker.runMu.Unlock()
	if n != 0 {
		t.Fatal("paused worker is still running")
	}
	time.Sleep(400 * time.Millisecond)
	other := NewService(store.rdb)
	current, err := other.GetRun(ctx, "s")
	if err != nil || current == nil || current.Interrupt == nil {
		t.Fatal(current, err)
	}
	if err = other.ResumeRun(ctx, "s", run.RunID, ResumeRequest{InterruptID: current.Interrupt.ID, Execution: req}); !errors.Is(err, ErrInvalidTarget) {
		t.Fatal(err)
	}
	if err = other.StopRun(ctx, "s", run.RunID); err != nil {
		t.Fatal(err)
	}
	if store.rdb.Exists(ctx, runMetaKey("s", run.RunID)).Val() != 0 {
		t.Fatal("checkpoint survived stop")
	}
}
