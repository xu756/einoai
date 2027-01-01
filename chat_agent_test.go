package einoai_test

import (
	"strings"
	"testing"

	"github.com/cloudwego/eino/adk"
	"github.com/cloudwego/eino/components/model"
	"github.com/cloudwego/eino/components/tool"
	"github.com/xu756/einoai"
)

func TestNewChatModelAgentBuiltins(t *testing.T) {
	ctx := t.Context()
	cfg := &adk.ChatModelAgentConfig{Name: "orders", Instruction: "Order {ID}", Model: struct{ model.BaseChatModel }{}}
	tools := make([]tool.BaseTool, 0, 4)
	cfg.ToolsConfig.Tools = tools
	for range 2 {
		if _, err := einoai.NewChatModelAgent(ctx, cfg); err != nil {
			t.Fatal(err)
		}
		if cfg.Instruction != "Order {ID}" || len(cfg.ToolsConfig.Tools) != 0 || tools[:1][0] != nil {
			t.Fatal("agent constructor modified shared config")
		}
	}
	ask, err := einoai.AskUserTool()
	if err != nil {
		t.Fatal(err)
	}
	cfg.ToolsConfig.Tools = []tool.BaseTool{ask}
	if _, err := einoai.NewChatModelAgent(ctx, cfg); err == nil || !strings.Contains(err.Error(), "ask_user") {
		t.Fatalf("expected a duplicate tool diagnostic, got %v", err)
	}
	if _, err := einoai.NewChatModelAgent(ctx, cfg, einoai.WithoutAskUser(), einoai.WithoutConfirmAction(), einoai.WithoutOpenUI()); err != nil {
		t.Fatal(err)
	}
}
