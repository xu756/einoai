package main

import (
	"context"
	"errors"
	"strings"

	"github.com/cloudwego/eino/components/tool"
	"github.com/cloudwego/eino/components/tool/utils"
)

const visualInstruction = `
- 服务器看板先调用 get_server_metrics。展示主机名、示例标记、当前 CPU/内存/磁盘、六个时点的 CPU 和内存趋势与优化追问。Trend 的每条线提供六个数字。
- 订单交接先调用 build_report，展示各状态汇总表、当前对话的任务数和下一步追问。填表查单时生成 Form(["订单号"])，收到查询条件后调用 lookup_order。
- 单独查订单和查看任务列表后用 render_ui 展示结果。任务显示编号和所属订单，可用 FollowUp("申请删除任务 #编号") 发起后续请求，仍由 delete_task 核实并中断确认。天气已有专用卡片，无需再渲染。`

type metricsQuery struct {
	Host string `json:"host,omitempty" jsonschema_description:"示例主机 web-01 或 db-01，默认 web-01"`
}

type metrics struct {
	Host   string   `json:"host"`
	Sample bool     `json:"sample"`
	Labels []string `json:"labels"`
	CPU    []int    `json:"cpuPercent"`
	Memory []int    `json:"memoryPercent"`
	Disk   int      `json:"diskPercent"`
}

func serverMetricsTool() (tool.BaseTool, error) {
	return utils.InferTool("get_server_metrics", "读取演示主机最近六个小时采样点的 CPU、内存百分比及当前磁盘占用。最后一个点为当前值，无真实服务器连接。", func(_ context.Context, q *metricsQuery) (*metrics, error) {
		m := metrics{Host: strings.ToLower(strings.TrimSpace(q.Host)), Sample: true, Labels: []string{"-5h", "-4h", "-3h", "-2h", "-1h", "当前"}}
		switch m.Host {
		case "", "web-01":
			m.Host = "web-01"
			m.CPU = []int{21, 28, 42, 35, 29, 32}
			m.Memory = []int{49, 53, 59, 66, 71, 76}
			m.Disk = 45
		case "db-01":
			m.CPU = []int{36, 42, 39, 47, 55, 51}
			m.Memory = []int{61, 63, 59, 60, 64, 62}
			m.Disk = 87
		default:
			return nil, errors.New("没有该示例主机，仅支持 web-01 或 db-01")
		}
		return &m, nil
	})
}

type orderTotal struct {
	Status string `json:"status"`
	Count  int64  `json:"count"`
}
type handover struct {
	Orders []orderTotal `json:"ordersByStatus"`
	Tasks  int64        `json:"threadTaskCount"`
}
