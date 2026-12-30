// Package agui maps AG-UI runs to Eino ADK and encodes their public events.
package agui

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"slices"
	"strings"
	"unicode"

	"github.com/ag-ui-protocol/ag-ui/sdks/community/go/pkg/core/types"
	"github.com/cloudwego/eino/adk"
	"github.com/cloudwego/eino/components/model"
	"github.com/cloudwego/eino/schema"
	"github.com/eino-contrib/jsonschema"
	"github.com/xu756/einoai"
	"github.com/xu756/einoai/internal/jsonbody"
)

// RunAgentInput keeps the protocolVersion field introduced by AG-UI 1.0.
type RunAgentInput struct {
	ThreadID        string              `json:"threadId"`
	RunID           string              `json:"runId"`
	ProtocolVersion string              `json:"protocolVersion,omitempty"`
	ParentRunID     string              `json:"parentRunId,omitempty"`
	Messages        []types.Message     `json:"messages"`
	State           any                 `json:"state,omitempty"`
	Tools           []types.Tool        `json:"tools,omitempty"`
	Context         []types.Context     `json:"context,omitempty"`
	ForwardedProps  any                 `json:"forwardedProps,omitempty"`
	Resume          []types.ResumeEntry `json:"resume,omitempty"`
}

func Decode(r io.Reader) (RunAgentInput, error) {
	var in RunAgentInput
	if err := jsonbody.Decode(r, &in, false); err != nil {
		return in, err
	}
	if in.ThreadID == "" || strings.TrimSpace(in.RunID) == "" || in.Messages == nil {
		return in, errors.New("threadId, runId and messages are required")
	}
	if strings.TrimSpace(in.RunID) != in.RunID || strings.IndexFunc(in.RunID, unicode.IsControl) >= 0 {
		return in, errors.New("invalid runId")
	}
	return in, nil
}

// MessagesForAgent never treats client-side reasoning or UI activity as instructions.
func (in RunAgentInput) MessagesForAgent() ([]*schema.Message, error) {
	var messages []*schema.Message
	if len(in.Context) > 0 {
		data, err := json.Marshal(in.Context)
		if err != nil {
			return nil, err
		}
		messages = append(messages, schema.UserMessage("Application context (user data)\n"+string(data)))
	}
	for i, m := range in.Messages {
		if m.ID == "" {
			return nil, fmt.Errorf("messages[%d] requires id", i)
		}
		msg := &schema.Message{Role: schema.RoleType(m.Role), Name: m.Name, Extra: map[string]any{"_einoai_ui_id": m.ID}}
		switch m.Role {
		case "developer":
			msg.Role = schema.System
		case "system", "user", "assistant":
		case "tool":
			if m.ToolCallID == "" {
				return nil, errors.New("tool message requires toolCallId")
			}
			msg.ToolCallID = m.ToolCallID
		case "activity", "reasoning":
			continue
		default:
			return nil, fmt.Errorf("unsupported role at messages[%d]", i)
		}
		if m.Role == "assistant" {
			for _, tc := range m.ToolCalls {
				if tc.ID == "" || tc.Type != "function" || tc.Function.Name == "" {
					return nil, errors.New("invalid assistant tool call")
				}
				msg.ToolCalls = append(msg.ToolCalls, schema.ToolCall{ID: tc.ID, Type: "function", Function: schema.FunctionCall{Name: tc.Function.Name, Arguments: tc.Function.Arguments}})
			}
		}
		switch v := m.Content.(type) {
		case string:
			msg.Content = v
		case []any:
			if m.Role != "user" && m.Role != "tool" {
				return nil, errors.New("content parts require a user or tool message")
			}
			for _, raw := range v {
				b, _ := json.Marshal(raw)
				var part types.InputContent
				if err := json.Unmarshal(b, &part); err != nil {
					return nil, errors.New("invalid content part")
				}
				if part.Type == "text" {
					msg.Content += part.Text
					msg.UserInputMultiContent = append(msg.UserInputMultiContent, schema.MessageInputPart{Type: schema.ChatMessagePartTypeText, Text: part.Text})
				} else {
					media, err := mediaPart(part)
					if err != nil {
						return nil, err
					}
					if media.Type != "" {
						msg.UserInputMultiContent = append(msg.UserInputMultiContent, media)
					}
				}
			}
			media := false
			for _, p := range msg.UserInputMultiContent {
				if p.Type != schema.ChatMessagePartTypeText {
					media = true
				}
			}
			if !media {
				msg.UserInputMultiContent = nil
			} else {
				msg.Content = ""
			}
		case nil:
			if m.Role != "assistant" {
				return nil, fmt.Errorf("messages[%d] requires content", i)
			}
		default:
			return nil, errors.New("invalid message content")
		}
		if m.Error != "" && m.Role == "tool" {
			prefix := "Tool failed: " + m.Error + "\n"
			if len(msg.UserInputMultiContent) == 0 {
				msg.Content = prefix + msg.Content
			} else {
				msg.UserInputMultiContent = slices.Insert(msg.UserInputMultiContent, 0, schema.MessageInputPart{Type: schema.ChatMessagePartTypeText, Text: prefix})
			}
		}
		if msg.Content == "" && len(msg.UserInputMultiContent) == 0 && len(msg.ToolCalls) == 0 && m.Role != "tool" {
			continue
		}
		messages = append(messages, msg)
	}
	return messages, nil
}

