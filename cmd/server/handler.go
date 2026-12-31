package main

import (
	"context"
	"errors"
	"net/http"
	"slices"

	"github.com/ag-ui-protocol/ag-ui/sdks/community/go/pkg/core/types"
	"github.com/cloudwego/eino/schema"
	"github.com/xu756/einoai"
	"github.com/xu756/einoai/agui"
	"github.com/xu756/einoai/httpapi"
)

// Bind business storage to the worker, never to the lifetime of an SSE reader.
// A different instance can rebind these hooks on a checkpoint resume.
func withHistory(svc einoai.ResumableService, store *historyStore, cfg httpapi.Config) httpapi.Config {
	visibility := cfg.Visibility
	cfg.UpdateThread = store.rename
	cfg.AfterStop = store.cancel
	cfg.AfterDelete = store.remove
	cfg.LoadThread = func(ctx context.Context, id string) (*agui.Thread, error) {
		if _, err := store.reconcile(ctx, svc, id, visibility); err != nil {
			return nil, err
		}
		return store.load(ctx, id)
	}
	cfg.ListThreads = func(ctx context.Context, q string) ([]agui.ThreadSummary, error) {
		var ids []string
		if err := store.db.WithContext(ctx).Model(&threadRow{}).Where("status = ?", "streaming").Pluck("id", &ids).Error; err != nil {
			return nil, err
		}
		waiting := map[string]bool{}
		for _, id := range ids {
			status, err := store.reconcile(ctx, svc, id, visibility)
			if err != nil {
				return nil, err
			}
			waiting[id] = status == einoai.RunStatusInterrupted
		}
		rows, err := store.list(ctx, q)
		for i := range rows {
			if waiting[rows[i].ID] {
				rows[i].Status = "idle"
			}
		}
		return rows, err
	}
	cfg.Configure = func(r *http.Request, in *agui.RunAgentInput, req *einoai.CreateRunRequest) error {
		// Filter before the HTTP adapter records eligible pending calls.
		in.Tools = slices.DeleteFunc(slices.Clone(in.Tools), func(t types.Tool) bool {
			return !slices.Contains(browserTools, t.Name)
		})
		input := *in
		options, err := input.Options()
		if err != nil {
			return err
		}
		req.RunOptions = options
		req.OnTerminated = func(ctx context.Context, result *einoai.RunResult) error {
			run := result.Run
			if run.Status != einoai.RunStatusCompleted {
				return store.finish(ctx, svc, run, visibility)
			}
			// The callback already contains the complete result. This path
			// also works when the short-lived Redis stream has just expired.
			events, err := einoai.ReplayResult(ctx, result)
			if err != nil {
				return err
			}
			defer events.Close()
			detail, err := agui.ReadThread(ctx, run, events, visibility)
			if err != nil {
				return err
			}
			return store.saveTerminal(ctx, run.RunID, detail)
		}
		if len(in.Resume) > 0 {
			return nil
		}
		previous, err := cfg.LoadThread(r.Context(), in.ThreadID)
		if err != nil {
			return errors.New("could not load thread history")
		}
		props, _ := in.ForwardedProps.(map[string]any)
		model, _ := props["modelId"].(string)
		effort, _ := props["reasoningEffort"].(string)
		public := in.PublicMessages()
		title := einoai.FallbackTitle(firstUserText(public))
		if previous != nil {
			title = previous.Title
			if model == "" {
				model = previous.ModelID
			}
			if effort == "" {
				effort = previous.ReasoningEffort
			}
			// The playground omits activity messages on the next POST.
			// Preserve display-only cards, never inject them into model input.
			public = restoreActivities(previous.Messages, public)
		}
		req.Metadata["title"], req.Metadata["modelId"], req.Metadata["reasoningEffort"] = title, model, effort
		input.Messages = public
		req.InitialEvents = input.Snapshots()
		detail := &agui.Thread{ThreadID: in.ThreadID, Title: title, State: in.State, ModelID: model, ReasoningEffort: effort, Messages: public, Status: "streaming"}
		titleTask := &einoai.AutoTitle{Save: store.saveAutoTitle}
		req.AutoTitle = titleTask
		req.OnStarted = func(ctx context.Context, run *einoai.RunInfo, _ []*schema.Message) error {
			message, err := store.persist(ctx, run.RunID, detail, func() error {
				active, err := svc.GetRun(ctx, in.ThreadID)
				if err != nil {
					return err
				}
				if active == nil || active.RunID != run.RunID {
					return einoai.ErrRunNotFound
				}
				return nil
			})
			titleTask.FirstMessage = message
			return err
		}
		return nil
	}
	return cfg
}

// A terminal XADD can win the race with OnTerminated, or the process can
// exit between them. Materialize the same public snapshot on demand.
func (s *historyStore) reconcile(ctx context.Context, svc einoai.ResumableService, id string, v agui.Visibility) (einoai.RunStatus, error) {
	var row threadRow
	result := s.db.WithContext(ctx).Select("job_id").Where("id = ? AND status = ?", id, "streaming").Limit(1).Find(&row)
	if result.Error != nil || result.RowsAffected == 0 {
		return "", result.Error
	}
	run, err := svc.GetRunByID(ctx, id, row.JobID)
	if errors.Is(err, einoai.ErrRunNotFound) {
		return "", s.cancel(ctx, id, row.JobID)
	}
	if err != nil {
		return "", err
	}
	switch run.Status {
	case einoai.RunStatusCompleted, einoai.RunStatusFailed, einoai.RunStatusCancelled:
		return run.Status, s.finish(ctx, svc, run, v)
	}
	return run.Status, nil
}

func (s *historyStore) finish(ctx context.Context, svc einoai.ResumableService, run *einoai.RunInfo, v agui.Visibility) error {
	stream, err := svc.SubscribeEvents(ctx, einoai.SubscribeRequest{SessionID: run.SessionID, RunID: run.RunID})
	if err != nil {
		return err
	}
	defer stream.Close()
	detail, err := agui.ReadThread(ctx, run, stream, v)
	if err != nil {
		return err
	}
	return s.saveTerminal(ctx, run.RunID, detail)
}

func restoreActivities(history, current []types.Message) []types.Message {
	seen := make(map[string]bool, len(current))
	for _, m := range current {
		seen[m.ID] = true
	}
	after := map[string][]types.Message{}
	var anchor string
	for _, m := range history {
		if m.Role == "user" {
			anchor = m.ID
		}
		if m.Role == "activity" && !seen[m.ID] && seen[anchor] {
			after[anchor] = append(after[anchor], m)
		}
	}
	if len(after) == 0 {
		return current
	}
	out := make([]types.Message, 0, len(current)+len(after))
	for i, m := range current {
		out = append(out, m)
		if m.Role == "user" && i+1 < len(current) {
			out = append(out, after[m.ID]...)
		}
	}
	return out
}
