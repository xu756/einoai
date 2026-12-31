package httpapi_test

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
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

type testAgent struct {
	pause bool
	calls atomic.Int32
}

func (*testAgent) Name(context.Context) string        { return "test" }
func (*testAgent) Description(context.Context) string { return "test agent" }
func (a *testAgent) Run(ctx context.Context, input *adk.AgentInput, _ ...adk.AgentRunOption) *adk.AsyncIterator[*adk.AgentEvent] {
	a.calls.Add(1)
	iter, gen := adk.NewAsyncIteratorPair[*adk.AgentEvent]()
	defer gen.Close()
	if a.pause {
		gen.Send(adk.StatefulInterrupt(ctx, "Continue?", "saved"))
		return iter
	}
	sr := schema.StreamReaderFromArray([]*schema.Message{
		{Role: schema.Assistant, ReasoningContent: "internal"},
		{Content: "answer "},
		{Content: input.Messages[len(input.Messages)-1].Content, ResponseMeta: &schema.ResponseMeta{FinishReason: "stop"}},
		{ResponseMeta: &schema.ResponseMeta{Usage: &schema.TokenUsage{PromptTokens: 3, CompletionTokens: 2, TotalTokens: 5}}},
	})
	gen.Send(adk.EventFromMessage(nil, sr, schema.Assistant, ""))
	return iter
}
func (a *testAgent) Resume(_ context.Context, info *adk.ResumeInfo, _ ...adk.AgentRunOption) *adk.AsyncIterator[*adk.AgentEvent] {
	iter, gen := adk.NewAsyncIteratorPair[*adk.AgentEvent]()
	defer gen.Close()
	text := fmt.Sprintf("%v %v", info.InterruptState, info.ResumeData)
	gen.Send(adk.EventFromMessage(schema.AssistantMessage(text, nil), nil, schema.Assistant, ""))
	return iter
}

func handlers(t *testing.T, agent *testAgent) (http.Handler, http.Handler) {
	t.Helper()
	db := redis.NewClient(&redis.Options{Addr: miniredis.RunT(t).Addr()})
	t.Cleanup(func() { db.Close() })
	cfg := httpapi.Config{Agent: agent, Prefix: "/api", Model: "default"}
	instance := func() http.Handler {
		return httpapi.New(einoai.NewService(db, einoai.WithRunTimeout(5*time.Second)), cfg)
	}
	return instance(), instance()
}

func send(h http.Handler, method, path, body string, headers ...string) *httptest.ResponseRecorder {
	w := httptest.NewRecorder()
	r := httptest.NewRequest(method, path, strings.NewReader(body))
	for i := 0; i < len(headers); i += 2 {
		r.Header.Set(headers[i], headers[i+1])
	}
	h.ServeHTTP(w, r)
	return w
}

func TestReplayFromEveryFrameAcrossInstances(t *testing.T) {
	cases := []struct{ path, body string }{
		{"/usechat/completions", `{"id":"s1","messages":[{"role":"user","parts":[{"type":"text","text":"hello"}]}]}`},
		{"/v1/chat/completions", `{"model":"requested","stream":true,"stream_options":{"include_usage":true},"messages":[{"role":"user","content":"hello"}]}`},
		{"/v1/responses", `{"model":"requested","input":"hello","metadata":{"key":"value"},"stream":true}`},
	}
	for _, tc := range cases {
		t.Run(tc.path, func(t *testing.T) {
			agent := &testAgent{}
			h, other := handlers(t, agent)
			w := send(h, "POST", "/api"+tc.path, tc.body)
			sid := w.Header().Get("X-Session-ID")
			body := w.Body.String()
			if w.Code != 200 || !strings.HasPrefix(w.Header().Get("Content-Type"), "text/event-stream") || !strings.Contains(body, "hello") || sid == "" {
				t.Fatalf("bad response %d %s %q", w.Code, sid, body)
			}
			if strings.Contains(tc.path, "usechat") {
				if w.Header().Get("X-Session-ID") != "s1" || w.Header().Get("x-vercel-ai-ui-message-stream") != "v1" || !strings.Contains(body, "reasoning-delta") {
					t.Fatal(body)
				}
			} else if strings.Contains(body, "internal") || !strings.Contains(body, `"total_tokens":5`) || !strings.Contains(body, "requested") {
				t.Fatal(body)
			}
			frames := strings.SplitAfter(body, "\n\n")
			for i, frame := range frames[:len(frames)-1] {
				if !strings.HasPrefix(frame, fmt.Sprintf("id: %d\n", i)) {
					t.Fatal(frame)
				}
				replay := send(other, "POST", "/api"+tc.path, "", "X-Session-ID", sid, "Last-Event-ID", strconv.Itoa(i))
				if replay.Code != 200 || replay.Body.String() != strings.Join(frames[i+1:], "") {
					t.Fatalf("resume at %d: %s", i, replay.Body.String())
				}
			}
			if agent.calls.Load() != 1 {
				t.Fatal("replay executed agent again")
			}
			if w := send(other, "POST", "/api"+tc.path, "", "X-Session-ID", sid, "Last-Event-ID", "bad"); w.Code != 400 {
				t.Fatal(w.Code)
			}
			if w := send(other, "GET", "/api/sessions/"+sid, ""); w.Code != 200 || !strings.Contains(w.Body.String(), `"status":"completed"`) {
				t.Fatal(w.Body.String())
			}
		})
	}
}

