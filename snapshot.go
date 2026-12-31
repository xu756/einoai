package einoai

import (
	"errors"
	"fmt"
	"maps"

	"github.com/cloudwego/eino/schema"
)

func requestSnapshotMessages(messages []*schema.Message) ([]*schema.Message, error) {
	if len(messages) == 0 {
		return nil, errors.New("messages is required")
	}
	out := make([]*schema.Message, len(messages))
	for i, msg := range messages {
		if msg == nil {
			return nil, fmt.Errorf("message %d is required", i)
		}
		out[i] = cloneMessage(msg)
	}
	return out, nil
}

func cloneMessage(message *schema.Message) *schema.Message {
	if message == nil {
		return nil
	}
	out := *message
	out.Extra = cloneAnyMap(message.Extra)

	if message.ResponseMeta != nil {
		responseMeta := *message.ResponseMeta
		if message.ResponseMeta.Usage != nil {
			usage := *message.ResponseMeta.Usage
			responseMeta.Usage = &usage
		}
		if message.ResponseMeta.LogProbs != nil {
			logProbs := *message.ResponseMeta.LogProbs
			logProbs.Content = append([]schema.LogProb(nil), message.ResponseMeta.LogProbs.Content...)
			for i := range logProbs.Content {
				logProbs.Content[i].Bytes = append([]int64(nil), message.ResponseMeta.LogProbs.Content[i].Bytes...)
				logProbs.Content[i].TopLogProbs = append([]schema.TopLogProb(nil), message.ResponseMeta.LogProbs.Content[i].TopLogProbs...)
				for j := range logProbs.Content[i].TopLogProbs {
					logProbs.Content[i].TopLogProbs[j].Bytes = append([]int64(nil), message.ResponseMeta.LogProbs.Content[i].TopLogProbs[j].Bytes...)
				}
			}
			responseMeta.LogProbs = &logProbs
		}
		out.ResponseMeta = &responseMeta
	}

	if message.ToolCalls != nil {
		out.ToolCalls = append([]schema.ToolCall(nil), message.ToolCalls...)
		for i := range out.ToolCalls {
			if message.ToolCalls[i].Index != nil {
				index := *message.ToolCalls[i].Index
				out.ToolCalls[i].Index = &index
			}
			out.ToolCalls[i].Extra = cloneAnyMap(message.ToolCalls[i].Extra)
		}
	}
	if message.MultiContent != nil {
		out.MultiContent = cloneLegacyMultiContent(message.MultiContent)
	}
	if message.UserInputMultiContent != nil {
		out.UserInputMultiContent = cloneInputMultiContent(message.UserInputMultiContent)
	}
	if message.AssistantGenMultiContent != nil {
		out.AssistantGenMultiContent = cloneOutputMultiContent(message.AssistantGenMultiContent)
	}
	return &out
}

func cloneLegacyMultiContent(parts []schema.ChatMessagePart) []schema.ChatMessagePart {
	out := append([]schema.ChatMessagePart(nil), parts...)
	for i := range out {
		if parts[i].ImageURL != nil {
			value := *parts[i].ImageURL
			value.Extra = cloneAnyMap(parts[i].ImageURL.Extra)
			out[i].ImageURL = &value
		}
		if parts[i].AudioURL != nil {
			value := *parts[i].AudioURL
			value.Extra = cloneAnyMap(parts[i].AudioURL.Extra)
			out[i].AudioURL = &value
		}
		if parts[i].VideoURL != nil {
			value := *parts[i].VideoURL
			value.Extra = cloneAnyMap(parts[i].VideoURL.Extra)
			out[i].VideoURL = &value
		}
		if parts[i].FileURL != nil {
			value := *parts[i].FileURL
			value.Extra = cloneAnyMap(parts[i].FileURL.Extra)
			out[i].FileURL = &value
		}
	}
	return out
}

