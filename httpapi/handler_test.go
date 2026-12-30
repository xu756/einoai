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
	"os"
	"os/exec"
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
	"github.com/xu756/einoai/agui"
	"github.com/xu756/einoai/httpapi"
)

const request = `{"threadId":"demo","runId":"one","messages":[{"id":"u1","role":"user","content":"hello"}]}`

type agent struct {
	starts, resumes atomic.Int32
	pause, twice    bool
	release         chan struct{}
}

func (*agent) Name(context.Context) string        { return "interactive" }
func (*agent) Description(context.Context) string { return "interactive test" }
func (a *agent) Run(ctx context.Context, input *adk.AgentInput, _ ...adk.AgentRunOption) *adk.AsyncIterator[*adk.AgentEvent] {
	a.starts.Add(1)
	it, gen := adk.NewAsyncIteratorPair[*adk.AgentEvent]()
	defer gen.Close()
	if a.release != nil {
		sr, sw := schema.Pipe[*schema.Message](2)
		go func() {
			defer sw.Close()
			sw.Send(schema.AssistantMessage("before", nil), nil)
			select {
			case <-ctx.Done():
			case <-a.release:
				sw.Send(&schema.Message{Content: "after"}, nil)
			}
		}()
		gen.Send(adk.EventFromMessage(nil, sr, schema.Assistant, ""))
		return it
	}
	gen.Send(&adk.AgentEvent{Output: &adk.AgentOutput{CustomizedOutput: einoai.UIEvent{"type": "STATE_SNAPSHOT", "snapshot": map[string]any{"progress": 20}}}})
	gen.Send(&adk.AgentEvent{Output: &adk.AgentOutput{CustomizedOutput: einoai.UIEvent{"type": "STATE_DELTA", "delta": []any{map[string]any{"op": "replace", "path": "/progress", "value": 50}}}}})
	gen.Send(&adk.AgentEvent{Output: &adk.AgentOutput{CustomizedOutput: einoai.UIEvent{
		"type": "ACTIVITY_SNAPSHOT", "activityType": "weather", "messageId": "card_1",
		"content": map[string]any{"city": "Tokyo", "temperature": 23},
	}}})
	msg := schema.AssistantMessage("received "+input.Messages[len(input.Messages)-1].Content, nil)
	msg.ReasoningContent = "private thoughts"
	gen.Send(adk.EventFromMessage(msg, nil, schema.Assistant, ""))
	if a.pause {
		gen.Send(adk.StatefulInterrupt(ctx, agui.Prompt{Reason: "approval", Message: "Continue?", ResponseSchema: map[string]any{"type": "boolean"}}, "private state"))
	}
	return it
}

func (a *agent) Resume(ctx context.Context, info *adk.ResumeInfo, _ ...adk.AgentRunOption) *adk.AsyncIterator[*adk.AgentEvent] {
	a.resumes.Add(1)
	it, gen := adk.NewAsyncIteratorPair[*adk.AgentEvent]()
	defer gen.Close()
	if info.InterruptState != "private state" && info.InterruptState != "again" {
		gen.Send(&adk.AgentEvent{Err: errors.New("missing state")})
		return it
	}
	gen.Send(adk.EventFromMessage(schema.AssistantMessage(fmt.Sprintf("reply %v", info.ResumeData), nil), nil, schema.Assistant, ""))
	if a.twice && info.InterruptState != "again" {
		gen.Send(adk.StatefulInterrupt(ctx, "Name?", "again"))
	}
	return it
}

