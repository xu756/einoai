package main

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/alicebob/miniredis/v2"
	"github.com/gin-gonic/gin"
	"github.com/redis/go-redis/v9"
	"github.com/xu756/einoai"
	"github.com/xu756/einoai/httpapi"
)

func TestMountUnderExistingGinGroup(t *testing.T) {
	db := redis.NewClient(&redis.Options{Addr: miniredis.RunT(t).Addr()})
	defer db.Close()
	router := gin.New()
	type userKey struct{}
	api := router.Group("/app/ai", func(c *gin.Context) {
		// In an application, take this ID from verified credentials.
		ctx := context.WithValue(c.Request.Context(), userKey{}, "alice")
		c.Request = c.Request.WithContext(ctx)
		c.Next()
	})
	api.GET("/v1/models", func(c *gin.Context) { c.String(http.StatusOK, "existing route") })
	mountEino(api, einoai.NewService(db), httpapi.Config{
		Authorize: func(r *http.Request, sid string) error {
			if r.Context().Value(userKey{}) != "alice" || sid != "mine" {
				return errors.New("access denied")
			}
			return nil
		},
	})

	for _, tc := range []struct {
		method, path, sid string
		want              int
	}{
		{"GET", "/v1/models", "", 200},
		{"GET", "/usechat/completions/mine/stream", "", 204},
		{"GET", "/usechat/completions/other/stream", "", 403},
		{"GET", "/sessions/mine", "", 200},
		{"POST", "/sessions/other", "", 403},
		{"DELETE", "/sessions/other", "", 403},
		{"DELETE", "/usechat/completions", "other", 403},
		{"DELETE", "/v1/chat/completions", "other", 403},
		{"DELETE", "/v1/responses", "other", 403},
	} {
		req := httptest.NewRequest(tc.method, "/app/ai"+tc.path, nil)
		if tc.sid != "" {
			req.Header.Set("X-Session-ID", tc.sid)
		}
		w := httptest.NewRecorder()
		router.ServeHTTP(w, req)
		if w.Code != tc.want {
			t.Errorf("%s %s: got %d, want %d, body %s", tc.method, tc.path, w.Code, tc.want, w.Body)
		}
	}
}
