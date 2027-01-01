package einoai

import (
	"context"
	"strings"

	"github.com/cloudwego/eino/adk"
	"github.com/cloudwego/eino/components/tool"
	"github.com/cloudwego/eino/components/tool/utils"
)

// OpenUIContent is the application payload of an AG-UI "openui" activity.
// Source is OpenUI Lang, not HTML. Only the client interprets the program.
type OpenUIContent struct {
	Source   string `json:"source" jsonschema_description:"Complete OpenUI Lang program using only the supplied component library. No Markdown fences."`
	Fallback string `json:"fallback" jsonschema_description:"Short plain-text equivalent of this card."`
}

// Snapshot starts a card. Use a unique, stable ID for each card in a thread.
func (c OpenUIContent) Snapshot(id string) UIEvent {
	return UIEvent{"type": "ACTIVITY_SNAPSHOT", "messageId": id, "activityType": "openui", "content": c}
}

// Delta replaces the accumulated source and fallback for an existing card.
// Callers with streamed model output can send the new cumulative program.
func (c OpenUIContent) Delta(id string) UIEvent {
	return UIEvent{"type": "ACTIVITY_DELTA", "messageId": id, "activityType": "openui", "patch": []map[string]any{
		{"op": "add", "path": "/source", "value": c.Source},
		{"op": "add", "path": "/fallback", "value": c.Fallback},
	}}
}

// OpenUITool registers an optional presentation-only tool. Include the
// component library's generated prompt in the agent instructions. Leave
// render_ui out of the public tool trace to avoid displaying its source twice.
func OpenUITool[M adk.MessageType]() (tool.BaseTool, error) {
	return utils.InferTool("render_ui", "用已核实的数据生成 OpenUI 卡片。仅展示信息或收集查询条件，不能授权、执行操作或代替业务工具。", func(ctx context.Context, in *OpenUIContent) (string, error) {
		in.Source = strings.TrimSpace(in.Source)
		in.Fallback = strings.TrimSpace(in.Fallback)
		if in.Source == "" || len(in.Source) > 65536 || in.Fallback == "" || len(in.Fallback) > 2048 {
			return "未发送卡片，请改用简短的纯文本回答。", nil
		}
		// Some providers reuse tool call IDs across turns. The generated
		// activity ID is stored with the event and survives replay.
		card := in.Snapshot("openui_" + newRunID())
		err := adk.TypedSendEvent(ctx, &adk.TypedAgentEvent[M]{
			Output: &adk.TypedAgentOutput[M]{CustomizedOutput: card},
		})
		if err != nil {
			return "", err
		}
		return "卡片已发送。用一句话总结，不重复输出卡片或源代码。", nil
	})
}
