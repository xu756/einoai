package main

import (
	"context"
	"fmt"
	"log"
	"net/http"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/cloudwego/eino-ext/components/model/agenticopenai"
	openaimodel "github.com/cloudwego/eino-ext/components/model/openai"
	"github.com/cloudwego/eino/adk"
	"github.com/cloudwego/eino/components/model"
	"github.com/cloudwego/eino/compose"
	"github.com/cloudwego/eino/schema"
	"github.com/joho/godotenv"
	"github.com/redis/go-redis/v9"
	"github.com/redis/go-redis/v9/maintnotifications"
	"github.com/xu756/einoai"
	"github.com/xu756/einoai/agui"
	"github.com/xu756/einoai/httpapi"
)

func main() {
	_ = godotenv.Load()
	history, err := openHistory(envOr("SQLITE_PATH", "threads.db"))
	if err != nil {
		log.Fatal(err)
	}
	defer history.Close()
	cfg, err := serverConfig(context.Background(), history)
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
	opts := []einoai.ServiceOption{
		einoai.WithRedisTTL(envDuration("REDIS_TTL", einoai.DefaultRedisTTL)),
		einoai.WithInterruptTTL(envDuration("INTERRUPT_TTL", einoai.DefaultInterruptTTL)),
		einoai.WithRunTimeout(envDuration("RUN_TIMEOUT", einoai.DefaultRunTimeout)),
	}
	if name := os.Getenv("TITLE_MODEL_NAME"); name != "" {
		titleModel, err := openaimodel.NewChatModel(context.Background(), &openaimodel.ChatModelConfig{
			Model:   name,
			APIKey:  envOr("TITLE_API_KEY", os.Getenv("OPENAI_API_KEY")),
			BaseURL: envOr("TITLE_BASE_URL", os.Getenv("OPENAI_BASE_URL")),
		})
		if err != nil {
			log.Print("title model unavailable, using first message")
		} else {
			opts = append(opts,
				einoai.WithTitleGenerator(einoai.NewLLMTitleGenerator(titleModel)),
				einoai.WithTitleTimeout(envDuration("TITLE_TIMEOUT", einoai.DefaultTitleTimeout)),
			)
		}
	}
	svc := einoai.NewService(rdb, opts...)
	cfg = withHistory(svc, history, cfg)
	server := &http.Server{
		Addr:              envOr("HTTP_ADDR", "127.0.0.1:8080"),
		Handler:           newRouter(svc, cfg),
		ReadHeaderTimeout: 10 * time.Second,
	}
	log.Printf("listening on %s", server.Addr)
	log.Fatal(server.ListenAndServe())
}

func serverConfig(ctx context.Context, history *historyStore) (httpapi.Config, error) {
	var cfg httpapi.Config
	modelName := os.Getenv("MODEL_NAME")
	key, base := os.Getenv("OPENAI_API_KEY"), os.Getenv("OPENAI_BASE_URL")
	confirmEnabled := envOr("ENABLE_CONFIRM_TOOL", "true") == "true"
	cfg.Visibility = agui.Visibility{Tool: func(name string) bool {
		return name == "get_server_metrics" || name == "get_weather" || name == "lookup_order" || name == "list_tasks" || name == "ask_user" || (confirmEnabled && name == "confirm_action")
	}}
	switch protocol := envOr("OPENAI_PROTOCOL", "chat"); protocol {
	case "chat":
		model, err := openaimodel.NewChatModel(ctx, &openaimodel.ChatModelConfig{APIKey: key, BaseURL: base, Model: modelName})
		if err != nil {
			return cfg, err
		}
		cfg.Agent, err = demoAgent[*schema.Message](ctx, model, history, confirmEnabled)
		return cfg, err
	case "responses":
		store := false
		model, err := agenticopenai.NewResponsesModel(ctx, &agenticopenai.ResponsesConfig{APIKey: key, BaseURL: base, Model: modelName, Store: &store})
		if err != nil {
			return cfg, err
		}
		cfg.AgenticAgent, err = demoAgent[*schema.AgenticMessage](ctx, model, history, confirmEnabled)
		return cfg, err
	default:
		return cfg, fmt.Errorf("unsupported OPENAI_PROTOCOL %q (use chat or responses)", protocol)
	}
}

func demoAgent[M adk.MessageType](ctx context.Context, llm model.BaseModel[M], history *historyStore, confirm bool) (*adk.TypedChatModelAgent[M], error) {
	list, err := demoTools[M](history.db, confirm)
	if err != nil {
		return nil, err
	}
	instruction := demoInstruction
	if envOr("ENABLE_OPENUI", "true") == "true" {
		render, err := einoai.OpenUITool[M]()
		if err != nil {
			return nil, err
		}
		list = append(list, render)
		// Chat's default input formatter treats braces in the generated
		// syntax guide as session placeholders. Responses uses literal text.
		prompt := openUIPrompt
		var zero M
		if _, chat := any(zero).(*schema.Message); chat {
			prompt = strings.NewReplacer("{", "{{", "}", "}}").Replace(prompt)
		}
		instruction += visualInstruction + prompt
	}
	return adk.NewTypedChatModelAgent(ctx, &adk.TypedChatModelAgentConfig[M]{
		Name:        "assistant",
		Model:       llm,
		Instruction: instruction,
		ToolsConfig: adk.ToolsConfig{ToolsNodeConfig: compose.ToolsNodeConfig{Tools: list}},
		Handlers:    []adk.TypedChatModelAgentMiddleware[M]{&agui.FrontendTools[M]{Names: browserTools}},
	})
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
