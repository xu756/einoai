package main

import (
	"context"

	"github.com/cloudwego/eino/components/tool"
	"github.com/cloudwego/eino/components/tool/utils"
	"github.com/xu756/einoai/agui"
)

type confirmation struct {
	Question string `json:"question" jsonschema_description:"Question to ask the user before continuing"`
}

// This optional example demonstrates a real ADK interrupt without performing
// any external side effects. Only an explicit boolean answer completes it.
func confirmationTool() (tool.BaseTool, error) {
	return utils.InferTool("confirm", "Ask the user for a yes/no decision", func(ctx context.Context, input *confirmation) (bool, error) {
		target, ok, approved := tool.GetResumeContext[bool](ctx)
		if !target || !ok {
			return false, tool.Interrupt(ctx, agui.Prompt{Reason: "approval", Message: input.Question, ResponseSchema: map[string]any{"type": "boolean"}})
		}
		return approved, nil
	})
}