func TestHTTPInterruptResumeAndCancel(t *testing.T) {
	for _, cancel := range []bool{false, true} {
		t.Run(fmt.Sprint("cancel=", cancel), func(t *testing.T) {
			a := &testAgent{pause: true}
			h, other := handlers(t, a)
			start := func() *httptest.ResponseRecorder {
				return send(h, "POST", "/api/v1/responses", `{"input":"hi"}`, "X-Session-ID", "s")
			}
			w := start()
			path := "/api/sessions/s"
			if w.Code != 409 || !strings.Contains(w.Body.String(), "run_interrupted") || w.Header().Get("X-Run-ID") == "" {
				t.Fatalf("create %d %s", w.Code, w.Body.String())
			}
			var result struct {
				Run *einoai.RunInfo `json:"run"`
			}
			deadline := time.Now().Add(3 * time.Second)
			for {
				current := send(other, "GET", "/api/sessions/s", "")
				if err := json.Unmarshal(current.Body.Bytes(), &result); err != nil {
					t.Fatal(err)
				}
				if result.Run != nil && result.Run.Interrupt != nil {
					break
				}
				if time.Now().After(deadline) {
					t.Fatalf("no interrupt: %s", send(other, "GET", path, "").Body.String())
				}
				time.Sleep(10 * time.Millisecond)
			}
			pause := result.Run.Interrupt
			if result.Run.Status != "interrupted" || len(pause.Targets) != 1 {
				t.Fatal(result.Run)
			}
			if retry := start(); retry.Code != 409 || retry.Header().Get("X-Run-ID") != w.Header().Get("X-Run-ID") {
				t.Fatal("interrupted run lost session ownership")
			}
			if cancel {
				if w := send(h, "DELETE", "/api/v1/responses", "", "X-Session-ID", "s"); w.Code != 202 {
					t.Fatal(w.Code)
				}
			} else {
				if w := send(other, "POST", path, `{"interrupt_id":"stale"}`); w.Code != 409 {
					t.Fatal(w.Code)
				}
				resume := einoai.ResumeRequest{InterruptID: pause.ID, Targets: map[string]any{"wrong": true}}
				body, _ := json.Marshal(resume)
				if w := send(other, "POST", path, string(body)); w.Code != 400 {
					t.Fatal(w.Code)
				}
				for id, v := range pause.Targets {
					if v != "Continue?" {
						t.Fatalf("wrong prompt %v", v)
					}
					resume.Targets = map[string]any{id: true}
				}
				body, _ = json.Marshal(resume)
				if w := send(other, "POST", path, string(body)); w.Code != 202 {
					t.Fatalf("resume: %d %s", w.Code, w.Body.String())
				}
				if w := send(other, "POST", path, string(body)); w.Code != 409 {
					t.Fatal("duplicate answer accepted")
				}
			}
			replay := send(other, "POST", "/api/v1/responses", "", "X-Session-ID", "s", "Accept", "text/event-stream")
			if cancel {
				if replay.Code != 404 {
					t.Fatal(replay.Code, replay.Body)
				}
			} else if !strings.Contains(replay.Body.String(), "saved true") || !strings.Contains(replay.Body.String(), "response.completed") {
				t.Fatal(replay.Body)
			}
			if a.calls.Load() != 1 {
				t.Fatal("run restarted")
			}
			if w := send(h, "DELETE", "/api/sessions/s", ""); w.Code != 202 {
				t.Fatal(w.Code)
			}
			if w := send(other, "POST", "/api/v1/responses", "", "X-Session-ID", "s"); w.Code != 404 {
				t.Fatal(w.Code)
			}
		})
	}
}

