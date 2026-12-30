package einoai

import (
	"context"
	"encoding/json"
	"errors"

	"github.com/cloudwego/eino/schema"
)

// UIEvent explicitly opts an ADK CustomizedOutput into the public
// AG-UI stream. Arbitrary ADK output is private by default.
type UIEvent map[string]any

func init() { schema.RegisterName[UIEvent]("einoai.UIEvent") }

// ADK retains CustomizedOutput in the checkpoint. JSON handles nested
// values without requiring applications to gob-register every map type.
func (e UIEvent) GobEncode() ([]byte, error)   { return json.Marshal(e) }
func (e *UIEvent) GobDecode(data []byte) error { return json.Unmarshal(data, e) }

// UIRecord anchors supplemental UI events relative to persisted messages.
type UIRecord struct {
	Before int    `json:"before"`
	Data   string `json:"data"`
}

func (b *runEventBuilder) writeUIEvent(ctx context.Context, chunk UIEvent) error {
	kind, _ := chunk["type"].(string)
	switch kind {
	case "STEP_STARTED", "STEP_FINISHED", "STATE_SNAPSHOT", "STATE_DELTA", "MESSAGES_SNAPSHOT", "ACTIVITY_SNAPSHOT", "ACTIVITY_DELTA", "CUSTOM", "SUBAGENT_STARTED", "SUBAGENT_FINISHED", "SUBAGENT_ERROR":
	default:
		return errors.New("unsupported or reserved AG-UI event type")
	}
	data, err := json.Marshal(chunk)
	if err != nil {
		return err
	}
	offset := len(b.outputMessages)
	if len(b.assistantChunks) > 0 {
		offset++
	}
	record := UIRecord{Before: offset, Data: string(data)}
	if _, err = b.sink.appendEvent(ctx, b.sessionID, b.runID, EventUI, record); err != nil {
		return err
	}
	b.uiEvents = append(b.uiEvents, record)
	return nil
}
