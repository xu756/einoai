package httpapi_test

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/alicebob/miniredis/v2"
	"github.com/cloudwego/eino/adk"
	"github.com/cloudwego/eino/schema"
	"github.com/redis/go-redis/v9"
	"github.com/xu756/einoai"
	"github.com/xu756/einoai/httpapi"
)

var protocols = []struct{ path, body, final string }{
	{"/usechat/completions", `{"messages":[{"role":"user","parts":[{"type":"text","text":"hi"}]}]}`, `"type":"finish"`},
	{"/v1/chat/completions", `{"stream":true,"stream_options":{"include_usage":true},"messages":[{"role":"user","content":"hi"}]}`, `"finish_reason":"stop"`},
	{"/v1/responses", `{"stream":true,"input":"hi","metadata":{"key":"value"}}`, "response.completed"},
}

type liveAgent struct {
	testAgent
	release chan struct{}
}

func (a *liveAgent) Run(ctx context.Context, _ *adk.AgentInput, _ ...adk.AgentRunOption) *adk.AsyncIterator[*adk.AgentEvent] {
	a.calls.Add(1)
	it, gen := adk.NewAsyncIteratorPair[*adk.AgentEvent]()
	defer gen.Close()
	sr, sw := schema.Pipe[*schema.Message](2)
	go func() {
		defer sw.Close()
		sw.Send(schema.AssistantMessage("before-refresh", nil), nil)
		select {
		case <-ctx.Done():
		case <-a.release:
			sw.Send(&schema.Message{Content: "after-refresh", ResponseMeta: &schema.ResponseMeta{FinishReason: "stop"}}, nil)
		}
	}()
	gen.Send(adk.EventFromMessage(nil, sr, schema.Assistant, ""))
	return it
}

// Simulate a reload: discard the first HTTP connection, all rendered text,
// the request, and every response header. The route still knows the session.
func TestRefreshOnlyNeedsSessionID(t *testing.T) {
	for _, tc := range protocols {
		t.Run(tc.path, func(t *testing.T) {
			db := redis.NewClient(&redis.Options{Addr: miniredis.RunT(t).Addr()})
			defer db.Close()
			a := &liveAgent{release: make(chan struct{})}
			var configured, started atomic.Int32
			cfg := httpapi.Config{Agent: a, Model: "test", Configure: func(_ *http.Request, req *einoai.CreateRunRequest) error {
				configured.Add(1)
				req.OnStarted = func(ctx context.Context, run *einoai.RunInfo, input []*schema.Message) error {
					if run.Status != einoai.RunStatusRunning || run.SessionID != "tenant:1" || run.RunID == "" || len(input) != 1 || input[0].Content != "hi" || a.calls.Load() != 0 {
						return errors.New("input was not available before generation")
					}
					started.Add(1)
					return nil
				}
				return nil
			}}
			first := httptest.NewServer(httpapi.New(einoai.NewService(db), cfg))
			defer first.Close()
			other := httptest.NewServer(httpapi.New(einoai.NewService(db), cfg))
			defer other.Close()
			release := sync.OnceFunc(func() { close(a.release) })
			defer release()
			ctx, cancel := context.WithTimeout(t.Context(), 6*time.Second)
			defer cancel()
			connect := func(server *httptest.Server, body string) (*http.Response, *bufio.Reader) {
				req, err := http.NewRequestWithContext(ctx, "POST", server.URL+tc.path, strings.NewReader(body))
				if err != nil {
					t.Fatal(err)
				}
				req.Header.Set("X-Session-ID", "tenant:1")
				resp, err := server.Client().Do(req)
				if err != nil {
					t.Fatal(err)
				}
				if resp.StatusCode != 200 || !strings.HasPrefix(resp.Header.Get("Content-Type"), "text/event-stream") {
					resp.Body.Close()
					t.Fatal(resp.StatusCode, resp.Header)
				}
				rd := bufio.NewReader(resp.Body)
				for {
					line, err := rd.ReadString('\n')
					if err != nil {
						resp.Body.Close()
						t.Fatal(err)
					}
					if strings.Contains(line, "before-refresh") {
						break
					}
				}
				return resp, rd
			}
			old, _ := connect(first, tc.body)
			old.Body.Close()
			fresh, reader := connect(other, "")
			defer fresh.Body.Close()
			retry, otherReader := connect(first, tc.body)
			defer retry.Body.Close()
			if id := old.Header.Get("X-Run-ID"); id == "" || id != fresh.Header.Get("X-Run-ID") || id != retry.Header.Get("X-Run-ID") {
				t.Fatal("run changed")
			}
			release()
			for _, rd := range []*bufio.Reader{reader, otherReader} {
				tail, err := io.ReadAll(rd)
				if err != nil || !strings.Contains(string(tail), "after-refresh") || !strings.Contains(string(tail), tc.final) {
					t.Fatalf("incomplete live response %v %s", err, tail)
				}
			}
			if a.calls.Load() != 1 || configured.Load() != 1 || started.Load() != 1 {
				t.Fatalf("calls=%d configured=%d started=%d", a.calls.Load(), configured.Load(), started.Load())
			}
		})
	}
}

