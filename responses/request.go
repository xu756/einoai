// Package responses adapts the OpenAI Responses API to Eino runs.
package responses

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"strings"

	"github.com/cloudwego/eino/schema"
	"github.com/xu756/einoai/internal/jsonbody"
)

// Request accepts either a JSON string or a list of input items.
// Executable tools belong to the agent. Client declarations describe output.
type Request struct {
	Model              string            `json:"model"`
	Input              json.RawMessage   `json:"input"`
	Instructions       string            `json:"instructions,omitempty"`
	Stream             bool              `json:"stream,omitempty"`
	MaxOutputTokens    *int              `json:"max_output_tokens,omitempty"`
	Temperature        *float64          `json:"temperature,omitempty"`
	TopP               *float64          `json:"top_p,omitempty"`
	Metadata           map[string]string `json:"metadata,omitempty"`
	Store              bool              `json:"store,omitempty"`
	Background         bool              `json:"background,omitempty"`
	PreviousResponseID string            `json:"previous_response_id,omitempty"`
	Text               map[string]any    `json:"text,omitempty"`
	Reasoning          map[string]any    `json:"reasoning,omitempty"`
	ToolChoice         json.RawMessage   `json:"tool_choice,omitempty"`
	ParallelToolCalls  *bool             `json:"parallel_tool_calls,omitempty"`
	Tools              []json.RawMessage `json:"tools,omitempty"`
}

type inputItem struct {
	Type      string          `json:"type"`
	Role      string          `json:"role"`
	Content   json.RawMessage `json:"content"`
	CallID    string          `json:"call_id"`
	Name      string          `json:"name"`
	Arguments string          `json:"arguments"`
	Output    json.RawMessage `json:"output"`
}

type inputPart struct {
	Type     string `json:"type"`
	Text     string `json:"text"`
	ImageURL string `json:"image_url"`
	Detail   string `json:"detail"`
	FileID   string `json:"file_id"`
	FileURL  string `json:"file_url"`
	FileData string `json:"file_data"`
	Filename string `json:"filename"`
}

func DecodeRequest(body io.Reader) (Request, error) {
	var req Request
	if err := jsonbody.Decode(body, &req, true); err != nil {
		return req, err
	}
	return req, req.validate()
}

func (req Request) validate() error {
	for _, raw := range req.Tools {
		var tool struct{ Type, Name string }
		if json.Unmarshal(raw, &tool) != nil || tool.Type != "function" || tool.Name == "" {
			return errors.New("expected a named function tool")
		}
	}
	switch {
	case len(req.Input) == 0 || string(req.Input) == "null":
		return errors.New("input is required")
	case req.Background:
		return errors.New("background mode is unsupported")
	case req.MaxOutputTokens != nil && *req.MaxOutputTokens <= 0:
		return errors.New("max_output_tokens must be positive")
	case req.Temperature != nil && (*req.Temperature < 0 || *req.Temperature > 2):
		return errors.New("temperature must be between 0 and 2")
	case req.TopP != nil && (*req.TopP < 0 || *req.TopP > 1):
		return errors.New("top_p must be between 0 and 1")
	}
	return nil
}

func ToSchemaMessages(req Request) ([]*schema.Message, error) {
	if err := req.validate(); err != nil {
		return nil, err
	}
	var messages []*schema.Message
	if req.Instructions != "" {
		messages = append(messages, schema.SystemMessage(req.Instructions))
	}
	input := bytes.TrimSpace(req.Input)
	if len(input) > 0 && input[0] == '"' {
		var text string
		if err := json.Unmarshal(input, &text); err != nil {
			return nil, err
		}
		if text == "" {
			return nil, errors.New("input cannot be empty")
		}
		return append(messages, schema.UserMessage(text)), nil
	}
	var items []inputItem
	if err := json.Unmarshal(input, &items); err != nil || len(items) == 0 {
		return nil, errors.New("input must be a string or a non-empty list of items")
	}
	for i, item := range items {
		msg, err := item.message()
		if err != nil {
			return nil, fmt.Errorf("input[%d]: %w", i, err)
		}
		// Parallel function calls belong to a single assistant turn.
		if item.Type == "function_call" && len(messages) > 0 && messages[len(messages)-1].Role == schema.Assistant {
			prev := messages[len(messages)-1]
			prev.ToolCalls = append(prev.ToolCalls, msg.ToolCalls...)
			continue
		}
		messages = append(messages, msg)
	}
	return messages, nil
}

