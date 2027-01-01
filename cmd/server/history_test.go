package main

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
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

type sampleAgent struct{}

func (sampleAgent) Name(context.Context) string        { return "sample" }
func (sampleAgent) Description(context.Context) string { return "thread store integration test" }
func (sampleAgent) Run(ctx context.Context, in *adk.AgentInput, _ ...adk.AgentRunOption) *adk.AsyncIterator[*adk.AgentEvent] {
	it, gen := adk.NewAsyncIteratorPair[*adk.AgentEvent]()
	defer gen.Close()
	message := in.Messages[len(in.Messages)-1].Content
	if message == "wait" {
		reader, writer := schema.Pipe[*schema.Message](2)
		go func() {
			defer writer.Close()
			writer.Send(schema.AssistantMessage("partial", nil), nil)
			<-ctx.Done()
		}()
		gen.Send(adk.EventFromMessage(nil, reader, schema.Assistant, ""))
		return it
	}
	if message == "weather" {
		for _, evt := range []einoai.UIEvent{
			{"type": "ACTIVITY_SNAPSHOT", "messageId": "card", "activityType": "weather_card", "content": map[string]any{"temperature": 20}},
			{"type": "ACTIVITY_DELTA", "messageId": "card", "activityType": "weather_card", "patch": []any{map[string]any{"op": "replace", "path": "/temperature", "value": 23}}},
			{"type": "STATE_DELTA", "delta": []any{map[string]any{"op": "add", "path": "/city", "value": "上海"}}},
		} {
			gen.Send(&adk.AgentEvent{Output: &adk.AgentOutput{CustomizedOutput: evt}})
		}
	}
	msg := schema.AssistantMessage("answer "+message, nil)
	msg.ReasoningContent = "hidden_reasoning"
	gen.Send(adk.EventFromMessage(msg, nil, schema.Assistant, ""))
	return it
}

const threadBase = "/api/agent/threads"

