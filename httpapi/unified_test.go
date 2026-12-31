package httpapi_test

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/cloudwego/eino/adk"
	"github.com/cloudwego/eino/schema"
	"github.com/xu756/einoai"
	"github.com/xu756/einoai/httpapi"
)

func TestAllRoutesUseTheSameInterruptibleAgent(t *testing.T) {
	a := &testAgent{pause: true}
	db := sdkDB(t)
	svc := einoai.NewService(db, einoai.WithRunTimeout(6*time.Second))
	var configured, started atomic.Int32
	cfg := httpapi.Config{Agent: a, Configure: func(_ *http.Request, r *einoai.CreateRunRequest) error {
		configured.Add(1)
		r.OnStarted = func(_ context.Context, run *einoai.RunInfo, messages []*schema.Message) error {
			if len(messages) != 1 || messages[0].Content != "hi" {
				return fmt.Errorf("invalid Eino messages %v", messages)
			}
			started.Add(1)
			return nil
		}
		return nil
	}}
	first := httpapi.New(svc, cfg)
	second := httpapi.New(einoai.NewService(db), cfg)
	for i, tc := range protocols {
		t.Run(tc.path, func(t *testing.T) {
			sid := fmt.Sprintf("test-%d", i)
			result := make(chan string, 1)
			go func() { result <- send(first, "POST", tc.path, tc.body, "X-Session-ID", sid).Body.String() }()
			deadline := time.Now().Add(4 * time.Second)
			var pause *einoai.Interrupt
			for pause == nil && time.Now().Before(deadline) {
				run, err := svc.GetRun(t.Context(), sid)
				if err != nil {
					t.Fatal(err)
				}
				if run != nil {
					pause = run.Interrupt
				}
				if pause == nil {
					time.Sleep(time.Millisecond * 10)
				}
			}
			if pause == nil {
				t.Fatal("did not reach the ADK interrupt")
			}
			targets := map[string]any{}
			for id := range pause.Targets {
				targets[id] = true
			}
			answer, _ := json.Marshal(einoai.ResumeRequest{InterruptID: pause.ID, Targets: targets})
			if w := send(second, "POST", "/sessions/"+sid, string(answer)); w.Code != 202 {
				t.Fatal(w.Code, w.Body.String())
			}
			select {
			case stream := <-result:
				if !strings.Contains(stream, "saved true") || !strings.Contains(stream, tc.final) {
					t.Fatal(stream)
				}
				if strings.Contains(stream, "data-interrupt") != strings.Contains(tc.path, "usechat") {
					t.Fatal("unexpected public interrupt envelope", stream)
				}
				if w := send(second, "POST", tc.path, "", "X-Session-ID", sid); w.Body.String() != stream {
					t.Fatalf("replay changed %s", w.Body.String())
				}
			case <-time.After(6 * time.Second):
				t.Fatal("resume timeout")
			}
		})
	}
	if a.calls.Load() != 3 || configured.Load() != 3 || started.Load() != 3 {
		t.Fatalf("agent=%d configured=%d started=%d", a.calls.Load(), configured.Load(), started.Load())
	}
}

type toolAgent struct{ testAgent }

func (a *toolAgent) Run(_ context.Context, _ *adk.AgentInput, _ ...adk.AgentRunOption) *adk.AsyncIterator[*adk.AgentEvent] {
	a.calls.Add(1)
	it, gen := adk.NewAsyncIteratorPair[*adk.AgentEvent]()
	defer gen.Close()
	// A completed server call shares the public function name. Neither its
	// argument nor its result should be present in Chat or Responses.
	gen.Send(adk.EventFromMessage(schema.AssistantMessage("", []schema.ToolCall{{ID: "private", Type: "function", Function: schema.FunctionCall{Name: "lookup", Arguments: `{"private":1}`}}}), nil, schema.Assistant, ""))
	gen.Send(adk.EventFromMessage(&schema.Message{Role: schema.Tool, ToolCallID: "private", ToolName: "lookup", Content: "secret result"}, nil, schema.Tool, "lookup"))
	idx := 0
	sr := schema.StreamReaderFromArray([]*schema.Message{
		{Role: schema.Assistant, ToolCalls: []schema.ToolCall{{ID: "call_pub", Index: &idx, Type: "function", Function: schema.FunctionCall{Name: "lookup", Arguments: `{"x":`}}}},
		{ToolCalls: []schema.ToolCall{{Index: &idx, Function: schema.FunctionCall{Arguments: "1}"}}}, ResponseMeta: &schema.ResponseMeta{FinishReason: "tool_calls"}},
	})
	gen.Send(adk.EventFromMessage(nil, sr, schema.Assistant, ""))
	return it
}

