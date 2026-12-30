package main

import (
	"context"
	"errors"
	"time"

	"github.com/cloudwego/eino/adk"
	"github.com/cloudwego/eino/components/tool"
	"github.com/cloudwego/eino/components/tool/utils"
	"github.com/cloudwego/eino/compose"
	"github.com/xu756/einoai"
	"gorm.io/gorm"
)

// 浏览器提供声明和实现。服务端仅允许这两个名称，不能覆盖本地工具。
var browserTools = []string{"get_browser_timezone", "get_browser_location"}

const demoInstruction = "根据用户请求调用相应工具，每次只调用一个工具，等待结果后再继续。只有用户明确要求时才请求定位或时区。用户拒绝后不要重试。天气、订单、审批和报告都是演示数据，不执行实际发布。"

type demoOrder struct {
	ID     string `gorm:"primaryKey" json:"id"`
	Item   string `json:"item"`
	Status string `json:"status"`
}

type orderQuery struct {
	ID string `json:"id"`
}

type noArgs struct{}

func emit[M adk.MessageType](ctx context.Context, event einoai.UIEvent) error {
	return adk.TypedSendEvent(ctx, &adk.TypedAgentEvent[M]{Output: &adk.TypedAgentOutput[M]{CustomizedOutput: event}})
}

func demoTools[M adk.MessageType](db *gorm.DB, confirm bool) ([]tool.BaseTool, error) {
	weather, err := weatherTool()
	if err != nil {
		return nil, err
	}
	order, err := utils.InferTool("lookup_order", "查询示例订单，传入订单号，如 A1001", func(ctx context.Context, q *orderQuery) (*demoOrder, error) {
		var row demoOrder
		err := db.WithContext(ctx).First(&row, "id = ?", q.ID).Error
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return &demoOrder{ID: q.ID, Status: "未找到订单"}, nil
		}
		return &row, err
	})
	if err != nil {
		return nil, err
	}
	report, err := utils.InferTool("build_report", "生成示例订单报告并实时显示进度", func(ctx context.Context, _ *noArgs) (string, error) {
		id := "report_" + compose.GetToolCallID(ctx)
		if err := emit[M](ctx, einoai.UIEvent{
			"type": "ACTIVITY_SNAPSHOT", "messageId": id, "activityType": "report_progress",
			"content": map[string]any{"percent": 0, "label": "开始统计订单"},
		}); err != nil {
			return "", err
		}
		var count int64
		if err := db.WithContext(ctx).Model(&demoOrder{}).Count(&count).Error; err != nil {
			return "", err
		}
		for i, label := range []string{"已读取订单", "正在汇总", "报告已生成"} {
			// Slow down the local fixture so each patch is visible.
			select {
			case <-ctx.Done():
				return "", ctx.Err()
			case <-time.After(400 * time.Millisecond):
			}
			patch := []map[string]any{
				{"op": "replace", "path": "/percent", "value": (i + 1) * 100 / 3},
				{"op": "replace", "path": "/label", "value": label},
				{"op": "add", "path": "/count", "value": count},
			}
			if err := emit[M](ctx, einoai.UIEvent{
				"type": "ACTIVITY_DELTA", "messageId": id, "activityType": "report_progress",
				"patch": patch,
			}); err != nil {
				return "", err
			}
		}
		return "报告已生成", nil
	})
	if err != nil {
		return nil, err
	}
	notify, err := utils.InferTool("notify_threads", "发送演示通知并刷新对话列表", func(ctx context.Context, _ *noArgs) (string, error) {
		if err := emit[M](ctx, einoai.UIEvent{
			"type": "CUSTOM", "name": "toast",
			"value": map[string]string{"title": "收到智能体通知", "description": "正在刷新对话列表"},
		}); err != nil {
			return "", err
		}
		return "已发送通知和列表刷新请求", emit[M](ctx, einoai.UIEvent{"type": "CUSTOM", "name": "refresh_threads", "value": map[string]any{}})
	})
	if err != nil {
		return nil, err
	}
	list := []tool.BaseTool{weather, order, report, notify}
	if confirm {
		approval, err := confirmationTool()
		if err != nil {
			return nil, err
		}
		list = append(list, approval)
	}
	return list, nil
}
