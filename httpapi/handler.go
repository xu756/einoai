// Package httpapi exposes three wire protocols over one run lifecycle.
// Mount the returned handler behind your authentication and authorization middleware.
package httpapi

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"

	"github.com/cloudwego/eino/adk"
	"github.com/cloudwego/eino/schema"
	"github.com/xu756/einoai"
	"github.com/xu756/einoai/aisdk"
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
	// Configure runs before submission and can set hooks, choose an agent,
	// restrict models or attach metadata. Keep the protocol settings intact.
	Configure func(*http.Request, *einoai.CreateRunRequest) error
}

type handler struct {
	svc    einoai.ResumableService
	config Config
}

func New(svc einoai.ResumableService, cfg Config) http.Handler {
	cfg.Prefix = strings.TrimRight(cfg.Prefix, "/")
	h := handler{svc: svc, config: cfg}
	mux := http.NewServeMux()
	for path, protocol := range map[string]string{"/usechat/completions": ui, "/v1/chat/completions": chat, "/v1/responses": response} {
		mux.HandleFunc("POST "+cfg.Prefix+path, func(w http.ResponseWriter, r *http.Request) { h.create(w, r, protocol) })
	}
	session := cfg.Prefix + "/sessions/{session}"
	run := session + "/runs/{run}"
	mux.HandleFunc("GET "+session, h.current)
	mux.HandleFunc("DELETE "+session, h.delete)
	mux.HandleFunc("GET "+run, h.get)
	mux.HandleFunc("POST "+run, h.resume)
	mux.HandleFunc("DELETE "+run, h.cancel)
	return mux
}

func (h handler) create(w http.ResponseWriter, r *http.Request, protocol string) {
	in, err := decode(protocol, r.Body)
	if err != nil {
		invalid(w, err)
		return
	}
	if in.model == "" {
		in.model = h.config.Model
	}
	sid := openai.ResolveSessionID(openai.ChatCompletionsRequest{}, r.Header.Get("X-Session-ID"), r.URL.Query().Get("sessionId"), in.session)
	req := einoai.CreateRunRequest{SessionID: sid, Messages: in.messages, Agent: h.config.Agent, AgenticAgent: h.config.AgenticAgent, RunOptions: in.options, Metadata: in.settings()}
	if h.config.Configure != nil {
		if err := h.config.Configure(r, &req); err != nil {
			invalid(w, err)
			return
		}
	}
	if req.SessionID == "" || req.SessionID == "." || req.SessionID == ".." || strings.ContainsAny(req.SessionID, "/\r\n") {
		invalid(w, errors.New("invalid session ID"))
		return
	}
	run, err := h.svc.CreateRun(r.Context(), req)
	if err != nil {
		failure(w, err)
		return
	}
	h.headers(w, run)
	if r.URL.Query().Get("async") == "true" {
		writeJSON(w, http.StatusAccepted, map[string]any{"run": run})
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
	writeJSON(w, http.StatusOK, map[string]any{"run": run})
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
	if after < 0 && r.URL.Query().Get("stream") != "true" && !strings.Contains(r.Header.Get("Accept"), "text/event-stream") {
		writeJSON(w, http.StatusOK, map[string]any{"run": run})
		return
	}
	f, err := savedFormat(run.Metadata)
	if err != nil {
		invalid(w, err)
		return
	}
	h.render(w, r, run, f, true, after)
}

func (h handler) resume(w http.ResponseWriter, r *http.Request) {
	var req einoai.ResumeRequest
	d := json.NewDecoder(r.Body)
	d.DisallowUnknownFields()
	if err := d.Decode(&req); err != nil {
		invalid(w, err)
		return
	}
	if req.InterruptID == "" || d.Decode(new(any)) != io.EOF {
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
	events, err := h.svc.SubscribeEvents(ctx, einoai.SubscribeRequest{SessionID: run.SessionID, RunID: run.RunID})
	if err != nil {
		failure(w, err)
		return
	}
	defer events.Close()
	cc := openai.ChatCompletionsRequest{Model: f.model, Stream: streaming, StreamOptions: &openai.StreamOptions{IncludeUsage: f.includeUsage}}
	resp := responses.Request{Model: f.model, Stream: streaming, Metadata: f.metadata}
	if !streaming {
		var body any
		if f.protocol == response {
			body, _, err = responses.Collect(ctx, resp, events)
		} else {
			body, _, err = openai.CollectChatCompletion(ctx, cc, events)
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
func invalid(w http.ResponseWriter, err error) { writeError(w, http.StatusBadRequest, err) }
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
		writeError(w, http.StatusInternalServerError, err)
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
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(body)
}