func TestReplayFromRedisThenDatabase(t *testing.T) {
	for _, tc := range protocols {
		t.Run(tc.path, func(t *testing.T) {
			srv := miniredis.RunT(t)
			db := redis.NewClient(&redis.Options{Addr: srv.Addr()})
			defer db.Close()
			a := &testAgent{}
			saved := make(chan *einoai.RunResult, 1)
			var row *einoai.RunResult
			reads := 0
			h := httpapi.New(einoai.NewService(db), httpapi.Config{
				Agent: a, Model: "test",
				Configure: func(_ *http.Request, req *einoai.CreateRunRequest) error {
					req.OnCompleted = func(_ context.Context, result *einoai.RunResult) error { saved <- result; return nil }
					return nil
				},
				LoadLatest: func(ctx context.Context, sid string) (*einoai.RunResult, error) {
					reads++
					if sid != "s" {
						t.Fatal(sid)
					}
					return row, nil
				},
			})
			post := func(body string, headers ...string) *httptest.ResponseRecorder {
				return send(h, "POST", tc.path, body, append([]string{"X-Session-ID", "s"}, headers...)...)
			}
			original := post(tc.body)
			if original.Code != 200 || reads != 0 {
				t.Fatal(original.Code, original.Body)
			}
			select {
			case row = <-saved:
			case <-time.After(2 * time.Second):
				t.Fatal("missing hook")
			}
			// Simulate serializing only one turn. History must never enter the output.
			row.Input = []*schema.Message{schema.UserMessage("hidden history")}
			row.Messages = row.Input
			data, err := json.Marshal(row)
			if err != nil {
				t.Fatal(err)
			}
			row = nil
			if err = json.Unmarshal(data, &row); err != nil {
				t.Fatal(err)
			}
			redisReplay := post("")
			if redisReplay.Code != 200 || redisReplay.Body.String() != original.Body.String() || reads != 0 {
				t.Fatal(redisReplay.Code, redisReplay.Body)
			}
			redisJSON := post("", "Accept", "application/json")
			if tc.path != "/usechat/completions" && (redisJSON.Code != 200 || !json.Valid(redisJSON.Body.Bytes())) {
				t.Fatal(redisJSON.Code, redisJSON.Body)
			}
			srv.FastForward(2 * time.Hour)
			replay := post("")
			if replay.Code != 200 || reads != 1 || !strings.HasPrefix(replay.Header().Get("Content-Type"), "text/event-stream") ||
				!strings.Contains(replay.Body.String(), tc.final) || !strings.Contains(replay.Body.String(), "answer hi") || strings.Contains(replay.Body.String(), "hidden history") ||
				replay.Header().Get("X-Run-ID") != row.Run.RunID {
				t.Fatalf("snapshot %d %s", replay.Code, replay.Body)
			}
			if tc.path != "/usechat/completions" {
				if strings.Contains(replay.Body.String(), "internal") || !strings.Contains(replay.Body.String(), `"total_tokens":5`) {
					t.Fatal(replay.Body)
				}
				if got := post("", "Accept", "application/json"); got.Body.String() != redisJSON.Body.String() {
					t.Fatalf("database JSON %s vs %s", got.Body, redisJSON.Body)
				}
			} else if !strings.Contains(replay.Body.String(), "reasoning-delta") {
				t.Fatal(replay.Body)
			}
			if w := post("", "Last-Event-ID", "1"); w.Code != 409 {
				t.Fatal(w.Code)
			}
			if a.calls.Load() != 1 {
				t.Fatal("replay ran the model")
			}
		})
	}
}

