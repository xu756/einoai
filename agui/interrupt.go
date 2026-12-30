package agui

import (
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"slices"

	"github.com/ag-ui-protocol/ag-ui/sdks/community/go/pkg/core/types"
	"github.com/cloudwego/eino/schema"
	"github.com/xu756/einoai"
)

// Prompt is optional user-facing interrupt info. Keep private data in
// adk.StatefulInterrupt's state argument, never in the prompt.
type Prompt struct {
	Reason         string         `json:"reason"`
	Message        string         `json:"message"`
	ResponseSchema map[string]any `json:"responseSchema,omitempty"`
	ToolCallID     string         `json:"toolCallId,omitempty"`
}

func init() { schema.RegisterName[Prompt]("einoai.agui.Prompt") }

// Arbitrarily nested JSON Schemas can contain values not registered in gob.
func (p Prompt) GobEncode() ([]byte, error)  { return json.Marshal(p) }
func (p *Prompt) GobDecode(raw []byte) error { return json.Unmarshal(raw, p) }

// Number targets in stable order without exposing internal ADK addresses.
func interrupts(p einoai.Interrupt) ([]types.Interrupt, map[string]string) {
	var items []types.Interrupt
	targets := map[string]string{}
	for i, key := range slices.Sorted(maps.Keys(p.Targets)) {
		id := fmt.Sprintf("%s_%d", p.ID, i)
		targets[id] = key
		item := types.Interrupt{ID: id, Reason: "input"}
		value := p.Targets[key]
		if msg, ok := value.(string); ok {
			item.Message = msg
		} else {
			raw, _ := json.Marshal(value)
			var prompt Prompt
			if json.Unmarshal(raw, &prompt) == nil && (prompt.Message != "" || prompt.ResponseSchema != nil) {
				if prompt.Reason != "" {
					item.Reason = prompt.Reason
				}
				item.Message = prompt.Message
				item.ResponseSchema = prompt.ResponseSchema
				item.ToolCallID = prompt.ToolCallID
			} else if value != nil {
				item.Message = string(raw)
			}
		}
		items = append(items, item)
	}
	return items, targets
}

// AnswersCurrent reports whether a request addresses any current target.
// A retry of an older response can arrive after the agent paused again.
func (in RunAgentInput) AnswersCurrent(p *einoai.Interrupt) bool {
	if p == nil || len(in.Resume) == 0 {
		return false
	}
	_, ids := interrupts(*p)
	for _, answer := range in.Resume {
		if _, ok := ids[answer.InterruptID]; ok {
			return true
		}
	}
	return false
}

func (in RunAgentInput) Answer(p *einoai.Interrupt) (einoai.ResumeRequest, error) {
	if p == nil {
		return einoai.ResumeRequest{}, einoai.ErrNotInterrupted
	}
	items, ids := interrupts(*p)
	reply := einoai.ResumeRequest{InterruptID: p.ID, Targets: map[string]any{}}
	if len(in.Resume) != len(items) {
		return reply, errors.New("resume must cover every interrupt")
	}
	for _, a := range in.Resume {
		key, ok := ids[a.InterruptID]
		if !ok {
			return reply, einoai.ErrNotInterrupted
		}
		delete(ids, a.InterruptID)
		switch a.Status {
		case "resolved":
			if a.Payload == nil {
				return reply, errors.New("missing resume payload")
			}
			for _, item := range items {
				if item.ID != a.InterruptID {
					continue
				}
				switch item.ResponseSchema["type"] {
				case "string":
					value, ok := a.Payload.(string)
					if !ok {
						return reply, errors.New("expected a string answer")
					}
					// interrupts() decodes the prompt's JSON schema into generic values.
					if choices, ok := item.ResponseSchema["enum"].([]any); ok && !slices.Contains(choices, any(value)) {
						return reply, errors.New("unexpected choice")
					}
				case "boolean":
					if _, ok := a.Payload.(bool); !ok {
						return reply, errors.New("expected a boolean answer")
					}
				}
			}
			reply.Targets[key] = a.Payload
		case "cancelled":
			if a.Payload != nil {
				return reply, errors.New("cancelled entry cannot carry an answer")
			}
			reply.Cancelled = true
		default:
			return reply, errors.New("invalid resume status")
		}
	}
	return reply, nil
}