func handler(t *testing.T, addr string, cfg httpapi.Config) http.Handler {
	t.Helper()
	db := redis.NewClient(&redis.Options{Addr: addr})
	t.Cleanup(func() { db.Close() })
	return httpapi.New(einoai.NewService(db, einoai.WithRunTimeout(6*time.Second)), cfg)
}
func send(h http.Handler, method, path, body string, headers ...string) *httptest.ResponseRecorder {
	r := httptest.NewRequest(method, path, strings.NewReader(body))
	r.Header.Set("Content-Type", "application/json")
	for i := 0; i < len(headers); i += 2 {
		r.Header.Set(headers[i], headers[i+1])
	}
	w := httptest.NewRecorder()
	h.ServeHTTP(w, r)
	return w
}
func post(h http.Handler, body string) *httptest.ResponseRecorder {
	if body == "" {
		return send(h, "GET", "/agent/threads/demo", "")
	}
	return send(h, "POST", "/agent/run", body)
}
func interruptID(t *testing.T, w *httptest.ResponseRecorder) string {
	t.Helper()
	if w.Code != 200 || !w.Flushed || strings.Contains(w.Body.String(), "private") {
		t.Fatal(w.Code, w.Body)
	}
	var ev struct {
		Outcome struct{ Interrupts []struct{ ID string } }
	}
	for _, line := range strings.Split(w.Body.String(), "\n") {
		if data, ok := strings.CutPrefix(line, "data: "); ok {
			if err := json.Unmarshal([]byte(data), &ev); err != nil {
				t.Fatal(err)
			}
		}
	}
	if len(ev.Outcome.Interrupts) != 1 {
		t.Fatal(w.Body)
	}
	return ev.Outcome.Interrupts[0].ID
}
func reply(run, id, payload string) string {
	return fmt.Sprintf(`{"threadId":"demo","runId":%q,"messages":[],"resume":[{"interruptId":%q,"status":"resolved","payload":%s}]}`, run, id, payload)
}

func TestInterruptsAcrossInstances(t *testing.T) {
	addr := miniredis.RunT(t).Addr()
	started := atomic.Int32{}
	completed := make(chan *einoai.RunResult, 2)
	instance := func(a *agent) http.Handler {
		return handler(t, addr, httpapi.Config{Agent: a, Configure: func(_ *http.Request, _ *agui.RunAgentInput, req *einoai.CreateRunRequest) error {
			req.OnTerminated = func(_ context.Context, r *einoai.RunResult) error {
				if r.Run.Error != "" {
					t.Errorf("run failed: %s", r.Run.Error)
				}
				return nil
			}
			req.OnStarted = func(context.Context, *einoai.RunInfo, []*schema.Message) error { started.Add(1); return nil }
			req.OnCompleted = func(_ context.Context, r *einoai.RunResult) error { completed <- r; return nil }
			return nil
		}})
	}
	first := instance(&agent{pause: true})
	a := &agent{twice: true}
	second := instance(a)
	start := post(first, request)
	id := interruptID(t, start)
	if r := post(second, ""); r.Body.String() != start.Body.String() {
		t.Fatal(r.Body)
	}
	if r := post(second, reply("one", id, "true")); r.Code != 409 {
		t.Fatal("resume reused the paused runId", r.Code, r.Body)
	}
	for _, bad := range []string{reply("two", "fake", "true"), reply("two", id, `"true"`), reply("two", id, "null"), strings.Replace(request, "one", "other", 1)} {
		if r := post(second, bad); r.Code < 400 {
			t.Fatal("invalid answer accepted", r.Body)
		}
	}
	mid := post(second, reply("two", id, "false"))
	id2 := interruptID(t, mid)
	if retried := post(first, reply("two", id, "false")); retried.Body.String() != mid.Body.String() {
		t.Fatal("retry did not replay the accepted answer", retried.Body)
	}
	if id2 == id || !strings.Contains(mid.Body.String(), "reply false") || strings.Contains(mid.Body.String(), "Continue?") {
		t.Fatal(mid.Body)
	}
	if w := post(first, reply("three", id, "true")); w.Code != 409 {
		t.Fatal(w.Code)
	}
	history := post(first, "").Body.String()
	if strings.Count(history, "RUN_STARTED") != 1 || strings.Count(history, "RUN_FINISHED") != 1 || !strings.Contains(history, "MESSAGES_SNAPSHOT") || !strings.Contains(history, "received hello") || strings.Contains(history, "Continue?") {
		t.Fatal(history)
	}
	frames := strings.SplitAfter(history, "\n\n")
	for i := 0; i < len(frames)-1; i++ {
		id, _, _ := strings.Cut(frames[i], "\n")
		r := send(first, "GET", "/agent/threads/demo", "", "Last-Event-ID", strings.TrimPrefix(id, "id: "))
		if r.Body.String() != strings.Join(frames[i+1:], "") {
			t.Fatal("mismatched cursor", i, r.Body)
		}
	}
	final := post(second, reply("three", id2, `"Ada"`))
	if final.Code != 200 || !strings.Contains(final.Body.String(), "reply Ada") || strings.Contains(final.Body.String(), "reply false") {
		t.Fatal(final.Body)
	}
	if a.starts.Load() != 0 || a.resumes.Load() != 2 || started.Load() != 1 {
		t.Fatal("agent restarted")
	}
	select {
	case result := <-completed:
		if len(result.Output) != 3 || result.Output[0].Content != "received hello" || len(result.Input) != 1 || result.Run.ExchangeID != "three" {
			t.Fatal(result)
		}
	case <-time.After(time.Second):
		t.Fatal("no completion")
	}
	detail := post(first, "")
	if !strings.HasPrefix(detail.Header().Get("Content-Type"), "application/json") || !strings.Contains(detail.Body.String(), "reply Ada") || strings.Contains(detail.Body.String(), "Continue?") {
		t.Fatal(detail.Body)
	}
}

