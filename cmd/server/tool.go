package main

import (
	"context"
	"strings"

	"github.com/cloudwego/eino/components/tool"
	"github.com/cloudwego/eino/components/tool/utils"
	"github.com/cloudwego/eino/compose"
	"github.com/xu756/einoai/agui"
)

type confirmation struct {
	Action string `json:"action" jsonschema_description:"Action to approve"`
	Target string `json:"target,omitempty"`
	Reason string `json:"reason,omitempty"`
}
type decision struct {
	Approved bool `json:"approved"`
}

// This is a server-side tool gated by a real Eino checkpoint. No external
// action is performed. Only an explicit boolean resume payload answers it.
func confirmationTool() (tool.BaseTool, error) {
	return utils.InferTool("confirm_action", "Request explicit approval before performing an action", func(ctx context.Context, input *confirmation) (*decision, error) {
		target, ok, approved := tool.GetResumeContext[bool](ctx)
		if !target || !ok {
			return nil, tool.Interrupt(ctx, agui.Prompt{
				Reason: "approval", Message: strings.TrimSpace(input.Action + " " + input.Target),
				ToolCallID: compose.GetToolCallID(ctx), ResponseSchema: map[string]any{"type": "boolean"},
			})
		}
		return &decision{Approved: approved}, nil
	})
}

type weatherQuery struct {
	City string `json:"city"`
}
type weatherReport struct {
	City        string `json:"city"`
	Temperature int    `json:"temperature"`
	Condition   string `json:"condition"`
	Humidity    int    `json:"humidity"`
	Wind        string `json:"wind"`
}

// A deterministic fixture for the playground's toolRenderers.get_weather.
func weatherTool() (tool.BaseTool, error) {
	return utils.InferTool("get_weather", "Return simulated weather for the selected city (demo only)", func(_ context.Context, q *weatherQuery) (*weatherReport, error) {
		return &weatherReport{City: q.City, Temperature: 23, Condition: "晴（示例）", Humidity: 52, Wind: "东风 2 级"}, nil
	})
}
