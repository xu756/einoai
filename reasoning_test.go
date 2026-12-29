package einoai

import (
	"context"
	"github.com/cloudwego/eino/schema"
	"testing"
)

func TestOnlyStructuredReasoningIsSeparated(t *testing.T) {
	store, cleanup := newTestRedisStore(t)
	defer cleanup()
	ctx := context.Background()
	if err := store.initRun(ctx, &RunInfo{SessionID: "s", RunID: "r", Status: RunStatusRunning}); err != nil {
		t.Fatal(err)
	}
	b := newRunEventBuilder(&service{store: store}, "s", "r")
	for _, msg := range []*schema.Message{
		{Role: schema.Assistant, ReasoningContent: "native", Content: "<thi"},
		{Content: "nk>literal</think>"},
		{Content: "<th"},
	} {
		if err := b.writeMessage(ctx, msg); err != nil {
			t.Fatal(err)
		}
	}
	events, err := store.readAfter(ctx, "s", "r", "0-0", 0, 20)
	if err != nil {
		t.Fatal(err)
	}
	var text, reasoning string
	for _, e := range events {
		switch e.Type {
		case EventTextDelta:
			d, _ := DecodeEventData[TextData](e)
			text += d.Delta
		case EventReasoningDelta:
			d, _ := DecodeEventData[ReasoningData](e)
			reasoning += d.Delta
		}
	}
	if text != "<think>literal</think><th" || reasoning != "native" {
		t.Fatalf("text=%q reasoning=%q", text, reasoning)
	}
}
