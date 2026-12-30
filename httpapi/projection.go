package httpapi

import (
	"encoding/json"
	"strings"

	"github.com/cloudwego/eino/schema"
	"github.com/xu756/einoai"
)

// projection supplies the text and token totals expected by existing hooks.
// Protocol frames, never this projection, are authoritative for replay.
type projection struct {
	text   strings.Builder
	usage  *schema.TokenUsage
	reason string
}

type responseSummary struct {
	Status string `json:"status"`
	Output []struct{ Content []struct{ Type, Text string } }
	Usage  *struct {
		Input  int `json:"input_tokens"`
		Output int `json:"output_tokens"`
		Total  int `json:"total_tokens"`
	}
}

func (p *projection) add(protocol string, frame einoai.ProtocolFrame) {
	if frame.Data == "[DONE]" {
		return
	}
	switch protocol {
	case ui:
		var chunk struct{ Type, Delta string }
		if json.Unmarshal([]byte(frame.Data), &chunk) == nil && chunk.Type == "text-delta" {
			p.text.WriteString(chunk.Delta)
		}
	case chat:
		var chunk struct {
			Choices []struct {
				Index          int
				Delta, Message struct{ Content string }
				Finish         string `json:"finish_reason"`
			}
			Usage *struct {
				Prompt     int `json:"prompt_tokens"`
				Completion int `json:"completion_tokens"`
				Total      int `json:"total_tokens"`
			}
		}
		if json.Unmarshal([]byte(frame.Data), &chunk) != nil {
			return
		}
		for _, c := range chunk.Choices {
			if c.Index != 0 {
				continue
			}
			p.text.WriteString(c.Delta.Content)
			p.text.WriteString(c.Message.Content)
			if c.Finish != "" {
				p.reason = c.Finish
			}
		}
		if u := chunk.Usage; u != nil {
			p.usage = &schema.TokenUsage{PromptTokens: u.Prompt, CompletionTokens: u.Completion, TotalTokens: u.Total}
		}
	case response:
		if !frame.Terminal {
			return
		}
		var env struct {
			responseSummary
			Response *responseSummary
		}
		if json.Unmarshal([]byte(frame.Data), &env) != nil {
			return
		}
		obj := &env.responseSummary
		if env.Response != nil {
			obj = env.Response
		}
		for _, item := range obj.Output {
			for _, part := range item.Content {
				if part.Type == "output_text" {
					p.text.WriteString(part.Text)
				}
			}
		}
		if u := obj.Usage; u != nil {
			p.usage = &schema.TokenUsage{PromptTokens: u.Input, CompletionTokens: u.Output, TotalTokens: u.Total}
		}
		switch obj.Status {
		case "failed", "cancelled", "incomplete":
			p.reason = obj.Status
		}
	}
}

func (p *projection) result() *einoai.StreamResult {
	res := &einoai.StreamResult{Usage: p.usage, FinishReason: p.reason}
	if p.text.Len() > 0 {
		res.Output = []*schema.Message{schema.AssistantMessage(p.text.String(), nil)}
	}
	return res
}
