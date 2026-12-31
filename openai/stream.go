package openai

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"

	"github.com/xu756/einoai"
	"github.com/xu756/einoai/internal/clienttools"
	"github.com/xu756/einoai/internal/sse"

	"github.com/cloudwego/eino/schema"
)

type chatCompletionChunk struct {
	ID           string   `json:"id"`
	Object       string   `json:"object"`
	Created      int64    `json:"created"`
	Model        string   `json:"model"`
	Choices      []choice `json:"choices"`
	Usage        *usage   `json:"usage,omitempty"`
	IncludeUsage bool     `json:"-"`
}

type choice struct {
	Index        int   `json:"index"`
	Delta        delta `json:"delta"`
	FinishReason any   `json:"finish_reason"`
	Logprobs     any   `json:"logprobs"`
}

type delta struct {
	ToolCalls []ToolCall `json:"tool_calls,omitempty"`
	Role      string     `json:"role,omitempty"`
	Content   string     `json:"content,omitempty"`
}

type usage struct {
	PromptTokens            int                     `json:"prompt_tokens"`
	CompletionTokens        int                     `json:"completion_tokens"`
	TotalTokens             int                     `json:"total_tokens"`
	PromptTokensDetails     promptTokensDetails     `json:"prompt_tokens_details,omitempty"`
	CompletionTokensDetails completionTokensDetails `json:"completion_tokens_details,omitempty"`
}

type promptTokensDetails struct {
	CachedTokens int `json:"cached_tokens,omitempty"`
}

type completionTokensDetails struct {
	ReasoningTokens int `json:"reasoning_tokens,omitempty"`
}

type streamState struct {
	tools        clienttools.Tracker
	completionID string
	created      int64
	modelName    string
	includeUsage bool
	failed       bool
}

// FlushFunc flushes buffered stream data to the client.
type FlushFunc func()

type chatCompletionStreamWriter struct {
	writer io.Writer
	flush  FlushFunc
}

// SetChatCompletionStreamHeaders sets OpenAI-compatible SSE headers.
func SetChatCompletionStreamHeaders(header http.Header) {
	sse.Headers(header)
}

// WriteChatCompletionStreamErrorTo writes an OpenAI-compatible SSE error and
// terminal [DONE] marker. It is intended for failures that happen before an
// EventStream can be created.
func WriteChatCompletionStreamErrorTo(writer io.Writer, flush FlushFunc, err error) error {
	return (chatCompletionStreamWriter{writer: writer, flush: flush}).writeStreamError(err)
}

// WriteChatCompletionStreamTo writes OpenAI-compatible SSE chunks to any writer.
//
// The returned result contains complete or partial Eino output, cumulative token
// usage, and the terminal finish reason. Internal messages are not written into
// the OpenAI wire protocol; callers can persist them after the stream finishes.
func WriteChatCompletionStreamTo(ctx context.Context, writer io.Writer, flush FlushFunc, req ChatCompletionsRequest, stream einoai.EventStream) (*einoai.StreamResult, error) {
	out := chatCompletionStreamWriter{writer: writer, flush: flush}
	var state *streamState
	return sse.Forward(ctx, stream, func(ev *einoai.RunEvent) (bool, error) {
		if state == nil {
			state = newStreamState(req, ev)
			if err := out.writeChunk(state.chunk([]choice{{Index: 0, Delta: delta{Role: "assistant"}}}, nil)); err != nil {
				return false, err
			}
		}
		return writeEvent(out, state, ev)
	}, out.writeDone, out.writeStreamError)
}

func newStreamState(req ChatCompletionsRequest, first *einoai.RunEvent) *streamState {
	id, created := first.RunID, first.CreatedAt
	if id == "" {
		id = fmt.Sprint(time.Now().UnixNano())
	}
	if created.IsZero() {
		created = time.Now()
	}
	s := &streamState{
		completionID: "chatcmpl-" + id,
		created:      created.Unix(),
		modelName:    req.Model,
		includeUsage: req.StreamOptions != nil && req.StreamOptions.IncludeUsage,
	}
	for _, tool := range req.Tools {
		name, _ := tool.Function["name"].(string)
		s.tools.Declare(name)
	}
	return s
}

func (s *streamState) chunk(choices []choice, u *usage) chatCompletionChunk {
	return chatCompletionChunk{
		ID:           s.completionID,
		Object:       "chat.completion.chunk",
		Created:      s.created,
		Model:        s.modelName,
		Choices:      choices,
		Usage:        u,
		IncludeUsage: s.includeUsage,
	}
}

