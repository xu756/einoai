package responses

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"strings"
	"testing"
	"time"

	"github.com/cloudwego/eino/schema"
	"github.com/xu756/einoai"
)

func TestInputConversion(t *testing.T) {
	req, err := DecodeRequest(strings.NewReader(`{"instructions":"system","input":[
  {"role":"developer","content":"guide"},
  {"role":"user","content":[{"type":"input_text","text":"read"},{"type":"input_image","image_url":"https://example.org/img","detail":"low"},{"type":"input_file","file_id":"file_1"}]},
  {"type":"message","role":"assistant","content":[{"type":"output_text","text":"calling"}]},
  {"type":"function_call","name":"f","call_id":"a","arguments":"{}"},
  {"type":"function_call","name":"g","call_id":"b","arguments":"{}"},
  {"type":"function_call_output","call_id":"a","output":"ok"},
  {"type":"function_call_output","call_id":"b","output":"ok"}
 ]}`))
	if err != nil {
		t.Fatal(err)
	}
	msgs, err := ToSchemaMessages(req)
	if err != nil {
		t.Fatal(err)
	}
	if len(msgs) != 6 || msgs[0].Content != "system" || msgs[1].Role != schema.System || msgs[1].Content != "guide" {
		t.Fatalf("bad messages %v", msgs)
	}
	parts := msgs[2].UserInputMultiContent
	if len(parts) != 3 || parts[0].Text != "read" || *parts[1].Image.URL != "https://example.org/img" || *parts[2].File.FileID != "file_1" {
		t.Fatal(parts)
	}
	if len(msgs[3].ToolCalls) != 2 || msgs[3].Content != "calling" || msgs[4].Role != schema.Tool || msgs[5].ToolCallID != "b" {
		t.Fatal(msgs)
	}
}

func TestInvalidInput(t *testing.T) {
	for _, body := range []string{
		`{}`, `{"input":""}`, `{"input":[]}`, `{"input":1}`, `{"input":"a"}{}`,
		`{"input":[{"role":"unknown","content":"x"}]}`,
		`{"input":[{"type":"function_call_output","output":"x"}]}`,
		`{"input":[{"role":"user","content":[{"type":"input_image"}]}]}`,
		`{"input":[{"role":"user","content":[{"type":"bad"}]}]}`,
		`{"input":"a","previous_response_id":"resp_x"}`, `{"input":"a","tools":[{}]}`,
		`{"input":"a","background":true}`, `{"input":"a","max_output_tokens":-1}`,
	} {
		req, err := DecodeRequest(strings.NewReader(body))
		if err == nil {
			_, err = ToSchemaMessages(req)
		}
		if err == nil {
			t.Errorf("accepted %s", body)
		}
	}
}

type events []einoai.RunEvent

func (s *events) Next(context.Context) (*einoai.RunEvent, error) {
	if len(*s) == 0 {
		return nil, io.EOF
	}
	ev := (*s)[0]
	*s = (*s)[1:]
	return &ev, nil
}
func (*events) Close() error { return nil }

func TestWireLifecycle(t *testing.T) {
	for _, tc := range []struct{ reason, status, detail string }{
		{"stop", "completed", ""}, {"length", "incomplete", "max_output_tokens"}, {"content_filter", "incomplete", "content_filter"}, {"error", "failed", ""},
	} {
		t.Run(tc.reason, func(t *testing.T) {
			stream := events{
				{Type: einoai.EventRunCreated, RunID: "r1", CreatedAt: time.Unix(100, 0)},
				{Type: einoai.EventReasoningDelta, Data: einoai.ReasoningData{Delta: "private"}},
				{Type: einoai.EventToolCall, Data: einoai.ToolCallData{Name: "private"}},
				{Type: einoai.EventFinish, Data: einoai.FinishData{FinishReason: "tool_calls"}},
				{Type: einoai.EventToolResult, Data: einoai.ToolResultData{Content: "private"}},
				{Type: einoai.EventTextDelta, RunID: "r1", Data: einoai.TextData{Delta: "hello"}},
			}
			if tc.reason == "error" {
				stream = append(stream, einoai.RunEvent{Type: einoai.EventError, Data: einoai.ErrorData{Message: "failed model"}})
			}
			stream = append(stream, einoai.RunEvent{Type: einoai.EventFinish, Data: einoai.FinishData{FinishReason: tc.reason, Output: []*schema.Message{schema.AssistantMessage("private", nil)}, Usage: &schema.TokenUsage{PromptTokens: 2, CompletionTokens: 4, TotalTokens: 6, CompletionTokensDetails: schema.CompletionTokensDetails{ReasoningTokens: 1}}}})
			copyOfStream := stream
			var buf bytes.Buffer
			result, err := WriteStreamTo(context.Background(), &buf, nil, Request{Model: "m"}, &stream)
			if (err != nil) != (tc.reason == "error") || len(result.Output) != 1 {
				t.Fatalf("err %v, result %v", err, result)
			}
			body := buf.String()
			if strings.Contains(body, "private") || strings.Contains(body, "[DONE]") || strings.Count(body, "event: response."+tc.status+"\n") != 1 {
				t.Fatal(body)
			}
			var final Response
			names := []string{"created", "in_progress", "output_item.added", "content_part.added", "output_text.delta", "output_text.done", "content_part.done", "output_item.done", tc.status}
			frames := strings.Split(strings.TrimSpace(body), "\n\n")
			if len(frames) != len(names) {
				t.Fatal(body)
			}
			for i, frame := range frames {
				header, data, _ := strings.Cut(frame, "\ndata: ")
				var event struct {
					Type     string   `json:"type"`
					Number   int      `json:"sequence_number"`
					Response Response `json:"response"`
				}
				if err := json.Unmarshal([]byte(data), &event); err != nil {
					t.Fatal(err)
				}
				if event.Number != i || header != "event: "+event.Type || event.Type != "response."+names[i] {
					t.Fatal(frame)
				}
				final = event.Response
			}
			if final.Status != tc.status || final.ID != "resp_r1" || final.Output[0].Content[0].Text != "hello" || final.Usage.OutputTokensDetails.ReasoningTokens != 1 {
				t.Fatal(final)
			}
			if tc.detail != "" && final.IncompleteDetails.Reason != tc.detail {
				t.Fatal(final)
			}
			collected, _, _ := Collect(context.Background(), Request{Model: "m"}, &copyOfStream)
			a, _ := json.Marshal(collected)
			b, _ := json.Marshal(final)
			if !bytes.Equal(a, b) {
				t.Fatalf("mismatched final response %s %s", a, b)
			}
		})
	}
}

func TestUnexpectedEOF(t *testing.T) {
	stream := events{{Type: einoai.EventRunCreated, RunID: "r"}}
	var b bytes.Buffer
	_, err := WriteStreamTo(context.Background(), &b, nil, Request{}, &stream)
	if !errors.Is(err, io.ErrUnexpectedEOF) || strings.Contains(b.String(), "response.completed") || !strings.Contains(b.String(), "event: error") {
		t.Fatalf("err=%v response=%s", err, b.String())
	}
}
