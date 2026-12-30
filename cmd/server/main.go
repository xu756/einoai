package main

import (
	"context"
	"fmt"
	"io"
	"log"
	"net/http"
	"os"
	"strconv"
	"time"

	"github.com/cloudwego/eino-ext/components/model/agenticopenai"
	openaimodel "github.com/cloudwego/eino-ext/components/model/openai"
	"github.com/cloudwego/eino/adk"
	"github.com/cloudwego/eino/components/tool"
	"github.com/cloudwego/eino/compose"
	"github.com/cloudwego/eino/schema"
	"github.com/joho/godotenv"
	"github.com/redis/go-redis/v9"
	"github.com/redis/go-redis/v9/maintnotifications"
	"github.com/xu756/einoai"
	"github.com/xu756/einoai/httpapi"
)

func main() {
	_ = godotenv.Load()
	cfg, err := serverConfig(context.Background())
	if err != nil {
		log.Fatal(err)
	}
	rdb := redis.NewClient(&redis.Options{
		Addr:     envOr("REDIS_ADDR", "127.0.0.1:6379"),
		Password: os.Getenv("REDIS_PASSWORD"),
		DB:       envInt("REDIS_DB", 1),
		MaintNotificationsConfig: &maintnotifications.Config{
			Mode: maintnotifications.ModeDisabled,
		},
	})
	defer func() {
		_ = rdb.Close()
	}()
	svc := einoai.NewService(rdb,
		einoai.WithRedisTTL(envDuration("REDIS_TTL", einoai.DefaultRedisTTL)),
		einoai.WithRunTimeout(envDuration("RUN_TIMEOUT", einoai.DefaultRunTimeout)),
	)
	mux := http.NewServeMux()
	mux.HandleFunc("GET /ping", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"message":"pong"}`)
	})
	mux.Handle("/", httpapi.New(svc, cfg))
	server := &http.Server{Addr: envOr("HTTP_ADDR", ":8080"), Handler: mux, ReadHeaderTimeout: 10 * time.Second}
	log.Printf("listening on %s", server.Addr)
	log.Fatal(server.ListenAndServe())
}

func serverConfig(ctx context.Context) (httpapi.Config, error) {
	cfg := httpapi.Config{Prefix: "/api", Model: os.Getenv("MODEL_NAME")}
	key, base := os.Getenv("OPENAI_API_KEY"), os.Getenv("OPENAI_BASE_URL")
	// Native OpenAI calls retain every provider field. A configured ADK
	// confirmation tool must never be bypassed by selecting a different route.
	switch mode := envOr("OPENAI_MODE", "auto"); mode {
	case "auto", "native":
		if os.Getenv("ENABLE_CONFIRM_TOOL") != "true" {
			cfg.UseOpenAI(base, key)
		} else if mode == "native" {
			return cfg, fmt.Errorf("ENABLE_CONFIRM_TOOL requires auto or agent mode")
		}
	case "agent":
	default:
		return cfg, fmt.Errorf("unsupported OPENAI_MODE %q", mode)
	}
	var tools adk.ToolsConfig
	if os.Getenv("ENABLE_CONFIRM_TOOL") == "true" {
		confirm, err := confirmationTool()
		if err != nil {
			return cfg, err
		}
		tools.ToolsNodeConfig = compose.ToolsNodeConfig{Tools: []tool.BaseTool{confirm}}
	}
	switch protocol := envOr("OPENAI_PROTOCOL", "chat"); protocol {
	case "chat":
		model, err := openaimodel.NewChatModel(ctx, &openaimodel.ChatModelConfig{APIKey: key, BaseURL: base, Model: cfg.Model})
		if err != nil {
			return cfg, err
		}
		cfg.Agent, err = adk.NewChatModelAgent(ctx, &adk.ChatModelAgentConfig{Name: "assistant", Model: model, ToolsConfig: tools})
		return cfg, err
	case "responses":
		store := false
		model, err := agenticopenai.NewResponsesModel(ctx, &agenticopenai.ResponsesConfig{APIKey: key, BaseURL: base, Model: cfg.Model, Store: &store})
		if err != nil {
			return cfg, err
		}
		cfg.AgenticAgent, err = adk.NewTypedChatModelAgent(ctx, &adk.TypedChatModelAgentConfig[*schema.AgenticMessage]{Name: "assistant", Model: model, ToolsConfig: tools})
		return cfg, err
	default:
		return cfg, fmt.Errorf("unsupported OPENAI_PROTOCOL %q (use chat or responses)", protocol)
	}
}

func envOr(key string, fallback string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}
	return fallback
}

func envInt(key string, fallback int) int {
	if v := os.Getenv(key); v != "" {
		n, err := strconv.Atoi(v)
		if err == nil {
			return n
		}
	}
	return fallback
}

func envDuration(key string, fallback time.Duration) time.Duration {
	if v := os.Getenv(key); v != "" {
		d, err := time.ParseDuration(v)
		if err == nil {
			return d
		}
	}
	return fallback
}
