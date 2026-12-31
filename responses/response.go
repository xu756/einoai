package responses

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"

	"github.com/xu756/einoai"
	"github.com/xu756/einoai/internal/clienttools"
	"github.com/xu756/einoai/internal/sse"
)

// Response contains assistant text and client function calls. Server tools and
// reasoning stay in StreamResult.Output for the application.
type Response struct {
	ID                 string             `json:"id"`
	Object             string             `json:"object"`
	CreatedAt          int64              `json:"created_at"`
	Model              string             `json:"model"`
	Status             string             `json:"status"`
	Output             []Message          `json:"output"`
	Usage              *Usage             `json:"usage"`
	Error              *ResponseError     `json:"error"`
	IncompleteDetails  *IncompleteDetails `json:"incomplete_details"`
	Metadata           map[string]string  `json:"metadata"`
	Store              bool               `json:"store"`
	AccessPrograms     any                `json:"access_programs"`
	Background         bool               `json:"background"`
	Instructions       *string            `json:"instructions"`
	ParallelToolCalls  bool               `json:"parallel_tool_calls"`
	ToolChoice         any                `json:"tool_choice"`
	Tools              []any              `json:"tools"`
	Temperature        *float64           `json:"temperature"`
	TopP               *float64           `json:"top_p"`
	MaxOutputTokens    *int               `json:"max_output_tokens"`
	PreviousResponseID *string            `json:"previous_response_id"`
	Reasoning          any                `json:"reasoning"`
	Text               map[string]any     `json:"text"`
	Truncation         string             `json:"truncation"`
	TopLogprobs        int                `json:"top_logprobs"`
}
type ResponseError struct {
	Code    string `json:"code"`
	Message string `json:"message"`
}
type IncompleteDetails struct {
	Reason string `json:"reason"`
}
type Message struct {
	ID        string       `json:"id"`
	Type      string       `json:"type"`
	Role      string       `json:"role,omitempty"`
	Name      string       `json:"name,omitempty"`
	CallID    string       `json:"call_id,omitempty"`
	Arguments *string      `json:"arguments,omitempty"`
	Status    string       `json:"status"`
	Content   []OutputText `json:"content,omitzero"`
}
type OutputText struct {
	Type        string `json:"type"`
	Text        string `json:"text"`
	Annotations []any  `json:"annotations"`
	Logprobs    []any  `json:"logprobs"`
}
type Usage struct {
	InputTokens        int `json:"input_tokens"`
	InputTokensDetails struct {
		CachedTokens int `json:"cached_tokens"`
	} `json:"input_tokens_details"`
	OutputTokens        int `json:"output_tokens"`
	OutputTokensDetails struct {
		ReasoningTokens int `json:"reasoning_tokens"`
	} `json:"output_tokens_details"`
	TotalTokens int `json:"total_tokens"`
}

func SetStreamHeaders(h http.Header) { sse.Headers(h) }

// Collect reads to a terminal event. A failed run has a non-nil Response
// and an error; an interrupted transport has no successful final response.
func Collect(ctx context.Context, req Request, stream einoai.EventStream) (*Response, *einoai.StreamResult, error) {
	return consume(ctx, req, stream, nil)
}

// WriteStreamTo writes named Responses SSE events, ending with a terminal
// response object. Responses streams have no Chat Completions [DONE] sentinel.
func WriteStreamTo(ctx context.Context, w io.Writer, flush func(), req Request, stream einoai.EventStream) (*einoai.StreamResult, error) {
	var sequence int
	emit := func(name string, fields map[string]any) error {
		fields["type"] = name
		fields["sequence_number"] = sequence
		sequence++
		return sse.Write(w, flush, name, fields)
	}
	_, result, err := consume(ctx, req, stream, emit)
	return result, err
}

type emitFunc func(string, map[string]any) error

