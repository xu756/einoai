package httpapi

import (
	"context"
	"errors"
	"io"
	"net/http"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/xu756/einoai"
)

// Only expose the settings used on the wire. Hooks can still use private
// metadata and read the upstream failure on the original RunInfo.
func writeRun(w http.ResponseWriter, status int, run *einoai.RunInfo) {
	var visible *einoai.RunInfo
	if run != nil {
		copyRun := *run
		copyRun.Metadata = nil
		if f, err := savedFormat(run.Metadata); err == nil {
			copyRun.Metadata = f.settings()
			delete(copyRun.Metadata, "wire_options")
		}
		if run.Error != "" {
			copyRun.Error = errRunFailed.Error()
		}
		visible = &copyRun
	}
	writeJSON(w, status, map[string]any{"run": visible})
}

func (h handler) authorize(w http.ResponseWriter, r *http.Request, sid string) bool {
	if sid == "" || strings.TrimSpace(sid) != sid || sid == "." || sid == ".." ||
		strings.ContainsAny(sid, "/\\") || !utf8.ValidString(sid) || strings.IndexFunc(sid, unicode.IsControl) >= 0 {
		invalid(w, errors.New("invalid session ID"))
		return false
	}
	if check := h.config.Authorize; check != nil && check(r, sid) != nil {
		writeError(w, http.StatusForbidden, errors.New("session access denied"))
		return false
	}
	return true
}

func (h handler) session(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if sid := r.Header.Get("X-Session-ID"); sid != "" && sid != r.PathValue("session") {
			invalid(w, errors.New("conflicting session IDs"))
			return
		}
		if h.authorize(w, r, r.PathValue("session")) {
			next(w, r)
		}
	}
}

var (
	errInterrupted = errors.New("run interrupted")
	errRunFailed   = errors.New("run failed")
)

// Keep internal provider and storage errors out of all three HTTP formats.
// A live JSON caller needs the interrupt immediately. A replay already has
// an answer for every earlier pause and must read through those events.
type clientStream struct {
	einoai.EventStream
	paused   func() (bool, error)
	protocol string
}

func (s clientStream) Next(ctx context.Context) (*einoai.RunEvent, error) {
	ev, err := s.EventStream.Next(ctx)
	if err != nil {
		if errors.Is(err, einoai.ErrRunNotFound) {
			if s.paused != nil {
				return nil, einoai.ErrRunNotFound
			}
			// Chat has no cancellation finish_reason. Do not report a
			// successful stop for an output which was explicitly discarded.
			if s.protocol == chat {
				return nil, errors.New("run is no longer available")
			}
			return &einoai.RunEvent{Type: einoai.EventFinish, Data: einoai.FinishData{FinishReason: "cancelled"}}, nil
		}
		if err == io.EOF || errors.Is(err, context.Canceled) {
			return nil, err
		}
		return nil, errRunFailed
	}
	if ev != nil {
		switch ev.Type {
		case einoai.EventInterrupted:
			if s.paused != nil {
				waiting, err := s.paused()
				if err != nil {
					return nil, errRunFailed
				}
				if waiting {
					return nil, errInterrupted
				}
			}
		case einoai.EventError:
			safe := *ev
			safe.Data = einoai.ErrorData{Message: errRunFailed.Error()}
			return &safe, nil
		}
	}
	return ev, nil
}
