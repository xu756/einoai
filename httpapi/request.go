package httpapi

import (
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strconv"

	"github.com/cloudwego/eino/adk"
	"github.com/cloudwego/eino/components/model"
	"github.com/cloudwego/eino/schema"

	"github.com/xu756/einoai/aisdk"
	"github.com/xu756/einoai/openai"
	"github.com/xu756/einoai/responses"
)

const (
	ui       = "aisdk"
	chat     = "chat"
	response = "responses"
)

// Save only the settings needed to reproduce frames, never the prompt.
type format struct {
	protocol     string
	wire         *wireOptions
	sampling     *sampling
	model        string
	stream       bool
	includeUsage bool
	metadata     map[string]string
}

type sampling struct {
	Temperature     *float64 `json:"temperature,omitempty"`
	TopP            *float64 `json:"top_p,omitempty"`
	MaxOutputTokens *int     `json:"max_output_tokens,omitempty"`
}

type input struct {
	format
	session             string
	chatOnly, typedOnly bool

	messages []*schema.Message
	options  []adk.AgentRunOption
}

func decode(protocol string, body io.Reader, defaultModel string) (input, error) {
	in := input{format: format{protocol: protocol}}
	var err error
	var temperature, topP *float64
	var maxTokens *int
	var opts []model.Option
	m := newModelOptions()
	switch protocol {
	case ui:
		req, e := aisdk.DecodeCompletionsRequest(body)
		if e != nil {
			return in, e
		}
		in.model, in.session, in.stream = req.Model, req.ID, true
		in.messages, err = aisdk.ToSchemaMessages(req)
	case chat:
		req, e := openai.DecodeChatCompletionsRequest(body)
		if e != nil {
			return in, e
		}
		stops, errStops := chatSettings(req)
		if errStops != nil {
			return in, errStops
		}
		if len(stops) > 0 {
			opts = append(opts, model.WithStop(stops))
			in.chatOnly = true
		}
		in.model, in.stream = req.Model, req.Stream
		in.includeUsage = req.StreamOptions != nil && req.StreamOptions.IncludeUsage
		temperature, topP, maxTokens = req.Temperature, req.TopP, req.MaxCompletionTokens
		if maxTokens == nil {
			maxTokens = req.MaxTokens
		}
		if err := m.fromChat(req); err != nil {
			return in, err
		}
		in.chatOnly = in.chatOnly || req.LogitBias != nil || req.PresencePenalty != nil || req.FrequencyPenalty != nil || req.Seed != nil || req.Store
		in.messages, err = openai.ToSchemaMessages(req)
	case response:
		req, e := responses.DecodeRequest(body)
		if e != nil {
			return in, e
		}
		in.model, in.stream, in.metadata = req.Model, req.Stream, req.Metadata
		temperature, topP, maxTokens = req.Temperature, req.TopP, req.MaxOutputTokens
		if temperature != nil || topP != nil || maxTokens != nil {
			in.sampling = &sampling{temperature, topP, maxTokens}
		}
		if err := m.fromResponses(req); err != nil {
			return in, err
		}
		in.typedOnly = req.Store || req.PreviousResponseID != "" || req.Reasoning["summary"] != nil
		in.messages, err = responses.ToSchemaMessages(req)
	}
	if err != nil {
		return in, err
	}
	if len(in.messages) == 0 {
		return in, errors.New("messages are required")
	}
	if in.model == "" {
		in.model = defaultModel
	}
	if in.model != "" {
		opts = append(opts, model.WithModel(in.model))
	}
	if temperature != nil {
		opts = append(opts, model.WithTemperature(float32(*temperature)))
	}
	if topP != nil {
		opts = append(opts, model.WithTopP(float32(*topP)))
	}
	if maxTokens != nil {
		if *maxTokens <= 0 {
			return in, errors.New("token limit must be positive")
		}
		opts = append(opts, model.WithMaxTokens(*maxTokens))
	}
	opts = append(opts, m.finish(&in)...)
	if len(opts) > 0 {
		in.options = []adk.AgentRunOption{adk.WithChatModelOptions(opts)}
	}
	return in, nil
}

// Reject unsupported options before creating a run. Standalone converters
// may still be used with applications that implement these features.
func chatSettings(req openai.ChatCompletionsRequest) ([]string, error) {
	switch {
	case req.N != nil && *req.N != 1:
		return nil, errors.New("only n=1 is supported")
	case req.MaxTokens != nil && req.MaxCompletionTokens != nil:
		return nil, errors.New("provide either max_tokens or max_completion_tokens")
	case req.Temperature != nil && (*req.Temperature < 0 || *req.Temperature > 2):
		return nil, errors.New("temperature must be between 0 and 2")
	case req.TopP != nil && (*req.TopP < 0 || *req.TopP > 1):
		return nil, errors.New("top_p must be between 0 and 1")
	}
	if len(req.Stop) > 0 && string(req.Stop) != "null" {
		var single string
		var stops []string
		if json.Unmarshal(req.Stop, &single) == nil {
			stops = []string{single}
		} else if json.Unmarshal(req.Stop, &stops) != nil || len(stops) == 0 || len(stops) > 4 {
			return nil, errors.New("stop must contain one to four strings")
		}
		for _, stop := range stops {
			if stop == "" {
				return nil, errors.New("stop strings must not be empty")
			}
		}
		return stops, nil
	}
	return nil, nil
}

func (f format) settings() map[string]any {
	settings := map[string]any{"protocol": f.protocol, "model": f.model, "include_usage": f.includeUsage, "stream": f.stream}
	if f.wire != nil {
		raw, _ := json.Marshal(f.wire)
		settings["wire_options"] = string(raw)
	}
	if f.sampling != nil {
		settings["sampling"] = *f.sampling
	}
	if f.metadata != nil {
		settings["response_metadata"] = f.metadata
	}
	return settings
}

func savedFormat(settings map[string]any) (format, error) {
	protocol, _ := settings["protocol"].(string)
	if protocol != ui && protocol != chat && protocol != response {
		return format{}, errors.New("run has no HTTP protocol")
	}
	name, _ := settings["model"].(string)
	usage, _ := settings["include_usage"].(bool)
	stream, _ := settings["stream"].(bool)

	f := format{protocol: protocol, model: name, includeUsage: usage, stream: protocol == ui || stream}
	if raw, _ := settings["wire_options"].(string); raw != "" {
		if err := json.Unmarshal([]byte(raw), &f.wire); err != nil {
			return format{}, err
		}
	}
	if protocol != response {
		return f, nil
	}
	if v := settings["sampling"]; v != nil {
		data, err := json.Marshal(v)
		if err != nil {
			return format{}, err
		}
		if err = json.Unmarshal(data, &f.sampling); err != nil {
			return format{}, err
		}
	}
	switch v := settings["response_metadata"].(type) {
	case map[string]string:
		f.metadata = v
	case map[string]any:
		f.metadata = map[string]string{}
		for key, value := range v {
			if str, ok := value.(string); ok {
				f.metadata[key] = str
			}
		}
	}
	return f, nil
}

func cursor(r *http.Request) (int64, error) {
	raw := r.Header.Get("Last-Event-ID")
	if raw == "" {
		return -1, nil
	}
	n, err := strconv.ParseInt(raw, 10, 64)
	if err != nil || n < 0 {
		return 0, errors.New("expected a non-negative SSE frame number")
	}
	return n, nil
}
