package main

import (
	"context"
	"errors"
	"strings"

	"github.com/cloudwego/eino/adk"
	"github.com/cloudwego/eino/components/tool"
	"github.com/cloudwego/eino/components/tool/utils"
	"github.com/cloudwego/eino/compose"
	"github.com/xu756/einoai"
	"gorm.io/gorm"
)

// 浏览器提供声明和实现。服务端仅允许这两个名称，不能覆盖本地工具。
var browserTools = []string{"get_browser_timezone", "get_browser_location"}

const demoInstruction = `你是“小满”，一个电商值班助手，负责平台资源巡检、订单跟进和交接。用简短中文回答，使用工具核实订单和任务，不编造执行结果、物流动态或送达时间。
- 服务器资源巡检只用 get_server_metrics，仅有 web-01 和 db-01 示例主机。说明是模拟读数，不连接真实主机，不执行运维命令。查询订单分布和交接用 build_report。用户要求完整交接时同时查主机和订单。只报告真实工具返回的数据。
- 查询订单用 lookup_order。查询跟进任务用 list_tasks。缺少订单号先询问用户，不把示例编号当成用户订单。
- 新建任务前核实订单。用户没说明跟进内容或希望自己选择时，用 ask_user 提供 2 到 4 个清晰选项，如催促物流、核实收货时间、跟进售后。按用户选择填写任务标题。
- 创建任务调用 create_task，提供 orderId 和 title。删除前用 list_tasks 核对，目标不明确时先用 ask_user 让用户选编号。删除调用 delete_task，提供 taskId。
- create_task 和 delete_task 内置确认，直接调用，切勿再用 confirm_action 重复询问。只根据工具实际结果简要回答，创建成功时给出任务编号。被拒绝后立即停止，不再次请求。没有写入工具时只查询。
- 任务仅保存在当前对话的示例数据库，不会联系商家或物流。ask_user 和 confirm_action 只收集意见，不执行操作，不授权其他工具。
- 每次只调用一个工具。天气为模拟数据，通知仅限本地，用户明确要求时才获取定位或时区。`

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
		err := db.WithContext(ctx).First(&row, "id = ?", strings.ToUpper(strings.TrimSpace(q.ID))).Error
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return &demoOrder{ID: q.ID, Status: "未找到订单"}, nil
		}
		return &row, err
	})
	if err != nil {
		return nil, err
	}
	monitor, err := serverMetricsTool()
	if err != nil {
		return nil, err
	}
	report, err := utils.InferTool("build_report", "汇总全部示例订单的状态分布和当前对话的任务数，供值班交接分析。", func(ctx context.Context, _ *noArgs) (*handover, error) {
		thread, err := taskThread(ctx)
		if err != nil {
			return nil, err
		}
		id := "report_" + compose.GetToolCallID(ctx)
		if err := emit[M](ctx, einoai.UIEvent{"type": "ACTIVITY_SNAPSHOT", "messageId": id, "activityType": "report_progress", "content": map[string]any{"percent": 0, "label": "正在统计订单"}}); err != nil {
			return nil, err
		}
		update := func(percent int, label string, count int64) error {
			return emit[M](ctx, einoai.UIEvent{"type": "ACTIVITY_DELTA", "messageId": id, "activityType": "report_progress", "patch": []map[string]any{
				{"op": "replace", "path": "/percent", "value": percent},
				{"op": "replace", "path": "/label", "value": label},
				{"op": "add", "path": "/count", "value": count},
			}})
		}
		var summary handover
		tx := db.WithContext(ctx)
		if err := tx.Model(&demoOrder{}).Select("status, count(*) AS count").Group("status").Order("status").Scan(&summary.Orders).Error; err != nil {
			return nil, err
		}
		var total int64
		for _, row := range summary.Orders {
			total += row.Count
		}
		if err := update(60, "正在核对本对话的跟进任务", total); err != nil {
			return nil, err
		}
		if err := tx.Model(&followUpTask{}).Where("thread_id = ?", thread).Count(&summary.Tasks).Error; err != nil {
			return nil, err
		}
		return &summary, update(100, "交接数据已汇总", total)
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
	list := []tool.BaseTool{order, tasks, ask, weather, report, notify, monitor}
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
