// Package clienttools selects public function calls from a completed ADK turn.
package clienttools

import (
	"strings"

	"github.com/cloudwego/eino/schema"
	"github.com/xu756/einoai"
)

type Call struct {
	ID, Name, Arguments string
	Deltas              []string
}

// Tracker keeps the original argument fragments. Only the final assistant
// message can request execution by the client. Calls consumed by a server
// tool, even one with the same name, stay private.
type Tracker struct {
	names  map[string]bool
	deltas map[string][]string
}

func (t *Tracker) Declare(name string) {
	if t.names == nil {
		t.names = make(map[string]bool)
		t.deltas = make(map[string][]string)
	}
	if name != "" {
		t.names[name] = true
	}
}
func (t *Tracker) Observe(ev *einoai.RunEvent) {
	if len(t.names) == 0 {
		return
	}
	switch ev.Type {
	case einoai.EventToolCall:
		d, ok := einoai.DecodeEventData[einoai.ToolCallData](ev)
		if ok && t.names[d.Name] && d.Arguments != "" {
			t.deltas[d.ID] = append(t.deltas[d.ID], d.Arguments)
		}
	case einoai.EventToolResult:
		if d, ok := einoai.DecodeEventData[einoai.ToolResultData](ev); ok {
			delete(t.deltas, d.ToolCallID)
		}
	}
}
func (t *Tracker) Final(d einoai.FinishData) []Call {
	if len(t.names) == 0 || len(d.Output) == 0 || d.FinishReason != "stop" {
		return nil
	}
	last := d.Output[len(d.Output)-1]
	if last == nil || last.Role != schema.Assistant {
		return nil
	}
	var calls []Call
	for _, tc := range last.ToolCalls {
		if !t.names[tc.Function.Name] || tc.ID == "" {
			continue
		}
		parts := t.deltas[tc.ID]
		if len(parts) == 0 || strings.Join(parts, "") != tc.Function.Arguments {
			parts = []string{tc.Function.Arguments}
		}
		calls = append(calls, Call{ID: tc.ID, Name: tc.Function.Name, Arguments: tc.Function.Arguments, Deltas: parts})
	}
	return calls
}