func requestThread(t *testing.T, h http.Handler, method, path, body string, status int) string {
	t.Helper()
	req := httptest.NewRequestWithContext(t.Context(), method, path, strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()
	h.ServeHTTP(w, req)
	if w.Code != status || w.Header().Get("X-Session-ID") != "" {
		t.Fatalf("%s %s: %d %s", method, path, w.Code, w.Body)
	}
	return w.Body.String()
}
func sampleRouter(t *testing.T, cache *miniredis.Miniredis, path string, options ...einoai.ServiceOption) (http.Handler, *historyStore) {
	t.Helper()
	db := redis.NewClient(&redis.Options{Addr: cache.Addr()})
	t.Cleanup(func() { db.Close() })
	store, err := openHistory(path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { store.Close() })
	svc := einoai.NewService(db, append([]einoai.ServiceOption{einoai.WithRunTimeout(10 * time.Second)}, options...)...)
	return newRouter(svc, withHistory(svc, store, httpapi.Config{Agent: sampleAgent{}})), store
}

func TestThreadHistorySearchAndClear(t *testing.T) {
	cache := miniredis.RunT(t)
	path := filepath.Join(t.TempDir(), "threads.db")
	h, store := sampleRouter(t, cache, path)
	get := func(path string) string { return requestThread(t, h, "GET", path, "", 200) }
	if strings.TrimSpace(get(threadBase)) != "[]" {
		t.Fatal("nonempty list")
	}
	requestThread(t, h, "GET", threadBase+"/t", "", 404)
	run := func(body string) {
		stream := requestThread(t, h, "POST", "/api/agent/run", body, 200)
		if !strings.Contains(stream, "RUN_FINISHED") || strings.Contains(stream, "hidden_") {
			t.Fatal(stream)
		}
	}
	run(`{"threadId":"t","runId":"r1","messages":[{"id":"s","role":"system","content":"hidden_prompt"},{"id":"q","role":"user","content":"weather"}],"state":{},"forwardedProps":{"modelId":"demo","reasoningEffort":"medium"}}`)
	first := get(threadBase + "/t")
	if !strings.Contains(first, `"temperature":23`) || !strings.Contains(first, `"city":"上海"`) || strings.Contains(first, "hidden_") {
		t.Fatal(first)
	}
	// As in the playground, send the complete conversation but omit UI activities.
	run(`{"threadId":"t","runId":"r2","state":{"city":"上海"},"messages":[{"id":"q","role":"user","content":"weather"},{"id":"a","role":"assistant","content":"answer weather"},{"id":"u2","role":"user","content":"第二条 100%"}]}`)
	second := get(threadBase + "/t")
	if strings.Count(second, `"role":"user"`) != 2 || strings.Count(second, `"activityType":"weather_card"`) != 1 {
		t.Fatal(second)
	}
	run(`{"threadId":"other","runId":"r3","messages":[{"id":"q","role":"user","content":"other"}]}`)
	var list []agui.ThreadSummary
	if err := json.Unmarshal([]byte(get(threadBase)), &list); err != nil || len(list) != 2 || list[0].ID != "other" || list[1].UpdatedAt.IsZero() || list[1].Status != "idle" || list[1].ModelID != "demo" || list[1].Title != "weather" {
		t.Fatal(err, list)
	}
	for _, query := range []string{"WeATHer", "%25", "第二条"} {
		if err := json.Unmarshal([]byte(get(threadBase+"?q="+query)), &list); err != nil || len(list) != 1 || list[0].ID != "t" {
			t.Fatal(query, err, list)
		}
	}
	cache.FlushAll()
	if err := store.Close(); err != nil {
		t.Fatal(err)
	}
	h, store = sampleRouter(t, cache, path)
	if got := get(threadBase + "/t"); got != second {
		t.Fatal("sqlite reload", got, second)
	}
	requestThread(t, h, "DELETE", threadBase+"/t", "", 202)
	requestThread(t, h, "GET", threadBase+"/t", "", 404)
	if err := store.saveTerminal(t.Context(), "stale", &agui.Thread{ThreadID: "t", Status: "completed"}); err != nil {
		t.Fatal(err)
	}
	if result := get(threadBase); strings.Contains(result, `"id":"t"`) || !strings.Contains(result, `"id":"other"`) {
		t.Fatal(result)
	}
	var count int64
	if err := store.db.Model(&messageRow{}).Where("thread_id = ?", "t").Count(&count).Error; err != nil || count != 0 {
		t.Fatal(err, count)
	}
}

func TestCancelThreadAfterReconnect(t *testing.T) {
	cache := miniredis.RunT(t)
	h, _ := sampleRouter(t, cache, ":memory:")
	server := httptest.NewServer(h)
	defer server.Close()
	ctx, cancel := context.WithTimeout(t.Context(), 7*time.Second)
	defer cancel()
	read := func(method, path, body string) *http.Response {
		t.Helper()
		req, err := http.NewRequestWithContext(ctx, method, server.URL+path, strings.NewReader(body))
		if err != nil {
			t.Fatal(err)
		}
		res, err := server.Client().Do(req)
		if err != nil {
			t.Fatal(err)
		}
		if res.StatusCode != 200 || !strings.Contains(res.Header.Get("Content-Type"), "text/event-stream") {
			t.Fatal(res.StatusCode, res.Header)
		}
		reader := bufio.NewReader(res.Body)
		for {
			l, err := reader.ReadString('\n')
			if err != nil {
				t.Fatal(err)
			}
			if strings.Contains(l, "partial") {
				return res
			}
		}
	}
	res := read("POST", "/api/agent/run", `{"threadId":"live","runId":"r","messages":[{"id":"u","role":"user","content":"wait"}]}`)
	res.Body.Close()
	if got := requestThread(t, h, "GET", threadBase, "", 200); !strings.Contains(got, `"status":"streaming"`) {
		t.Fatal(got)
	}
	res = read("GET", threadBase+"/live", "")
	defer res.Body.Close()
	requestThread(t, h, "POST", threadBase+"/live/cancel", "", 202)
	if _, err := io.ReadAll(res.Body); err != nil {
		t.Fatal(err)
	}
	if got := requestThread(t, h, "GET", threadBase+"/live", "", 200); !strings.Contains(got, `"status":"idle"`) || strings.Contains(got, "partial") || !strings.Contains(got, `"content":"wait"`) {
		t.Fatal(got)
	}
	if len(cache.Keys()) != 0 {
		t.Fatal(cache.Keys())
	}
}

func TestWeatherTool(t *testing.T) {
	t.Setenv("ENABLE_OPENUI", "false")
	calls := 0
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		calls++
		w.Header().Set("Content-Type", "text/event-stream")
		if calls == 1 {
			if strings.Contains(string(body), "render_ui") || strings.Contains(string(body), "OpenUI Lang") {
				t.Error("disabled OpenUI tool or prompt sent to model")
			}
			if strings.Count(string(body), `"name":"get_weather"`) != 1 || strings.Count(string(body), `"name":"confirm_action"`) != 1 {
				t.Error(string(body))
			}
			fmt.Fprint(w, `data: {"id":"test","choices":[{"index":0,"delta":{"role":"assistant","tool_calls":[{"index":0,"id":"weather-1","type":"function","function":{"name":"get_weather","arguments":"{\"city\":\"上海\"}"}}]}}]}

data: {"id":"test","choices":[{"index":0,"delta":{},"finish_reason":"tool_calls"}]}

data: [DONE]

`)
			return
		}
		if !strings.Contains(string(body), "temperature") {
			t.Error(string(body))
		}
		fmt.Fprint(w, `data: {"id":"end","choices":[{"index":0,"delta":{"role":"assistant","content":"23 C"},"finish_reason":"stop"}]}

data: [DONE]

`)
	}))
	defer upstream.Close()
	t.Setenv("OPENAI_API_KEY", "test")
	t.Setenv("OPENAI_BASE_URL", upstream.URL+"/v1")
	t.Setenv("MODEL_NAME", "test")
	t.Setenv("OPENAI_PROTOCOL", "chat")
	t.Setenv("ENABLE_CONFIRM_TOOL", "true")
	cache := miniredis.RunT(t)
	db := redis.NewClient(&redis.Options{Addr: cache.Addr()})
	defer db.Close()
	store, err := openHistory(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	cfg, err := serverConfig(t.Context(), store)
	if err != nil {
		t.Fatal(err)
	}

	svc := einoai.NewService(db)
	h := newRouter(svc, withHistory(svc, store, cfg))
	out := requestThread(t, h, "POST", "/api/agent/run", `{"threadId":"weather","runId":"r","messages":[{"id":"u","role":"user","content":"上海天气"}],"tools":[{"name":"confirm_action","description":"approval","parameters":{"type":"object"}}]}`, 200)
	if !strings.Contains(out, "TOOL_CALL_RESULT") || !strings.Contains(out, "temperature") || !strings.Contains(out, "23 C") {
		t.Fatal(out)
	}
	got := requestThread(t, h, "GET", threadBase+"/weather", "", 200)
	if !strings.Contains(got, `"toolCallId":"weather-1"`) || !strings.Contains(got, `"name":"get_weather"`) {
		t.Fatal(got)
	}
}