func TestJSONAndValidation(t *testing.T) {
	h, _ := handlers(t, &testAgent{})
	for _, tc := range []struct{ path, body, marker string }{
		{"/api/v1/responses", `{"input":"hi"}`, `"object":"response"`},
		{"/api/v1/chat/completions", `{"stream":false,"messages":[{"role":"user","content":"hi"}]}`, `"object":"chat.completion"`},
	} {
		w := send(h, "POST", tc.path, tc.body)
		if w.Code != 200 || !strings.Contains(w.Body.String(), tc.marker) || !strings.Contains(w.Body.String(), "answer hi") {
			t.Fatal(w.Body.String())
		}
	}
	for _, path := range []string{"/api/v1/chat/completions", "/api/v1/responses", "/api/usechat/completions"} {
		if w := send(h, "POST", path, "{"); w.Code != 400 || !strings.Contains(w.Body.String(), "invalid_request_error") {
			t.Fatal(w.Code, w.Body.String())
		}
	}
	for _, path := range []string{"/api/sessions/s/messages", "/api/usechat/sessions/s", "/api/v1/sessions/s"} {
		if w := send(h, "GET", path, ""); w.Code != 404 {
			t.Fatal(w.Code)
		}
	}
}

func TestClosingHTTPStreamDoesNotStopRun(t *testing.T) {
	agent := &testAgent{pause: true}
	h, other := handlers(t, agent)
	server := httptest.NewServer(h)
	defer server.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 4*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, "POST", server.URL+"/api/usechat/completions", strings.NewReader(`{"id":"drop","messages":[{"role":"user","parts":[{"type":"text","text":"test"}]}]}`))
	if err != nil {
		t.Fatal(err)
	}
	resp, err := server.Client().Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	scanner := bufio.NewScanner(resp.Body)
	var id string
	var pause struct {
		Data einoai.Interrupt `json:"data"`
	}
	for scanner.Scan() {
		line := scanner.Text()
		if strings.HasPrefix(line, "id: ") {
			id = strings.TrimPrefix(line, "id: ")
		}
		if strings.HasPrefix(line, "data: ") && strings.Contains(line, "data-interrupt") {
			if err := json.Unmarshal([]byte(strings.TrimPrefix(line, "data: ")), &pause); err != nil {
				t.Fatal(err)
			}
			break
		}
	}
	resp.Body.Close()
	if pause.Data.ID == "" || id == "" {
		t.Fatalf("no interrupt: %v", scanner.Err())
	}
	path := "/api/sessions/drop"
	targets := map[string]any{}
	for key := range pause.Data.Targets {
		targets[key] = true
	}
	body, _ := json.Marshal(einoai.ResumeRequest{InterruptID: pause.Data.ID, Targets: targets})
	if w := send(other, "POST", path, string(body)); w.Code != 202 {
		t.Fatal(w.Body.String())
	}
	follow, err := http.NewRequestWithContext(ctx, "POST", server.URL+"/api/usechat/completions", nil)
	if err != nil {
		t.Fatal(err)
	}
	follow.Header.Set("X-Session-ID", "drop")
	follow.Header.Set("Last-Event-ID", id)
	tail, err := server.Client().Do(follow)
	if err != nil {
		t.Fatal(err)
	}
	defer tail.Body.Close()
	data, err := io.ReadAll(tail.Body)
	if err != nil || !strings.Contains(string(data), "saved true") || strings.Contains(string(data), "data-interrupt") || agent.calls.Load() != 1 {
		t.Fatalf("resume: %v %s", err, data)
	}
}

