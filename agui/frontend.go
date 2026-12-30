package agui

import (
	"context"
	"encoding/json"
	"errors"
	"slices"

	"github.com/cloudwego/eino/adk"
	"github.com/cloudwego/eino/schema"
)

const frontendToolsKey = "agui.frontend_tools"

// FrontendTools reserves Names for client-only functions. Filter input.Tools to
// the same allowlist before Options. Never reserve the name of a Go tool.
type FrontendTools[M adk.MessageType] struct {
	adk.TypedBaseChatModelAgentMiddleware[M]
	Names []string
}

func (h *FrontendTools[M]) BeforeModelRewriteState(ctx context.Context, s *adk.TypedChatModelAgentState[M], _ *adk.TypedModelContext[M]) (context.Context, *adk.TypedChatModelAgentState[M], error) {
	// ADK binds the local tool node after run options. Merge the declarations
	// here, replacing client definitions inherited from a previous model step.
	s.ToolInfos = slices.DeleteFunc(slices.Clone(s.ToolInfos), func(t *schema.ToolInfo) bool { return slices.Contains(h.Names, t.Name) })
	raw, _ := adk.GetSessionValue(ctx, frontendToolsKey)
	if data, ok := raw.(string); ok {
		var in RunAgentInput
		if err := json.Unmarshal([]byte(data), &in.Tools); err != nil {
			return ctx, s, err
		}
		infos, err := in.frontendInfos()
		if err != nil {
			return ctx, s, err
		}
		for _, info := range infos {
			if slices.Contains(h.Names, info.Name) {
				s.ToolInfos = append(s.ToolInfos, info)
			}
		}
	}
	return ctx, s, nil
}

func (h *FrontendTools[M]) AfterModelRewriteState(ctx context.Context, s *adk.TypedChatModelAgentState[M], _ *adk.TypedModelContext[M]) (context.Context, *adk.TypedChatModelAgentState[M], error) {
	last := len(s.Messages) - 1
	if last < 0 {
		return ctx, s, nil
	}
	var names []string
	var end M
	switch m := any(s.Messages[last]).(type) {
	case *schema.Message:
		for _, call := range m.ToolCalls {
			names = append(names, call.Function.Name)
		}
		end = any(schema.AssistantMessage("", nil)).(M)
	case *schema.AgenticMessage:
		for _, block := range m.ContentBlocks {
			if call := block.FunctionToolCall; call != nil {
				names = append(names, call.Name)
			}
		}
		end = any(&schema.AgenticMessage{Role: schema.AgenticRoleTypeAssistant}).(M)
	}
	browser := 0
	for _, name := range names {
		if slices.Contains(h.Names, name) {
			if !slices.ContainsFunc(s.ToolInfos, func(t *schema.ToolInfo) bool { return t.Name == name }) {
				return ctx, s, errors.New("client tool was not declared")
			}
			browser++
		}
	}
	if browser > 0 {
		if browser != len(names) {
			return ctx, s, errors.New("cannot dispatch browser and server tools in the same step")
		}
		// ADK already emitted the original assistant message. End only the graph's
		// local dispatch step, leaving the emitted calls intact for RUN_FINISHED.
		s.Messages[last] = end
	}
	return ctx, s, nil
}
