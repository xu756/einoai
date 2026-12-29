// Package httpapi exposes three wire protocols over one run lifecycle.
// Mount the returned handler behind your authentication and authorization middleware.
package httpapi

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"net/http"
	"net/url"
	"strings"

	"github.com/cloudwego/eino/adk"
	"github.com/cloudwego/eino/schema"
	"github.com/xu756/einoai"
	"github.com/xu756/einoai/aisdk"
	"github.com/xu756/einoai/internal/jsonbody"
	"github.com/xu756/einoai/internal/sse"
	"github.com/xu756/einoai/openai"
	"github.com/xu756/einoai/responses"
)

// Config accepts one agent or a per-request Configure callback. Prefix is an
// optional path such as /api. Model supplies the default model name.
type Config struct {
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
		mux.HandleFunc("POST "+cfg.Prefix+path, func(w http.ResponseWriter, r *http.Request) { h.create(w, r, protocol) })
	}
	session := cfg.Prefix + "/sessions/{session}"
	run := session + "/runs/{run}"
	mux.HandleFunc("GET "+session, h.session(h.current))
	mux.HandleFunc("DELETE "+session, h.session(h.delete))
	mux.HandleFunc("GET "+run, h.session(h.get))
	mux.HandleFunc("POST "+run, h.session(h.resume))
	mux.HandleFunc("DELETE "+run, h.session(h.cancel))
	return http.MaxBytesHandler(mux, cfg.MaxBodyBytes)
}

func (h handler) create(w http.ResponseWriter, r *http.Request, protocol string) {
	async, err := flag(r, "async")
	if err != nil {
		invalid(w, err)
		return
	}
	in, err := decode(protocol, r.Body, h.config.Model)
	if err != nil {
		invalid(w, err)
		return
	}
	sid := openai.ResolveSessionID(openai.ChatCompletionsRequest{}, r.Header.Get("X-Session-ID"), r.URL.Query().Get("sessionId"), in.session)
	if !h.authorize(w, r, sid) {
		return
	}
	req := einoai.CreateRunRequest{
		SessionID: sid, Messages: in.messages, RunOptions: in.options,
		Agent: h.config.Agent, AgenticAgent: h.config.AgenticAgent,
		Metadata: in.settings(),
	}
	if h.config.Configure != nil {
		if err := h.config.Configure(r, &req); err != nil {
			invalid(w, err)
			return
		}
		// Business metadata must not override the settings required for replay.
		metadata := make(map[string]any, len(req.Metadata)+4)
		maps.Copy(metadata, req.Metadata)
		delete(metadata, "response_metadata")
		maps.Copy(metadata, in.settings())
		req.Metadata = metadata
	}
	if req.SessionID != sid && !h.authorize(w, r, req.SessionID) {
		return
	}
	run, err := h.svc.CreateRun(r.Context(), req)
	if err != nil {
		failure(w, err)
		return
	}
	h.headers(w, run)
	if async {
		writeRun(w, http.StatusAccepted, run)
		return
	}
	h.render(w, r, run, in.format, in.stream, -1)
}

func (h handler) headers(w http.ResponseWriter, run *einoai.RunInfo) {
	w.Header().Set("X-Session-ID", run.SessionID)
	w.Header().Set("X-Run-ID", run.RunID)
	w.Header().Set("Location", fmt.Sprintf("%s/sessions/%s/runs/%s", h.config.Prefix, url.PathEscape(run.SessionID), url.PathEscape(run.RunID)))
	w.Header().Set("Cache-Control", "no-store")
}

func (h handler) current(w http.ResponseWriter, r *http.Request) {
	run, err := h.svc.GetRun(r.Context(), r.PathValue("session"))
	if err != nil {
		failure(w, err)
		return
	}
	if run != nil {
		h.headers(w, run)
	}
	writeRun(w, http.StatusOK, run)
}