func TestInvalidRequestDoesNotStartRun(t *testing.T) {
	a := &testAgent{}
	h, _ := handlers(t, a)
	for _, tc := range []struct{ path, body string }{
		{"/v1/chat/completions", `{"messages":[{"role":"user","content":"hello"}]}{}`},
		{"/usechat/completions", `{"messages":[{"role":"user","parts":[{"type":"text","text":"hello"}]}]}junk`},
		{"/v1/chat/completions", `{"messages":[{"role":"unexpected","content":"hello"}]}`},
		{"/v1/chat/completions", `{"messages":[{"role":"user","content":"hello"}],"n":2}`},
		{"/v1/chat/completions", `{"messages":[{"role":"user","content":"hello"}],"max_tokens":-1}`},
		{"/v1/chat/completions", `{"messages":[{"role":"user","content":"hello"}],"temperature":-1}`},
		{"/v1/chat/completions", `{"messages":[{"role":"user","content":"hello"}],"tools":[{"type":"function"}]}`},
		{"/usechat/completions", `{"messages":[{"role":"bad","parts":[{"type":"text","text":"hello"}]}]}`},
		{"/v1/responses?async=xyz", `{"input":"hello"}`},
	} {
		w := send(h, "POST", "/api"+tc.path, tc.body)
		if w.Code != 400 {
			t.Errorf("got %d for %s: %s", w.Code, tc.path, tc.body)
		}
	}
	if a.calls.Load() != 0 {
		t.Errorf("agent invoked %d times", a.calls.Load())
	}
}

func TestJSONPauseAndReadResult(t *testing.T) {
	for _, tc := range []struct{ path, body, id string }{
		{"/api/v1/responses", `{"input":"hi"}`, "resp_"},
		{"/api/v1/chat/completions", `{"messages":[{"role":"user","content":"hi"}]}`, "chatcmpl-"},
	} {
		t.Run(tc.path, func(t *testing.T) {
			a := &testAgent{pause: true}
			h, other := handlers(t, a)
			w := send(h, "POST", tc.path, tc.body)
			sid := w.Header().Get("X-Session-ID")
			path := "/api/sessions/" + sid
			if w.Code != 409 || !strings.Contains(w.Body.String(), "run_interrupted") || strings.Contains(w.Body.String(), `"run":`) {
				t.Fatal(w.Code, w.Body)
			}
			var reply struct{ Run einoai.RunInfo }
			current := send(other, "GET", path, "")
			if current.Code != 200 || json.Unmarshal(current.Body.Bytes(), &reply) != nil || reply.Run.Interrupt == nil {
				t.Fatal(current.Body)
			}
			if refresh := send(other, "POST", tc.path, "", "X-Session-ID", sid); refresh.Code != 409 || !strings.Contains(refresh.Body.String(), "run_interrupted") {
				t.Fatal(refresh.Body)
			}
			targets := map[string]any{}
			for id := range reply.Run.Interrupt.Targets {
				targets[id] = true
			}
			answer, _ := json.Marshal(einoai.ResumeRequest{InterruptID: reply.Run.Interrupt.ID, Targets: targets})
			if r := send(other, "POST", path, string(answer)); r.Code != 202 {
				t.Fatal(r.Body)
			}
			result := send(other, "POST", tc.path, "", "X-Session-ID", sid)
			if result.Code != 200 || !strings.Contains(result.Body.String(), tc.id+reply.Run.RunID) || !strings.Contains(result.Body.String(), "saved true") {
				t.Fatalf("result %d %s", result.Code, result.Body)
			}
			if replay := send(h, "POST", tc.path, "", "X-Session-ID", sid); replay.Body.String() != result.Body.String() || a.calls.Load() != 1 {
				t.Fatalf("unstable replay: %s", replay.Body)
			}
		})
	}
}

