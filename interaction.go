package einoai

import (
	"context"
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"unicode/utf8"

	"github.com/cloudwego/eino/components/tool"
	"github.com/cloudwego/eino/components/tool/utils"
	"github.com/cloudwego/eino/compose"
	"github.com/cloudwego/eino/schema"
)

// InteractionPrompt is optional user-facing interrupt info. Keep private data in
// adk.StatefulInterrupt's state argument, never in the prompt.
type InteractionPrompt struct {
	Reason         string         `json:"reason"`
	Message        string         `json:"message"`
	ResponseSchema map[string]any `json:"responseSchema,omitempty"`
	ToolCallID     string         `json:"toolCallId,omitempty"`
}

func init() { schema.RegisterName[InteractionPrompt]("einoai.agui.Prompt") }

// Arbitrarily nested JSON Schemas can contain values not registered in gob.
func (p InteractionPrompt) GobEncode() ([]byte, error)  { return json.Marshal(p) }
func (p *InteractionPrompt) GobDecode(raw []byte) error { return json.Unmarshal(raw, p) }

type questionOption struct {
	Label       string `json:"label"`
	Description string `json:"description"`
}
type question struct {
	Question   string           `json:"question"`
	Options    []questionOption `json:"options" jsonschema_description:"2 到 4 个互不重复的选项，每项包含简短标题和说明"`
	AllowOther bool             `json:"allowOther" jsonschema_description:"是否允许自填答案"`
}

// AskUserTool builds the ask_user single-choice tool. It only collects a preference.
func AskUserTool() (tool.BaseTool, error) {
	return utils.InferTool("ask_user", "请用户单选一个方案。只收集意向，不执行任何操作。", func(ctx context.Context, q *question) (map[string]string, error) {
		labels := make([]string, 0, len(q.Options))
		var choices []map[string]any
		for _, o := range q.Options {
			label := strings.TrimSpace(o.Label)
			if label == "" || slices.Contains(labels, label) || utf8.RuneCountInString(label) > 100 {
				return map[string]string{"error": "选项标题必须简短、非空且不重复"}, nil
			}
			labels = append(labels, label)
			choices = append(choices, map[string]any{"const": label, "description": o.Description})
		}
		if strings.TrimSpace(q.Question) == "" || len(labels) < 2 || len(labels) > 4 {
			return map[string]string{"error": "请提供问题和 2 至 4 个选项"}, nil
		}
		target, ok, answer := tool.GetResumeContext[string](ctx)
		answer = strings.TrimSpace(answer)
		if target && ok && answer != "" && utf8.RuneCountInString(answer) <= 100 && (q.AllowOther || slices.Contains(labels, answer)) {
			return map[string]string{"answer": answer}, nil
		}
		schema := map[string]any{"type": "string", "minLength": 1, "maxLength": 100}
		if !q.AllowOther {
			schema["enum"] = labels
		} else {
			choices = append(choices, map[string]any{"type": "string"})
		}
		// Keep the complete UI contract in the interrupt, even for private tool calls.
		schema["anyOf"] = choices
		return nil, tool.Interrupt(ctx, InteractionPrompt{Reason: "choice", Message: q.Question, ToolCallID: compose.GetToolCallID(ctx), ResponseSchema: schema})
	})
}

type actionRequest struct {
	Action string `json:"action" jsonschema_description:"要确认的操作或问题"`
	Target string `json:"target,omitempty" jsonschema_description:"确认对象"`
	Reason string `json:"reason,omitempty" jsonschema_description:"请求确认的原因"`
}

// ConfirmActionTool builds confirm_action. A decision is informational only.
// A tool performing a write must call Confirm itself with its verified target.
func ConfirmActionTool() (tool.BaseTool, error) {
	return utils.InferTool("confirm_action", "向用户征求同意或拒绝，只返回决定，不执行任何业务操作。", func(ctx context.Context, in *actionRequest) (map[string]bool, error) {
		message := strings.TrimSpace(in.Action + " " + in.Target)
		if reason := strings.TrimSpace(in.Reason); reason != "" {
			message += "\n" + reason
		}
		approved, err := Confirm(ctx, message, nil)
		if err != nil {
			return nil, err
		}
		return map[string]bool{"approved": approved}, nil
	})
}

// Confirm suspends the calling Eino tool until the user explicitly answers.
// Only message is public. To bind the approval to a specific operation, pass
// registered checkpoint state and recover it using tool.GetInterruptState on
// re-entry. Propagate the interrupt error unchanged. A refusal returns false.
func Confirm(ctx context.Context, message string, state any) (bool, error) {
	if strings.TrimSpace(message) == "" {
		return false, errors.New("confirmation requires a message")
	}
	if target, ok, approved := tool.GetResumeContext[bool](ctx); target && ok {
		return approved, nil
	}
	prompt := InteractionPrompt{Reason: "approval", Message: message, ToolCallID: compose.GetToolCallID(ctx), ResponseSchema: map[string]any{"type": "boolean"}}
	if state == nil {
		return false, tool.Interrupt(ctx, prompt)
	}
	return false, tool.StatefulInterrupt(ctx, prompt, state)
}
