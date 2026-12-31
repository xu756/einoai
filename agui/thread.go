package agui

import (
	"context"
	"encoding/json"
	"errors"
	"time"

	"github.com/ag-ui-protocol/ag-ui/sdks/community/go/pkg/core/types"
	jsonpatch "github.com/evanphx/json-patch/v5"
	"github.com/xu756/einoai"
)

// Thread is an application resource containing public AG-UI messages.
// It deliberately omits private model input, checkpoints and internal IDs.
type Thread struct {
	TitleSource     einoai.TitleSource `json:"titleSource,omitempty"`
	ThreadID        string             `json:"threadId"`
	Title           string             `json:"title,omitempty"`
	ModelID         string             `json:"modelId,omitempty"`
	ReasoningEffort string             `json:"reasoningEffort,omitempty"`
	Status          string             `json:"status"`
	State           any                `json:"state,omitempty"`
	Messages        []types.Message    `json:"messages"`
}

type ThreadSummary struct {
	TitleSource     einoai.TitleSource `json:"titleSource,omitempty"`
	ID              string             `json:"id"`
	Title           string             `json:"title"`
	UpdatedAt       time.Time          `json:"updatedAt"`
	ModelID         string             `json:"modelId,omitempty"`
	ReasoningEffort string             `json:"reasoningEffort,omitempty"`
	Preview         string             `json:"preview,omitempty"`
	Status          string             `json:"status"`
}

// ReadThread applies the same visibility and tool rules used for SSE. Pass a
// terminal stream from SubscribeEvents or ReplayResult, and close it afterwards.
func ReadThread(ctx context.Context, run *einoai.RunInfo, stream einoai.EventStream, visibility Visibility) (*Thread, error) {
	t := &Thread{ThreadID: run.SessionID, Status: "completed", Messages: []types.Message{}}
	t.Title, _ = run.Metadata["title"].(string)
	t.ModelID, _ = run.Metadata["modelId"].(string)
	t.ReasoningEffort, _ = run.Metadata["reasoningEffort"].(string)
	switch run.Status {
	case einoai.RunStatusFailed:
		t.Status = "failed"
	case einoai.RunStatusCancelled:
		t.Status = "idle"
	case einoai.RunStatusCompleted:
	default:
		return nil, errors.New("cannot materialize an active run")
	}
	p := newProjection(t)
	if err := encode(ctx, run, stream, visibility, func(v any, _ bool) error { return p.apply(v) }); err != nil {
		return nil, err
	}
	p.flush()
	return t, nil
}

// A projection consumes the exact public events used on the wire. Buffer text
// and arguments per message to avoid a string allocation on every delta.
type projection struct {
	thread           *Thread
	text, args       map[string][]byte
	positions, calls map[string]int
}

func newProjection(t *Thread) *projection {
	p := &projection{thread: t}
	p.reset()
	return p
}
func (p *projection) reset() {
	p.text, p.args = map[string][]byte{}, map[string][]byte{}
	p.positions, p.calls = map[string]int{}, map[string]int{}
	for i, m := range p.thread.Messages {
		p.positions[m.ID] = i
	}
}
func (p *projection) put(m types.Message) {
	if i, ok := p.positions[m.ID]; ok {
		p.thread.Messages[i] = m
		return
	}
	p.positions[m.ID] = len(p.thread.Messages)
	p.thread.Messages = append(p.thread.Messages, m)
}
func (p *projection) apply(v any) error {
	e, ok := v.(event)
	if !ok {
		raw, ok := v.(json.RawMessage)
		if !ok || json.Unmarshal(raw, &e) != nil {
			return errors.New("invalid UI event")
		}
	}
	id, _ := e["messageId"].(string)
	tc, _ := e["toolCallId"].(string)
	delta, _ := e["delta"].(string)
	switch e["type"] {
	case "MESSAGES_SNAPSHOT":
		raw, err := json.Marshal(e["messages"])
		if err != nil {
			return err
		}
		if err = json.Unmarshal(raw, &p.thread.Messages); err != nil {
			return err
		}
		p.reset()
	case "STATE_SNAPSHOT":
		p.thread.State = e["snapshot"]
	case "STATE_DELTA":
		var err error
		p.thread.State, err = patchValue(p.thread.State, e["delta"])
		return err
	case "ACTIVITY_SNAPSHOT":
		kind, _ := e["activityType"].(string)
		p.put(types.Message{ID: id, Role: "activity", ActivityType: kind, Content: e["content"]})
	case "ACTIVITY_DELTA":
		i, ok := p.positions[id]
		if !ok || p.thread.Messages[i].Role != "activity" {
			return errors.New("missing activity snapshot")
		}
		updated, err := patchValue(p.thread.Messages[i].Content, e["patch"])
		if err != nil {
			return err
		}
		p.thread.Messages[i].Content = updated
	case "TEXT_MESSAGE_START", "REASONING_MESSAGE_START":
		role, _ := e["role"].(string)
		p.put(types.Message{ID: id, Role: types.Role(role), Content: ""})
		p.text[id] = nil
	case "TEXT_MESSAGE_CONTENT", "REASONING_MESSAGE_CONTENT":
		p.text[id] = append(p.text[id], delta...)
	case "TOOL_CALL_START":
		name, _ := e["toolCallName"].(string)
		mid := "call_" + tc
		p.put(types.Message{ID: mid, Role: "assistant", ToolCalls: []types.ToolCall{{ID: tc, Type: "function", Function: types.FunctionCall{Name: name}}}})
		p.calls[tc] = p.positions[mid]
	case "TOOL_CALL_ARGS":
		p.args[tc] = append(p.args[tc], delta...)
	case "TOOL_CALL_RESULT":
		p.put(types.Message{ID: id, Role: "tool", ToolCallID: tc, Content: e["content"]})
	}
	return nil
}

func (p *projection) flush() {
	for id, b := range p.text {
		if i, ok := p.positions[id]; ok {
			p.thread.Messages[i].Content = string(b)
		}
	}
	for tc, b := range p.args {
		if i, ok := p.calls[tc]; ok && len(p.thread.Messages[i].ToolCalls) > 0 {
			p.thread.Messages[i].ToolCalls[0].Function.Arguments = string(b)
		}
	}
}

func patchValue(value, delta any) (any, error) {
	if value == nil {
		value = map[string]any{}
	}
	data, err := json.Marshal(value)
	if err != nil {
		return nil, err
	}
	raw, err := json.Marshal(delta)
	if err != nil {
		return nil, err
	}
	patch, err := jsonpatch.DecodePatch(raw)
	if err != nil {
		return nil, err
	}
	opts := jsonpatch.NewApplyOptions()
	opts.SupportNegativeIndices = false
	opts.AccumulatedCopySizeLimit = 16 << 20
	data, err = patch.ApplyWithOptions(data, opts)
	if err != nil {
		return nil, err
	}
	var result any
	err = json.Unmarshal(data, &result)
	return result, err
}
