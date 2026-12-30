package httpapi_test

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"strings"
	"testing"
	"time"

	"github.com/redis/go-redis/v9"
	"github.com/xu756/einoai"
	"github.com/xu756/einoai/httpapi"
)

// The first OS process and all of its Go objects must be gone before the
// second request. No channel, global agent registry or goroutine can help.
func TestRedisProcessRestart(t *testing.T) {
	addr := os.Getenv("EINOAI_TEST_REDIS_ADDR")
	if addr == "" {
		t.Skip("set EINOAI_TEST_REDIS_ADDR to an isolated test Redis")
	}
	sid := os.Getenv("EINOAI_CHILD_THREAD")
	if sid != "" {
		server := handler(t, addr, httpapi.Config{Agent: &agent{pause: true}})
		w := send(server, "POST", "/agent", strings.Replace(request, "demo", sid, 1))
		if interruptID(t, w) == "" {
			t.Fatal(w.Body)
		}
		return
	}
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
	defer cancel()
	sid = fmt.Sprintf("process-%d", time.Now().UnixNano())
	db := redis.NewClient(&redis.Options{Addr: addr})
	defer db.Close()
	svc := einoai.NewService(db)
	defer svc.DeleteSession(context.Background(), sid)
	child := exec.CommandContext(ctx, os.Args[0], "-test.run=^TestRedisProcessRestart$")
	child.Env = append(os.Environ(), "EINOAI_CHILD_THREAD="+sid)
	if out, err := child.CombinedOutput(); err != nil {
		t.Fatalf("%s %v", out, err)
	}
	a := &agent{}
	server := httpapi.New(svc, httpapi.Config{Agent: a})
	reload := send(server, "POST", "/agent", "", "X-Session-ID", sid)
	id := interruptID(t, reload)
	w := send(server, "POST", "/agent", strings.Replace(reply("two", id, "true"), "demo", sid, 1))
	if w.Code != 200 || !strings.Contains(w.Body.String(), "reply true") || a.starts.Load() != 0 || a.resumes.Load() != 1 {
		t.Fatalf("not restored: %d %s", w.Code, w.Body)
	}
}
