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
	"github.com/cloudwego/eino-ext/components/model/agenticopenai"
	chatmodel "github.com/cloudwego/eino-ext/components/model/openai"
	"github.com/cloudwego/eino/adk"
	"github.com/cloudwego/eino/schema"
	"github.com/redis/go-redis/v9"
	"github.com/xu756/einoai"
	"github.com/xu756/einoai/aisdk"
	"github.com/xu756/einoai/httpapi"
	"github.com/xu756/einoai/openai"
	"github.com/xu756/einoai/responses"
)

const toolRequest = `{"model":"example","stream":true,"stream_options":{"include_usage":true},"messages":[{"role":"user","content":"Hi"}],"tools":[{"type":"function","function":{"name":"lookup","parameters":{"type":"object"}}}],"tool_choice":"auto","parallel_tool_calls":false}`
const responseRequest = `{"model":"example","input":[{"type":"function_call_output","call_id":"call_1","output":"ok"}],"previous_response_id":"resp_prev","reasoning":{"effort":"low","summary":"auto"},"store":true,"text":{"format":{"type":"json_object"}},"stream":true}`

// Both model clients below are Eino models. Configure selects an agent for
// this fixture so both adapters can be exercised against one local upstream.
func sdkAgents(t *testing.T) httpapi.Config {
	t.Helper()
	base := sdkProvider(t).URL + "/v1"
	ctx := t.Context()
	chat, err := chatmodel.NewChatModel(ctx, &chatmodel.ChatModelConfig{BaseURL: base, APIKey: "private-provider-key", Model: "fixture"})
	if err != nil {
		t.Fatal(err)
	}
	a, err := adk.NewChatModelAgent(ctx, &adk.ChatModelAgentConfig{Name: "chat", Model: chat})
	if err != nil {
		t.Fatal(err)
	}
	resp, err := agenticopenai.NewResponsesModel(ctx, &agenticopenai.ResponsesConfig{BaseURL: base, APIKey: "private-provider-key", Model: "fixture"})
	if err != nil {
		t.Fatal(err)
	}
	b, err := adk.NewTypedChatModelAgent(ctx, &adk.TypedChatModelAgentConfig[*schema.AgenticMessage]{Name: "responses", Model: resp})
	if err != nil {
		t.Fatal(err)
	}
	return httpapi.Config{Agent: a, Configure: func(r *http.Request, req *einoai.CreateRunRequest) error {
		if req.Metadata["protocol"] != "aisdk" {
			req.Messages = append([]*schema.Message{schema.SystemMessage("ADK-only marker")}, req.Messages...)
		}
		if req.Metadata["protocol"] == "responses" {
			req.Agent = nil
			req.AgenticAgent = b
		}
		return nil
	}}
}

func sdkProvider(t *testing.T) *httptest.Server {
	t.Helper()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer private-provider-key" || r.Header.Get("X-Session-ID") != "" || r.Header.Get("Cookie") != "" {
			t.Error("credential/session boundary")
		}
		data, _ := io.ReadAll(r.Body)
		var provider struct {
			Stream    bool
			Text      struct{ Format struct{ Type string } }
			Reasoning struct{ Effort string }
		}
		if json.Unmarshal(data, &provider) != nil || !provider.Stream || !strings.Contains(string(data), "ADK-only marker") {
			t.Errorf("model did not receive the Eino run input: %s", data)
		}
		w.Header().Set("Content-Type", "application/json")
		stream := func() { w.Header().Set("Content-Type", "text/event-stream; charset=utf-8") }
		switch r.URL.Path {
		case "/v1/chat/completions":
			q, s, err := openai.DecodeSDKRequest(strings.NewReader(string(data)))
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
			q, s, err := responses.DecodeSDKRequest(strings.NewReader(string(data)))
			if err != nil || provider.Text.Format.Type != "json_object" || provider.Reasoning.Effort != "low" || q.PreviousResponseID.Value != "resp_prev" || !q.Store.Value || !strings.Contains(string(data), "function_call_output") {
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
	cfg := sdkAgents(t)
	configure := cfg.Configure
	cfg.Configure = func(r *http.Request, req *einoai.CreateRunRequest) error {
		if req.SessionID == "ui-demo" {
			req.Agent = a
			var body aisdk.CreateRunRequest
			if json.NewDecoder(r.Body).Decode(&body) != nil || body.Trigger != "submit-message" || body.MessageID != "m1" {
				return fmt.Errorf("invalid UI transport body")
			}
		}
		return configure(r, req)
	}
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

func TestUIReconnectAuthorizationAndReplay(t *testing.T) {
	db := sdkDB(t)
	var saved *einoai.RunResult
	done := make(chan *einoai.RunResult, 1)
	cfg := httpapi.Config{Agent: &richAgent{}, Authorize: func(_ *http.Request, sid string) error {
		if sid != "allowed" {
			return fmt.Errorf("denied")
		}
		return nil
	}, Configure: func(_ *http.Request, req *einoai.CreateRunRequest) error {
		req.OnCompleted = func(_ context.Context, r *einoai.RunResult) error { done <- r; return nil }
		return nil
	}, LoadLatest: func(context.Context, string) (*einoai.RunResult, error) { return saved, nil }}
	h := httpapi.New(einoai.NewService(db), cfg)
	path := "/usechat/completions"
	if w := send(h, "GET", path+"/denied/stream", ""); w.Code != 403 {
		t.Fatal(w.Code)
	}
	if w := send(h, "GET", path+"/allowed/stream", "", "X-Session-ID", "different"); w.Code != 400 {
		t.Fatal(w.Code)
	}
	if w := send(h, "GET", path+"/allowed/stream", "", "Last-Event-ID", "-1"); w.Code != 400 {
		t.Fatal(w.Code)
	}
	original := send(h, "POST", path, `{"id":"allowed","messages":[{"role":"user","parts":[{"type":"text","text":"go"}]}]}`)
	if original.Code != 200 || !strings.Contains(original.Body.String(), "source-url") {
		t.Fatal(original.Body.String())
	}
	select {
	case saved = <-done:
	case <-time.After(time.Second * 3):
		t.Fatal("no hook")
	}
	if w := send(h, "GET", path+"/allowed/stream", ""); w.Code != 204 {
		t.Fatal(w.Code)
	}
	if w := send(h, "DELETE", "/sessions/allowed", ""); w.Code != 202 {
		t.Fatal(w.Code)
	}
	if w := send(h, "POST", path, "", "X-Session-ID", "allowed"); w.Body.String() != original.Body.String() {
		t.Fatal(w.Body.String())
	}
}
