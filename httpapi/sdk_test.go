package httpapi_test

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"strings"
	"testing"
	"time"

	"github.com/alicebob/miniredis/v2"
	"github.com/cloudwego/eino/adk"
	"github.com/redis/go-redis/v9"
	"github.com/xu756/einoai"
	"github.com/xu756/einoai/aisdk"
	"github.com/xu756/einoai/httpapi"
	"github.com/xu756/einoai/openai"
	"github.com/xu756/einoai/responses"
)

const toolRequest = `{"model":"example","stream":true,"stream_options":{"include_usage":true},"messages":[{"role":"user","content":"Hi"}],"tools":[{"type":"function","function":{"name":"lookup","parameters":{"type":"object"}}}],"tool_choice":"auto","parallel_tool_calls":false}`
const responseRequest = `{"model":"example","input":[{"type":"function_call_output","call_id":"call_1","output":"ok"}],"previous_response_id":"resp_prev","reasoning":{"effort":"low","summary":"auto"},"store":true,"text":{"format":{"type":"json_object"}},"stream":true}`

func sdkProvider(t *testing.T) *httptest.Server {
	t.Helper()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer private-provider-key" || r.Header.Get("X-Session-ID") != "" || r.Header.Get("Cookie") != "" {
			t.Error("credential/session boundary")
		}
		data, _ := io.ReadAll(r.Body)
		w.Header().Set("Content-Type", "application/json")
		stream := func() { w.Header().Set("Content-Type", "text/event-stream; charset=utf-8") }
		switch r.URL.Path {
		case "/v1/chat/completions":
			q, s, err := openai.DecodeNativeRequest(strings.NewReader(string(data)))
			if err != nil || len(q.Tools) != 1 || q.ParallelToolCalls.Value || !strings.Contains(string(data), "lookup") {
				t.Errorf("chat request %s %v", data, err)
			}
			if !s {
				io.WriteString(w, `{"id":"chatcmpl-1","created":1,"object":"chat.completion","model":"example","choices":[{"index":0,"message":{"role":"assistant","content":null,"refusal":null,"tool_calls":[{"id":"call_1","type":"function","function":{"name":"lookup","arguments":"{\"x\":1}"}}]},"finish_reason":"tool_calls","logprobs":null}]}`)
				return
			}
			stream()
			for _, part := range []string{
				`"choices":[{"index":0,"delta":{"role":"assistant","tool_calls":[{"index":0,"id":"call_1","type":"function","function":{"name":"lookup","arguments":"{\"x\":"}}]},"finish_reason":null,"logprobs":null}],"usage":null`,
				`"choices":[{"index":0,"delta":{"tool_calls":[{"index":0,"function":{"arguments":"1}"}}]},"finish_reason":null,"logprobs":null}],"usage":null`,
				`"choices":[{"index":0,"delta":{},"finish_reason":"tool_calls","logprobs":null}],"usage":null`,
				`"choices":[],"usage":{"prompt_tokens":5,"completion_tokens":3,"total_tokens":8}`,
			} {
				fmt.Fprintf(w, "data: {\"id\":\"chatcmpl-1\",\"object\":\"chat.completion.chunk\",\"created\":1,\"model\":\"example\",%s}\r\n\r\n", part)
			}
			io.WriteString(w, "data: [DONE]\r\n\r\n")
		case "/v1/responses":
			q, s, err := responses.DecodeNativeRequest(strings.NewReader(string(data)))
			if err != nil || q.PreviousResponseID.Value != "resp_prev" || !q.Store.Value || !strings.Contains(string(data), "function_call_output") {
				t.Errorf("responses request %s %v", data, err)
			}
			const base = `"id":"resp_1","model":"example","object":"response","created_at":1,"error":null,"instructions":null,"incomplete_details":null,"metadata":{},"parallel_tool_calls":true,"tools":[],"tool_choice":"auto","temperature":1,"top_p":1`
			const part = `{"type":"output_text","text":"{\"ok\":true}","annotations":[],"logprobs":[]}`
			const item = `{"type":"message","id":"msg_1","role":"assistant","status":"completed","content":[` + part + `]}`
			const result = `{` + base + `,"status":"completed","output":[` + item + `]}`
			if !s {
				io.WriteString(w, result)
				return
			}
			stream()
			const ix = `"output_index":0,"item_id":"msg_1","content_index":0,`
			for i, ev := range [][2]string{
				{"response.created", `"response":{` + base + `,"output":[],"status":"in_progress"}`},
				{"response.in_progress", `"response":{` + base + `,"output":[],"status":"in_progress"}`},
				{"response.output_item.added", `"output_index":0,"item":{"type":"message","id":"msg_1","role":"assistant","status":"in_progress","content":[]}`},
				{"response.content_part.added", ix + `"part":{"type":"output_text","text":"","annotations":[],"logprobs":[]}`},
				{"response.output_text.delta", ix + `"delta":"{\"ok\":true}","logprobs":[]`},
				{"response.output_text.done", ix + `"text":"{\"ok\":true}","logprobs":[]`},
				{"response.content_part.done", ix + `"part":` + part},
				{"response.output_item.done", `"output_index":0,"item":` + item},
				{"response.completed", `"response":` + result},
			} {
				fmt.Fprintf(w, "event: %s\ndata: {\"type\":%q,\"sequence_number\":%d,%s}\n\n", ev[0], ev[0], i, ev[1])
			}
		default:
			t.Errorf("unexpected path %s", r.URL.Path)
			w.WriteHeader(404)
		}
	}))
	t.Cleanup(server.Close)
	return server
}