func (c chatCompletionChunk) MarshalJSON() ([]byte, error) {
	if c.IncludeUsage {
		type chunkWithUsage struct {
			ID      string   `json:"id"`
			Object  string   `json:"object"`
			Created int64    `json:"created"`
			Model   string   `json:"model"`
			Choices []choice `json:"choices"`
			Usage   *usage   `json:"usage"`
		}
		return json.Marshal(chunkWithUsage{
			ID:      c.ID,
			Object:  c.Object,
			Created: c.Created,
			Model:   c.Model,
			Choices: c.Choices,
			Usage:   c.Usage,
		})
	}
	type chunkWithoutUsage struct {
		ID      string   `json:"id"`
		Object  string   `json:"object"`
		Created int64    `json:"created"`
		Model   string   `json:"model"`
		Choices []choice `json:"choices"`
		Usage   *usage   `json:"usage,omitempty"`
	}
	return json.Marshal(chunkWithoutUsage{
		ID:      c.ID,
		Object:  c.Object,
		Created: c.Created,
		Model:   c.Model,
		Choices: c.Choices,
		Usage:   c.Usage,
	})
}

// CollectChatCompletion aggregates the protocol-level final response while also
// returning the complete Eino output messages. Intermediate tool steps stay internal.
func CollectChatCompletion(ctx context.Context, req ChatCompletionsRequest, stream einoai.EventStream) (map[string]any, []*schema.Message, error) {
	var output []*schema.Message
	var content strings.Builder
	var finalUsage *usage
	var streamErr error
	var state *streamState
	finishReason := "stop"
	var calls []clienttools.Call
collect:
	for {
		ev, err := stream.Next(ctx)
		if err == io.EOF {
			if streamErr != nil {
				return nil, output, streamErr
			}
			return nil, output, io.ErrUnexpectedEOF
		}
		if err != nil {
			return nil, output, err
		}
		if ev == nil {
			continue
		}
		if state == nil {
			state = newStreamState(req, ev)
		}
		state.tools.Observe(ev)
		switch ev.Type {
		case einoai.EventTextDelta:
			data, _ := einoai.DecodeEventData[einoai.TextData](ev)
			content.WriteString(data.Delta)
		case einoai.EventReasoningDelta, einoai.EventToolCall, einoai.EventToolResult:
			// Chat Completions has no standard server-executed agent-step or raw
			// reasoning event. Keep those details in FinishData.Output instead of
			// leaking provider-specific fields into the OpenAI wire response.
		case einoai.EventFinish:
			data, ok := einoai.DecodeEventData[einoai.FinishData](ev)
			if !ok {
				return nil, output, errors.New("invalid finish event")
			}
			if streamErr == nil && (data.FinishReason == "error" || data.FinishReason == "failed") {
				streamErr = errors.New("agent failed")
			}
			if einoai.IsToolStep(data.FinishReason) {
				continue
			}
			if data.FinishReason != "" {
				finishReason = normalizeFinishReason(data.FinishReason)
			}
			if data.Usage != nil {
				finalUsage = convertUsage(data.Usage)
			}
			calls = state.tools.Final(data)
			if data.Output != nil {
				output = data.Output
			}
			break collect
		case einoai.EventError:
			data, _ := einoai.DecodeEventData[einoai.ErrorData](ev)
			streamErr = fmt.Errorf("%s", data.Message)
		}
	}
	if streamErr != nil {
		return nil, output, streamErr
	}
	message := map[string]any{
		"role":    "assistant",
		"content": content.String(), "refusal": nil, "annotations": []any{},
	}
	if len(calls) > 0 {
		finishReason = "tool_calls"
		if content.Len() == 0 {
			message["content"] = nil
		}
		tools := make([]ToolCall, 0, len(calls))
		for _, c := range calls {
			tools = append(tools, ToolCall{ID: c.ID, Type: "function", Function: FunctionCall{Name: c.Name, Arguments: c.Arguments}})
		}
		message["tool_calls"] = tools
	}
	body := map[string]any{
		"id":      state.completionID,
		"object":  "chat.completion",
		"created": state.created,
		"model":   req.Model,
		"choices": []map[string]any{{
			"index":   0,
			"message": message, "logprobs": nil,
			"finish_reason": finishReason,
		}},
	}
	if finalUsage != nil {
		body["usage"] = finalUsage
	}
	return body, output, nil
}

