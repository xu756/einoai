package httpapi

import (
	"errors"
	"mime"
	"net/http"
	"strconv"
	"strings"

	"github.com/xu756/einoai"
)

func matchesRun(r *http.Request, run *einoai.RunInfo) bool {
	expected := r.Header.Get("X-Run-ID")
	return expected == "" || expected == run.RunID
}

func (h handler) recoverTurn(w http.ResponseWriter, r *http.Request, sid, protocol string, after int64, requested *bool) {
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
			if after >= 0 && len(saved.Frames) == 0 {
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
	h.attach(w, r, run, protocol, requested, after, saved)
}

func (h handler) attach(w http.ResponseWriter, r *http.Request, run *einoai.RunInfo, protocol string, requested *bool, after int64, saved *einoai.RunResult) {
	f, err := savedFormat(run.Metadata)
	if err != nil || f.protocol != protocol {
		// AI SDK exposes tool and reasoning events. A different wire adapter
		// must not make those visible on a Chat or Responses turn.
		writeError(w, http.StatusConflict, errors.New("use the original protocol for this turn"))
		return
	}
	if requested != nil {
		f.stream = *requested
	} else if protocol != ui {
		f.stream = preferStream(r.Header.Get("Accept"), f.stream)
	}
	if after >= 0 {
		f.stream = true
	}
	var events einoai.EventStream
	if saved != nil {
		if f.native && len(saved.Frames) == 0 {
			// Older storage implementations may only have saved assistant text.
			// Never pretend a tool-only response had an empty text result.
			if len(saved.Output) == 0 || einoai.IsToolStep(saved.FinishReason) {
				failure(w, errRunFailed)
				return
			}
			f.native = false
		}
		events, err = einoai.ReplayResult(r.Context(), saved)
	} else {
		events, err = h.svc.SubscribeEvents(r.Context(), einoai.SubscribeRequest{SessionID: run.SessionID, RunID: run.RunID})
	}
	if err != nil {
		failure(w, err)
		return
	}
	h.headers(w, run)
	h.render(w, r, run, f, after, events)
}

// Browsers normally send */*. Preserve the original representation unless
// the client explicitly asks for SSE or JSON on an empty POST.
func preferStream(accept string, original bool) bool {
	best := 0.0
	for _, part := range strings.Split(accept, ",") {
		kind, params, err := mime.ParseMediaType(strings.TrimSpace(part))
		if err != nil || (kind != "text/event-stream" && kind != "application/json") {
			continue
		}
		q := 1.0
		if raw, ok := params["q"]; ok {
			q, err = strconv.ParseFloat(raw, 64)
			if err != nil || q > 1 {
				continue
			}
		}
		if q > best {
			best = q
			original = kind == "text/event-stream"
		}
	}
	return original
}

// DefaultChatTransport probes only for active UI streams. Unlike an empty
// POST, this must not resurrect an already completed assistant message.
func (h handler) reconnectUI(w http.ResponseWriter, r *http.Request) {
	after, err := cursor(r)
	if err != nil {
		invalid(w, err)
		return
	}
	run, err := h.svc.GetRun(r.Context(), r.PathValue("session"))
	if err != nil {
		failure(w, err)
		return
	}
	if run == nil || run.Metadata["protocol"] != ui || !matchesRun(r, run) {
		w.Header().Set("Cache-Control", "no-store")
		w.WriteHeader(http.StatusNoContent)
		return
	}
	h.attach(w, r, run, ui, nil, after, nil)
}