type richAgent struct{ testAgent }

func (*richAgent) Run(_ context.Context, _ *adk.AgentInput, _ ...adk.AgentRunOption) *adk.AsyncIterator[*adk.AgentEvent] {
	iter, gen := adk.NewAsyncIteratorPair[*adk.AgentEvent]()
	defer gen.Close()
	for _, chunk := range []aisdk.Chunk{
		{"type": "source-url", "sourceId": "src", "url": "https://example.com"},
		{"type": "file", "url": "data:text/plain;base64,YQ==", "filename": "a.txt", "mediaType": "text/plain"},
		{"type": "tool-input-available", "toolCallId": "call", "toolName": "weather", "dynamic": true, "input": map[string]any{}},
		{"type": "tool-output-available", "toolCallId": "call", "dynamic": true, "output": "sunny"},
		{"type": "data-progress", "data": 100},
	} {
		gen.Send(&adk.AgentEvent{Output: &adk.AgentOutput{CustomizedOutput: chunk}})
	}
	return iter
}

func TestJavaScriptSDKs(t *testing.T) {
	if os.Getenv("EINOAI_TEST_SDK") != "1" {
		t.Skip("install integration/sdk dependencies and set EINOAI_TEST_SDK=1")
	}
	db := redis.NewClient(&redis.Options{Addr: miniredis.RunT(t).Addr()})
	defer db.Close()
	svc := einoai.NewService(db, einoai.WithRunTimeout(15*time.Second))
	a := &testAgent{pause: true}
	cfg := httpapi.Config{Agent: a, Configure: func(r *http.Request, req *einoai.CreateRunRequest) error {
		if req.SessionID == "ui-demo" {
			var body aisdk.CreateRunRequest
			if json.NewDecoder(r.Body).Decode(&body) != nil || body.Trigger != "submit-message" || body.MessageID != "m1" {
				return fmt.Errorf("invalid UI transport body")
			}
		}
		return nil
	}}
	cfg.UseOpenAI(sdkProvider(t).URL+"/v1", "private-provider-key")
	mux := http.NewServeMux()
	mux.Handle("/rich/", httpapi.New(svc, httpapi.Config{Prefix: "/rich", Agent: &richAgent{}}))
	mux.Handle("/", httpapi.New(svc, cfg))
	server := httptest.NewServer(mux)
	defer server.Close()
	ctx, cancel := context.WithTimeout(t.Context(), 25*time.Second)
	defer cancel()
	out, err := exec.CommandContext(ctx, "node", "../integration/sdk/roundtrip.mjs", server.URL).CombinedOutput()
	if err != nil || a.calls.Load() != 1 {
		t.Fatalf("SDKs failed %s %v", out, err)
	}
	t.Log(string(out))
}