func writeEvent(w chatCompletionStreamWriter, state *streamState, ev *einoai.RunEvent) (bool, error) {
	state.tools.Observe(ev)
	d := delta{}
	var finishReason any

	switch ev.Type {
	case einoai.EventTextDelta:
		data, _ := einoai.DecodeEventData[einoai.TextData](ev)
		d.Content = data.Delta
	case einoai.EventReasoningStart, einoai.EventReasoningDelta, einoai.EventReasoningEnd,
		einoai.EventToolCall, einoai.EventToolResult:
		// Eino agent reasoning and server-executed tools are internal agent
		// steps. Chat Completions does not define a provider-executed tool-step
		// lifecycle, so these are intentionally omitted from the wire stream.
		return false, nil
	case einoai.EventFinish:
		data, _ := einoai.DecodeEventData[einoai.FinishData](ev)
		finishReason = normalizeFinishReason(data.FinishReason)
		// Tool calls are executed inside the Eino agent. An intermediate
		// tool_calls finish marker would prematurely terminate an OpenAI client
		// choice, so only the terminal agent step gets a finish_reason.
		if finishReason == "tool_calls" {
			return false, nil
		}
		// A run failure is sent as an OpenAI-compatible error payload first. The
		// following internal finish event only exists so we can collect the exact
		// Eino output messages; do not leak the internal "error" reason as an
		// invalid ChatCompletion finish_reason.
		if state.failed {
			return true, nil
		}
		for index, call := range state.tools.Final(data) {
			finishReason = "tool_calls"
			for i, args := range call.Deltas {
				tc := ToolCall{Index: &index, Function: FunctionCall{Arguments: args}}
				if i == 0 {
					tc.ID, tc.Type, tc.Function.Name = call.ID, "function", call.Name
				}
				part := delta{ToolCalls: []ToolCall{tc}}
				if err := w.writeChunk(state.chunk([]choice{{Index: 0, Delta: part}}, nil)); err != nil {
					return false, err
				}
			}
		}
		if state.includeUsage {
			if err := w.writeChunk(state.chunk([]choice{{Index: 0, Delta: d, FinishReason: finishReason}}, nil)); err != nil {
				return false, err
			}
			if err := w.writeChunk(state.chunk([]choice{}, convertUsage(data.Usage))); err != nil {
				return false, err
			}
			return true, nil
		}
	case einoai.EventError:
		data, _ := einoai.DecodeEventData[einoai.ErrorData](ev)
		if err := w.writeErrorData(data.Message); err != nil {
			return false, err
		}
		state.failed = true
		return false, nil
	default:
		return false, nil
	}

	if err := w.writeChunk(state.chunk([]choice{{Index: 0, Delta: d, FinishReason: finishReason}}, nil)); err != nil {
		return false, err
	}
	return ev.Type == einoai.EventFinish, nil
}

func normalizeFinishReason(reason string) string {
	switch reason {
	case "", "stop":
		return "stop"
	case "length", "max_output_tokens":
		return "length"
	case "tool_calls", "tool-calls":
		return "tool_calls"
	case "content_filter", "content-filter":
		return "content_filter"
	case "function_call", "function-call":
		return "function_call"
	default:
		// Internal reasons such as cancelled/error are not valid OpenAI
		// ChatCompletion finish reasons. Error runs are handled separately;
		// cancellation is represented as an ordinary stopped stream.
		return "stop"
	}
}

func convertUsage(u *schema.TokenUsage) *usage {
	normalized := einoai.NormalizeTokenUsage(u)
	if normalized == nil {
		return nil
	}
	return &usage{
		PromptTokens:     normalized.InputTokens,
		CompletionTokens: normalized.OutputTokens,
		TotalTokens:      normalized.TotalTokens,
		PromptTokensDetails: promptTokensDetails{
			CachedTokens: normalized.CachedInputTokens,
		},
		CompletionTokensDetails: completionTokensDetails{
			ReasoningTokens: normalized.ReasoningTokens,
		},
	}
}

func (w chatCompletionStreamWriter) writeChunk(chunk chatCompletionChunk) error {
	return sse.Write(w.writer, w.flush, "", chunk)
}
func (w chatCompletionStreamWriter) writeDone() error {
	return sse.Write(w.writer, w.flush, "", nil)
}
func (w chatCompletionStreamWriter) writeErrorData(message string) error {
	return sse.Write(w.writer, w.flush, "", map[string]any{"error": map[string]any{"message": message, "type": "server_error", "code": nil, "param": nil}})
}

func (w chatCompletionStreamWriter) writeStreamError(err error) error {
	if err == nil {
		return nil
	}
	if writeErr := w.writeErrorData(err.Error()); writeErr != nil {
		return writeErr
	}
	return w.writeDone()
}
