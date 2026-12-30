package agui_test

import (
	"encoding/json"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/cloudwego/eino/schema"
	"github.com/xu756/einoai"
	"github.com/xu756/einoai/agui"
)

func TestInputAndPublicSnapshots(t *testing.T) {
	in, err := agui.Decode(strings.NewReader(`{
		"threadId":"thread", "runId":"turn", "state":{"city":"Beijing"},
		"context":[{"description":"locale","value":"zh"}],
		"tools":[{"name":"show","description":"show an image","parameters":{"type":"object"}}],
		"messages":[
			{"id":"sys","role":"developer","content":"private instructions"},
			{"id":"u","role":"user","encryptedValue":"private blob","content":[
				{"type":"text","text":"describe"},
				{"type":"image","source":{"type":"url","value":"https://example.com/image"}},
				{"type":"audio","source":{"type":"data","value":"YQ==","mimeType":"audio/mp3"}},
				{"type":"document","source":{"type":"file","value":"report"}}
			]},
			{"id":"a","role":"assistant","toolCalls":[{"id":"call","type":"function","function":{"name":"show","arguments":"{}"}}]},
			{"id":"r","role":"tool","toolCallId":"call","content":[{"type":"text","text":"ok"},{"type":"image","source":{"type":"file","value":"img"}}]},
			{"id":"p","role":"reasoning","content":"private reasoning"},
			{"id":"card","role":"activity","activityType":"weather","content":{"city":"Beijing"}}
		]}`))
	if err != nil {
		t.Fatal(err)
	}
	opts, err := in.Options()
	if err != nil || len(opts) != 2 {
		t.Fatal(err, len(opts))
	}
	msgs, err := in.MessagesForAgent()
	if err != nil || len(msgs) != 5 {
		t.Fatal(err, len(msgs))
	}
	if msgs[0].Role != schema.User || msgs[1].Role != schema.System || msgs[2].Content != "" {
		t.Fatal(msgs)
	}
	parts := msgs[2].UserInputMultiContent
	if len(parts) != 4 || parts[0].Text != "describe" || *parts[1].Image.URL != "https://example.com/image" || *parts[2].Audio.Base64Data != "YQ==" || *parts[3].File.FileID != "report" {
		t.Fatal(parts)
	}
	if msgs[3].ToolCalls[0].ID != "call" || msgs[4].ToolCallID != "call" || len(msgs[4].UserInputMultiContent) != 2 {
		t.Fatal(msgs)
	}
	data, err := json.Marshal(in.Snapshots())
	if err != nil || strings.Contains(string(data), "private") || !strings.Contains(string(data), "weather") || !strings.Contains(string(data), "STATE_SNAPSHOT") {
		t.Fatal(err, string(data))
	}
}

func TestToolVisibilityAndFrontendActions(t *testing.T) {
	call := func(id, name string) *schema.Message {
		return schema.AssistantMessage("", []schema.ToolCall{{ID: id, Type: "function", Function: schema.FunctionCall{Name: name, Arguments: `{"q":1}`}}})
	}
	result := &einoai.RunResult{
		Run: &einoai.RunInfo{SessionID: "thread", RunID: "task", ExchangeID: "turn", CreatedAt: time.Now(), Status: einoai.RunStatusCompleted,
			Metadata: map[string]any{"frontend_tools": `["show"]`}},
		Output: []*schema.Message{
			call("internal", "db_query"),
			{Role: schema.Tool, ToolCallID: "internal", Content: "secret"},
			call("action", "show"),
		},
		UIEvents: []einoai.UIRecord{{Before: 2, Data: `{"type":"ACTIVITY_SNAPSHOT","messageId":"card","activityType":"weather","content":{"city":"Tokyo"}}`}},
	}
	for _, visible := range []bool{false, true} {
		stream, err := einoai.ReplayResult(t.Context(), result)
		if err != nil {
			t.Fatal(err)
		}
		rec := httptest.NewRecorder()
		err = agui.WriteStream(t.Context(), rec, result.Run, stream, -1, false, agui.Visibility{Tool: func(name string) bool { return visible && name == "db_query" }})
		stream.Close()
		if err != nil {
			t.Fatal(err)
		}
		body := rec.Body.String()
		for _, token := range []string{"internal", "db_query", "TOOL_CALL_RESULT", "secret"} {
			if strings.Contains(body, token) != visible {
				t.Fatal(token, body)
			}
		}
		for _, token := range []string{"ACTIVITY_SNAPSHOT", "Tokyo", `"toolCallName":"show"`, `"pendingToolCallIds":["action"]`} {
			if strings.Count(body, token) != 1 {
				t.Fatal(token, body)
			}
		}
		if strings.Count(body, "TOOL_CALL_START") != strings.Count(body, "TOOL_CALL_END") {
			t.Fatal(body)
		}
	}
}

func TestMultipleInterrupts(t *testing.T) {
	p := &einoai.Interrupt{ID: "pause", Targets: map[string]any{"b": "Name?", "a": agui.Prompt{Reason: "approval", Message: "Approve?", ResponseSchema: map[string]any{"type": "boolean"}}}}
	var in agui.RunAgentInput
	if err := json.Unmarshal([]byte(`{"resume":[{"interruptId":"pause_1","status":"resolved","payload":"Ada"},{"interruptId":"pause_0","status":"resolved","payload":false}]}`), &in); err != nil {
		t.Fatal(err)
	}
	reply, err := in.Answer(p)
	if err != nil || reply.Targets["a"] != false || reply.Targets["b"] != "Ada" {
		t.Fatal(reply, err)
	}
	in.Resume[0].InterruptID = "pause_0"
	if _, err := in.Answer(p); err == nil {
		t.Fatal("duplicate interrupt accepted")
	}
	in.Resume = in.Resume[:1]
	if _, err := in.Answer(p); err == nil {
		t.Fatal("partial answer accepted")
	}
}