func consume(ctx context.Context, req Request, stream einoai.EventStream, emit emitFunc) (*Response, *einoai.StreamResult, error) {
	result := &einoai.StreamResult{}
	if emit == nil {
		emit = func(string, map[string]any) error { return nil }
	}
	var resp *Response
	var tools clienttools.Tracker
	for _, def := range req.Tools {
		var t struct{ Name string }
		if json.Unmarshal(def, &t) == nil {
			tools.Declare(t.Name)
		}
	}
	var start *einoai.RunEvent
	var text strings.Builder
	var runErr error
	for {
		ev, err := stream.Next(ctx)
		if err != nil {
			if err == io.EOF {
				err = io.ErrUnexpectedEOF
			}
			if ctx.Err() == nil && !errors.Is(err, context.Canceled) {
				if e := emit("error", map[string]any{"code": "server_error", "message": err.Error(), "param": nil}); e != nil {
					return nil, result, e
				}
			}
			return nil, result, err
		}
		if ev == nil {
			continue
		}
		tools.Observe(ev)
		if resp == nil {
			if start == nil {
				start = ev
			}
			if req.Store && (ev.Type == einoai.EventRunCreated || ev.Type == einoai.EventRunStarted) {
				continue
			}
			id := "resp_" + start.RunID
			if req.Store && ev.Type == einoai.EventModelResponse {
				if info, ok := einoai.DecodeEventData[einoai.ModelResponseData](ev); ok && info.ID != "" {
					id = info.ID
				}
			}
			resp = &Response{ID: id, Object: "response", CreatedAt: start.CreatedAt.Unix(), Model: req.Model, Status: "in_progress", Output: []Message{}, Metadata: req.Metadata,
				Tools: []any{}, ToolChoice: "auto", ParallelToolCalls: true,
				Temperature: req.Temperature, TopP: req.TopP, MaxOutputTokens: req.MaxOutputTokens,
				Text: map[string]any{"format": map[string]any{"type": "text"}}, Truncation: "disabled",
			}
			resp.Store = req.Store
			if req.PreviousResponseID != "" {
				resp.PreviousResponseID = &req.PreviousResponseID
			}
			if req.Text != nil {
				resp.Text = req.Text
			}
			if req.Reasoning != nil {
				resp.Reasoning = req.Reasoning
			}
			if req.ParallelToolCalls != nil {
				resp.ParallelToolCalls = *req.ParallelToolCalls
			}
			if len(req.ToolChoice) > 0 {
				resp.ToolChoice = req.ToolChoice
			}
			for _, tool := range req.Tools {
				resp.Tools = append(resp.Tools, tool)
			}
			if req.Instructions != "" {
				resp.Instructions = &req.Instructions
			}
			if resp.Metadata == nil {
				resp.Metadata = map[string]string{}
			}
			for _, name := range []string{"response.created", "response.in_progress"} {
				if err := emit(name, map[string]any{"response": resp}); err != nil {
					return nil, result, err
				}
			}
		}
		switch ev.Type {
		case einoai.EventTextDelta:
			d, ok := einoai.DecodeEventData[einoai.TextData](ev)
			if !ok {
				return nil, result, errors.New("invalid text delta")
			}
			if len(resp.Output) == 0 {
				item := Message{ID: "msg_" + ev.RunID, Role: "assistant", Type: "message", Status: "in_progress", Content: []OutputText{}}
				if err := emit("response.output_item.added", map[string]any{"output_index": 0, "item": item}); err != nil {
					return nil, result, err
				}
				part := OutputText{Type: "output_text", Annotations: []any{}, Logprobs: []any{}}
				if err := emit("response.content_part.added", map[string]any{"item_id": item.ID, "output_index": 0, "content_index": 0, "part": part}); err != nil {
					return nil, result, err
				}
				item.Content = append(item.Content, part)
				resp.Output = append(resp.Output, item)
			}
			text.WriteString(d.Delta)
			if err := emit("response.output_text.delta", map[string]any{"item_id": resp.Output[0].ID, "output_index": 0, "content_index": 0, "delta": d.Delta, "logprobs": []any{}}); err != nil {
				return nil, result, err
			}
		case einoai.EventError:
			d, _ := einoai.DecodeEventData[einoai.ErrorData](ev)
			runErr = errors.New(d.Message)
		case einoai.EventFinish:
			d, ok := einoai.DecodeEventData[einoai.FinishData](ev)
			if !ok {
				return nil, result, fmt.Errorf("invalid finish event %s", ev.ID)
			}
			if einoai.IsToolStep(d.FinishReason) {
				continue
			}
			result.Output, result.Usage, result.FinishReason = d.Output, d.Usage, d.FinishReason
			if (d.FinishReason == "error" || d.FinishReason == "failed") && runErr == nil {
				runErr = errors.New("agent failed")
			}
			if err := resp.finish(emit, text.String(), result, runErr, tools.Final(d)); err != nil {
				return nil, result, err
			}
			return resp, result, runErr
		}
	}
}

