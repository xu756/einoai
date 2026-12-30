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
	"github.com/cloudwego/eino/schema"
	"github.com/openai/openai-go/v3"
	"github.com/openai/openai-go/v3/option"
	"github.com/openai/openai-go/v3/responses"
	"github.com/redis/go-redis/v9"
	"github.com/xu756/einoai"
	"github.com/xu756/einoai/httpapi"
)

// Exercise both real Eino model adapters and the official OpenAI client with
// loopback transports. No external credentials or model calls are required.
func TestSDKRoundTrip(t *testing.T) {
	for _, protocol := range []string{"chat", "responses"} {
		t.Run(protocol, func(t *testing.T) {
			upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				body, _ := io.ReadAll(r.Body)
				var req map[string]any
				if err := json.Unmarshal(body, &req); err != nil {
					t.Error(err)
				}
				wantModel := "requested"
				if strings.Contains(string(body), "fallback hello") {
					wantModel = "fallback"
				}
				if req["stream"] != true || req["model"] != wantModel || !strings.Contains(string(body), "hello") {
					t.Errorf("unexpected upstream request %s %s", r.URL, body)
				}
				if strings.Contains(string(body), "format hello") {
					if protocol == "chat" {
						if !strings.Contains(string(body), `"response_format"`) || !strings.Contains(string(body), `"json_schema":{`) || !strings.Contains(string(body), `"reasoning_effort":"low"`) {
							t.Errorf("invalid Chat options %s", body)
						}
					} else {
						if !strings.Contains(string(body), `"text":{"format":`) || strings.Contains(string(body), `"json_schema":{`) || !strings.Contains(string(body), `"effort":"low"`) {
							t.Errorf("invalid Responses options %s", body)
						}
					}
				}
				w.Header().Set("Content-Type", "text/event-stream")
				if protocol == "chat" {
					if r.URL.Path != "/v1/chat/completions" {
						t.Error(r.URL.Path)
					}
					for _, data := range []string{
						`{"id":"cc","choices":[{"index":0,"delta":{"role":"assistant","content":"answer"}}]}`,
						`{"id":"cc","choices":[{"index":0,"delta":{},"finish_reason":"stop"}]}`,
						`{"id":"cc","choices":[],"usage":{"prompt_tokens":3,"completion_tokens":2,"total_tokens":5}}`,
						"[DONE]",
					} {
						fmt.Fprintf(w, "data: %s\n\n", data)
					}
					return
				}
				if r.URL.Path != "/v1/responses" || req["store"] != false || (!strings.Contains(string(body), "UI hello") && req["max_output_tokens"] != float64(60)) {
					t.Errorf("unexpected Responses request: %s %s", r.URL, body)
				}
				writeResponse(w)
			}))
			defer upstream.Close()
			t.Setenv("OPENAI_API_KEY", "fake")
			t.Setenv("OPENAI_BASE_URL", upstream.URL+"/v1")
			t.Setenv("MODEL_NAME", "default")
			t.Setenv("OPENAI_PROTOCOL", protocol)

			t.Setenv("ENABLE_CONFIRM_TOOL", "false")
			ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
			defer cancel()
			cfg, err := serverConfig(ctx)
			if err != nil {
				t.Fatal(err)
			}
			db := redis.NewClient(&redis.Options{Addr: miniredis.RunT(t).Addr()})
			defer db.Close()
			// The HTTP default must override the model adapter's original default.
			cfg.Model = "fallback"
			server := httptest.NewServer(httpapi.New(einoai.NewService(db), cfg))
			defer server.Close()
			client := openai.NewClient(option.WithAPIKey("test"), option.WithBaseURL(server.URL+"/api/v1"), option.WithMaxRetries(0))
			// One configured Eino model serves all three endpoints. Even the UI
			// route must hit the selected adapter, with server-side model options.
			ui, err := server.Client().Post(server.URL+"/api/usechat/completions", "application/json", strings.NewReader(`{"id":"test-ui","model":"requested","messages":[{"role":"user","parts":[{"type":"text","text":"UI hello"}]}]}`))
			if err != nil {
				t.Fatal(err)
			}
			uiData, err := io.ReadAll(ui.Body)
			ui.Body.Close()
			if err != nil || ui.StatusCode != 200 || !strings.Contains(string(uiData), `"delta":"answer"`) || !strings.Contains(string(uiData), "[DONE]") {
				t.Fatalf("UI %d %v %s", ui.StatusCode, err, uiData)
			}
			for path, body := range map[string]string{
				"/v1/chat/completions": `{"model":"requested","max_completion_tokens":60,"messages":[{"role":"user","content":"format hello"}],"reasoning_effort":"low","response_format":{"type":"json_schema","json_schema":{"name":"answer","schema":{"type":"object"}}}}`,
				"/v1/responses":        `{"model":"requested","max_output_tokens":60,"input":"format hello","reasoning":{"effort":"low"},"text":{"format":{"type":"json_schema","name":"answer","schema":{"type":"object"}}}}`,
			} {
				r, err := server.Client().Post(server.URL+"/api"+path, "application/json", strings.NewReader(body))
				if err != nil {
					t.Fatal(err)
				}
				data, err := io.ReadAll(r.Body)
				r.Body.Close()
				if err != nil || r.StatusCode != 200 || !strings.Contains(string(data), "answer") {
					t.Fatalf("structured output %s: %v %d %s", path, err, r.StatusCode, data)
				}
			}
			chatParams := openai.ChatCompletionNewParams{
				Model:               "requested",
				Messages:            []openai.ChatCompletionMessageParamUnion{openai.UserMessage("hello")},
				MaxCompletionTokens: openai.Int(60),
			}
			chat, err := client.Chat.Completions.New(ctx, chatParams)
			if err != nil {
				t.Fatal(err)
			}
			if len(chat.Choices) != 1 || chat.Choices[0].Message.Content != "answer" || chat.Usage.TotalTokens != 5 {
				t.Fatal(chat.RawJSON())
			}
			chatStream := client.Chat.Completions.NewStreaming(ctx, chatParams)
			defer chatStream.Close()
			var streamed string
			for chatStream.Next() {
				for _, choice := range chatStream.Current().Choices {
					streamed += choice.Delta.Content
				}
			}
			if err := chatStream.Err(); err != nil || streamed != "answer" {
				t.Fatalf("chat stream: %v %q", err, streamed)
			}

			// No model supplied. A direct request tests the handler fallback
			// independently of the SDK, which requires an explicit model.
			fallback, err := http.NewRequestWithContext(ctx, "POST", server.URL+"/api/v1/responses", strings.NewReader(`{"input":"fallback hello","max_output_tokens":60}`))
			if err != nil {
				t.Fatal(err)
			}
			res, err := server.Client().Do(fallback)
			if err != nil {
				t.Fatal(err)
			}
			data, err := io.ReadAll(res.Body)
			res.Body.Close()
			if err != nil || res.StatusCode != 200 || !strings.Contains(string(data), `"model":"fallback"`) {
				t.Fatalf("default model: %v %s", err, data)
			}

			params := responses.ResponseNewParams{Model: "requested", Input: responses.ResponseNewParamsInputUnion{OfString: openai.String("hello")}, MaxOutputTokens: openai.Int(60)}
			result, err := client.Responses.New(ctx, params)
			if err != nil {
				t.Fatal(err)
			}
			if result.OutputText() != "answer" || result.Status != "completed" || result.Usage.TotalTokens != 5 {
				t.Fatalf("unexpected JSON %s", result.RawJSON())
			}
			stream := client.Responses.NewStreaming(ctx, params)
			defer stream.Close()
			var delta, final string
			count := int64(0)
			for stream.Next() {
				ev := stream.Current()
				if ev.SequenceNumber != count {
					t.Errorf("sequence %d expected %d", ev.SequenceNumber, count)
				}
				count++
				switch data := ev.AsAny().(type) {
				case responses.ResponseTextDeltaEvent:
					delta += data.Delta
				case responses.ResponseCompletedEvent:
					final = data.Response.OutputText()
				}
			}
			if err := stream.Err(); err != nil {
				t.Fatal(err)
			}
			if delta != "answer" || final != delta {
				t.Fatalf("got %q final %q", delta, final)
			}
		})
	}
}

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

