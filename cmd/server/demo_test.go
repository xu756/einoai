package main

import (
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/alicebob/miniredis/v2"
	"github.com/redis/go-redis/v9"
	"github.com/xu756/einoai"
)

func TestPlaygroundExamples(t *testing.T) {
	for _, tc := range []struct {
		protocol, name, args string
		expected             []string
	}{
		{"chat", "get_browser_timezone", "{}", nil},
		{"responses", "get_browser_location", "{}", nil},
		{"chat", "lookup_order", `{"id":"A1001"}`, []string{"机械键盘", "已发货"}},
		{"chat", "get_server_metrics", `{"host":"web-01"}`, []string{"cpuPercent", "memoryPercent", "76", "45"}},
		{"responses", "render_ui", `{"source":"root = Card(\"值班看板\", [Text(\"模拟数据\")])","fallback":"仅示例"}`, []string{"ACTIVITY_SNAPSHOT", `"activityType":"openui"`, "值班看板"}},
		{"chat", "render_ui", `{"source":"root = Card(\"值班看板\", [Text(\"模拟数据\")])","fallback":"仅示例"}`, []string{"ACTIVITY_SNAPSHOT", `"activityType":"openui"`, "值班看板"}},
		{"chat", "build_report", "{}", []string{"ACTIVITY_SNAPSHOT", "ACTIVITY_DELTA", `"patch":`}},
		{"responses", "notify_threads", "{}", []string{`"name":"toast"`, `"name":"refresh_threads"`}},
	} {
		t.Run(tc.protocol+"/"+tc.name, func(t *testing.T) {
			var count atomic.Int32
			upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				data, _ := io.ReadAll(r.Body)
				body := string(data)
				w.Header().Set("Content-Type", "text/event-stream")
				if count.Add(1) == 1 {
					for _, name := range []string{"ask_user", "confirm_action", "lookup_order", "get_browser_location", "get_browser_timezone"} {
						if strings.Count(body, `"name":"`+name+`"`) != 1 {
							t.Errorf("missing or duplicate tool %s: %s", name, body)
						}
					}
					if !strings.Contains(body, "OpenUI Lang") || strings.Count(body, `"name":"render_ui"`) != 1 {
						t.Errorf("missing OpenUI instructions or tool: %s", body)
					}
					if strings.Count(body, "Inventory(sku: string)") != 1 {
						t.Errorf("missing client component signature: %s", body)
					}
					if strings.Contains(body, "blocked_tool") || strings.Contains(body, "shadow") {
						t.Error("unexpected client declaration", body)
					}
					writeToolCall(w, tc.protocol, tc.name, tc.args)
					return
				}
				if tc.expected == nil && (!strings.Contains(body, "call_1") || !strings.Contains(body, "client-result")) {
					t.Error("missing client result", body)
				}
				writeAnswer(w, tc.protocol)
			}))
			defer upstream.Close()
			t.Setenv("ENABLE_OPENUI", "true")
			t.Setenv("OPENAI_PROTOCOL", tc.protocol)
			t.Setenv("OPENAI_BASE_URL", upstream.URL+"/v1")
			t.Setenv("OPENAI_API_KEY", "test")
			t.Setenv("MODEL_NAME", "test")
			history, err := openHistory(":memory:")
			if err != nil {
				t.Fatal(err)
			}
			defer history.Close()
			cfg, err := serverConfig(t.Context(), history)
			if err != nil {
				t.Fatal(err)
			}
			db := redis.NewClient(&redis.Options{Addr: miniredis.RunT(t).Addr()})
			defer db.Close()
			svc := einoai.NewService(db)
			router := newRouter(svc, withHistory(svc, history, cfg))
			const endpoint = "/api/agent/run"
			first := requestThread(t, router, "POST", endpoint, `{
    "threadId":"demo","runId":"r1","context":[{"description":"OpenUI components","value":"Inventory(sku: string)"}],"messages":[{"id":"u","role":"user","content":"demo"}],
    "tools":[{"name":"get_browser_location","parameters":{"type":"object"}},
      {"name":"get_browser_timezone","parameters":{"type":"object"}},
      {"name":"blocked_tool"},{"name":"lookup_order","description":"shadow"}]
   }`, 200)
			if strings.Contains(first, "Inventory(") {
				t.Fatal("catalog leaked into public events")
			}
			for _, want := range tc.expected {
				if !strings.Contains(first, want) {
					t.Fatal(first)
				}
			}
			if tc.expected == nil {
				if count.Load() != 1 || !strings.Contains(first, `"pendingToolCallIds":["call_1"]`) || strings.Contains(first, "TOOL_CALL_RESULT") {
					t.Fatal(first)
				}
				previous := requestThread(t, router, "GET", threadBase+"/demo", "", 200)
				if !strings.Contains(previous, tc.name) || count.Load() != 1 {
					t.Fatal(previous)
				}
				second := requestThread(t, router, "POST", endpoint, `{"threadId":"demo","runId":"r2","messages":[
       {"id":"u","role":"user","content":"demo"},
       {"id":"a","role":"assistant","toolCalls":[{"id":"call_1","type":"function","function":{"name":"`+tc.name+`","arguments":"{}"}}]},
       {"id":"t","role":"tool","toolCallId":"call_1","content":"client-result"}
    ]}`, 200)
				if !strings.Contains(second, `"delta":"answer"`) {
					t.Fatal(second)
				}
			}
			if count.Load() != 2 {
				t.Fatalf("got %d model calls", count.Load())
			}
			detail := requestThread(t, router, "GET", threadBase+"/demo", "", 200)
			if tc.name == "build_report" && (!strings.Contains(detail, `"activityType":"openui"`) || !strings.Contains(detail, `已汇总 5 笔订单`) || !strings.Contains(detail, `, 100)`) || strings.Contains(detail, "正在统计订单")) {
				t.Fatal(detail)
			}
			if tc.name == "render_ui" && (!strings.Contains(detail, `"role":"activity"`) || !strings.Contains(detail, "值班看板") || strings.Contains(first, `"toolCallName":"render_ui"`) || strings.Contains(detail, `"name":"render_ui"`)) {
				t.Fatal(first, detail)
			}
			if strings.Contains(detail, "Inventory(") || !strings.Contains(detail, `"title":"demo"`) {
				t.Fatal("context changed public history or title", detail)
			}
			if strings.Contains(detail, "refresh_threads") {
				t.Fatal("persisted notification in history", detail)
			}
		})
	}
}
