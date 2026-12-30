package main

import (
	"context"
	"github.com/cloudwego/eino/components/tool"
	"github.com/cloudwego/eino/components/tool/utils"
)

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
