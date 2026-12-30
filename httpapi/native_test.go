package httpapi_test

import (
	"bufio"
	"context"
	"encoding/json"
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
	sdk "github.com/openai/openai-go/v3"
	"github.com/openai/openai-go/v3/option"
	"github.com/redis/go-redis/v9"
	"github.com/xu756/einoai"
	"github.com/xu756/einoai/httpapi"
	"github.com/xu756/einoai/openai"
	"github.com/xu756/einoai/responses"
)

func nativeDB(t *testing.T) *redis.Client {
	db := redis.NewClient(&redis.Options{Addr: miniredis.RunT(t).Addr()})
	t.Cleanup(func() { db.Close() })
	return db
}

func TestNativeGoSDK(t *testing.T) {
	cfg := httpapi.Config{}
	cfg.UseOpenAI(sdkProvider(t).URL+"/v1", "private-provider-key")
	server := httptest.NewServer(httpapi.New(einoai.NewService(nativeDB(t)), cfg))
	defer server.Close()
	c := sdk.NewClient(option.WithAPIKey("client"), option.WithBaseURL(server.URL+"/v1"), option.WithMaxRetries(0))
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	chat, stream, err := openai.DecodeNativeRequest(strings.NewReader(toolRequest))
	if err != nil || !stream {
		t.Fatal(err)
	}
	completion, err := c.Chat.Completions.New(ctx, chat)
	if err != nil || len(completion.Choices) != 1 || len(completion.Choices[0].Message.ToolCalls) != 1 {
		t.Fatalf("chat %v %v", completion, err)
	}
	chunks := c.Chat.Completions.NewStreaming(ctx, chat)
	defer chunks.Close()
	var acc sdk.ChatCompletionAccumulator
	for chunks.Next() {
		if !acc.AddChunk(chunks.Current()) {
			t.Fatal("invalid chunk")
		}
	}
	if chunks.Err() != nil || acc.Usage.TotalTokens != 8 || len(acc.Choices) != 1 || len(acc.Choices[0].Message.ToolCalls) != 1 || acc.Choices[0].Message.ToolCalls[0].Function.Arguments != `{"x":1}` {
		t.Fatalf("chat tool stream %v %v", acc, chunks.Err())
	}
	resp, stream, err := responses.DecodeNativeRequest(strings.NewReader(responseRequest))
	if err != nil || !stream {
		t.Fatal(err)
	}
	res, err := c.Responses.New(ctx, resp)
	if err != nil || res.OutputText() != `{"ok":true}` {
		t.Fatalf("response %v %v", res, err)
	}
	events := c.Responses.NewStreaming(ctx, resp)
	defer events.Close()
	var names []string
	for events.Next() {
		event := events.Current()
		names = append(names, event.Type)
	}
	if events.Err() != nil || len(names) != 9 || names[8] != "response.completed" {
		t.Fatalf("events %v %v", names, events.Err())
	}
}

func TestNativeRecovery(t *testing.T) {
	for _, tc := range []struct{ path, body, marker string }{
		{"/v1/chat/completions", toolRequest, `"arguments":"{\"x\":1}"`},
		{"/v1/responses", responseRequest, `"id":"resp_1"`},
	} {
		t.Run(tc.path, func(t *testing.T) {
			db := nativeDB(t)
			var saved *einoai.RunResult
			snapshot := make(chan []byte, 1)
			var starts atomic.Int32
			cfg := httpapi.Config{Configure: func(_ *http.Request, req *einoai.CreateRunRequest) error {
				starts.Add(1)
				req.OnTerminated = func(_ context.Context, r *einoai.RunResult) error { r.Frames[0].Data = "redacted"; return nil }
				req.OnCompleted = func(_ context.Context, r *einoai.RunResult) error {
					data, err := json.Marshal(r)
					snapshot <- data
					return err
				}
				return nil
			}, LoadLatest: func(context.Context, string) (*einoai.RunResult, error) { return saved, nil }}
			cfg.UseOpenAI(sdkProvider(t).URL+"/v1", "private-provider-key")
			h := httpapi.New(einoai.NewService(db), cfg)
			other := httpapi.New(einoai.NewService(db), cfg)
			request := func(body string, headers ...string) string {
				w := send(other, "POST", tc.path, body, append([]string{"X-Session-ID", "recover", "Cookie", "private"}, headers...)...)
				if w.Code != 200 {
					t.Fatalf("%d %s", w.Code, w.Body.String())
				}
				return w.Body.String()
			}
			original := request(tc.body)
			if !strings.HasPrefix(original, "id: 0\n") {
				t.Fatal(original)
			}
			select {
			case data := <-snapshot:
				if err := json.Unmarshal(data, &saved); err != nil {
					t.Fatal(err)
				}
			case <-time.After(3 * time.Second):
				t.Fatal("missing completion")
			}
			if tc.path == "/v1/chat/completions" && saved.FinishReason != "tool_calls" {
				t.Fatalf("lost provider finish reason %q", saved.FinishReason)
			}
			if len(saved.Frames) < 3 || saved.Frames[0].Data == "redacted" {
				t.Fatal("lost native frames")
			}
			check := func() {
				t.Helper()
				if got := request(""); got != original {
					t.Errorf("replay changed\n%s", got)
				}
				if got := request("", "Last-Event-ID", "0"); got != strings.SplitN(original, "\n\n", 2)[1] {
					t.Errorf("cursor changed\n%s", got)
				}
				if got := request("", "Accept", "application/json"); !json.Valid([]byte(got)) || !strings.Contains(got, tc.marker) {
					t.Errorf("bad snapshot %s", got)
				}
				if starts.Load() != 1 {
					t.Fatal("restarted")
				}
			}
			check()
			if w := send(h, "DELETE", "/sessions/recover", ""); w.Code != 202 {
				t.Fatal(w.Code)
			}
			check()
			jsonBody := request(strings.ReplaceAll(tc.body, `"stream":true`, `"stream":false`))
			if !strings.Contains(jsonBody, tc.marker) || request("") != jsonBody {
				t.Fatalf("json replay %s", jsonBody)
			}
			if got := request("", "Accept", "text/event-stream"); !strings.HasPrefix(got, "id: 0") || !strings.Contains(got, tc.marker) {
				t.Fatalf("converted stream %s", got)
			}
			<-snapshot
		})
	}
}