func TestEinoClientToolsAndDatabaseReplay(t *testing.T) {
	for _, tc := range []struct{ path, body, streamMarker, jsonMarker string }{
		{"/v1/chat/completions", toolRequest, `"finish_reason":"tool_calls"`, `"tool_calls":[`},
		{"/v1/responses", `{"model":"example","stream":true,"input":"hi","tools":[{"type":"function","name":"lookup","parameters":{"type":"object"}}],"tool_choice":{"type":"function","name":"lookup"},"parallel_tool_calls":false}`, "event: response.function_call_arguments.done", `"type":"function_call"`},
	} {
		t.Run(tc.path, func(t *testing.T) {
			db := sdkDB(t)
			a := &toolAgent{}
			var saved *einoai.RunResult
			done := make(chan []byte, 1)
			cfg := httpapi.Config{Agent: a, Configure: func(_ *http.Request, req *einoai.CreateRunRequest) error {
				req.OnCompleted = func(_ context.Context, r *einoai.RunResult) error { b, e := json.Marshal(r); done <- b; return e }
				return nil
			}, LoadLatest: func(context.Context, string) (*einoai.RunResult, error) { return saved, nil }}
			h := httpapi.New(einoai.NewService(db), cfg)
			w := send(h, "POST", tc.path, tc.body, "X-Session-ID", "tool")
			body := w.Body.String()
			if w.Code != 200 || !strings.Contains(body, tc.streamMarker) || !strings.Contains(body, "call_pub") || strings.Contains(body, "private") || strings.Contains(body, "secret result") {
				t.Fatal(w.Code, body)
			}
			if strings.Contains(tc.path, "responses") && strings.Count(body, "event: response.function_call_arguments.delta") != 2 {
				t.Fatal(body)
			}
			if replay := send(h, "POST", tc.path, "", "X-Session-ID", "tool", "Last-Event-ID", "0"); replay.Body.String() != strings.SplitN(body, "\n\n", 2)[1] {
				t.Fatal("cursor mismatch")
			}
			select {
			case b := <-done:
				if err := json.Unmarshal(b, &saved); err != nil {
					t.Fatal(err)
				}
			case <-time.After(3 * time.Second):
				t.Fatal("missing completion")
			}
			if len(saved.Output) != 3 || saved.Output[1].Content != "secret result" {
				t.Fatalf("lost internal tool history %#v", saved.Output)
			}
			check := func() string {
				t.Helper()
				obj := send(h, "POST", tc.path, "", "X-Session-ID", "tool", "Accept", "application/json").Body.String()
				if !json.Valid([]byte(obj)) || !strings.Contains(obj, tc.jsonMarker) || !strings.Contains(obj, `"arguments":"{\"x\":1}"`) || strings.Contains(obj, "private") || strings.Contains(obj, "secret result") {
					t.Fatal(obj)
				}
				return obj
			}
			original := check()
			if w := send(h, "DELETE", "/sessions/tool", ""); w.Code != 202 {
				t.Fatal(w.Code)
			}
			if replay := check(); replay != original || a.calls.Load() != 1 {
				t.Fatal("replay must not run the agent twice", replay)
			}
		})
	}
}

func TestInvalidOptionsDoNotInvokeEino(t *testing.T) {
	a := &testAgent{}
	h, _ := handlers(t, a)
	for _, tc := range []struct{ path, body string }{
		{"/v1/responses", `{"input":"hi","previous_response_id":"resp_1"}`},
		{"/v1/responses", `{"input":"hi","store":true}`},
		{"/v1/responses", `{"input":"hi","background":true}`},
		{"/v1/responses", `{"input":"hi","tools":[{"type":"web_search"}]}`},
		{"/v1/chat/completions", `{"messages":[{"role":"user","content":"hi"}],"response_format":{"type":"json_schema"}}`},
		{"/v1/chat/completions", `{"messages":[{"role":"user","content":"hi"}],"tool_choice":{"type":"function","function":{"name":"not_registered"}}}`},
		{"/v1/chat/completions", `{"messages":[{"role":"user","content":"hi"}],"logprobs":true}`},
	} {
		if w := send(h, "POST", "/api"+tc.path, tc.body); w.Code != 400 || !strings.Contains(w.Body.String(), "invalid_request_error") {
			t.Errorf("expected SDK error %d %s", w.Code, w.Body.String())
		}
	}
	if a.calls.Load() != 0 {
		t.Fatal("agent must not run for unsupported options")
	}
}

func TestChatSDKResponseCanBeSubmittedAsHistory(t *testing.T) {
	a := &toolAgent{}
	h := httpapi.New(einoai.NewService(sdkDB(t)), httpapi.Config{Agent: a})
	first := send(h, "POST", "/v1/chat/completions", strings.Replace(toolRequest, `"stream":true`, `"stream":false`, 1))
	var reply struct {
		Choices []struct{ Message json.RawMessage }
	}
	if json.Unmarshal(first.Body.Bytes(), &reply) != nil || len(reply.Choices) != 1 {
		t.Fatal(first.Body.String())
	}
	body := fmt.Sprintf(`{"model":"m","messages":[{"role":"user","content":"hi"},%s,{"role":"tool","tool_call_id":"call_pub","content":"ok"}]}`, reply.Choices[0].Message)
	next := send(h, "POST", "/v1/chat/completions", body)
	if next.Code != 200 || a.calls.Load() != 2 {
		t.Fatal(next.Code, next.Body.String())
	}
}
