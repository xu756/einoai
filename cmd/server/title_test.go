package main

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/alicebob/miniredis/v2"
	"github.com/xu756/einoai"
)

type titleFunc func(context.Context, string) (string, error)

func (f titleFunc) Generate(ctx context.Context, msg string) (string, error) { return f(ctx, msg) }

const titleInput = `{"threadId":"t","runId":"r","messages":[{"id":"s","role":"system","content":"private"},{"id":"q","role":"user","content":"帮我查询一下最近三个月的销售数据，并按照月份统计"}]}`

func TestLateTitle(t *testing.T) {
	for _, mode := range []string{"auto", "manual", "error", "timeout", "empty"} {
		t.Run(mode, func(t *testing.T) {
			var calls atomic.Int32
			release := make(chan struct{})
			started := make(chan context.Context, 2)
			gen := titleFunc(func(ctx context.Context, message string) (string, error) {
				calls.Add(1)
				if message != "帮我查询一下最近三个月的销售数据，并按照月份统计" {
					t.Error(message)
				}
				started <- ctx
				if mode == "timeout" {
					<-ctx.Done()
					return "超时", nil
				}
				select {
				case <-release:
				case <-ctx.Done():
					return "", ctx.Err()
				}
				if mode == "error" {
					return "", errors.New("offline")
				}
				if mode == "empty" {
					return "  ", nil
				}
				return " “近三个月销售统计” ", nil
			})
			timeout := 5 * time.Second
			if mode == "timeout" {
				timeout = 50 * time.Millisecond
			}
			h, _ := sampleRouter(t, miniredis.RunT(t), ":memory:", einoai.WithTitleGenerator(gen), einoai.WithTitleTimeout(timeout))
			post := func(body string) string { return requestThread(t, h, "POST", "/api/agent/run", body, 200) }
			stream := post(titleInput)
			if !strings.Contains(stream, "RUN_FINISHED") || strings.Contains(stream, einoai.ThreadTitleUpdated) {
				t.Fatal(stream)
			}
			var ctx context.Context
			select {
			case ctx = <-started:
			case <-time.After(time.Second):
				t.Fatal("no title task")
			}
			if mode != "timeout" && ctx.Err() != nil {
				t.Fatal("agent waited for title")
			}
			get := func(path string) string { return requestThread(t, h, "GET", path, "", 200) }
			path := threadBase + "/t"
			fallback := einoai.FallbackTitle("帮我查询一下最近三个月的销售数据，并按照月份统计")
			expected, source := fallback, "fallback"
			if got := get(path); !strings.Contains(got, fallback) || !strings.Contains(got, `"titleSource":"fallback"`) {
				t.Fatal(got)
			}
			if mode == "manual" {
				requestThread(t, h, "PATCH", path, `{"title":"  我的销售报表  "}`, 200)
				expected, source = "我的销售报表", "manual"
			} else if mode == "auto" {
				expected, source = "近三个月销售统计", "auto"
			}
			if replay := post(titleInput); replay != stream {
				t.Fatal(replay)
			}
			post(`{"threadId":"t","runId":"r2","messages":[{"id":"next","role":"user","content":"后续问题"}]}`)
			close(release)
			select {
			case <-ctx.Done():
			case <-time.After(time.Second):
				t.Fatal("title task did not finish")
			}
			for _, got := range []string{get(path), get(threadBase)} {
				if !strings.Contains(got, `"title":"`+expected+`"`) || !strings.Contains(got, `"titleSource":"`+source+`"`) {
					t.Fatal(got)
				}
			}
			if calls.Load() != 1 {
				t.Fatal(calls.Load())
			}
		})
	}
}

func TestTitleWhileStreaming(t *testing.T) {
	var calls atomic.Int32
	release := make(chan struct{})
	gen := titleFunc(func(ctx context.Context, msg string) (string, error) {
		calls.Add(1)
		select {
		case <-release:
			return "实时标题", nil
		case <-ctx.Done():
			return "", ctx.Err()
		}
	})
	h, _ := sampleRouter(t, miniredis.RunT(t), ":memory:", einoai.WithTitleGenerator(gen))
	server := httptest.NewServer(h)
	defer server.Close()
	client := server.Client()
	client.Timeout = 5 * time.Second
	res, err := client.Post(server.URL+"/api/agent/run", "application/json", strings.NewReader(`{"threadId":"live","runId":"r","messages":[{"id":"u","role":"user","content":"wait"}]}`))
	if err != nil {
		t.Fatal(err)
	}
	defer res.Body.Close()
	reader := bufio.NewReader(res.Body)
	for {
		line, err := reader.ReadString('\n')
		if err != nil {
			t.Fatal(err)
		}
		if strings.Contains(line, "partial") {
			break
		}
	}
	res.Body.Close()
	close(release)
	res, err = client.Get(server.URL + threadBase + "/live")
	if err != nil {
		t.Fatal(err)
	}
	defer res.Body.Close()
	reader = bufio.NewReader(res.Body)
	for {
		line, err := reader.ReadString('\n')
		if err != nil {
			t.Fatal(err)
		}
		if strings.Contains(line, einoai.ThreadTitleUpdated) {
			var ev struct {
				Type  string
				Value struct{ ThreadID, Title string }
			}
			if json.Unmarshal([]byte(strings.TrimPrefix(line, "data: ")), &ev) != nil || ev.Type != "CUSTOM" || ev.Value.ThreadID != "live" || ev.Value.Title != "实时标题" {
				t.Fatal(line)
			}
			break
		}
	}
	requestThread(t, h, "POST", threadBase+"/live/cancel", "", 202)
	if calls.Load() != 1 {
		t.Fatal(calls.Load())
	}
}

func TestRenameAndRecreate(t *testing.T) {
	h, store := sampleRouter(t, miniredis.RunT(t), ":memory:")
	path := threadBase + "/t"
	patch := func(body string, code int) { requestThread(t, h, "PATCH", path, body, code) }
	patch(`{"title":"未创建"}`, 404)
	requestThread(t, h, "POST", "/api/agent/run", titleInput, 200)
	for _, body := range []string{`{"title":"  "}`, `{"title":"a\nb"}`, `{"title":"a","titleSource":"auto"}`, `{"title":"` + strings.Repeat("中", 101) + `"}`} {
		patch(body, 400)
	}
	var row threadRow
	if err := store.db.First(&row, "id = ?", "t").Error; err != nil || len([]rune(row.Title)) != 20 || row.TitleJobID == "" {
		t.Fatal(err, row)
	}
	requestThread(t, h, "DELETE", path, "", 202)
	requestThread(t, h, "POST", "/api/agent/run", titleInput, 200)
	if changed, err := store.saveAutoTitle(t.Context(), "t", row.TitleJobID, "stale"); err != nil || changed {
		t.Fatal(err, changed)
	}
}
