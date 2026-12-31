package main

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/alicebob/miniredis/v2"
	"github.com/redis/go-redis/v9"
	"github.com/xu756/einoai"
)

func writeResponse(w http.ResponseWriter) {
	for _, data := range []string{
		`{"type":"response.created","response":{"id":"resp_1","status":"in_progress","object":"response","output":[]}}`,
		`{"type":"response.output_item.added","output_index":0,"item":{"type":"message","id":"msg_1","role":"assistant","status":"in_progress","content":[]}}`,
		`{"type":"response.content_part.added","output_index":0,"content_index":0,"item_id":"msg_1","part":{"type":"output_text","text":"","annotations":[]}}`,
		`{"type":"response.output_text.delta","output_index":0,"content_index":0,"item_id":"msg_1","delta":"answer"}`,
		`{"type":"response.output_text.done","output_index":0,"content_index":0,"item_id":"msg_1","text":"answer"}`,
		`{"type":"response.content_part.done","output_index":0,"content_index":0,"item_id":"msg_1","part":{"type":"output_text","text":"answer","annotations":[]}}`,
		`{"type":"response.output_item.done","output_index":0,"item":{"type":"message","id":"msg_1","role":"assistant","status":"completed","content":[{"type":"output_text","text":"answer","annotations":[]}]}}`,
		`{"type":"response.completed","response":{"id":"resp_1","status":"completed","object":"response","usage":{"input_tokens":3,"output_tokens":2,"total_tokens":5},"output":[{"type":"message","id":"msg_1","role":"assistant","content":[{"type":"output_text","text":"answer","annotations":[]}]}]}}`,
	} {
		fmt.Fprintf(w, "data: %s\n\n", data)
	}
}

func writeToolCall(w io.Writer, protocol, name, args string) {
	fixture := `data: {"id":"cc","choices":[{"index":0,"delta":{"role":"assistant","tool_calls":[{"index":0,"id":"call_1","type":"function","function":{"name":"__tool__","arguments":"__args__"}}]}}]}

data: {"id":"cc","choices":[{"index":0,"delta":{},"finish_reason":"tool_calls"}]}

data: [DONE]

`
	if protocol == "responses" {
		fixture = `data: {"type":"response.created","response":{"id":"resp_tool","status":"in_progress","object":"response","output":[]}}

data: {"type":"response.output_item.added","output_index":0,"item":{"type":"function_call","name":"__tool__","id":"fc_1","call_id":"call_1","arguments":"","status":"in_progress"}}

data: {"type":"response.function_call_arguments.delta","output_index":0,"item_id":"fc_1","delta":"__args__"}

data: {"type":"response.function_call_arguments.done","output_index":0,"item_id":"fc_1","arguments":"__args__"}

data: {"type":"response.output_item.done","output_index":0,"item":{"type":"function_call","id":"fc_1","call_id":"call_1","name":"__tool__","arguments":"__args__","status":"completed"}}

data: {"type":"response.completed","response":{"id":"resp_tool","status":"completed","object":"response","output":[{"type":"function_call","id":"fc_1","call_id":"call_1","name":"__tool__","arguments":"__args__","status":"completed"}]}}

`
	}
	encoded, _ := json.Marshal(args)
	fmt.Fprint(w, strings.NewReplacer("__tool__", name, `"__args__"`, string(encoded)).Replace(fixture))
}

func writeAnswer(w http.ResponseWriter, protocol string) {
	if protocol == "responses" {
		writeResponse(w)
		return
	}
	fmt.Fprint(w, `data: {"id":"cc2","choices":[{"index":0,"delta":{"role":"assistant","content":"answer"},"finish_reason":"stop"}]}

data: [DONE]

`)
}