func cloneInputMultiContent(parts []schema.MessageInputPart) []schema.MessageInputPart {
	out := append([]schema.MessageInputPart(nil), parts...)
	for i := range out {
		out[i].Extra = cloneAnyMap(parts[i].Extra)
		if parts[i].Image != nil {
			value := *parts[i].Image
			value.MessagePartCommon = cloneMessagePartCommon(parts[i].Image.MessagePartCommon)
			out[i].Image = &value
		}
		if parts[i].Audio != nil {
			value := *parts[i].Audio
			value.MessagePartCommon = cloneMessagePartCommon(parts[i].Audio.MessagePartCommon)
			out[i].Audio = &value
		}
		if parts[i].Video != nil {
			value := *parts[i].Video
			value.MessagePartCommon = cloneMessagePartCommon(parts[i].Video.MessagePartCommon)
			out[i].Video = &value
		}
		if parts[i].File != nil {
			value := *parts[i].File
			value.MessagePartCommon = cloneMessagePartCommon(parts[i].File.MessagePartCommon)
			out[i].File = &value
		}
		if parts[i].ToolSearchResult != nil {
			value := *parts[i].ToolSearchResult
			out[i].ToolSearchResult = &value
		}
	}
	return out
}

func cloneOutputMultiContent(parts []schema.MessageOutputPart) []schema.MessageOutputPart {
	out := append([]schema.MessageOutputPart(nil), parts...)
	for i := range out {
		out[i].Extra = cloneAnyMap(parts[i].Extra)
		if parts[i].Image != nil {
			value := *parts[i].Image
			value.MessagePartCommon = cloneMessagePartCommon(parts[i].Image.MessagePartCommon)
			out[i].Image = &value
		}
		if parts[i].Audio != nil {
			value := *parts[i].Audio
			value.MessagePartCommon = cloneMessagePartCommon(parts[i].Audio.MessagePartCommon)
			out[i].Audio = &value
		}
		if parts[i].Video != nil {
			value := *parts[i].Video
			value.MessagePartCommon = cloneMessagePartCommon(parts[i].Video.MessagePartCommon)
			out[i].Video = &value
		}
		if parts[i].Reasoning != nil {
			value := *parts[i].Reasoning
			out[i].Reasoning = &value
		}
		if parts[i].StreamingMeta != nil {
			value := *parts[i].StreamingMeta
			out[i].StreamingMeta = &value
		}
	}
	return out
}

func cloneMessagePartCommon(value schema.MessagePartCommon) schema.MessagePartCommon {
	out := value
	out.URL = cloneStringPointer(value.URL)
	out.FileID = cloneStringPointer(value.FileID)
	out.Base64Data = cloneStringPointer(value.Base64Data)
	out.Extra = cloneAnyMap(value.Extra)
	return out
}

func cloneStringPointer(value *string) *string {
	if value == nil {
		return nil
	}
	out := *value
	return &out
}

func cloneRunInfo(run *RunInfo) *RunInfo {
	if run == nil {
		return nil
	}
	out := *run
	out.Metadata = cloneAnyMap(run.Metadata)
	return &out
}

func cloneAnyMap(src map[string]any) map[string]any {
	if src == nil {
		return nil
	}
	out := make(map[string]any, len(src))
	for key, value := range src {
		out[key] = cloneAnyValue(value)
	}
	return out
}

func cloneAnyValue(value any) any {
	switch value := value.(type) {
	case map[string]string:
		return maps.Clone(value)
	case map[string]any:
		return cloneAnyMap(value)
	case []any:
		out := make([]any, len(value))
		for i := range value {
			out[i] = cloneAnyValue(value[i])
		}
		return out
	default:
		return value
	}
}

func cloneMessages(messages []*schema.Message) []*schema.Message {
	if messages == nil {
		return nil
	}
	out := make([]*schema.Message, len(messages))
	for i := range messages {
		out[i] = cloneMessage(messages[i])
	}
	return out
}

func cloneTokenUsage(usage *schema.TokenUsage) *schema.TokenUsage {
	if usage == nil {
		return nil
	}
	out := *usage
	return &out
}
