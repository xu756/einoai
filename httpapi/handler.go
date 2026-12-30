// Package httpapi exposes AG-UI over HTTP and SSE.
// Mount the returned handler behind your authentication and authorization middleware.
package httpapi

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strings"

	"github.com/cloudwego/eino/adk"
	"github.com/cloudwego/eino/schema"
	"github.com/xu756/einoai"
	"github.com/xu756/einoai/agui"
)

// Config selects one Eino agent, optionally per request. Prefix is an
// optional path such as /api. Configure the model on the Eino agent.
type Config struct {
	Prefix       string
	Visibility   agui.Visibility
	Agent        adk.Agent
	AgenticAgent adk.TypedAgent[*schema.AgenticMessage]
	// MaxBodyBytes limits each create or resume request. Zero defaults to 16 MiB.
	MaxBodyBytes int64
	// Authorize checks the resolved session on every operation. A non-nil
	// error denies access with HTTP 403. Authenticate the caller in middleware.
	Authorize func(*http.Request, string) error
	// Configure binds the agent and hooks on both create and resume. On resume
	// the checkpoint is authoritative for the original input and task metadata.
	// Use OnStarted for non-repeatable work. Validation errors are public.
	Configure func(*http.Request, *agui.RunAgentInput, *einoai.CreateRunRequest) error
	// LoadLatest returns the latest completed RunResult saved by the application.
	// Called only for recovery on a Redis miss. Return (nil,nil) for no result.
	LoadLatest func(ctx context.Context, sessionID string) (*einoai.RunResult, error)
	// AfterStop cleans up just the stopped turn. AfterDelete cleans up the
	// session. Both run synchronously after Redis removal and should be idempotent.
	AfterStop   func(ctx context.Context, sessionID, runID string) error
	AfterDelete func(ctx context.Context, sessionID string) error
}

type handler struct {
	svc    einoai.ResumableService
	config Config
}

func New(svc einoai.ResumableService, cfg Config) http.Handler {
	cfg.Prefix = strings.TrimRight(cfg.Prefix, "/")
	if cfg.MaxBodyBytes <= 0 {
		cfg.MaxBodyBytes = 16 << 20
	}
	h := handler{svc: svc, config: cfg}
	mux := http.NewServeMux()
	mux.HandleFunc("POST "+cfg.Prefix+"/agent", h.agent)
	mux.HandleFunc("DELETE "+cfg.Prefix+"/agent", h.stop)
	mux.HandleFunc("DELETE "+cfg.Prefix+"/sessions/{session}", h.session(h.delete))
	return http.MaxBytesHandler(mux, cfg.MaxBodyBytes)
}

func accepted(w http.ResponseWriter, err error) {
	if err != nil {
		failure(w, err)
		return
	}
	writeJSON(w, http.StatusAccepted, map[string]bool{"ok": true})
}

func invalid(w http.ResponseWriter, err error) {
	var limit *http.MaxBytesError
	if errors.As(err, &limit) {
		writeError(w, http.StatusRequestEntityTooLarge, err)
		return
	}
	writeError(w, http.StatusBadRequest, err)
}

func failure(w http.ResponseWriter, err error) {
	switch {
	case errors.Is(err, context.Canceled):
		return
	case errors.Is(err, einoai.ErrRunNotFound):
		writeError(w, http.StatusNotFound, einoai.ErrRunNotFound)
	case errors.Is(err, einoai.ErrRunActive):
		writeError(w, http.StatusConflict, einoai.ErrRunActive)
	case errors.Is(err, einoai.ErrCheckpoint), errors.Is(err, einoai.ErrNotInterrupted):
		writeError(w, http.StatusConflict, err)
	case errors.Is(err, einoai.ErrInvalidTarget):
		invalid(w, einoai.ErrInvalidTarget)
	default:
		writeError(w, http.StatusInternalServerError, errRunFailed)
	}
}

func writeError(w http.ResponseWriter, status int, err error) {
	writeJSON(w, status, map[string]string{"error": err.Error()})
}

func writeJSON(w http.ResponseWriter, status int, body any) {
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(body)
}

