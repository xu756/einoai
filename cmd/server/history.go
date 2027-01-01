package main

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"time"

	"github.com/ag-ui-protocol/ag-ui/sdks/community/go/pkg/core/types"
	"github.com/xu756/einoai"
	"github.com/xu756/einoai/agui"
	"gorm.io/driver/sqlite"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
	"gorm.io/gorm/logger"
)

// SQLite holds demo business data and public thread messages. Redis
// owns execution, event cursors and checkpoints. JobID fences late callbacks.
type threadRow struct {
	ID    string `gorm:"primaryKey"`
	Title string
	// Treat pre-migration titles as manual. New rows explicitly start at default.
	TitleSource     einoai.TitleSource `gorm:"not null;default:manual"`
	TitleJobID      string             `gorm:"not null;default:''"`
	Preview         string
	Status          string
	ModelID         string
	ReasoningEffort string
	JobID           string
	State           []byte
	CreatedAt       time.Time
	UpdatedAt       time.Time `gorm:"index"`
}

func (threadRow) TableName() string { return "threads" }

type messageRow struct {
	ThreadID   string `gorm:"primaryKey"`
	Position   int    `gorm:"primaryKey;autoIncrement:false"`
	MessageID  string
	Role       string
	Payload    []byte
	SearchText string
}

func (messageRow) TableName() string { return "messages" }

type historyStore struct{ db *gorm.DB }

func openHistory(path string) (*historyStore, error) {
	db, err := gorm.Open(sqlite.Open(path), &gorm.Config{Logger: logger.Default.LogMode(logger.Silent)})
	if err != nil {
		return nil, err
	}
	conn, err := db.DB()
	if err != nil {
		return nil, err
	}
	// Serialize writers and keep an in-memory test database on one connection.
	conn.SetMaxOpenConns(1)
	if err = db.AutoMigrate(&threadRow{}, &messageRow{}, &demoOrder{}, &followUpTask{}); err != nil {
		conn.Close()
		return nil, err
	}
	orders := []demoOrder{
		{ID: "A1001", Item: "机械键盘", Status: "已发货"},
		{ID: "A1002", Item: "显示器", Status: "物流异常"},
		{ID: "A1003", Item: "扩展坞", Status: "待发货"},
		{ID: "A1004", Item: "耳机", Status: "已发货"},
		{ID: "A1005", Item: "鼠标", Status: "已签收"},
	}
	if err := db.Clauses(clause.OnConflict{DoNothing: true}).Create(&orders).Error; err != nil {
		_ = conn.Close()
		return nil, err
	}
	return &historyStore{db: db}, nil
}
func (s *historyStore) Close() error {
	conn, err := s.db.DB()
	if err != nil {
		return err
	}
	return conn.Close()
}

func messageText(m types.Message) string {
	if text, ok := m.Content.(string); ok {
		return strings.TrimSpace(text)
	}
	var parts []string
	if data, ok := m.Content.([]any); ok {
		for _, part := range data {
			if p, ok := part.(map[string]any); ok && p["type"] == "text" {
				if t, ok := p["text"].(string); ok {
					parts = append(parts, t)
				}
			}
		}
	}
	return strings.TrimSpace(strings.Join(parts, " "))
}
func shorten(text string, n int) string {
	r := []rune(strings.Join(strings.Fields(text), " "))
	if len(r) > n {
		return string(r[:n]) + "…"
	}
	return string(r)
}
func firstUserText(messages []types.Message) string {
	for _, m := range messages {
		if m.Role == "user" {
			return messageText(m)
		}
	}
	return ""
}

func (s *historyStore) rename(ctx context.Context, id, title string) error {
	r := s.db.WithContext(ctx).Model(&threadRow{}).Where("id = ?", id).Updates(map[string]any{"title": title, "title_source": einoai.TitleManual})
	if r.Error == nil && r.RowsAffected == 0 {
		return einoai.ErrRunNotFound
	}
	return r.Error
}

func (s *historyStore) saveAutoTitle(ctx context.Context, id, job, title string) (bool, error) {
	// The original job survives follow-up turns, but not a clear and recreate.
	r := s.db.WithContext(ctx).Model(&threadRow{}).Where("id = ? AND title_job_id = ? AND title_source = ?", id, job, einoai.TitleFallback).
		UpdateColumns(map[string]any{"title": title, "title_source": einoai.TitleAuto})
	return r.RowsAffected == 1, r.Error
}

func (s *historyStore) saveTerminal(ctx context.Context, job string, detail *agui.Thread) error {
	_, err := s.persist(ctx, job, detail, nil)
	return err
}