func TestSessionAuthorizationAndReplaySettings(t *testing.T) {
	db := redis.NewClient(&redis.Options{Addr: miniredis.RunT(t).Addr()})
	defer db.Close()
	svc := einoai.NewService(db)
	a := &testAgent{}
	cfg := httpapi.Config{Agent: a, Model: "chosen", MaxBodyBytes: 100,
		Authorize: func(r *http.Request, sid string) error {
			if sid != "authorized" || r.Header.Get("X-Test-Identity") != "owner" {
				return fmt.Errorf("private reason")
			}
			return nil
		},
		Configure: func(_ *http.Request, req *einoai.CreateRunRequest) error {
			req.Metadata = map[string]any{"business": "private metadata"}
			return nil
		},
	}
	h := httpapi.New(svc, cfg)
	headers := []string{"X-Test-Identity", "owner", "X-Session-ID", "authorized"}
	const body = `{"input":"hello","metadata":{"public":"visible"}}`
	if w := send(h, "POST", "/v1/responses", body+strings.Repeat(" ", 100), headers...); w.Code != 413 {
		t.Fatal(w.Code, w.Body)
	}
	if w := send(h, "POST", "/v1/responses", body, "X-Test-Identity", "owner", "X-Session-ID", "blocked"); w.Code != 403 {
		t.Fatal(w.Code)
	}
	if w := send(h, "POST", "/v1/responses", body, "X-Session-ID", "bad/id"); w.Code != 400 {
		t.Fatal(w.Code)
	}
	w := send(h, "POST", "/v1/responses", body, headers...)
	path := "/sessions/authorized"
	if w.Code != 200 || strings.Contains(w.Body.String(), "private") {
		t.Fatal(w.Code, w.Body)
	}
	for _, tc := range []struct{ method, path string }{
		{"POST", "/v1/responses"}, {"DELETE", "/v1/responses"},
		{"GET", path}, {"POST", path}, {"DELETE", path},
	} {
		w := send(h, tc.method, tc.path, body, "X-Session-ID", "authorized")
		if w.Code != 403 || strings.Contains(w.Body.String(), "private") {
			t.Fatal(tc, w.Code, w.Body)
		}
	}
	if w := send(h, "POST", "/v1/responses", "", "X-Session-ID", "authorized"); w.Code != 403 {
		t.Fatal(w.Code)
	}
	for _, w := range []*httptest.ResponseRecorder{
		send(h, "GET", path, "", headers...),
		send(h, "POST", "/v1/responses", "", headers...),
		send(h, "POST", "/v1/responses", "", append(headers, "Accept", "text/event-stream")...),
	} {
		if w.Code != 200 || strings.Contains(w.Body.String(), "private") || !strings.Contains(w.Body.String(), "visible") || !strings.Contains(w.Body.String(), "chosen") {
			t.Fatal(w.Code, w.Body)
		}
	}
	got, err := svc.GetRunByID(t.Context(), "authorized", w.Header().Get("X-Run-ID"))
	if err != nil || got.Metadata["business"] != "private metadata" || a.calls.Load() != 1 {
		t.Fatal(got, err)
	}
	if w := send(h, "POST", path, `{"interrupt_id":"x"}`+strings.Repeat(" ", 100), headers...); w.Code != 413 {
		t.Fatal(w.Code, w.Body)
	}
}

type failedAgent struct{ testAgent }

func (*failedAgent) Run(context.Context, *adk.AgentInput, ...adk.AgentRunOption) *adk.AsyncIterator[*adk.AgentEvent] {
	iter, gen := adk.NewAsyncIteratorPair[*adk.AgentEvent]()
	defer gen.Close()
	gen.Send(&adk.AgentEvent{Err: fmt.Errorf("private provider diagnostics")})
	return iter
}

func TestProviderFailureStaysPrivate(t *testing.T) {
	db := redis.NewClient(&redis.Options{Addr: miniredis.RunT(t).Addr()})
	defer db.Close()
	svc := einoai.NewService(db)
	h := httpapi.New(svc, httpapi.Config{Agent: &failedAgent{}})
	w := send(h, "POST", "/v1/responses", `{"input":"hello"}`)
	if w.Code != 500 || strings.Contains(w.Body.String(), "private") {
		t.Fatal(w.Code, w.Body)
	}
	sid := w.Header().Get("X-Session-ID")
	for _, result := range []*httptest.ResponseRecorder{
		send(h, "GET", "/sessions/"+sid, ""),
		send(h, "POST", "/v1/responses", "", "X-Session-ID", sid),
		send(h, "POST", "/v1/responses", "", "X-Session-ID", sid, "Accept", "text/event-stream"),
	} {
		if !strings.Contains(result.Body.String(), "run failed") || strings.Contains(result.Body.String(), "private") {
			t.Fatal(result.Body)
		}
	}
	got, err := svc.GetRunByID(t.Context(), w.Header().Get("X-Session-ID"), w.Header().Get("X-Run-ID"))
	if err != nil || !strings.Contains(got.Error, "private") {
		t.Fatal(got, err)
	}
}
