package httpapi

import (
	"errors"
	"net/http"

	"github.com/xu756/einoai"
)

func (h handler) stop(w http.ResponseWriter, r *http.Request) {
	sid := r.Header.Get("X-Session-ID")
	if !h.authorize(w, r, sid) {
		return
	}
	ctx := r.Context()
	run, err := h.svc.GetRun(ctx, sid)
	if err != nil {
		failure(w, err)
		return
	}
	if run == nil || !matchesRun(r, run) {
		failure(w, einoai.ErrRunNotFound)
		return
	}
	if err = h.svc.StopRun(ctx, sid, run.RunID); err == nil && h.config.AfterStop != nil {
		if err := h.config.AfterStop(ctx, sid, run.RunID); err != nil {
			writeError(w, http.StatusInternalServerError, errors.New("application cleanup failed"))
			return
		}
	}
	accepted(w, err)
}

func (h handler) delete(w http.ResponseWriter, r *http.Request) {
	sid := r.PathValue("session")
	if r.Header.Get("X-Run-ID") != "" {
		invalid(w, errors.New("use DELETE on the agent endpoint to stop one turn"))
		return
	}
	ctx := r.Context()
	err := h.svc.DeleteSession(ctx, sid)
	if err == nil && h.config.AfterDelete != nil {
		if err := h.config.AfterDelete(ctx, sid); err != nil {
			writeError(w, http.StatusInternalServerError, errors.New("application cleanup failed"))
			return
		}
	}
	accepted(w, err)
}
