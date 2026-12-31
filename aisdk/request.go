package aisdk

import (
	"encoding/json"
	"errors"
	"io"

	"github.com/xu756/einoai/internal/jsonbody"
)

// CreateRunRequest is the AI SDK / assistant-ui request body.
type CreateRunRequest struct {
	Trigger   string         `json:"trigger,omitempty"`
	MessageID string         `json:"messageId,omitempty"`
	ID        string         `json:"id,omitempty"`
	Messages  []Message      `json:"messages"`
	Model     string         `json:"model,omitempty"`
	Params    map[string]any `json:"params,omitempty"`
}

// Message is an AI SDK UI message.
type Message struct {
	ID       string         `json:"id,omitempty"`
	Role     string         `json:"role"`
	Metadata map[string]any `json:"metadata,omitempty"`
	Parts    []Part         `json:"parts"`
	// MetadataValue preserves a non-object metadata value used by an SDK
	// application. Object metadata continues to use Metadata.
	MetadataValue json.RawMessage `json:"-"`
}

// Part is an AI SDK UI message part.
type Part struct {
	ToolName               string            `json:"toolName,omitempty"`
	ToolMetadata           map[string]any    `json:"toolMetadata,omitempty"`
	InputEncoding          string            `json:"inputEncoding,omitempty"`
	RawInput               any               `json:"rawInput,omitempty"`
	Preliminary            *bool             `json:"preliminary,omitempty"`
	Approval               map[string]any    `json:"approval,omitempty"`
	CallProviderMetadata   map[string]any    `json:"callProviderMetadata,omitempty"`
	ResultProviderMetadata map[string]any    `json:"resultProviderMetadata,omitempty"`
	ProviderReference      map[string]string `json:"providerReference,omitempty"`
	Kind                   string            `json:"kind,omitempty"`
	Citations              []any             `json:"citations,omitempty"`
	Parts                  []Part            `json:"parts,omitempty"`
	LateToolCallIDs        []string          `json:"lateToolCallIds,omitempty"`
	RunningToolResults     []any             `json:"runningToolResults,omitempty"`
	ID                     string            `json:"id,omitempty"`
	Type                   string            `json:"type"`
	Text                   string            `json:"text,omitempty"`
	State                  string            `json:"state,omitempty"`
	Data                   any               `json:"data,omitempty"`
	ToolCallID             string            `json:"toolCallId,omitempty"`
	Input                  any               `json:"input,omitempty"`
	Output                 any               `json:"output,omitempty"`
	ErrorText              string            `json:"errorText,omitempty"`
	ProviderExecuted       *bool             `json:"providerExecuted,omitempty"`
	URL                    string            `json:"url,omitempty"`
	MediaType              string            `json:"mediaType,omitempty"`
	Filename               string            `json:"filename,omitempty"`
	SourceID               string            `json:"sourceId,omitempty"`
	Title                  string            `json:"title,omitempty"`
	ProviderMetadata       map[string]any    `json:"providerMetadata,omitempty"`
}

// DecodeCreateRunRequest decodes a create-run request body.
func DecodeCreateRunRequest(body io.Reader) (CreateRunRequest, error) {
	var req CreateRunRequest
	if err := jsonbody.Decode(body, &req, false); err != nil {
		return req, err
	}
	if len(req.Messages) == 0 {
		return req, errors.New("messages is required")
	}
	return req, nil
}

// DecodeCompletionsRequest is the same AI SDK request shape for direct completions.
func DecodeCompletionsRequest(body io.Reader) (CreateRunRequest, error) {
	return DecodeCreateRunRequest(body)
}

// UIMessage metadata is application-defined and may be any JSON value.
func (m *Message) UnmarshalJSON(data []byte) error {
	type fields Message
	var wire struct {
		fields
		Metadata json.RawMessage `json:"metadata"`
	}
	if err := json.Unmarshal(data, &wire); err != nil {
		return err
	}
	*m = Message(wire.fields)
	if len(wire.Metadata) > 0 && wire.Metadata[0] == '{' {
		return json.Unmarshal(wire.Metadata, &m.Metadata)
	}
	m.MetadataValue = wire.Metadata
	return nil
}
func (m Message) MarshalJSON() ([]byte, error) {
	type fields Message
	if m.Metadata != nil || len(m.MetadataValue) == 0 {
		return json.Marshal(fields(m))
	}
	return json.Marshal(struct {
		fields
		Metadata json.RawMessage `json:"metadata"`
	}{fields(m), m.MetadataValue})
}
