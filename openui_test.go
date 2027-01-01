package einoai_test

import (
	"encoding/json"
	"testing"
	"time"

	"github.com/xu756/einoai"
	"github.com/xu756/einoai/agui"
)

func TestOpenUIReplay(t *testing.T) {
	result := &einoai.RunResult{Run: &einoai.RunInfo{SessionID: "t", RunID: "r", ExchangeID: "e", CreatedAt: time.Now(), Status: einoai.RunStatusCompleted}}
	start := einoai.OpenUIContent{Source: `root = Card("加载中", [])`}
	end := einoai.OpenUIContent{Source: `root = Card("完成", [Text("100%")])`, Fallback: "已完成"}
	for _, event := range []einoai.UIEvent{start.Snapshot("card"), end.Delta("card")} {
		data, err := json.Marshal(event)
		if err != nil {
			t.Fatal(err)
		}
		result.UIEvents = append(result.UIEvents, einoai.UIRecord{Data: string(data)})
	}
	stream, err := einoai.ReplayResult(t.Context(), result)
	if err != nil {
		t.Fatal(err)
	}
	defer stream.Close()
	thread, err := agui.ReadThread(t.Context(), result.Run, stream, agui.Visibility{})
	if err != nil {
		t.Fatal(err)
	}
	if len(thread.Messages) != 1 || thread.Messages[0].ID != "card" || thread.Messages[0].ActivityType != "openui" {
		t.Fatal(thread.Messages)
	}
	data, err := json.Marshal(thread.Messages[0].Content)
	if err != nil {
		t.Fatal(err)
	}
	var content einoai.OpenUIContent
	if err := json.Unmarshal(data, &content); err != nil || content != end {
		t.Fatal(err, content)
	}
}