func TestNativeWireFidelity(t *testing.T) {
	for _, tc := range []struct{ path, body, chunk, end string }{
		{"/v1/responses", `{"model":"m","stream":true,"include":["reasoning.encrypted_content"],"tools":[{"type":"web_search"}],"reasoning":{"effort":"low"},"previous_response_id":"resp_x"}`, `{"type":"response.reasoning_summary_text.delta","sequence_number":0,"output_index":0,"summary_index":0,"item_id":"rs_1","delta":"text","extra":9007199254740993}`, `{"type":"response.completed","sequence_number":1,"response":{"id":"resp_1","status":"completed","output":[]}}`},
		{"/v1/chat/completions", `{"model":"m","messages":[{"role":"user","content":"x"}],"n":2,"logprobs":true,"seed":9007199254740993,"stream":true,"response_format":{"type":"json_schema","json_schema":{"name":"n","schema":{}}}}`, `{"choices":[{"index":1,"delta":{"refusal":"no"},"logprobs":{"refusal":[]}}],"extra":9007199254740993}`, "[DONE]"},
		{"/usechat/completions", `{"id":"ui","trigger":"submit-message","messageId":"m","custom":true,"messages":[{"role":"user","parts":[{"type":"data-upload","data":{"key":"v"}}]}]}`, `{"type":"data-note","id":"n","data":{"extra":9007199254740993}}`, "[DONE]"},
	} {
		t.Run(tc.path, func(t *testing.T) {
			var calls atomic.Int32
			up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				calls.Add(1)
				b, _ := io.ReadAll(r.Body)
				if string(b) != tc.body {
					t.Errorf("changed request %s", b)
				}
				w.Header().Set("Content-Type", "text/event-stream")
				fmt.Fprintf(w, ": ping\r\n\r\ndata: %s\r\n\r\ndata: %s\r\n\r\n", tc.chunk, tc.end)
			}))
			defer up.Close()
			cfg := httpapi.Config{UseChat: &httpapi.Endpoint{URL: up.URL}}
			cfg.UseOpenAI(up.URL, "")
			h := httpapi.New(einoai.NewService(nativeDB(t)), cfg)
			w := send(h, "POST", tc.path, tc.body)
			sid := w.Header().Get("X-Session-ID")
			replay := send(h, "POST", tc.path, "", "X-Session-ID", sid)
			if w.Code != 200 || !strings.Contains(w.Body.String(), tc.chunk) || !strings.Contains(w.Body.String(), tc.end) || replay.Body.String() != w.Body.String() || calls.Load() != 1 {
				t.Fatal(w.Code, w.Body.String(), replay.Body.String())
			}
			if tc.path == "/usechat/completions" && (sid != "ui" || w.Header().Get("x-vercel-ai-ui-message-stream") != "v1") {
				t.Fatal(w.Header())
			}
		})
	}
}

func TestNativeFailure(t *testing.T) {
	for _, tc := range []struct {
		name           string
		status, want   int
		data, expected string
	}{
		{"client", 400, 400, `{"error":{"message":"bad tool","code":"invalid_value","param":"tools","type":"invalid_request_error"}}`, "bad tool"},
		{"credentials", 401, 502, `{"error":{"message":"invalid private-key"}}`, "provider request failed"},
		{"redirect", 302, 502, "", "provider request failed"},
		{"broken", 200, 200, "data: {\"type\":\"response.in_progress\",\"sequence_number\":0}\n\n", "event: error"},
		{"failed", 200, 200, "data: {\"type\":\"response.failed\",\"sequence_number\":0,\"response\":{\"status\":\"failed\"}}\n\n", "event: response.failed"},
		{"invalid", 200, 502, "data: oops\n\n", "provider request failed"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if tc.status == 200 {
					w.Header().Set("Content-Type", "text/event-stream")
				}
				w.WriteHeader(tc.status)
				io.WriteString(w, tc.data)
			}))
			defer up.Close()
			svc := einoai.NewService(nativeDB(t))
			cfg := httpapi.Config{}
			cfg.UseOpenAI(up.URL, "private-key")
			h := httpapi.New(svc, cfg)
			w := send(h, "POST", "/v1/responses", responseRequest, "X-Session-ID", "failed")
			if w.Code != tc.want || !strings.Contains(w.Body.String(), tc.expected) || strings.Contains(w.Body.String(), "private-key") || strings.Contains(w.Body.String(), "response.completed") {
				t.Error(w.Code, w.Body.String())
			}
			run, err := svc.LatestRun(t.Context(), "failed")
			if err != nil || run == nil || run.Status != einoai.RunStatusFailed {
				t.Fatal(run, err)
			}
		})
	}
}

