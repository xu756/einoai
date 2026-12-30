package main

import (
	"context"
	"slices"
	"strings"
	"unicode/utf8"

	"github.com/cloudwego/eino/components/tool"
	"github.com/cloudwego/eino/components/tool/utils"
	"github.com/cloudwego/eino/compose"
	"github.com/xu756/einoai/agui"
)

type questionOption struct {
	Label       string `json:"label"`
	Description string `json:"description"`
}
type question struct {
	Question   string           `json:"question"`
	Options    []questionOption `json:"options" jsonschema_description:"2 到 4 个互不重复的选项，每项包含简短标题和说明"`
	AllowOther bool             `json:"allowOther" jsonschema_description:"是否允许自填答案"`
}

// This tool only collects a preference. It never authorizes a write.
func askUserTool() (tool.BaseTool, error) {
	return utils.InferTool("ask_user", "请用户单选一个方案。只收集意向，不执行任何操作。", func(ctx context.Context, q *question) (map[string]string, error) {
		labels := make([]string, 0, len(q.Options))
		for _, o := range q.Options {
			label := strings.TrimSpace(o.Label)
			if label == "" || slices.Contains(labels, label) || utf8.RuneCountInString(label) > 100 {
				return map[string]string{"error": "选项标题必须简短、非空且不重复"}, nil
			}
			labels = append(labels, label)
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
		}
		return nil, tool.Interrupt(ctx, agui.Prompt{Reason: "choice", Message: q.Question, ToolCallID: compose.GetToolCallID(ctx), ResponseSchema: schema})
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
