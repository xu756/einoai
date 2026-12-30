package httpapi_test

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/alicebob/miniredis/v2"
	"github.com/redis/go-redis/v9"
	"github.com/xu756/einoai"
	"github.com/xu756/einoai/agui"
	"github.com/xu756/einoai/httpapi"
)

func TestBoundariesAndLegacyRoutes(t *testing.T) {
	a := &agent{}
	h := handler(t, miniredis.RunT(t).Addr(), httpapi.Config{Agent: a, MaxBodyBytes: 256, Authorize: func(_ *http.Request, sid string) error {
		if sid != "demo" {
			return errors.New("internal details")
		}
		return nil
	}})
	for _, path := range []string{"/usechat/completions", "/usechat/completions/demo/stream", "/v1/chat/completions", "/v1/responses", "/sessions/demo", "/agent"} {
		for _, m := range []string{"GET", "POST", "DELETE"} {
			if w := send(h, m, path, request); w.Code != 404 && w.Code != 405 {
				t.Error("old route active", m, path, w.Code)
			}
		}
	}
	for _, tc := range []struct {
		body   string
		status int
	}{
		{"", 400}, {strings.Replace(request, "demo", "private", 1), 403}, {request + "{}", 400},
		{`{"threadId":"demo","runId":"a"}`, 400}, {`{"messages":[]}`, 400},
		{request + strings.Repeat(" ", 256), 413}, {strings.Replace(request, "demo", "bad/id", 1), 400},
	} {
		if w := send(h, "POST", "/agent/run", tc.body); w.Code != tc.status || strings.Contains(w.Body.String(), "internal details") {
			t.Fatal(w.Code, w.Body)
		}
	}
	for _, headers := range [][]string{{"Last-Event-ID", "0"}, {"X-Run-ID", "a"}} {
		if w := send(h, "POST", "/agent/run", request, headers...); w.Code != 400 {
			t.Fatal(w.Code)
		}
	}
	if a.starts.Load() != 0 {
		t.Fatal("invalid request ran agent")
	}
}

func TestDatabaseReplay(t *testing.T) {
	cache := miniredis.RunT(t)
	a := &agent{}
	var saved *einoai.RunResult
	results := make(chan *einoai.RunResult, 1)
	loads := 0
	h := handler(t, cache.Addr(), httpapi.Config{Agent: a, Configure: func(_ *http.Request, _ *agui.RunAgentInput, r *einoai.CreateRunRequest) error {
		r.OnCompleted = func(_ context.Context, r *einoai.RunResult) error { results <- r; return nil }
		return nil
	}, LoadLatest: func(context.Context, string) (*einoai.RunResult, error) { loads++; return saved, nil }})
	if w := post(h, request); w.Code != 200 {
		t.Fatal(w.Body)
	}
	original := post(h, "").Body.String()
	if !strings.Contains(original, "received hello") || !strings.Contains(original, `"progress":50`) || strings.Contains(original, "private") {
		t.Fatal(original)
	}
	if got := post(h, "").Body.String(); got != original || loads != 0 {
		t.Fatal(got)
	}
	select {
	case result := <-results:
		data, err := json.Marshal(result)
		if err != nil || json.Unmarshal(data, &saved) != nil {
			t.Fatal("cannot save history")
		}
	case <-time.After(time.Second):
		t.Fatal("missing history")
	}
	cache.FlushAll()
	if w := send(h, "GET", "/agent/threads/demo", "", "Last-Event-ID", "1"); w.Code != 200 || w.Body.String() != original {
		t.Fatal(w.Code)
	}
	if got := post(h, "").Body.String(); got != original || loads != 2 || a.starts.Load() != 1 {
		t.Fatal(got, original)
	}
}