func TestNativeDisconnectAndStop(t *testing.T) {
	for _, stop := range []bool{false, true} {
		t.Run(fmt.Sprint("stop=", stop), func(t *testing.T) {
			db := nativeDB(t)
			release := make(chan struct{})
			open := sync.OnceFunc(func() { close(release) })
			exited := make(chan struct{}, 2)
			var calls atomic.Int32
			up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				calls.Add(1)
				defer func() { exited <- struct{}{} }()
				w.Header().Set("Content-Type", "text/event-stream")
				fmt.Fprint(w, "data: {\"choices\":[{\"index\":0,\"delta\":{\"content\":\"before\"}}]}\n\n")
				w.(http.Flusher).Flush()
				select {
				case <-release:
					fmt.Fprint(w, "data: {\"choices\":[{\"index\":0,\"delta\":{\"content\":\"after\"}}]}\n\ndata: [DONE]\n\n")
				case <-r.Context().Done():
				}
			}))
			defer up.Close()
			cfg := httpapi.Config{}
			cfg.UseOpenAI(up.URL, "")
			server := httptest.NewServer(httpapi.New(einoai.NewService(db), cfg))
			defer server.Close()
			defer open()
			other := httpapi.New(einoai.NewService(db), cfg)
			path := "/v1/chat/completions"
			ctx, cancel := context.WithTimeout(t.Context(), 6*time.Second)
			defer cancel()
			connect := func(body string) *http.Response {
				req, _ := http.NewRequestWithContext(ctx, "POST", server.URL+path, strings.NewReader(body))
				req.Header.Set("X-Session-ID", "active")
				res, err := server.Client().Do(req)
				if err != nil {
					t.Fatal(err)
				}
				scan := bufio.NewScanner(res.Body)
				for scan.Scan() {
					if strings.Contains(scan.Text(), "before") {
						return res
					}
				}
				res.Body.Close()
				t.Fatal("lost initial event", scan.Err())
				return nil
			}
			connect(toolRequest).Body.Close()
			connect("").Body.Close()
			connect(toolRequest).Body.Close()
			if stop {
				if w := send(other, "DELETE", path, "", "X-Session-ID", "active"); w.Code != 202 {
					t.Fatal(w.Code)
				}
			} else {
				open()
				w := send(other, "POST", path, "", "X-Session-ID", "active", "Last-Event-ID", "0")
				if !strings.Contains(w.Body.String(), "after") || strings.Contains(w.Body.String(), "before") || !strings.Contains(w.Body.String(), "[DONE]") {
					t.Fatal(w.Body.String())
				}
			}
			select {
			case <-exited:
			case <-ctx.Done():
				t.Fatal("upstream did not stop")
			}
			if calls.Load() != 1 {
				t.Fatal(calls.Load())
			}
		})
	}
}

func TestUIReconnectAuthorizationAndReplay(t *testing.T) {
	db := nativeDB(t)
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

func TestNativeFunctionSnapshot(t *testing.T) {
	const raw = `{"id":"resp_fn","object":"response","status":"completed","output":[{"id":"fc_1","type":"function_call","name":"lookup","arguments":"{\"x\":1}","call_id":"call_1","status":"completed"},{"id":"ct_1","type":"custom_tool_call","name":"write","input":"hello","call_id":"call_2","status":"completed"}]}`
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { io.WriteString(w, raw) }))
	defer up.Close()
	cfg := httpapi.Config{}
	cfg.UseOpenAI(up.URL, "")
	h := httpapi.New(einoai.NewService(nativeDB(t)), cfg)
	if w := send(h, "POST", "/v1/responses", `{"input":"go","tools":[{"type":"custom","name":"write"}]}`, "X-Session-ID", "fn"); w.Body.String() != raw {
		t.Fatal(w.Body.String())
	}
	w := send(h, "POST", "/v1/responses", "", "X-Session-ID", "fn", "Accept", "text/event-stream")
	for _, kind := range []string{"response.function_call_arguments.delta", "response.function_call_arguments.done", "response.custom_tool_call_input.delta", "response.custom_tool_call_input.done", "response.completed"} {
		if strings.Count(w.Body.String(), "event: "+kind+"\n") != 1 {
			t.Fatal(w.Body.String())
		}
	}
}
