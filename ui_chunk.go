package einoai

import (
	"context"
	"encoding/json"
	"errors"
)

// UIMessageChunk explicitly opts an ADK CustomizedOutput into the public
// useChat stream. Arbitrary ADK output is private by default.
type UIMessageChunk map[string]any

// UIChunkData anchors supplemental UI events relative to persisted messages.
type UIChunkData struct {
	Before int    `json:"before"`
	Data   string `json:"data"`
}

func (b *runEventBuilder) writeUIChunk(ctx context.Context, chunk UIMessageChunk) error {
	kind, _ := chunk["type"].(string)
	switch kind {
	case "", "start", "finish", "abort", "error":
		return errors.New("missing or reserved UI chunk type")
	}
	data, err := json.Marshal(chunk)
	if err != nil {
		return err
	}
	offset := len(b.outputMessages)
	if len(b.assistantChunks) > 0 {
		offset++
	}
	record := UIChunkData{Before: offset, Data: string(data)}
	if _, err = b.sink.appendEvent(ctx, b.sessionID, b.runID, EventUIChunk, record); err != nil {
		return err
	}
	b.uiChunks = append(b.uiChunks, record)
	return nil
}