func (r *Response) finish(emit emitFunc, text string, result *einoai.StreamResult, runErr error, calls []clienttools.Call) error {
	if u := einoai.NormalizeTokenUsage(result.Usage); u != nil {
		r.Usage = &Usage{InputTokens: u.InputTokens, OutputTokens: u.OutputTokens, TotalTokens: u.TotalTokens}
		r.Usage.InputTokensDetails.CachedTokens = u.CachedInputTokens
		r.Usage.OutputTokensDetails.ReasoningTokens = u.ReasoningTokens
	}
	r.Status = "completed"
	switch {
	case runErr != nil:
		r.Status = "failed"
		r.Error = &ResponseError{Code: "server_error", Message: runErr.Error()}
	case result.FinishReason == "length" || result.FinishReason == "max_output_tokens":
		r.Status = "incomplete"
		r.IncompleteDetails = &IncompleteDetails{Reason: "max_output_tokens"}
	case result.FinishReason == "content_filter" || result.FinishReason == "content-filter":
		r.Status = "incomplete"
		r.IncompleteDetails = &IncompleteDetails{Reason: "content_filter"}
	case result.FinishReason == "cancelled" || result.FinishReason == "canceled":
		r.Status = "cancelled"
	}
	if len(r.Output) > 0 {
		item := &r.Output[0]
		item.Status = "completed"
		if r.Status != "completed" {
			item.Status = "incomplete"
		}
		item.Content[0].Text = text
		if err := emit("response.output_text.done", map[string]any{"item_id": item.ID, "output_index": 0, "content_index": 0, "text": text, "logprobs": []any{}}); err != nil {
			return err
		}
		if err := emit("response.content_part.done", map[string]any{"item_id": item.ID, "output_index": 0, "content_index": 0, "part": item.Content[0]}); err != nil {
			return err
		}
		if err := emit("response.output_item.done", map[string]any{"output_index": 0, "item": item}); err != nil {
			return err
		}
	}
	for _, call := range calls {
		index := len(r.Output)
		item := Message{ID: fmt.Sprintf("fc_%s_%d", r.ID, index), Type: "function_call", Status: "in_progress", Name: call.Name, CallID: call.ID, Arguments: new(string)}
		if err := emit("response.output_item.added", map[string]any{"output_index": index, "item": item}); err != nil {
			return err
		}
		for _, delta := range call.Deltas {
			if err := emit("response.function_call_arguments.delta", map[string]any{"output_index": index, "item_id": item.ID, "delta": delta}); err != nil {
				return err
			}
		}
		item.Arguments, item.Status = &call.Arguments, "completed"
		if err := emit("response.function_call_arguments.done", map[string]any{"output_index": index, "item_id": item.ID, "arguments": item.Arguments}); err != nil {
			return err
		}
		if err := emit("response.output_item.done", map[string]any{"output_index": index, "item": item}); err != nil {
			return err
		}
		r.Output = append(r.Output, item)
	}
	// Cancellation has a Response status but no dedicated Responses SSE
	// event. Use the incomplete terminal event for a locally cancelled run.
	event := "response." + r.Status
	if r.Status == "cancelled" {
		event = "response.incomplete"
	}
	return emit(event, map[string]any{"response": r})
}
