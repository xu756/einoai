package main

import (
	"net/http"

	"github.com/gin-gonic/gin"
	"github.com/xu756/einoai"
	"github.com/xu756/einoai/httpapi"
)

func newRouter(svc einoai.ResumableService, cfg httpapi.Config) *gin.Engine {
	router := gin.New()
	router.Use(gin.Logger(), gin.Recovery())
	router.GET("/ping", func(c *gin.Context) {
		c.JSON(http.StatusOK, gin.H{"message": "pong"})
	})

	// Existing apps can pass their authenticated route group here.
	mountEino(router.Group("/api"), svc, cfg)
	return router
}

// mountEino shares one service and one HTTP handler for the AG-UI endpoint and cleanup.
// WrapH preserves the full request path, body, headers and SSE flushing.
func mountEino(api *gin.RouterGroup, svc einoai.ResumableService, cfg httpapi.Config) {
	cfg.Prefix = api.BasePath()
	handle := gin.WrapH(httpapi.New(svc, cfg))

	// Register only the Eino routes so other business endpoints can coexist.
	api.POST("/agent/run", handle)
	api.GET("/agent/threads", handle)
	api.GET("/agent/threads/:threadId", handle)
	if cfg.UpdateThread != nil {
		api.PATCH("/agent/threads/:threadId", handle)
	}
	api.POST("/agent/threads/:threadId/cancel", handle)
	api.DELETE("/agent/threads/:threadId", handle)
}
