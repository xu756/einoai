// Package httpapi exposes three wire protocols over one run lifecycle.
// Mount the returned handler behind your authentication and authorization middleware.
package httpapi

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"maps"
	"net/http"
	"strings"

	"github.com/cloudwego/eino/adk"
	"github.com/cloudwego/eino/schema"
	"github.com/xu756/einoai"
	"github.com/xu756/einoai/aisdk"
	"github.com/xu756/einoai/internal/sse"
	"github.com/xu756/einoai/openai"
	"github.com/xu756/einoai/responses"
)

// Config selects protocol endpoints or a local agent. Prefix is an
// optional path such as /api. Model supplies the default model name.
type Config struct {
	// Each non-nil endpoint selects a native protocol worker for that
	// route. A nil endpoint uses the configured Eino agent.
	ChatCompletions *Endpoint
	Responses       *Endpoint
	UseChat         *Endpoint

	Prefix       string
	Model        string
	Agent        adk.Agent
	AgenticAgent adk.TypedAgent[*schema.AgenticMessage]
	// MaxBodyBytes limits each create or resume request. Zero defaults to 16 MiB.
	MaxBodyBytes int64
	// Authorize checks the resolved session on every operation. A non-nil
	// error denies access with HTTP 403. Authenticate the caller in middleware.
	Authorize func(*http.Request, string) error
	// Configure runs before submission and can set hooks, choose an agent,
	// restrict models or attach metadata. Its validation errors are public.
	Configure func(*http.Request, *einoai.CreateRunRequest) error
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
	for path, protocol := range map[string]string{"/usechat/completions": ui, "/v1/chat/completions": chat, "/v1/responses": response} {
		mux.HandleFunc("POST "+cfg.Prefix+path, func(w http.ResponseWriter, r *http.Request) { h.completion(w, r, protocol) })
		mux.HandleFunc("DELETE "+cfg.Prefix+path, func(w http.ResponseWriter, r *http.Request) { h.stop(w, r, protocol) })
	}
	mux.HandleFunc("GET "+cfg.Prefix+"/usechat/completions/{session}/stream", h.session(h.reconnectUI))
	session := cfg.Prefix + "/sessions/{session}"
	mux.HandleFunc("GET "+session, h.session(h.current))
	mux.HandleFunc("POST "+session, h.session(h.resume))
	mux.HandleFunc("DELETE "+session, h.session(h.delete))
	return http.MaxBytesHandler(mux, cfg.MaxBodyBytes)
}