// Return the first message only to the transaction that claimed its title.
func (s *historyStore) persist(ctx context.Context, job string, detail *agui.Thread, checkStart func() error) (string, error) {
	var first string
	state, err := json.Marshal(detail.State)
	if err != nil {
		return "", err
	}
	row := threadRow{TitleSource: einoai.TitleDefault, ID: detail.ThreadID, JobID: job, Title: detail.Title,
		Status: detail.Status, State: state, ModelID: detail.ModelID, ReasoningEffort: detail.ReasoningEffort}
	messages := make([]messageRow, 0, len(detail.Messages))
	for i, m := range detail.Messages {
		data, err := json.Marshal(m)
		if err != nil {
			return "", err
		}
		messages = append(messages, messageRow{ThreadID: row.ID, Position: i, MessageID: m.ID, Role: string(m.Role), Payload: data, SearchText: messageText(m)})
		if m.Role == "user" || m.Role == "assistant" {
			if text := messageText(m); text != "" {
				row.Preview = shorten(text, 100)
			}
		}
	}
	err = s.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		if checkStart != nil {
			// Check while holding our single DB connection. A concurrent clear
			// either runs after this transaction or has already removed the job.
			if err := checkStart(); err != nil {
				return err
			}
			// A full snapshot replaces a previous snapshot. Appending the
			// browser's entire history on every message would duplicate turns.
			err := tx.Clauses(clause.OnConflict{
				Columns: []clause.Column{{Name: "id"}},
				DoUpdates: clause.AssignmentColumns([]string{
					"job_id", "state", "status", "model_id", "reasoning_effort", "preview", "updated_at",
				}),
			}).Create(&row).Error
			if err != nil {
				return err
			}
			if message := firstUserText(detail.Messages); message != "" {
				claim := tx.Model(&threadRow{}).Where("id = ? AND title_source = ? AND title_job_id = ''", row.ID, einoai.TitleDefault).
					UpdateColumns(map[string]any{"title": einoai.FallbackTitle(message), "title_source": einoai.TitleFallback, "title_job_id": job})
				if claim.Error != nil {
					return claim.Error
				}
				if claim.RowsAffected == 1 {
					first = message
				}
			}
		} else {
			result := tx.Model(&threadRow{}).Where("id = ? AND job_id = ? AND status = ?", row.ID, job, "streaming").
				Updates(map[string]any{"state": row.State, "preview": row.Preview, "status": row.Status})
			if result.Error != nil || result.RowsAffected == 0 {
				return result.Error
			}
		}
		if err := tx.Where("thread_id = ?", row.ID).Delete(&messageRow{}).Error; err != nil {
			return err
		}
		if len(messages) > 0 {
			return tx.CreateInBatches(&messages, 100).Error
		}
		return nil
	})
	if err != nil {
		return "", err
	}
	return first, nil
}

func (s *historyStore) load(ctx context.Context, id string) (*agui.Thread, error) {
	var row threadRow
	var rows []messageRow
	err := s.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		if err := tx.First(&row, "id = ?", id).Error; err != nil {
			return err
		}
		return tx.Where("thread_id = ?", id).Order("position").Find(&rows).Error
	})
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	thread := &agui.Thread{ThreadID: id, Title: row.Title, TitleSource: row.TitleSource, Status: row.Status, ModelID: row.ModelID, ReasoningEffort: row.ReasoningEffort, Messages: make([]types.Message, len(rows))}
	if err = json.Unmarshal(row.State, &thread.State); err != nil {
		return nil, err
	}
	for i, r := range rows {
		if err = json.Unmarshal(r.Payload, &thread.Messages[i]); err != nil {
			return nil, err
		}
	}
	return thread, nil
}

func (s *historyStore) list(ctx context.Context, q string) ([]agui.ThreadSummary, error) {
	db := s.db.WithContext(ctx)
	if q != "" {
		// Use literal substring matching, including percent signs and underscores.
		db = db.Where(`instr(lower(title), lower(?)) > 0 OR instr(lower(preview), lower(?)) > 0
			OR EXISTS (SELECT 1 FROM messages WHERE messages.thread_id = threads.id
			AND messages.role IN ('user','assistant') AND instr(lower(messages.search_text), lower(?)) > 0)`, q, q, q)
	}
	var rows []threadRow
	if err := db.Omit("state").Order("updated_at DESC, id ASC").Find(&rows).Error; err != nil {
		return nil, err
	}
	result := make([]agui.ThreadSummary, 0, len(rows))
	for _, r := range rows {
		status := "idle"
		if r.Status == "streaming" {
			status = "streaming"
		}
		result = append(result, agui.ThreadSummary{ID: r.ID, Title: r.Title, TitleSource: r.TitleSource, Preview: r.Preview, UpdatedAt: r.UpdatedAt, Status: status, ModelID: r.ModelID, ReasoningEffort: r.ReasoningEffort})
	}
	return result, nil
}

func (s *historyStore) cancel(ctx context.Context, id, job string) error {
	return s.db.WithContext(ctx).Model(&threadRow{}).Where("id = ? AND job_id = ? AND status = ?", id, job, "streaming").Update("status", "idle").Error
}
func (s *historyStore) remove(ctx context.Context, id string) error {
	return s.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		if err := tx.Where("thread_id = ?", id).Delete(&messageRow{}).Error; err != nil {
			return err
		}
		return tx.Delete(&threadRow{}, "id = ?", id).Error
	})
}
