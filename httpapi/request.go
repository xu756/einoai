package httpapi

import (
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
	model        string
	includeUsage bool
	metadata     map[string]string
}

type input struct {
	format
	session  string
	stream   bool
	messages []*schema.Message
	options  []adk.AgentRunOption
}

func decode(protocol string, body io.Reader) (input, error) {
	in := input{format: format{protocol: protocol}}
	var err error
	var temperature, topP *float64
	var maxTokens *int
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
		in.model, in.stream = req.Model, req.Stream
		in.includeUsage = req.StreamOptions != nil && req.StreamOptions.IncludeUsage
		temperature, topP, maxTokens = req.Temperature, req.TopP, req.MaxCompletionTokens
		if maxTokens == nil {
			maxTokens = req.MaxTokens
		}
		in.messages, err = openai.ToSchemaMessages(req)
	case response:
		req, e := responses.DecodeRequest(body)
		if e != nil {
			return in, e
		}
		in.model, in.stream, in.metadata = req.Model, req.Stream, req.Metadata
		temperature, topP, maxTokens = req.Temperature, req.TopP, req.MaxOutputTokens
		in.messages, err = responses.ToSchemaMessages(req)
	}
	if err != nil {
		return in, err
	}
	if len(in.messages) == 0 {
		return in, errors.New("messages are required")
	}
	var opts []model.Option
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
		opts = append(opts, model.WithMaxTokens(*maxTokens))
	}
	if len(opts) > 0 {
		in.options = []adk.AgentRunOption{adk.WithChatModelOptions(opts)}
	}
	return in, nil
}

func (f format) settings() map[string]any {
	settings := map[string]any{"protocol": f.protocol, "model": f.model, "include_usage": f.includeUsage}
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
	f := format{protocol: protocol, model: name, includeUsage: usage}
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
		raw = r.URL.Query().Get("starting_after")
	}
	if raw == "" {
		return -1, nil
	}
	n, err := strconv.ParseInt(raw, 10, 64)
	if err != nil || n < 0 {
		return 0, errors.New("expected a non-negative SSE frame number")
	}
	return n, nil
}
