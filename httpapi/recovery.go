package httpapi

import (
	"errors"
	"net/http"
	"strconv"

	"github.com/xu756/einoai"
	"github.com/xu756/einoai/agui"
)

func matchesRun(r *http.Request, run *einoai.RunInfo) bool {
	expected := r.Header.Get("X-Run-ID")
	return expected == "" || expected == run.ExchangeID
}

func (h handler) getThread(w http.ResponseWriter, r *http.Request) {
	ctx, id := r.Context(), r.PathValue("threadId")
	after, err := cursor(r)
	if err != nil {
		invalid(w, err)
		return
	}
	run, err := h.svc.LatestRun(ctx, id)
	if err != nil {
		failure(w, err)
		return
	}
	if run != nil && !matchesRun(r, run) {
		failure(w, einoai.ErrRunNotFound)
		return
	}
	if run != nil && (run.Status == einoai.RunStatusQueued || run.Status == einoai.RunStatusRunning || run.Status == einoai.RunStatusInterrupted) {
		h.attach(w, r, run, after, true)
		return
	}
	// The stream is closed. A full JSON snapshot replaces the browser state,
	// even when a reconnect races the final SSE frame.
	if load := h.config.LoadThread; load != nil {
		thread, err := load(ctx, id)
		if err != nil && !errors.Is(err, einoai.ErrRunNotFound) {
			failure(w, errRunFailed)
			return
		}
		if thread != nil && err == nil {
			if thread.ThreadID != id {
				failure(w, errRunFailed)
				return
			}
			if thread.Status != "streaming" || run == nil {
				writeJSON(w, http.StatusOK, thread)
				return
			}
		}
	}
	var stream einoai.EventStream
	if run != nil {
		stream, err = h.svc.SubscribeEvents(ctx, einoai.SubscribeRequest{SessionID: id, RunID: run.RunID})
	} else if load := h.config.LoadLatest; load != nil {
		var saved *einoai.RunResult
		saved, err = load(ctx, id)
		if err == nil && saved != nil {
			run = saved.Run
			if run == nil || run.SessionID != id {
				failure(w, errRunFailed)
				return
			}
			stream, err = einoai.ReplayResult(ctx, saved)
		}
	}
	if err != nil {
		failure(w, err)
		return
	}
	if stream == nil {
		failure(w, einoai.ErrRunNotFound)
		return
	}
	defer stream.Close()
	if run.Metadata["protocol"] != "ag-ui" || !matchesRun(r, run) {
		failure(w, einoai.ErrRunNotFound)
		return
	}
	detail, err := agui.ReadThread(ctx, run, stream, h.config.Visibility)
	if err != nil {
		failure(w, errRunFailed)
		return
	}
	writeJSON(w, http.StatusOK, detail)
}

func (h handler) attach(w http.ResponseWriter, r *http.Request, run *einoai.RunInfo, after int64, history bool) {
	if run.ExchangeID == "" || run.Metadata["protocol"] != "ag-ui" {
		writeError(w, http.StatusConflict, errors.New("not an AG-UI run"))
		return
	}
	events, err := h.svc.SubscribeEvents(r.Context(), einoai.SubscribeRequest{SessionID: run.SessionID, RunID: run.RunID})
	if err != nil {
		failure(w, err)
		return
	}
	defer events.Close()
	w.Header().Set("X-Run-ID", run.ExchangeID)
	_ = agui.WriteStream(r.Context(), w, run, events, after, history, h.config.Visibility)
}

func cursor(r *http.Request) (int64, error) {
	raw := r.Header.Get("Last-Event-ID")
	if raw == "" {
		return -1, nil
	}
	n, err := strconv.ParseInt(raw, 10, 64)
	if err != nil || n < 0 {
		return 0, errors.New("expected a non-negative SSE frame number")
	}
	return n, nil
}
