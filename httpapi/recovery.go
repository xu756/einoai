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

func (h handler) recoverTurn(w http.ResponseWriter, r *http.Request, sid string, after int64) {
	ctx := r.Context()
	run, err := h.svc.LatestRun(ctx, sid)
	if err != nil {
		failure(w, err)
		return
	}
	var saved *einoai.RunResult
	if run == nil && h.config.LoadLatest != nil {
		saved, err = h.config.LoadLatest(ctx, sid)
		if err != nil && !errors.Is(err, einoai.ErrRunNotFound) {
			failure(w, errRunFailed)
			return
		}
		if err == nil && saved != nil {
			run = saved.Run
			if run == nil || run.SessionID != sid || run.Status != einoai.RunStatusCompleted {
				failure(w, errRunFailed)
				return
			}
			if after >= 0 {
				// A snapshot stores messages, not the original token boundaries.
				writeError(w, http.StatusConflict, errors.New("original stream expired, retry without Last-Event-ID"))
				return
			}
		}
	}
	if run == nil || !matchesRun(r, run) {
		failure(w, einoai.ErrRunNotFound)
		return
	}
	h.attach(w, r, run, after, true, saved)
}

func (h handler) attach(w http.ResponseWriter, r *http.Request, run *einoai.RunInfo, after int64, history bool, saved *einoai.RunResult) {
	if run.ExchangeID == "" || run.Metadata["protocol"] != "ag-ui" {
		writeError(w, http.StatusConflict, errors.New("not an AG-UI run"))
		return
	}
	var err error
	var events einoai.EventStream
	if saved != nil {
		events, err = einoai.ReplayResult(r.Context(), saved)
	} else {
		events, err = h.svc.SubscribeEvents(r.Context(), einoai.SubscribeRequest{SessionID: run.SessionID, RunID: run.RunID})
	}
	if err != nil {
		failure(w, err)
		return
	}
	defer events.Close()
	w.Header().Set("X-Session-ID", run.SessionID)
	w.Header().Set("X-Run-ID", run.ExchangeID)
	// Once the stream starts only AG-UI terminal events can report errors.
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