func TestStopDeleteAndInterruptTTL(t *testing.T) {
	cache := miniredis.RunT(t)
	db := redis.NewClient(&redis.Options{Addr: cache.Addr()})
	defer db.Close()
	ctx := t.Context()
	svc := einoai.NewService(db, einoai.WithInterruptTTL(2*time.Hour), einoai.WithRedisTTL(time.Minute))
	for _, action := range []string{"stop", "delete", "expire"} {
		called := false
		check := func(ctx context.Context, sid string) error {
			called = true
			if sid != "demo" || len(cache.Keys()) != 0 {
				return errors.New("cleanup ran before Redis removal")
			}
			return nil
		}
		h := httpapi.New(svc, httpapi.Config{Agent: &agent{pause: true}, AfterDelete: check, AfterStop: func(ctx context.Context, sid, run string) error { return check(ctx, sid) }})
		id := interruptID(t, post(h, request))
		cache.FastForward(time.Hour)
		if r, err := svc.GetRun(ctx, "demo"); err != nil || r == nil || r.Interrupt == nil {
			t.Fatal("expired during human wait", r, err)
		}
		switch action {
		case "stop":
			if w := send(h, "POST", "/agent/threads/demo/cancel", "", "X-Run-ID", "stale"); w.Code != 404 {
				t.Fatal(w.Code)
			}
			if w := send(h, "POST", "/agent/threads/demo/cancel", "", "X-Run-ID", "one"); w.Code != 202 || !called {
				t.Fatal(w.Code, w.Body)
			}
		case "delete":
			if w := send(h, "DELETE", "/agent/threads/demo", ""); w.Code != 202 || !called {
				t.Fatal(w.Code, w.Body)
			}
		case "expire":
			cache.FastForward(2 * time.Hour)
		}
		if len(cache.Keys()) != 0 || post(h, "").Code != 404 || post(h, reply("next", id, "true")).Code != 409 {
			t.Fatal("stale checkpoint", cache.Keys())
		}
	}
}

func TestDatabaseReplayAfterInterrupt(t *testing.T) {
	cache := miniredis.RunT(t)
	results := make(chan *einoai.RunResult, 1)
	var saved *einoai.RunResult
	a := &agent{pause: true}
	h := handler(t, cache.Addr(), httpapi.Config{
		Agent: a,
		Configure: func(_ *http.Request, _ *agui.RunAgentInput, req *einoai.CreateRunRequest) error {
			req.OnCompleted = func(_ context.Context, r *einoai.RunResult) error { results <- r; return nil }
			return nil
		},
		LoadLatest: func(context.Context, string) (*einoai.RunResult, error) { return saved, nil },
	})
	id := interruptID(t, post(h, request))
	if w := post(h, reply("two", id, "true")); w.Code != 200 {
		t.Fatal(w.Body)
	}
	select {
	case saved = <-results:
	case <-time.After(2 * time.Second):
		t.Fatal("missing completion")
	}
	cache.FlushAll()
	w := post(h, "")
	body := w.Body.String()
	if w.Code != 200 || strings.Count(body, `"role":"assistant"`) != 2 ||
		!strings.Contains(body, "received hello") || !strings.Contains(body, "reply true") || strings.Contains(body, "Continue?") ||
		strings.Count(body, `"role":"activity"`) != 1 || a.starts.Load() != 1 || a.resumes.Load() != 1 {
		t.Fatal(w.Code, body)
	}
}

func TestMissingCheckpointIsNotRestarted(t *testing.T) {
	cache := miniredis.RunT(t)
	db := redis.NewClient(&redis.Options{Addr: cache.Addr()})
	defer db.Close()
	ctx := t.Context()
	a := &agent{pause: true}
	svc := einoai.NewService(db)
	h := httpapi.New(svc, httpapi.Config{Agent: a})
	id := interruptID(t, post(h, request))
	run, err := svc.GetRun(ctx, "demo")
	if err != nil || run == nil {
		t.Fatal(err, run)
	}
	for _, key := range cache.Keys() {
		if strings.HasSuffix(key, ":meta") {
			if n, err := db.HDel(ctx, key, "cp:"+run.RunID).Result(); err != nil || n != 1 {
				t.Fatal(n, err)
			}
		}
	}
	if w := post(h, reply("two", id, "true")); w.Code != 409 || a.starts.Load() != 1 || a.resumes.Load() != 0 {
		t.Fatal(w.Code, w.Body)
	}
	if interruptID(t, post(h, "")) != id {
		t.Fatal("failed claim consumed the pause")
	}
}
