package httpapi

import (
	"errors"
	"net/http"

	"github.com/xu756/einoai"
	"github.com/xu756/einoai/internal/jsonbody"
)

// The shared session resource is for explicit management only. Protocol
// responses are always read by posting to the original completion endpoint.
func (h handler) current(w http.ResponseWriter, r *http.Request) {
	run, err := h.svc.LatestRun(r.Context(), r.PathValue("session"))
	if err != nil {
		failure(w, err)
		return
	}
	if run != nil {
		h.headers(w, run)
	}
	writeRun(w, http.StatusOK, run)
}

func (h handler) resume(w http.ResponseWriter, r *http.Request) {
	var req einoai.ResumeRequest
	if err := jsonbody.Decode(r.Body, &req, true); err != nil {
		invalid(w, err)
		return
	}
	if req.InterruptID == "" {
		invalid(w, errors.New("interrupt_id is required"))
		return
	}
	sid := r.PathValue("session")
	run, err := h.svc.GetRun(r.Context(), sid)
	if err != nil {
		failure(w, err)
		return
	}
	if run == nil || !matchesRun(r, run) {
		failure(w, einoai.ErrNotInterrupted)
		return
	}
	accepted(w, h.svc.ResumeRun(r.Context(), sid, run.RunID, req))
}

func (h handler) stop(w http.ResponseWriter, r *http.Request, protocol string) {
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
	if run == nil || !matchesRun(r, run) || run.Metadata["protocol"] != protocol {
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
		invalid(w, errors.New("use DELETE on the completion endpoint to stop one turn"))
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
