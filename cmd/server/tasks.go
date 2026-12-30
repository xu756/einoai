package main

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"unicode/utf8"

	"github.com/cloudwego/eino/adk"
	"github.com/cloudwego/eino/components/tool"
	"github.com/cloudwego/eino/components/tool/utils"
	"github.com/cloudwego/eino/schema"
	"github.com/xu756/einoai"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

// Demo data is scoped to the current thread. A real service should also
// scope every query to the authenticated user or tenant.
type followUpTask struct {
	ID       uint   `gorm:"primaryKey;autoIncrement" json:"id"`
	ThreadID string `gorm:"uniqueIndex:task_identity" json:"-"`
	OrderID  string `gorm:"uniqueIndex:task_identity" json:"orderId"`
	Title    string `gorm:"uniqueIndex:task_identity" json:"title"`
}

func (followUpTask) TableName() string { return "follow_up_tasks" }

func taskThread(ctx context.Context) (string, error) {
	value, _ := adk.GetSessionValue(ctx, "agui.thread_id")
	id, _ := value.(string)
	if id == "" {
		return "", errors.New("missing task thread")
	}
	return id, nil
}

type taskQuery struct {
	OrderID string `json:"orderId,omitempty" jsonschema_description:"可选的订单号，留空返回本对话的全部任务"`
}

func listTasksTool(db *gorm.DB) (tool.BaseTool, error) {
	return utils.InferTool("list_tasks", "查询当前对话的跟进任务，按编号倒序返回。删除前可用来核对任务编号。", func(ctx context.Context, q *taskQuery) ([]followUpTask, error) {
		thread, err := taskThread(ctx)
		if err != nil {
			return nil, err
		}
		rows := []followUpTask{}
		query := db.WithContext(ctx).Where("thread_id = ?", thread)
		if order := strings.ToUpper(strings.TrimSpace(q.OrderID)); order != "" {
			query = query.Where("order_id = ?", order)
		}
		err = query.Order("id DESC").Find(&rows).Error
		return rows, err
	})
}

type createTaskInput struct {
	OrderID string `json:"orderId" jsonschema_description:"订单号"`
	Title   string `json:"title" jsonschema_description:"跟进事项"`
}
type deleteTaskInput struct {
	TaskID uint `json:"taskId" jsonschema_description:"跟进任务编号"`
}

type decision struct {
	Approved bool          `json:"approved"`
	Message  string        `json:"message,omitempty"`
	Task     *followUpTask `json:"task,omitempty"`
}

// Keep the server-verified target in the Eino checkpoint. The only input
// accepted on resume is a boolean, never a replacement ID or title.
type pendingChange struct {
	Action  string
	Task    followUpTask
	Message string
}

func init() { schema.RegisterName[pendingChange]("einoai.demo.pendingChange") }

func createTaskTool(db *gorm.DB) (tool.BaseTool, error) {
	return utils.InferTool("create_task", "为订单新建跟进任务。工具会请用户确认，批准后直接创建。", func(ctx context.Context, in *createTaskInput) (*decision, error) {
		return changeTask(ctx, db, "create_task", func(tx *gorm.DB, thread string) (pendingChange, error) {
			change := pendingChange{Action: "create_task"}

			orderID := strings.ToUpper(strings.TrimSpace(in.OrderID))
			title := strings.TrimSpace(in.Title)
			if title == "" || utf8.RuneCountInString(title) > 100 || strings.ContainsAny(title, "\r\n") {
				return pendingChange{Message: "请提供 1 至 100 个字符的单行任务内容。"}, nil
			}
			var order demoOrder
			err := tx.First(&order, "id = ?", orderID).Error
			if errors.Is(err, gorm.ErrRecordNotFound) {
				return pendingChange{Message: "未找到该订单，请核对订单号。"}, nil
			}
			if err != nil {
				return change, err
			}
			change.Task = followUpTask{ThreadID: thread, OrderID: order.ID, Title: title}
			var existing followUpTask
			err = tx.Where(&change.Task).First(&existing).Error
			if err == nil {
				return pendingChange{Message: fmt.Sprintf("跟进任务 #%d 已存在，未重复创建。", existing.ID)}, nil
			}
			if !errors.Is(err, gorm.ErrRecordNotFound) {
				return change, err
			}
			change.Message = fmt.Sprintf("为订单 %s（%s）创建跟进任务「%s」？", order.ID, order.Item, title)
			return change, nil
		})
	})
}

func deleteTaskTool(db *gorm.DB) (tool.BaseTool, error) {
	return utils.InferTool("delete_task", "按任务编号删除一条跟进任务。工具会展示实际记录，请用户确认后删除。", func(ctx context.Context, in *deleteTaskInput) (*decision, error) {
		return changeTask(ctx, db, "delete_task", func(tx *gorm.DB, thread string) (pendingChange, error) {
			change := pendingChange{Action: "delete_task"}
			err := tx.Where("thread_id = ? AND id = ?", thread, in.TaskID).First(&change.Task).Error
			if errors.Is(err, gorm.ErrRecordNotFound) {
				return pendingChange{Message: "本对话中没有该任务，未删除任何数据。"}, nil
			}
			if err != nil {
				return change, err
			}
			change.Message = fmt.Sprintf("删除订单 %s 的跟进任务 #%d「%s」？删除后无法恢复。", change.Task.OrderID, change.Task.ID, change.Task.Title)
			return change, nil
		})
	})
}

func changeTask(ctx context.Context, db *gorm.DB, action string, prepare func(*gorm.DB, string) (pendingChange, error)) (*decision, error) {
	thread, err := taskThread(ctx)
	if err != nil {
		return nil, err
	}
	tx := db.WithContext(ctx)
	interrupted, saved, change := tool.GetInterruptState[pendingChange](ctx)
	if interrupted && !saved {
		return nil, errors.New("missing task checkpoint")
	}
	if !saved {
		change, err = prepare(tx, thread)
		if err != nil {
			return nil, err
		}
		if change.Action == "" {
			return &decision{Message: change.Message}, nil
		}
	}
	row := change.Task
	if change.Action != action || row.ThreadID != thread {
		return nil, errors.New("task checkpoint mismatch")
	}
	approved, err := einoai.Confirm(ctx, change.Message, change)
	if err != nil {
		return nil, err
	}
	if !approved {
		return &decision{Approved: false}, nil
	}
	switch change.Action {
	case "create_task":
		result := tx.Clauses(clause.OnConflict{DoNothing: true}).Create(&row)
		if result.Error != nil {
			return nil, result.Error
		}
		if result.RowsAffected == 0 {
			return &decision{Message: "同名任务已存在，未重复创建。"}, nil
		}
		return &decision{Approved: true, Message: "跟进任务已创建", Task: &row}, nil
	case "delete_task":
		result := tx.Where("thread_id = ? AND id = ? AND order_id = ? AND title = ?", thread, row.ID, row.OrderID, row.Title).Delete(&followUpTask{})
		if result.Error != nil {
			return nil, result.Error
		}
		if result.RowsAffected == 0 {
			return &decision{Message: "任务已变化或被删除，请重新查询。"}, nil
		}
		return &decision{Approved: true, Message: "跟进任务已删除", Task: &row}, nil
	default:
		return nil, errors.New("unknown task operation")
	}
}
