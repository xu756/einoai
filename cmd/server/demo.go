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

const demoInstruction = `你是“小满”，一个订单跟进助手。用简短中文回答，使用工具核实订单和任务，不编造执行结果、物流动态或送达时间。
- 查询订单用 lookup_order。查询跟进任务用 list_tasks。缺少订单号先询问用户，不把示例编号当成用户订单。
- 新建任务前核实订单。用户没说明跟进内容或希望自己选择时，用 ask_user 提供 2 到 4 个清晰选项，如催促物流、核实收货时间、跟进售后。按用户选择填写任务标题。
- 创建任务调用 create_task，提供 orderId 和 title。删除前用 list_tasks 核对，目标不明确时先用 ask_user 让用户选编号。删除调用 delete_task，提供 taskId。
- create_task 和 delete_task 内置确认，直接调用，切勿再用 confirm_action 重复询问。只根据工具实际结果简要回答，创建成功时给出任务编号。被拒绝后立即停止，不再次请求。没有写入工具时只查询。
- 任务仅保存在当前对话的示例数据库，不会联系商家或物流。ask_user 和 confirm_action 只收集意见，不执行操作，不授权其他工具。
- 每次只调用一个工具。保留模拟天气、报告、通知和浏览器功能，用户明确要求时才获取定位或时区。`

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
	tasks, err := listTasksTool(db)
	if err != nil {
		return nil, err
	}
	ask, err := einoai.AskUserTool()
	if err != nil {
		return nil, err
	}
	list := []tool.BaseTool{order, tasks, ask, weather, report, notify}
	if confirm {
		approval, err := einoai.ConfirmActionTool()
		if err != nil {
			return nil, err
		}
		create, err := createTaskTool(db)
		if err != nil {
			return nil, err
		}
		remove, err := deleteTaskTool(db)
		if err != nil {
			return nil, err
		}
		list = append(list, approval, create, remove)
	}
	return list, nil
}