func TestRecoveryCannotStartNewTurn(t *testing.T) {
	a := &testAgent{}
	h, other := handlers(t, a)
	const path = "/api/v1/responses"
	post := func(body string, headers ...string) *httptest.ResponseRecorder {
		return send(h, "POST", path, body, append([]string{"X-Session-ID", "s"}, headers...)...)
	}
	if w := send(h, "POST", path, ""); w.Code != 400 {
		t.Fatal(w.Code)
	}
	if w := post(""); w.Code != 404 {
		t.Fatal(w.Code)
	}
	if w := post("{}"); w.Code != 400 {
		t.Fatal(w.Code)
	}
	for _, q := range []string{"result=true", "stream=true", "async=true"} {
		if w := send(h, "POST", path+"?"+q, `{"input":"hi"}`); w.Code != 400 {
			t.Fatal(w.Code)
		}
	}
	if a.calls.Load() != 0 {
		t.Fatal("created during invalid recovery")
	}
	first := post(`{"input":"first"}`)
	if first.Code != 200 {
		t.Fatal(first.Body)
	}
	if w := post(""); w.Body.String() != first.Body.String() {
		t.Fatal(w.Body)
	}
	if w := send(other, "POST", "/api/usechat/completions", "", "X-Session-ID", "s"); w.Code != 409 {
		t.Fatal(w.Code)
	}
	if w := post("", "Accept", "text/event-stream"); !strings.Contains(w.Body.String(), "response.completed") {
		t.Fatal(w.Body)
	}
	next := post(`{"input":"second"}`)
	if next.Code != 200 || !strings.Contains(next.Body.String(), "answer second") || next.Header().Get("X-Run-ID") == first.Header().Get("X-Run-ID") {
		t.Fatal(next.Body)
	}
	if w := post(""); w.Body.String() != next.Body.String() {
		t.Fatal(w.Body)
	}
	if w := post(`{"input":"retry"}`, "X-Run-ID", first.Header().Get("X-Run-ID")); w.Code != 404 {
		t.Fatal(w.Code)
	}
	if w := send(h, "GET", "/api/sessions/s/runs/"+first.Header().Get("X-Run-ID"), ""); w.Code != 404 {
		t.Fatal(w.Code)
	}
	if a.calls.Load() != 2 {
		t.Fatal(a.calls.Load())
	}
}

// The HTTP reader can release before the other process has observed the
// stop. Wait for the worker context too, before closing its Redis client.
func watchWorker(done chan struct{}) func(*http.Request, *einoai.CreateRunRequest) error {
	return func(_ *http.Request, req *einoai.CreateRunRequest) error {
		req.OnStarted = func(ctx context.Context, _ *einoai.RunInfo, _ []*schema.Message) error {
			context.AfterFunc(ctx, func() { close(done) })
			return nil
		}
		return nil
	}
}

func checkWorkerStopped(t *testing.T, done <-chan struct{}) {
	t.Helper()
	select {
	case <-done:
	case <-time.After(3 * time.Second):
		t.Fatal("remote worker ignored stop")
	}
}

func TestStopAndDeleteOrder(t *testing.T) {
	db := redis.NewClient(&redis.Options{Addr: miniredis.RunT(t).Addr()})
	defer db.Close()
	svc := einoai.NewService(db)
	var callbacks []string
	var previous, active string
	cfg := httpapi.Config{
		Agent: &testAgent{},
		AfterStop: func(ctx context.Context, sid, rid string) error {
			if rid != active || sid != "s" {
				t.Fatal(rid, sid)
			}
			if _, err := svc.GetRunByID(ctx, sid, rid); !errors.Is(err, einoai.ErrRunNotFound) {
				t.Fatal("stopped turn not removed", err)
			}
			if latest, err := svc.LatestRun(ctx, sid); err != nil || latest == nil || latest.RunID != previous {
				t.Fatal(latest, err)
			}
			callbacks = append(callbacks, "stop")
			return nil
		},
		AfterDelete: func(ctx context.Context, sid string) error {
			if latest, err := svc.LatestRun(ctx, sid); err != nil || latest != nil {
				t.Fatal(latest, err)
			}
			if _, err := svc.GetRunByID(ctx, sid, previous); !errors.Is(err, einoai.ErrRunNotFound) {
				t.Fatal("older turn not removed", err)
			}
			callbacks = append(callbacks, "delete")
			return fmt.Errorf("private cleanup failure")
		},
	}
	const path = "/v1/responses"
	first := send(httpapi.New(svc, cfg), "POST", path, `{"input":"first"}`, "X-Session-ID", "s")
	previous = first.Header().Get("X-Run-ID")
	cfg.Agent = &testAgent{pause: true}
	stopped := make(chan struct{})
	cfg.Configure = watchWorker(stopped)
	worker := httpapi.New(svc, cfg)
	other := httpapi.New(einoai.NewService(db), cfg)
	start := send(worker, "POST", path, `{"input":"next"}`, "X-Session-ID", "s")
	active = start.Header().Get("X-Run-ID")
	if start.Code != 409 || previous == "" || active == "" || active == previous {
		t.Fatal(start.Code, start.Body)
	}
	if w := send(other, "DELETE", path, "", "X-Session-ID", "s", "X-Run-ID", previous); w.Code != 404 || len(callbacks) > 0 {
		t.Fatal(w.Code)
	}
	if w := send(other, "DELETE", path, "", "X-Session-ID", "s"); w.Code != 202 {
		t.Fatal(w.Code, w.Body)
	}
	if w := send(other, "POST", path, "", "X-Session-ID", "s"); w.Body.String() != first.Body.String() {
		t.Fatal(w.Code, w.Body)
	}
	if w := send(other, "DELETE", "/sessions/s", ""); w.Code != 500 || strings.Contains(w.Body.String(), "private") {
		t.Fatal(w.Code, w.Body)
	}
	checkWorkerStopped(t, stopped)
	if fmt.Sprint(callbacks) != "[stop delete]" {
		t.Fatal(callbacks)
	}
}