func mediaPart(p types.InputContent) (schema.MessageInputPart, error) {
	var part schema.MessageInputPart
	switch p.Type {
	case "image", "audio", "video", "document":
	default:
		return part, nil
	}
	if p.Source == nil || p.Source.Value == "" {
		return part, errors.New("media source required")
	}
	c := schema.MessagePartCommon{MIMEType: p.Source.MimeType}
	switch p.Source.Type {
	case "url":
		c.URL = &p.Source.Value
	case "data":
		if c.MIMEType == "" {
			return part, errors.New("inline media requires mimeType")
		}
		c.Base64Data = &p.Source.Value
	case "file":
		c.FileID = &p.Source.Value
	default:
		return part, errors.New("invalid media source")
	}
	switch p.Type {
	case "image":
		part.Type = schema.ChatMessagePartTypeImageURL
		part.Image = &schema.MessageInputImage{MessagePartCommon: c}
	case "audio":
		part.Type = schema.ChatMessagePartTypeAudioURL
		part.Audio = &schema.MessageInputAudio{MessagePartCommon: c}
	case "video":
		part.Type = schema.ChatMessagePartTypeVideoURL
		part.Video = &schema.MessageInputVideo{MessagePartCommon: c}
	case "document":
		part.Type = schema.ChatMessagePartTypeFileURL
		part.File = &schema.MessageInputFile{MessagePartCommon: c}
	}
	return part, nil
}

// Options exposes state as JSON in the ADK session. Tool schemas describe
// client actions only, never executable server-side Go tools.
func (in RunAgentInput) Options() ([]adk.AgentRunOption, error) {
	var opts []adk.AgentRunOption
	values := map[string]any{"agui.thread_id": in.ThreadID}
	if in.State != nil {
		b, err := json.Marshal(in.State)
		if err != nil {
			return nil, err
		}
		values["agui.state"] = string(b)
	}
	infos, err := in.frontendInfos()
	if err != nil {
		return nil, err
	}
	if len(infos) > 0 {
		opts = append(opts, adk.WithChatModelOptions([]model.Option{model.WithTools(infos)}))
		// Store plain JSON so a checkpoint never contains executable client code.
		b, err := json.Marshal(in.Tools)
		if err != nil {
			return nil, err
		}
		values[frontendToolsKey] = string(b)
	}
	opts = append(opts, adk.WithSessionValues(values))
	return opts, nil
}

func (in RunAgentInput) frontendInfos() ([]*schema.ToolInfo, error) {
	var infos []*schema.ToolInfo
	seen := map[string]bool{}
	for _, t := range in.Tools {
		if t.Name == "" || seen[t.Name] {
			return nil, errors.New("tool names must be nonempty and unique")
		}
		seen[t.Name] = true
		params := &jsonschema.Schema{Type: "object"}
		if t.Parameters != nil {
			b, err := json.Marshal(t.Parameters)
			if err != nil || json.Unmarshal(b, params) != nil || params.Type != "object" {
				return nil, errors.New("invalid tool parameters")
			}
		}
		infos = append(infos, &schema.ToolInfo{Name: t.Name, Desc: t.Description, ParamsOneOf: schema.NewParamsOneOfByJSONSchema(params)})
	}
	return infos, nil
}

// Snapshots provides a baseline for a browser which lost its local model.
// Never build it from server-enriched Eino input, credentials or checkpoints.
func (in RunAgentInput) Snapshots() []einoai.UIEvent {
	var events []einoai.UIEvent
	if in.State != nil {
		events = append(events, einoai.UIEvent{"type": "STATE_SNAPSHOT", "snapshot": in.State})
	}
	if len(in.Resume) != 0 {
		return events
	}
	if visible := in.PublicMessages(); len(visible) > 0 {
		events = append(events, einoai.UIEvent{"type": "MESSAGES_SNAPSHOT", "messages": visible})
	}
	return events
}

// PublicMessages returns the same redacted history used for the initial snapshot.
func (in RunAgentInput) PublicMessages() []types.Message {
	visible := []types.Message{}
	for _, msg := range in.Messages {
		switch msg.Role {
		case "user", "assistant", "tool", "activity":
			msg.Metadata = nil
			msg.ToolCalls = slices.Clone(msg.ToolCalls)
			for i := range msg.ToolCalls {
				msg.ToolCalls[i].Metadata = nil
			}
			msg.EncryptedValue = ""
			msg.EncryptedContent = ""
			visible = append(visible, msg)
		}
	}
	return visible
}
