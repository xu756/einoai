package httpapi

import (
	"errors"
	"net/http"
	"strings"
	"unicode/utf8"

	"github.com/xu756/einoai"
	"github.com/xu756/einoai/agui"
	"github.com/xu756/einoai/internal/jsonbody"
)

func (h handler) updateThread(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Title string `json:"title"`
	}
	if err := jsonbody.Decode(r.Body, &body, true); err != nil {
		invalid(w, err)
		return
	}
	title := strings.TrimSpace(body.Title)
	if title == "" || strings.ContainsAny(title, "\r\n") || utf8.RuneCountInString(title) > einoai.MaxTitleLength {
		invalid(w, errors.New("expected a non-empty single-line title of at most 100 characters"))
		return
	}
	id := r.PathValue("threadId")
	if err := h.config.UpdateThread(r.Context(), id, title); err != nil {
		failure(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"threadId": id, "title": title, "titleSource": einoai.TitleManual})
}

func (h handler) cancelRun(w http.ResponseWriter, r *http.Request) {
	threadID := r.PathValue("threadId")
	ctx := r.Context()
	run, err := h.svc.GetRun(ctx, threadID)
	if err != nil {
		failure(w, err)
		return
	}
	if run == nil || !matchesRun(r, run) {
		failure(w, einoai.ErrRunNotFound)
		return
	}
	if err = h.svc.StopRun(ctx, threadID, run.RunID); err == nil && h.config.AfterStop != nil {
		if err := h.config.AfterStop(ctx, threadID, run.RunID); err != nil {
			writeError(w, http.StatusInternalServerError, errors.New("application cleanup failed"))
			return
		}
	}
	accepted(w, err)
}

func (h handler) clearThread(w http.ResponseWriter, r *http.Request) {
	threadID := r.PathValue("threadId")
	if r.Header.Get("X-Run-ID") != "" {
		invalid(w, errors.New("use the thread cancel endpoint to stop one run"))
		return
	}
	ctx := r.Context()
	err := h.svc.DeleteSession(ctx, threadID)
	if err == nil && h.config.AfterDelete != nil {
		if err := h.config.AfterDelete(ctx, threadID); err != nil {
			writeError(w, http.StatusInternalServerError, errors.New("application cleanup failed"))
			return
		}
	}
	accepted(w, err)
}

func (h handler) listThreads(w http.ResponseWriter, r *http.Request) {
	items := []agui.ThreadSummary{}
	if list := h.config.ListThreads; list != nil {
		rows, err := list(r.Context(), strings.TrimSpace(r.URL.Query().Get("q")))
		if err != nil {
			failure(w, errRunFailed)
			return
		}
		for _, row := range rows {
			if check := h.config.Authorize; check == nil || check(r, row.ID) == nil {
				items = append(items, row)
			}
		}
	}
	writeJSON(w, http.StatusOK, items)
}