func TestConfirmationToolRoundTrip(t *testing.T) {
	for _, protocol := range []string{"chat", "responses"} {
		t.Run(protocol, func(t *testing.T) {
			var calls atomic.Int32
			upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				body, _ := io.ReadAll(r.Body)
				w.Header().Set("Content-Type", "text/event-stream")
				if calls.Add(1) == 1 {
					if !strings.Contains(string(body), "confirm_action") {
						t.Errorf("tool not bound %s", body)
					}
					writeToolCall(w, protocol, "confirm_action", `{"action":"Continue?"}`)
					return
				}
				if !strings.Contains(string(body), "call_1") || !strings.Contains(string(body), `approved\":true`) {
					t.Errorf("missing tool reply: %s", body)
				}
				writeAnswer(w, protocol)
			}))
			defer upstream.Close()
			t.Setenv("OPENAI_API_KEY", "test")
			t.Setenv("OPENAI_BASE_URL", upstream.URL+"/v1")
			t.Setenv("MODEL_NAME", "test")
			t.Setenv("OPENAI_PROTOCOL", protocol)

			t.Setenv("ENABLE_CONFIRM_TOOL", "true")
			ctx, cancel := context.WithTimeout(context.Background(), 8*time.Second)
			defer cancel()
			cache := miniredis.RunT(t)
			history, err := openHistory(":memory:")
			if err != nil {
				t.Fatal(err)
			}
			defer history.Close()
			var titleCalls atomic.Int32
			titleDone := make(chan context.Context, 2)
			title := titleFunc(func(ctx context.Context, message string) (string, error) {
				titleCalls.Add(1)
				titleDone <- ctx
				return "授权确认", nil
			})
			connect := func() (http.Handler, *redis.Client) {
				t.Helper()
				cfg, err := serverConfig(ctx, history)
				if err != nil {
					t.Fatal(err)
				}
				db := redis.NewClient(&redis.Options{Addr: cache.Addr()})
				svc := einoai.NewService(db, einoai.WithRunTimeout(5*time.Second), einoai.WithTitleGenerator(title))
				return newRouter(svc, withHistory(svc, history, cfg)), db
			}
			router, db := connect()
			post := func(body string) string {
				t.Helper()
				method, path := "POST", "/api/agent/run"
				if body == "" {
					method, path = "GET", "/api/agent/threads/s"
				}
				r := httptest.NewRequestWithContext(ctx, method, path, strings.NewReader(body))
				r.Header.Set("Content-Type", "application/json")
				w := httptest.NewRecorder()
				router.ServeHTTP(w, r)
				if w.Code != 200 || (body != "" && !w.Flushed) || w.Header().Get("X-Session-ID") != "" || (body != "" && !strings.HasPrefix(w.Header().Get("Content-Type"), "text/event-stream")) {
					t.Fatal(w.Code, w.Header(), w.Body)
				}
				return w.Body.String()
			}
			first := post(`{"threadId":"s","runId":"r1","messages":[{"id":"question","role":"user","content":"please confirm"}]}`)
			select {
			case task := <-titleDone:
				<-task.Done()
			case <-ctx.Done():
				t.Fatal("no title")
			}
			db.Close()
			var last struct {
				Outcome struct {
					Type       string
					Interrupts []struct{ ID, Message, ToolCallID string }
				}
			}
			for _, line := range strings.Split(first, "\n") {
				if raw, ok := strings.CutPrefix(line, "data: "); ok {
					if err := json.Unmarshal([]byte(raw), &last); err != nil {
						t.Fatal(err)
					}
				}
			}
			if last.Outcome.Type != "interrupt" || len(last.Outcome.Interrupts) != 1 || last.Outcome.Interrupts[0].Message != "Continue?" || last.Outcome.Interrupts[0].ToolCallID != "call_1" || !strings.Contains(first, `"toolCallName":"confirm_action"`) {
				t.Fatal(first)
			}
			// Recreate the Gin server, Redis client, Eino model, agent and tools.
			router, db = connect()
			defer db.Close()
			if reload := post(""); reload != first {
				t.Fatal(reload)
			}
			answer := fmt.Sprintf(`{"threadId":"s","runId":"r2","messages":[],"resume":[{"interruptId":%q,"status":"resolved","payload":true}]}`, last.Outcome.Interrupts[0].ID)
			out := post(answer)
			if !strings.Contains(out, `"delta":"answer"`) || !strings.Contains(out, `"type":"success"`) || strings.Contains(out, `"runId":"r1"`) {
				t.Fatal(out)
			}
			if retry := post(answer); retry != out || calls.Load() != 2 {
				t.Fatal(retry, calls.Load())
			}
			if replay := post(""); titleCalls.Load() != 1 || !strings.Contains(replay, `"title":"授权确认"`) || !strings.Contains(replay, `"status":"completed"`) || !strings.Contains(replay, `"role":"tool"`) || !strings.Contains(replay, `"content":"answer"`) {
				t.Fatal("different history", replay)
			}
		})
	}
}
