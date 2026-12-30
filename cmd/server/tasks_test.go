package main

import (
	"encoding/json"
	"fmt"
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

func TestTaskWorkflow(t *testing.T) {
	for _, protocol := range []string{"chat", "responses"} {
		t.Run(protocol, func(t *testing.T) {
			const create = `{"orderId":"A1001","title":"催促物流"}`
			const remove = `{"taskId":1}`
			steps := [][2]string{
				{"ask_user", `{"question":"如何跟进？","options":[{"label":"催促物流"},{"label":"核实时间"}],"allowOther":false}`},
				{"create_task", create}, {},
				{"create_task", create}, {},
				{"list_tasks", "{}"}, {},
				{"delete_task", remove}, {}, // different thread
				{"delete_task", remove}, {}, // refused
				{"delete_task", remove}, {}, // approved
			}
			var calls atomic.Int32
			upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "text/event-stream")
				i := int(calls.Add(1)) - 1
				if i >= len(steps) {
					t.Error("unexpected model call")
					writeAnswer(w, protocol)
					return
				}
				// Private business results go to the model, never into the approval UI.
				if want := map[int]string{2: "跟进任务已创建", 4: "未重复创建", 8: "没有该任务", 12: "跟进任务已删除"}[i]; want != "" {
					body, err := io.ReadAll(r.Body)
					if err != nil || !strings.Contains(string(body), want) {
						t.Errorf("step %d missing result %s: %v", i, want, err)
					}
				}
				if steps[i][0] == "" {
					writeAnswer(w, protocol)
					return
				}
				var fixture strings.Builder
				writeToolCall(&fixture, protocol, steps[i][0], steps[i][1])
				fmt.Fprint(w, strings.ReplaceAll(fixture.String(), "call_1", fmt.Sprintf("step_%d", i)))
			}))
			defer upstream.Close()
			t.Setenv("OPENAI_PROTOCOL", protocol)
			t.Setenv("OPENAI_BASE_URL", upstream.URL+"/v1")
			t.Setenv("OPENAI_API_KEY", "test")
			t.Setenv("MODEL_NAME", "test")
			t.Setenv("ENABLE_CONFIRM_TOOL", "true")
			store, err := openHistory(":memory:")
			if err != nil {
				t.Fatal(err)
			}
			defer store.Close()
			db := redis.NewClient(&redis.Options{Addr: miniredis.RunT(t).Addr()})
			defer db.Close()
			svc := einoai.NewService(db)
			connect := func() http.Handler {
				cfg, err := serverConfig(t.Context(), store)
				if err != nil {
					t.Fatal(err)
				}
				return newRouter(svc, withHistory(svc, store, cfg))
			}
			h := connect()
			post := func(body string, status int) string {
				t.Helper()
				return requestThread(t, h, "POST", "/api/agent/run", body, status)
			}
			run := func(thread, id string) string {
				return post(fmt.Sprintf(`{"threadId":%q,"runId":%q,"messages":[{"role":"user","id":"u","content":"demo"}]}`, thread, id), 200)
			}
			resume := func(stream, runID, payload string) string {
				t.Helper()
				var event struct {
					Outcome struct{ Interrupts []struct{ ID string } }
				}
				for _, line := range strings.Split(stream, "\n") {
					if raw, ok := strings.CutPrefix(line, "data: "); ok {
						if err := json.Unmarshal([]byte(raw), &event); err != nil {
							t.Fatal(err)
						}
					}
				}
				if len(event.Outcome.Interrupts) != 1 {
					t.Fatal(stream)
				}
				return fmt.Sprintf(`{"threadId":"a","runId":%q,"messages":[],"resume":[{"interruptId":%q,"status":"resolved","payload":%s}]}`, runID, event.Outcome.Interrupts[0].ID, payload)
			}
			count := func(want int64) {
				t.Helper()
				var got int64
				if err := store.db.Model(&followUpTask{}).Count(&got).Error; err != nil || got != want {
					t.Fatalf("tasks=%d want=%d err=%v", got, want, err)
				}
			}
			choice := run("a", "choose")
			if !strings.Contains(choice, "如何跟进") || !strings.Contains(choice, `"const":"催促物流"`) {
				t.Fatal(choice)
			}
			post(resume(choice, "bad", `"不存在的选项"`), 400)
			confirm := post(resume(choice, "select", `"催促物流"`), 200)
			if !strings.Contains(confirm, "机械键盘") || !strings.Contains(confirm, "催促物流") {
				t.Fatal(confirm)
			}
			count(0)
			h = connect()
			reload := requestThread(t, h, "GET", threadBase+"/a", "", 200)
			post(resume(reload, "forged", `{"approved":true,"taskId":9}`), 400)
			count(0)
			body := resume(reload, "approve", "true")
			result := post(body, 200)
			if !strings.Contains(result, `"type":"success"`) || post(body, 200) != result {
				t.Fatal(result)
			}
			count(1)
			if duplicate := run("a", "again"); !strings.Contains(duplicate, `"type":"success"`) {
				t.Fatal(duplicate)
			}
			count(1)
			if list := run("a", "list"); !strings.Contains(list, "催促物流") {
				t.Fatal(list)
			}
			if other := run("b", "other"); !strings.Contains(other, `"type":"success"`) || strings.Contains(other, "催促物流") {
				t.Fatal(other)
			}
			removePrompt := run("a", "delete")
			if !strings.Contains(removePrompt, "#1「催促物流」") {
				t.Fatal(removePrompt)
			}
			post(resume(removePrompt, "deny", "false"), 200)
			count(1)
			post(resume(run("a", "retry"), "yes", "true"), 200)
			count(0)
			if calls.Load() != int32(len(steps)) {
				t.Fatal(calls.Load())
			}
		})
	}
}