// Only an empty POST reattaches without an AG-UI run input. A resume always
// identifies a fresh public run on the same authenticated thread.
func (h handler) agent(w http.ResponseWriter, r *http.Request) {
	if len(r.URL.Query()) != 0 {
		invalid(w, errors.New("use an AG-UI request or an empty POST"))
		return
	}
	after, err := cursor(r)
	if err != nil {
		invalid(w, err)
		return
	}
	body, err := io.ReadAll(r.Body)
	if err != nil {
		invalid(w, err)
		return
	}
	sid := r.Header.Get("X-Session-ID")
	if len(bytes.TrimSpace(body)) == 0 {
		if h.authorize(w, r, sid) {
			h.recoverTurn(w, r, sid, after)
		}
		return
	}
	if after >= 0 || r.Header.Get("X-Run-ID") != "" {
		invalid(w, errors.New("use an empty POST to recover a run"))
		return
	}
	in, err := agui.Decode(bytes.NewReader(body))
	if err != nil {
		invalid(w, err)
		return
	}
	if sid != "" && sid != in.ThreadID {
		invalid(w, errors.New("threadId conflicts with X-Session-ID"))
		return
	}
	sid = in.ThreadID
	if !h.authorize(w, r, sid) {
		return
	}
	ctx := r.Context()
	current, err := h.svc.LatestRun(ctx, sid)
	if err != nil {
		failure(w, err)
		return
	}
	if current != nil && current.ExchangeID == in.RunID {
		// A retry of an accepted answer can encounter a second pause. Only
		// an answer to the current pause requires a fresh public run ID.
		if in.AnswersCurrent(current.Interrupt) {
			writeError(w, http.StatusConflict, errors.New("use a new runId to resume"))
			return
		}
		h.attach(w, r, current, -1, false, nil)
		return
	}
	var answer einoai.ResumeRequest
	resuming := len(in.Resume) > 0
	if resuming {
		if current == nil || current.Interrupt == nil {
			failure(w, einoai.ErrNotInterrupted)
			return
		}
		answer, err = in.Answer(current.Interrupt)
		if err != nil {
			if errors.Is(err, einoai.ErrNotInterrupted) {
				failure(w, err)
			} else {
				invalid(w, err)
			}
			return
		}
	} else if current != nil && (current.Status == einoai.RunStatusQueued || current.Status == einoai.RunStatusRunning || current.Status == einoai.RunStatusInterrupted) {
		failure(w, einoai.ErrRunActive)
		return
	}
	req := einoai.CreateRunRequest{
		SessionID: sid, ExchangeID: in.RunID, Agent: h.config.Agent, AgenticAgent: h.config.AgenticAgent,
		Metadata: map[string]any{},
	}
	if resuming {
		req.Metadata = current.Metadata
	} else {
		req.InitialEvents = in.Snapshots()
		req.Messages, err = in.MessagesForAgent()
		if err != nil {
			invalid(w, err)
			return
		}
	}
	req.RunOptions, err = in.Options()
	if err != nil {
		invalid(w, err)
		return
	}
	if h.config.Configure != nil {
		r = r.WithContext(ctx)
		r.Body = io.NopCloser(bytes.NewReader(body))
		if err = h.config.Configure(r, &in, &req); err != nil {
			invalid(w, err)
			return
		}
	}
	if req.SessionID != sid || req.ExchangeID != in.RunID {
		invalid(w, errors.New("cannot change threadId or runId"))
		return
	}
	if (req.Agent == nil) == (req.AgenticAgent == nil) {
		failure(w, errRunFailed)
		return
	}
	var run *einoai.RunInfo
	if resuming {
		answer.Execution = req
		if err = h.svc.ResumeRun(ctx, sid, current.RunID, answer); err == nil {
			run, err = h.svc.GetRunByID(ctx, sid, current.RunID)
		}
	} else {
		if len(req.Messages) == 0 {
			invalid(w, errors.New("no usable messages"))
			return
		}
		if req.Metadata == nil {
			req.Metadata = map[string]any{}
		}
		req.Metadata["protocol"] = "ag-ui"
		req.Metadata["parent_run_id"] = in.ParentRunID
		var names []string
		for _, t := range in.Tools {
			names = append(names, t.Name)
		}
		data, _ := json.Marshal(names)
		req.Metadata["frontend_tools"] = string(data)
		run, err = h.svc.CreateRun(ctx, req)
	}
	if errors.Is(err, einoai.ErrRunActive) || errors.Is(err, einoai.ErrNotInterrupted) {
		// Concurrent retries can subscribe to the exact winning exchange only.
		latest, readErr := h.svc.LatestRun(ctx, sid)
		if readErr == nil && latest != nil && latest.ExchangeID == in.RunID {
			run, err = latest, nil
		}
	}
	if err != nil {
		failure(w, err)
		return
	}
	if run == nil || run.ExchangeID != in.RunID {
		failure(w, einoai.ErrRunActive)
		return
	}
	h.attach(w, r, run, -1, false, nil)
}
