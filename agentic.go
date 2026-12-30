package einoai

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/cloudwego/eino/schema"
)

// Keep schema.Message at the public history boundary. Inside a typed agent
// Eino retains the native blocks (including provider state) across tool steps.
func agenticInput(input []*schema.Message) ([]*schema.AgenticMessage, error) {
	out := make([]*schema.AgenticMessage, 0, len(input))
	for i, m := range input {
		var a *schema.AgenticMessage
		switch m.Role {
		case schema.System:
			a = schema.SystemAgenticMessage(m.Content)
		case schema.User:
			a = &schema.AgenticMessage{Role: schema.AgenticRoleTypeUser}
			if m.Content != "" {
				a = schema.UserAgenticMessage(m.Content)
			}
			for _, p := range m.UserInputMultiContent {
				block, err := inputBlock(p)
				if err != nil {
					return nil, fmt.Errorf("message %d: %w", i, err)
				}
				a.ContentBlocks = append(a.ContentBlocks, block)
			}
		case schema.Assistant:
			a = &schema.AgenticMessage{Role: schema.AgenticRoleTypeAssistant}
			if m.Content != "" {
				a.ContentBlocks = append(a.ContentBlocks, schema.NewContentBlock(&schema.AssistantGenText{Text: m.Content}))
			}
			for _, call := range m.ToolCalls {
				a.ContentBlocks = append(a.ContentBlocks, schema.NewContentBlock(&schema.FunctionToolCall{CallID: call.ID, Name: call.Function.Name, Arguments: call.Function.Arguments}))
			}
		case schema.Tool:
			result := &schema.FunctionToolResult{CallID: m.ToolCallID, Name: m.ToolName}
			if m.Content != "" || len(m.UserInputMultiContent) == 0 {
				result.Content = append(result.Content, &schema.FunctionToolResultContentBlock{
					Type: schema.FunctionToolResultContentBlockTypeText, Text: &schema.UserInputText{Text: m.Content},
				})
			}
			for _, p := range m.UserInputMultiContent {
				block, err := inputBlock(p)
				if err != nil {
					return nil, fmt.Errorf("tool message %d: %w", i, err)
				}
				part := &schema.FunctionToolResultContentBlock{
					Text: block.UserInputText, Image: block.UserInputImage, Audio: block.UserInputAudio,
					Video: block.UserInputVideo, File: block.UserInputFile,
				}
				switch {
				case part.Text != nil:
					part.Type = schema.FunctionToolResultContentBlockTypeText
				case part.Image != nil:
					part.Type = schema.FunctionToolResultContentBlockTypeImage
				case part.Audio != nil:
					part.Type = schema.FunctionToolResultContentBlockTypeAudio
				case part.Video != nil:
					part.Type = schema.FunctionToolResultContentBlockTypeVideo
				case part.File != nil:
					part.Type = schema.FunctionToolResultContentBlockTypeFile
				}
				result.Content = append(result.Content, part)
			}
			a = &schema.AgenticMessage{Role: schema.AgenticRoleTypeUser, ContentBlocks: []*schema.ContentBlock{schema.NewContentBlock(result)}}
		default:
			return nil, fmt.Errorf("message %d: unsupported role %q", i, m.Role)
		}
		if len(a.ContentBlocks) == 0 || len(m.MultiContent) > 0 {
			return nil, fmt.Errorf("message %d: empty or unsupported content", i)
		}
		out = append(out, a)
	}
	return out, nil
}

func inputBlock(p schema.MessageInputPart) (*schema.ContentBlock, error) {
	value := func(v *string) string {
		if v == nil {
			return ""
		}
		return *v
	}
	switch {
	case p.Type == schema.ChatMessagePartTypeText:
		return schema.NewContentBlock(&schema.UserInputText{Text: p.Text}), nil
	case p.Image != nil:
		v := p.Image
		return schema.NewContentBlock(&schema.UserInputImage{URL: value(v.URL), Base64Data: value(v.Base64Data), FileID: value(v.FileID), MIMEType: v.MIMEType, Detail: v.Detail}), nil
	case p.Audio != nil:
		v := p.Audio
		return schema.NewContentBlock(&schema.UserInputAudio{URL: value(v.URL), Base64Data: value(v.Base64Data), FileID: value(v.FileID), MIMEType: v.MIMEType}), nil
	case p.Video != nil:
		v := p.Video
		return schema.NewContentBlock(&schema.UserInputVideo{URL: value(v.URL), Base64Data: value(v.Base64Data), FileID: value(v.FileID), MIMEType: v.MIMEType}), nil
	case p.File != nil:
		v := p.File
		return schema.NewContentBlock(&schema.UserInputFile{URL: value(v.URL), Base64Data: value(v.Base64Data), FileID: value(v.FileID), MIMEType: v.MIMEType, Name: v.Name}), nil
	default:
		return nil, fmt.Errorf("unsupported input block %q", p.Type)
	}
}

func (b *runEventBuilder) writeAgentic(ctx context.Context, m *schema.AgenticMessage) error {
	if m == nil {
		return nil
	}
	msg := &schema.Message{Role: schema.Assistant}
	if meta := m.ResponseMeta; meta != nil {
		msg.ResponseMeta = &schema.ResponseMeta{Usage: meta.TokenUsage}
		if ext := meta.OpenAIExtension; ext != nil {
			if ext.ID != "" && b.modelResponseID == "" {
				b.modelResponseID = ext.ID
				if _, err := b.sink.appendEvent(ctx, b.sessionID, b.runID, EventModelResponse, ModelResponseData{ID: ext.ID}); err != nil {
					return err
				}
			}
			switch ext.Status {
			case "failed":
				if ext.Error != nil {
					return errors.New(ext.Error.Message)
				}
				return errors.New("upstream response failed")
			case "cancelled":
				return context.Canceled
			case "incomplete":
				msg.ResponseMeta.FinishReason = "length"
				if ext.IncompleteDetails != nil && ext.IncompleteDetails.Reason == "content_filter" {
					msg.ResponseMeta.FinishReason = "content_filter"
				}
			}
		}
	}
	for pos, block := range m.ContentBlocks {
		if block == nil {
			continue
		}
		switch {
		case block.AssistantGenText != nil:
			text := block.AssistantGenText
			msg.Content += text.Text
			if ext := text.OpenAIExtension; ext != nil && ext.Refusal != nil {
				msg.Content += ext.Refusal.Reason
			}
		case block.Reasoning != nil:
			msg.ReasoningContent += block.Reasoning.Text
		case block.FunctionToolCall != nil:
			call := block.FunctionToolCall
			index := pos
			if block.StreamingMeta != nil {
				index = block.StreamingMeta.Index
			}
			msg.ToolCalls = append(msg.ToolCalls, schema.ToolCall{Index: &index, Type: "function", ID: call.CallID, Function: schema.FunctionCall{Name: call.Name, Arguments: call.Arguments}})
		case block.FunctionToolResult != nil:
			result := block.FunctionToolResult
			var content strings.Builder
			for _, part := range result.Content {
				if part != nil && part.Text != nil {
					content.WriteString(part.Text.Text)
				}
			}
			if err := b.writeMessage(ctx, &schema.Message{Role: schema.Tool, ToolName: result.Name, ToolCallID: result.CallID, Content: content.String()}); err != nil {
				return err
			}
		}
	}
	return b.writeMessage(ctx, msg)
}
