package httpapi_test

import (
	"context"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/alicebob/miniredis/v2"
	sdk "github.com/openai/openai-go/v3"
	"github.com/openai/openai-go/v3/option"
	"github.com/redis/go-redis/v9"
	"github.com/xu756/einoai"
	"github.com/xu756/einoai/httpapi"
	"github.com/xu756/einoai/openai"
	"github.com/xu756/einoai/responses"
)

func sdkDB(t *testing.T) *redis.Client {
	db := redis.NewClient(&redis.Options{Addr: miniredis.RunT(t).Addr()})
	t.Cleanup(func() { db.Close() })
	return db
}

func TestEinoGoSDK(t *testing.T) {
	cfg := sdkAgents(t)
	server := httptest.NewServer(httpapi.New(einoai.NewService(sdkDB(t)), cfg))
	defer server.Close()
	c := sdk.NewClient(option.WithAPIKey("client"), option.WithBaseURL(server.URL+"/v1"), option.WithMaxRetries(0))
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	chat, stream, err := openai.DecodeSDKRequest(strings.NewReader(toolRequest))
	if err != nil || !stream {
		t.Fatal(err)
	}
	completion, err := c.Chat.Completions.New(ctx, chat)
	if err != nil || len(completion.Choices) != 1 || len(completion.Choices[0].Message.ToolCalls) != 1 {
		t.Fatalf("chat %v %v", completion, err)
	}
	chunks := c.Chat.Completions.NewStreaming(ctx, chat)
	defer chunks.Close()
	var acc sdk.ChatCompletionAccumulator
	for chunks.Next() {
		if !acc.AddChunk(chunks.Current()) {
			t.Fatal("invalid chunk")
		}
	}
	if chunks.Err() != nil || acc.Usage.TotalTokens != 8 || len(acc.Choices) != 1 || len(acc.Choices[0].Message.ToolCalls) != 1 || acc.Choices[0].Message.ToolCalls[0].Function.Arguments != `{"x":1}` {
		t.Fatalf("chat tool stream %v %v", acc, chunks.Err())
	}
	resp, stream, err := responses.DecodeSDKRequest(strings.NewReader(responseRequest))
	if err != nil || !stream {
		t.Fatal(err)
	}
	res, err := c.Responses.New(ctx, resp)
	if err != nil || res.ID != "resp_1" || res.PreviousResponseID != "resp_prev" || res.OutputText() != `{"ok":true}` {
		t.Fatalf("response %v %v", res, err)
	}
	events := c.Responses.NewStreaming(ctx, resp)
	defer events.Close()
	var names []string
	for events.Next() {
		event := events.Current()
		names = append(names, event.Type)
	}
	if events.Err() != nil || len(names) != 9 || names[8] != "response.completed" {
		t.Fatalf("events %v %v", names, events.Err())
	}
}