func (h handler) get(w http.ResponseWriter, r *http.Request) {
	run, err := h.svc.GetRunByID(r.Context(), r.PathValue("session"), r.PathValue("run"))
	if err != nil {
		failure(w, err)
		return
	}
	h.headers(w, run)
	after, err := cursor(r)
	if err != nil {
		invalid(w, err)
		return
	}
	streaming, err := flag(r, "stream")
	if err != nil {
		invalid(w, err)
		return
	}
	result, err := flag(r, "result")
	if err != nil {
		invalid(w, err)
		return
	}
	streaming = streaming || after >= 0 || strings.Contains(r.Header.Get("Accept"), "text/event-stream")
	if streaming && result {
		invalid(w, errors.New("result cannot be combined with streaming or a cursor"))
		return
	}
	if !streaming && !result {
		writeRun(w, http.StatusOK, run)
		return
	}
	f, err := savedFormat(run.Metadata)
	if err != nil {
		invalid(w, err)
		return
	}
	if result {
		if f.protocol == ui {
			invalid(w, errors.New("use stream=true for AI SDK"))
			return
		}
		switch run.Status {
		case einoai.RunStatusQueued, einoai.RunStatusRunning, einoai.RunStatusInterrupted:
			writeRun(w, http.StatusAccepted, run)
			return
		}
	}
	if r.Method == http.MethodHead {
		if streaming {
			sse.Headers(w.Header())
		} else {
			w.Header().Set("Content-Type", "application/json; charset=utf-8")
		}
		return
	}
	h.render(w, r, run, f, streaming, after)
}

func (h handler) resume(w http.ResponseWriter, r *http.Request) {
	var req einoai.ResumeRequest
	if err := jsonbody.Decode(r.Body, &req, true); err != nil {
		invalid(w, err)
		return
	}
	if req.InterruptID == "" {
		invalid(w, errors.New("expected one resume request with interrupt_id"))
		return
	}
	accepted(w, h.svc.ResumeRun(r.Context(), r.PathValue("session"), r.PathValue("run"), req))
}

func (h handler) cancel(w http.ResponseWriter, r *http.Request) {
	accepted(w, h.svc.CancelRun(r.Context(), r.PathValue("session"), r.PathValue("run")))
}

func (h handler) delete(w http.ResponseWriter, r *http.Request) {
	accepted(w, h.svc.DeleteSession(r.Context(), r.PathValue("session")))
}

func (h handler) render(w http.ResponseWriter, r *http.Request, run *einoai.RunInfo, f format, streaming bool, after int64) {
	ctx := r.Context()
	raw, err := h.svc.SubscribeEvents(ctx, einoai.SubscribeRequest{SessionID: run.SessionID, RunID: run.RunID})
	if err != nil {
		failure(w, err)
		return
	}
	defer raw.Close()
	events := clientStream{EventStream: raw, stopAtPause: !streaming && r.Method == http.MethodPost}
	cc := openai.ChatCompletionsRequest{
		Model: f.model, Stream: streaming,
		StreamOptions: &openai.StreamOptions{IncludeUsage: f.includeUsage},
	}
	resp := responses.Request{Model: f.model, Stream: streaming, Metadata: f.metadata}
	if !streaming {
		var body any
		if f.protocol == response {
			body, _, err = responses.Collect(ctx, resp, events)
		} else {
			body, _, err = openai.CollectChatCompletion(ctx, cc, events)
		}
		if errors.Is(err, errInterrupted) {
			current, lookupErr := h.svc.GetRunByID(ctx, run.SessionID, run.RunID)
			if lookupErr != nil {
				failure(w, lookupErr)
				return
			}
			writeRun(w, http.StatusAccepted, current)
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
	writeJSON(w, status, map[string]any{"error": map[string]any{"type": kind, "message": err.Error()}})
}

func writeJSON(w http.ResponseWriter, status int, body any) {
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(body)
}