// The presence of a valid protocol body distinguishes the next turn from a
// refresh. Neither a cursor nor a pinned run ID may accidentally start a run.
func (h handler) completion(w http.ResponseWriter, r *http.Request, protocol string) {
	q := r.URL.Query()
	if q.Has("stream") || q.Has("result") || q.Has("async") || q.Has("starting_after") {
		invalid(w, errors.New("use the protocol body for generation or an empty POST for recovery"))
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
	var in input
	if ep := h.config.endpoint(protocol); ep != nil {
		in, err = decodeNative(protocol, body, h.config.Model, *ep)
	} else {
		in, err = decode(protocol, bytes.NewReader(body), h.config.Model)
	}
	empty := err == io.EOF
	if err != nil && !empty {
		invalid(w, err)
		return
	}
	sid := r.Header.Get("X-Session-ID")
	recoverOnly := empty || after >= 0 || r.Header.Get("X-Run-ID") != ""
	if recoverOnly && sid == "" {
		invalid(w, errors.New("recovery requires X-Session-ID"))
		return
	}
	sid = openai.ResolveSessionID(openai.ChatCompletionsRequest{}, sid, in.session)
	if !h.authorize(w, r, sid) {
		return
	}
	if recoverOnly {
		var requested *bool
		if !empty {
			requested = &in.stream
		}
		h.recoverTurn(w, r, sid, protocol, after, requested)
		return
	}
	// Repeated submissions during an active run are subscriptions. Do not
	// invoke Configure or any application creation hooks a second time.
	active, err := h.svc.GetRun(r.Context(), sid)
	if err != nil {
		failure(w, err)
		return
	}
	if active != nil {
		h.attach(w, r, active, protocol, &in.stream, -1, nil)
		return
	}
	req := einoai.CreateRunRequest{
		SessionID: sid, Messages: in.messages, RunOptions: in.options,
		Agent: h.config.Agent, AgenticAgent: h.config.AgenticAgent,
		Metadata: in.settings(),
	}
	if in.runner != nil {
		req.Agent, req.AgenticAgent, req.Protocol = nil, nil, in.runner
	}
	if h.config.Configure != nil {
		// Provide a fresh reader without letting application hooks rewrite the
		// validated provider request or the request used for session routing.
		r = r.WithContext(r.Context())
		r.Body = io.NopCloser(bytes.NewReader(body))
		if err := h.config.Configure(r, &req); err != nil {
			invalid(w, err)
			return
		}
		// Business metadata must not override the settings required for replay.
		metadata := make(map[string]any, len(req.Metadata)+4)
		maps.Copy(metadata, req.Metadata)
		delete(metadata, "response_metadata")
		delete(metadata, "native")
		delete(metadata, "sampling")
		maps.Copy(metadata, in.settings())
		req.Metadata = metadata
	}
	if req.SessionID != sid && !h.authorize(w, r, req.SessionID) {
		return
	}
	run, err := h.svc.CreateRun(r.Context(), req)
	if errors.Is(err, einoai.ErrRunActive) {
		// A concurrent POST on another instance won the atomic reservation.
		h.recoverTurn(w, r, req.SessionID, protocol, -1, &in.stream)
		return
	}
	if err != nil {
		failure(w, err)
		return
	}
	h.attach(w, r, run, protocol, &in.stream, -1, nil)
}

func (h handler) headers(w http.ResponseWriter, run *einoai.RunInfo) {
	w.Header().Set("X-Session-ID", run.SessionID)
	w.Header().Set("X-Run-ID", run.RunID)
	w.Header().Set("Cache-Control", "no-store")
}

func (h handler) render(w http.ResponseWriter, r *http.Request, run *einoai.RunInfo, f format, after int64, raw einoai.EventStream) {
	ctx := r.Context()
	defer raw.Close()
	if f.native {
		renderNative(w, r, f, after, raw)
		return
	}
	events := clientStream{EventStream: raw, protocol: f.protocol}
	if !f.stream {
		// An old pause in the replay may already have been answered. Only
		// interrupt this JSON request if the worker still needs an answer.
		events.paused = func() (bool, error) {
			current, err := h.svc.GetRunByID(ctx, run.SessionID, run.RunID)
			return current != nil && current.Status == einoai.RunStatusInterrupted, err
		}
	}
	cc := openai.ChatCompletionsRequest{
		Model: f.model, Stream: f.stream,
		StreamOptions: &openai.StreamOptions{IncludeUsage: f.includeUsage},
	}
	resp := responses.Request{Model: f.model, Stream: f.stream, Metadata: f.metadata}
	if f.sampling != nil {
		resp.Temperature = f.sampling.Temperature
		resp.TopP = f.sampling.TopP
		resp.MaxOutputTokens = f.sampling.MaxOutputTokens
	}
	if !f.stream {
		var err error
		var body any
		if f.protocol == response {
			body, _, err = responses.Collect(ctx, resp, events)
		} else {
			body, _, err = openai.CollectChatCompletion(ctx, cc, events)
		}
		if errors.Is(err, errInterrupted) {
			writeJSON(w, http.StatusConflict, map[string]any{"error": map[string]any{
				"message": "agent is waiting for confirmation", "type": "invalid_request_error", "code": "run_interrupted", "param": nil,
			}})
			return
		}
		if err != nil {
			failure(w, err)
			return
		}
		writeJSON(w, http.StatusOK, body)
		return
	}
	if f.protocol == ui {
		aisdk.SetEventStreamHeaders(w.Header())
	} else {
		sse.Headers(w.Header())
	}
	out := sse.WithCursor(w, after)
	flush := func() { _ = http.NewResponseController(w).Flush() }
	// Once streaming starts the encoder owns protocol errors. Never append JSON.
	switch f.protocol {
	case ui:
		_, _ = aisdk.WriteEventStreamTo(ctx, out, flush, events)
	case chat:
		_, _ = openai.WriteChatCompletionStreamTo(ctx, out, flush, cc, events)
	case response:
		_, _ = responses.WriteStreamTo(ctx, out, flush, resp, events)
	}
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
		writeError(w, http.StatusNotFound, err)
	case errors.Is(err, einoai.ErrRunActive), errors.Is(err, einoai.ErrNotInterrupted):
		writeError(w, http.StatusConflict, err)
	case errors.Is(err, einoai.ErrInvalidTarget):
		invalid(w, err)
	default:
		writeError(w, http.StatusInternalServerError, errRunFailed)
	}
}

func writeError(w http.ResponseWriter, status int, err error) {
	kind := "invalid_request_error"
	if status >= 500 {
		kind = "server_error"
	}
	writeJSON(w, status, map[string]any{"error": map[string]any{"type": kind, "message": err.Error(), "param": nil, "code": nil}})
}

func writeJSON(w http.ResponseWriter, status int, body any) {
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(body)
}