func (item inputItem) message() (*schema.Message, error) {
	switch item.Type {
	case "function_call":
		if item.CallID == "" || item.Name == "" || item.Arguments == "" {
			return nil, errors.New("function_call requires call_id, name and arguments")
		}
		return schema.AssistantMessage("", []schema.ToolCall{{ID: item.CallID, Type: "function", Function: schema.FunctionCall{Name: item.Name, Arguments: item.Arguments}}}), nil
	case "function_call_output":
		var text *string
		if item.CallID == "" || json.Unmarshal(item.Output, &text) != nil || text == nil {
			return nil, errors.New("function_call_output requires call_id and a string output")
		}
		return &schema.Message{Role: schema.Tool, ToolCallID: item.CallID, Content: *text}, nil
	case "", "message":
	default:
		return nil, fmt.Errorf("unsupported item type %q", item.Type)
	}
	role := schema.RoleType(item.Role)
	switch item.Role {
	case "developer":
		role = schema.System
	case "system", "assistant", "user":
	default:
		return nil, fmt.Errorf("unsupported role %q", item.Role)
	}
	msg := &schema.Message{Role: role}
	var text *string
	if json.Unmarshal(item.Content, &text) == nil && text != nil {
		msg.Content = *text
		return msg, nil
	}
	var parts []inputPart
	if err := json.Unmarshal(item.Content, &parts); err != nil || len(parts) == 0 {
		return nil, errors.New("content must be a string or non-empty parts array")
	}
	var content strings.Builder
	var inputs []schema.MessageInputPart
	media := false
	for i, p := range parts {
		switch p.Type {
		case "input_text", "output_text":
			if p.Type == "output_text" && role != schema.Assistant {
				return nil, errors.New("output_text requires assistant role")
			}
			content.WriteString(p.Text)
			inputs = append(inputs, schema.MessageInputPart{Type: schema.ChatMessagePartTypeText, Text: p.Text})
		case "input_image", "input_file":
			if role != schema.User {
				return nil, errors.New("media requires user role")
			}
			part, err := p.media()
			if err != nil {
				return nil, fmt.Errorf("content[%d]: %w", i, err)
			}
			inputs = append(inputs, part)
			media = true
		default:
			return nil, fmt.Errorf("unsupported content type %q", p.Type)
		}
	}
	if media {
		msg.UserInputMultiContent = inputs
	} else {
		msg.Content = content.String()
	}
	return msg, nil
}

func (p inputPart) media() (schema.MessageInputPart, error) {
	var part schema.MessageInputPart
	var common schema.MessagePartCommon
	url := p.FileURL
	if p.Type == "input_image" {
		url = p.ImageURL
	}
	count := 0
	if url != "" {
		common.URL = &url
		count++
	}
	if p.FileID != "" {
		common.FileID = &p.FileID
		count++
	}
	if p.FileData != "" && p.Type == "input_file" {
		data := p.FileData
		if head, body, ok := strings.Cut(data, ";base64,"); ok && strings.HasPrefix(head, "data:") {
			common.MIMEType = strings.TrimPrefix(head, "data:")
			data = body
		}
		common.Base64Data = &data
		count++
	}
	if count != 1 {
		return part, errors.New("provide exactly one media source")
	}
	if p.Type == "input_image" {
		part.Type = schema.ChatMessagePartTypeImageURL
		part.Image = &schema.MessageInputImage{MessagePartCommon: common, Detail: schema.ImageURLDetail(p.Detail)}
	} else {
		part.Type = schema.ChatMessagePartTypeFileURL
		part.File = &schema.MessageInputFile{MessagePartCommon: common, Name: p.Filename}
	}
	return part, nil
}