func TestConfirmationToolRoundTrip(t *testing.T) {
	for _, protocol := range []string{"chat", "responses"} {
		t.Run(protocol, func(t *testing.T) {
			var calls atomic.Int32
			upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				body, _ := io.ReadAll(r.Body)
				w.Header().Set("Content-Type", "text/event-stream")
				if calls.Add(1) == 1 {
					if !strings.Contains(string(body), "confirm") {
						t.Errorf("tool not bound %s", body)
					}
					if protocol == "chat" {
						fmt.Fprint(w, `data: {"id":"cc","choices":[{"index":0,"delta":{"role":"assistant","tool_calls":[{"index":0,"id":"call_1","type":"function","function":{"name":"confirm","arguments":"{\"question\":\"Continue?\"}"}}]}}]}

data: {"id":"cc","choices":[{"index":0,"delta":{},"finish_reason":"tool_calls"}]}

data: [DONE]

`)
					} else {
						fmt.Fprint(w, `data: {"type":"response.created","response":{"id":"resp_tool","status":"in_progress","object":"response","output":[]}}

data: {"type":"response.output_item.added","output_index":0,"item":{"type":"function_call","name":"confirm","id":"fc_1","call_id":"call_1","arguments":"","status":"in_progress"}}

data: {"type":"response.function_call_arguments.delta","output_index":0,"item_id":"fc_1","delta":"{\"question\":\"Continue?\"}"}

data: {"type":"response.function_call_arguments.done","output_index":0,"item_id":"fc_1","arguments":"{\"question\":\"Continue?\"}"}

data: {"type":"response.output_item.done","output_index":0,"item":{"type":"function_call","id":"fc_1","call_id":"call_1","name":"confirm","arguments":"{\"question\":\"Continue?\"}","status":"completed"}}

data: {"type":"response.completed","response":{"id":"resp_tool","status":"completed","object":"response","output":[{"type":"function_call","id":"fc_1","call_id":"call_1","name":"confirm","arguments":"{\"question\":\"Continue?\"}","status":"completed"}]}}

`)
					}
					return
				}
				if !strings.Contains(string(body), "call_1") || !strings.Contains(string(body), `"true"`) {
					t.Errorf("missing tool reply: %s", body)
				}
				if protocol == "responses" {
					writeResponse(w)
					return
				}
				fmt.Fprint(w, `data: {"id":"cc2","choices":[{"index":0,"delta":{"role":"assistant","content":"answer"},"finish_reason":"stop"}]}

data: [DONE]

`)
			}))
			defer upstream.Close()
			t.Setenv("OPENAI_API_KEY", "test")
			t.Setenv("OPENAI_BASE_URL", upstream.URL+"/v1")
			t.Setenv("MODEL_NAME", "test")
			t.Setenv("OPENAI_PROTOCOL", protocol)

			t.Setenv("ENABLE_CONFIRM_TOOL", "true")
			ctx, cancel := context.WithTimeout(context.Background(), 8*time.Second)
			defer cancel()
			cfg, err := serverConfig(ctx)
			if err != nil {
				t.Fatal(err)
			}
			db := redis.NewClient(&redis.Options{Addr: miniredis.RunT(t).Addr()})
			defer db.Close()
			svc := einoai.NewService(db, einoai.WithRunTimeout(6*time.Second))
			run, err := svc.CreateRun(ctx, einoai.CreateRunRequest{SessionID: "s", Agent: cfg.Agent, AgenticAgent: cfg.AgenticAgent, Messages: []*schema.Message{schema.UserMessage("please confirm")}})
			if err != nil {
				t.Fatal(err)
			}
			events, err := svc.SubscribeEvents(ctx, einoai.SubscribeRequest{SessionID: "s", RunID: run.RunID})
			if err != nil {
				t.Fatal(err)
			}
			defer events.Close()
			var paused, toolResult bool
			for {
				ev, err := events.Next(ctx)
				if err != nil {
					t.Fatal(err)
				}
				switch ev.Type {
				case einoai.EventInterrupted:
					if paused {
						t.Fatal("unexpected second interrupt")
					}
					paused = true
					pause, _ := einoai.DecodeEventData[einoai.Interrupt](ev)
					targets := map[string]any{}
					for id := range pause.Targets {
						targets[id] = true
					}
					if err := svc.ResumeRun(ctx, "s", run.RunID, einoai.ResumeRequest{InterruptID: pause.ID, Targets: targets}); err != nil {
						t.Fatal(err)
					}
				case einoai.EventToolResult:
					toolResult = true
				case einoai.EventError:
					t.Fatal(ev.Data)
				case einoai.EventFinish:
					d, _ := einoai.DecodeEventData[einoai.FinishData](ev)
					if einoai.IsToolStep(d.FinishReason) {
						continue
					}
					if !paused || !toolResult || calls.Load() != 2 || len(d.Output) != 3 || d.Output[2].Content != "answer" {
						t.Fatalf("paused=%t tool result=%t calls=%d output=%v", paused, toolResult, calls.Load(), d.Output)
					}
					return
				}
			}
		})
	}
}