func TestConcurrentClaimAndCancellation(t *testing.T) {
	for _, cancel := range []bool{false, true} {
		addr := miniredis.RunT(t).Addr()
		a := &agent{pause: true}
		h := handler(t, addr, httpapi.Config{Agent: a})
		other := handler(t, addr, httpapi.Config{Agent: a})
		id := interruptID(t, post(h, request))
		var wg sync.WaitGroup
		for i := 0; i < 8; i++ {
			wg.Go(func() {
				answer := reply("next", id, "true")
				if cancel {
					answer = strings.Replace(answer, `"resolved","payload":true`, `"cancelled"`, 1)
				}
				w := post([]http.Handler{h, other}[i%2], answer)
				want := `"type":"success"`
				if cancel {
					want = `"type":"cancelled"`
				}
				if w.Code != 200 || !strings.Contains(w.Body.String(), want) {
					t.Errorf("%d %s", w.Code, w.Body)
				}
			})
		}
		wg.Wait()
		expected := int32(1)
		if cancel {
			expected = 0
		}
		if a.resumes.Load() != expected || a.starts.Load() != 1 {
			t.Fatal("duplicate execution")
		}
	}
}

func TestRefreshWhileStreaming(t *testing.T) {
	addr := miniredis.RunT(t).Addr()
	a := &agent{release: make(chan struct{})}
	start := httptest.NewServer(handler(t, addr, httpapi.Config{Agent: a}))
	defer start.Close()
	join := httptest.NewServer(handler(t, addr, httpapi.Config{Agent: a}))
	defer join.Close()
	release := sync.OnceFunc(func() { close(a.release) })
	defer release()
	ctx, cancel := context.WithTimeout(t.Context(), 6*time.Second)
	defer cancel()
	connect := func(server *httptest.Server, body string) (*http.Response, *bufio.Reader) {
		method, path := "POST", "/agent/run"
		if body == "" {
			method, path = "GET", "/agent/threads/demo"
		}
		req, err := http.NewRequestWithContext(ctx, method, server.URL+path, strings.NewReader(body))
		if err != nil {
			t.Fatal(err)
		}
		res, err := server.Client().Do(req)
		if err != nil {
			t.Fatal(err)
		}
		if res.StatusCode != 200 || res.Header.Get("X-Run-ID") != "one" || !strings.HasPrefix(res.Header.Get("Content-Type"), "text/event-stream") {
			t.Fatal(res.StatusCode, res.Header)
		}
		rd := bufio.NewReader(res.Body)
		for {
			line, err := rd.ReadString('\n')
			if err != nil {
				res.Body.Close()
				t.Fatal(err)
			}
			if strings.Contains(line, "before") {
				return res, rd
			}
		}
	}
	old, _ := connect(start, request)
	old.Body.Close()
	fresh, reader := connect(join, "")
	defer fresh.Body.Close()
	release()
	got, err := io.ReadAll(reader)
	if err != nil || !strings.Contains(string(got), "after") || !strings.Contains(string(got), "RUN_FINISHED") || a.starts.Load() != 1 {
		t.Fatal(err, string(got))
	}
}

func TestJSClient(t *testing.T) {
	if os.Getenv("EINOAI_TEST_SDK") != "1" {
		t.Skip("install integration/sdk and set EINOAI_TEST_SDK=1")
	}
	a := &agent{pause: true}
	server := httptest.NewServer(handler(t, miniredis.RunT(t).Addr(), httpapi.Config{Agent: a}))
	defer server.Close()
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()
	out, err := exec.CommandContext(ctx, "node", "../integration/sdk/roundtrip.mjs", server.URL+"/agent/run").CombinedOutput()
	if err != nil || a.starts.Load() != 1 || a.resumes.Load() != 1 {
		t.Fatalf("%s %v", out, err)
	}
}