func TestStorageErrorsNeverCreateOrExposeTurns(t *testing.T) {
	db := redis.NewClient(&redis.Options{Addr: miniredis.RunT(t).Addr()})
	defer db.Close()
	svc := einoai.NewService(db)
	a := &testAgent{}
	var calls int
	const path = "/v1/responses"
	cfg := httpapi.Config{Agent: a,
		Configure: func(_ *http.Request, req *einoai.CreateRunRequest) error {
			req.OnStarted = func(context.Context, *einoai.RunInfo, []*schema.Message) error {
				return errors.New("private write failure")
			}
			return nil
		},
		LoadLatest: func(_ context.Context, sid string) (*einoai.RunResult, error) {
			calls++
			switch sid {
			case "missing":
				return nil, nil
			case "wrong":
				return &einoai.RunResult{Run: &einoai.RunInfo{SessionID: "other", Status: einoai.RunStatusCompleted}, Output: []*schema.Message{schema.AssistantMessage("private", nil)}}, nil
			default:
				return nil, errors.New("private DB error")
			}
		},
		AfterDelete: func(context.Context, string) error { t.Fatal("cleanup after Redis failure"); return nil },
	}
	h := httpapi.New(svc, cfg)
	for sid, want := range map[string]int{"missing": 404, "wrong": 500, "error": 500} {
		w := send(h, "POST", path, "", "X-Session-ID", sid)
		if w.Code != want || strings.Contains(w.Body.String(), "private") {
			t.Fatal(w.Code, w.Body)
		}
	}
	if w := send(h, "POST", path, `{"input":"hi"}`, "X-Session-ID", "s"); w.Code != 500 || strings.Contains(w.Body.String(), "private") {
		t.Fatal(w.Code, w.Body)
	}
	if a.calls.Load() != 0 || calls != 3 {
		t.Fatal(a.calls.Load(), calls)
	}
	db.Close()
	if w := send(h, "DELETE", "/sessions/s", ""); w.Code != 500 {
		t.Fatal(w.Code)
	}
	if w := send(h, "POST", path, "", "X-Session-ID", "missing"); w.Code != 500 || calls != 3 {
		t.Fatal(w.Code, calls)
	}
}

func TestStopReleasesConnectedReaders(t *testing.T) {
	for _, tc := range protocols {
		t.Run(tc.path, func(t *testing.T) {
			db := redis.NewClient(&redis.Options{Addr: miniredis.RunT(t).Addr()})
			defer db.Close()
			a := &liveAgent{release: make(chan struct{})}
			defer close(a.release)
			stopped := make(chan struct{})
			config := httpapi.Config{Agent: a, Configure: watchWorker(stopped)}
			server := httptest.NewServer(httpapi.New(einoai.NewService(db), config))
			defer server.Close()
			other := httpapi.New(einoai.NewService(db), config)
			ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
			defer cancel()
			req, err := http.NewRequestWithContext(ctx, "POST", server.URL+tc.path, strings.NewReader(tc.body))
			if err != nil {
				t.Fatal(err)
			}
			req.Header.Set("X-Session-ID", "stop")
			res, err := server.Client().Do(req)
			if err != nil {
				t.Fatal(err)
			}
			defer res.Body.Close()
			reader := bufio.NewReader(res.Body)
			for {
				line, err := reader.ReadString('\n')
				if err != nil {
					t.Fatal(err)
				}
				if strings.Contains(line, "before-refresh") {
					break
				}
			}
			if w := send(other, "DELETE", tc.path, "", "X-Session-ID", "stop"); w.Code != 202 {
				t.Fatal(w.Body)
			}
			tail, err := io.ReadAll(reader)
			checkWorkerStopped(t, stopped)
			marker := map[string]string{"/usechat/completions": `"type":"abort"`, "/v1/chat/completions": `"error"`, "/v1/responses": `"status":"cancelled"`}[tc.path]
			if err != nil || !strings.Contains(string(tail), marker) || strings.Contains(string(tail), "unexpected EOF") {
				t.Fatal(err, string(tail))
			}
		})
	}
}
