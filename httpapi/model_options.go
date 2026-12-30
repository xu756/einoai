package httpapi

import (
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"regexp"

	"github.com/cloudwego/eino-ext/components/model/agenticopenai"
	chatmodel "github.com/cloudwego/eino-ext/components/model/openai"
	"github.com/cloudwego/eino/components/model"
	"github.com/cloudwego/eino/schema"
	"github.com/eino-contrib/jsonschema"
	"github.com/xu756/einoai/openai"
	"github.com/xu756/einoai/responses"
)

// Keep only output settings needed by the wire encoders during replay.
// Never round-trip messages, instructions or arbitrary model options here.
type wireOptions struct {
	Names     []string          `json:"names,omitempty"`
	Tools     []json.RawMessage `json:"tools,omitempty"`
	Choice    json.RawMessage   `json:"tool_choice,omitempty"`
	Parallel  *bool             `json:"parallel_tool_calls,omitempty"`
	Text      map[string]any    `json:"text,omitempty"`
	Reasoning map[string]any    `json:"reasoning,omitempty"`
	Previous  string            `json:"previous_response_id,omitempty"`
	Store     bool              `json:"store,omitempty"`
}

func (o *wireOptions) apply(cc *openai.ChatCompletionsRequest, resp *responses.Request) {
	if o == nil {
		return
	}
	for _, name := range o.Names {
		cc.Tools = append(cc.Tools, openai.Tool{Type: "function", Function: map[string]any{"name": name}})
	}
	resp.Tools, resp.ToolChoice, resp.ParallelToolCalls = o.Tools, o.Choice, o.Parallel
	resp.Text, resp.Reasoning = o.Text, o.Reasoning
	resp.PreviousResponseID, resp.Store = o.Previous, o.Store
}

type modelOptions struct {
	opts       []model.Option
	chat, resp map[string]any
	wire       wireOptions
}

func newModelOptions() *modelOptions {
	return &modelOptions{chat: map[string]any{}, resp: map[string]any{}}
}

// Eino's model adapters unwrap only their own implementation options.
// Neither option contains the original request body or a transport.
func (m *modelOptions) finish(in *input) []model.Option {
	if len(m.chat) > 0 {
		m.opts = append(m.opts, chatmodel.WithExtraFields(m.chat))
	}
	if len(m.resp) > 0 {
		m.opts = append(m.opts, agenticopenai.WithExtraFields(m.resp))
	}
	if len(m.wire.Names) > 0 || len(m.wire.Tools) > 0 || len(m.wire.Choice) > 0 || m.wire.Parallel != nil || m.wire.Text != nil || m.wire.Reasoning != nil || m.wire.Previous != "" || m.wire.Store {
		in.wire = &m.wire
	}
	return m.opts
}

var functionName = regexp.MustCompile(`^[a-zA-Z0-9_-]{1,64}$`)

// Client declarations describe the model's output. They never register
// executable tools in an ADK ToolsNode.
func (m *modelOptions) functions(defs []openai.Tool, choice json.RawMessage, parallel *bool) error {
	names := map[string]bool{}
	var infos []*schema.ToolInfo
	var flat []map[string]any
	explicitStrict := false
	for _, def := range defs {
		if def.Type != "function" {
			return errors.New("only function tools are supported by the Eino adapter")
		}
		f := def.Function
		name, _ := f["name"].(string)
		if !functionName.MatchString(name) || names[name] {
			return errors.New("expected a unique function name")
		}
		names[name] = true
		description, _ := f["description"].(string)
		params := &jsonschema.Schema{Type: "object"}
		if v := f["parameters"]; v != nil {
			raw, err := json.Marshal(v)
			if err != nil || json.Unmarshal(raw, params) != nil || params.Type != "object" {
				return fmt.Errorf("invalid parameters for function %s", name)
			}
		}
		if strict, ok := f["strict"]; ok && strict != nil {
			if _, ok := strict.(bool); !ok {
				return errors.New("function strict must be boolean")
			}
			explicitStrict = true
		}
		infos = append(infos, &schema.ToolInfo{Name: name, Desc: description, ParamsOneOf: schema.NewParamsOneOfByJSONSchema(params)})
		fn := maps.Clone(f)
		fn["type"] = "function"
		flat = append(flat, fn)
	}
	if len(infos) > 0 {
		m.opts = append(m.opts, model.WithTools(infos))
		// ToolInfo does not represent strict. Supply the validated tool schemas
		// using the two Eino model adapters' protocol-specific field options.
		if explicitStrict {
			m.chat["tools"], m.resp["tools"] = defs, flat
		}
	}
	if parallel != nil {
		m.chat["parallel_tool_calls"] = *parallel
		m.opts = append(m.opts, agenticopenai.WithResponsesParallelToolCalls(*parallel))
	}
	if len(choice) == 0 || string(choice) == "null" {
		return nil
	}
	var mode string
	if json.Unmarshal(choice, &mode) == nil {
		switch mode {
		case "auto", "none", "required":
			if mode == "required" && len(infos) == 0 {
				return errors.New("tool_choice requires tools")
			}
			m.chat["tool_choice"], m.resp["tool_choice"] = mode, mode
			return nil
		default:
			return errors.New("unsupported tool_choice")
		}
	}
	var c struct {
		Type, Name string
		Function   struct{ Name string }
	}
	if json.Unmarshal(choice, &c) != nil || c.Type != "function" {
		return errors.New("expected a function tool_choice")
	}
	if c.Name == "" {
		c.Name = c.Function.Name
	}
	if !names[c.Name] {
		return errors.New("tool_choice must name a declared function")
	}
	m.chat["tool_choice"] = map[string]any{"type": "function", "function": map[string]string{"name": c.Name}}
	m.resp["tool_choice"] = map[string]string{"type": "function", "name": c.Name}
	return nil
}

func (m *modelOptions) outputFormat(format map[string]any, fromChat bool) error {
	kind, _ := format["type"].(string)
	switch kind {
	case "text", "json_object":
		m.chat["response_format"] = format
		m.resp["text"] = map[string]any{"format": format}
	case "json_schema":
		schemaFields := format
		if fromChat {
			schemaFields, _ = format["json_schema"].(map[string]any)
		}
		name, _ := schemaFields["name"].(string)
		if !functionName.MatchString(name) || schemaFields["schema"] == nil {
			return errors.New("json_schema requires name and schema")
		}
		nested := maps.Clone(schemaFields)
		delete(nested, "type")
		flat := maps.Clone(nested)
		flat["type"] = "json_schema"
		m.chat["response_format"] = map[string]any{"type": "json_schema", "json_schema": nested}
		m.resp["text"] = map[string]any{"format": flat}
	default:
		return errors.New("unsupported output format")
	}
	return nil
}

func (m *modelOptions) fromChat(q openai.ChatCompletionsRequest) error {
	if err := m.functions(q.Tools, q.ToolChoice, q.ParallelToolCalls); err != nil {
		return err
	}
	for _, tool := range q.Tools {
		m.wire.Names = append(m.wire.Names, tool.Function["name"].(string))
	}
	if len(q.ResponseFormat) > 0 && string(q.ResponseFormat) != "null" {
		var format map[string]any
		if err := json.Unmarshal(q.ResponseFormat, &format); err != nil {
			return errors.New("invalid response_format")
		}
		if err := m.outputFormat(format, true); err != nil {
			return err
		}
	}
	if q.ReasoningEffort != "" {
		m.chat["reasoning_effort"] = q.ReasoningEffort
		m.resp["reasoning"] = map[string]any{"effort": q.ReasoningEffort}
	}
	if q.PresencePenalty != nil {
		m.chat["presence_penalty"] = *q.PresencePenalty
	}
	if q.FrequencyPenalty != nil {
		m.chat["frequency_penalty"] = *q.FrequencyPenalty
	}
	if q.LogitBias != nil {
		m.chat["logit_bias"] = q.LogitBias
	}
	if q.Seed != nil {
		m.chat["seed"] = *q.Seed
	}
	if q.User != "" {
		m.chat["user"], m.resp["user"] = q.User, q.User
	}
	if q.Metadata != nil {
		m.chat["metadata"], m.resp["metadata"] = q.Metadata, q.Metadata
	}
	if q.Store {
		m.chat["store"] = true
	}
	return nil
}

func (m *modelOptions) fromResponses(q responses.Request) error {
	var defs []openai.Tool
	for _, raw := range q.Tools {
		var f map[string]any
		if json.Unmarshal(raw, &f) != nil || f["type"] != "function" {
			return errors.New("expected a function tool")
		}
		delete(f, "type")
		defs = append(defs, openai.Tool{Type: "function", Function: f})
	}
	if err := m.functions(defs, q.ToolChoice, q.ParallelToolCalls); err != nil {
		return err
	}
	m.wire = wireOptions{Tools: q.Tools, Choice: q.ToolChoice, Parallel: q.ParallelToolCalls, Text: q.Text, Reasoning: q.Reasoning, Previous: q.PreviousResponseID, Store: q.Store}
	if q.Text != nil {
		if v, ok := q.Text["format"]; ok {
			format, _ := v.(map[string]any)
			if err := m.outputFormat(format, false); err != nil {
				return err
			}
		}
		if verbosity, ok := q.Text["verbosity"]; ok {
			m.chat["verbosity"] = verbosity
		}
		m.resp["text"] = q.Text
	}
	if q.Reasoning != nil {
		m.resp["reasoning"] = q.Reasoning
		if effort, ok := q.Reasoning["effort"]; ok {
			m.chat["reasoning_effort"] = effort
		}
	}
	if q.Metadata != nil {
		m.chat["metadata"], m.resp["metadata"] = q.Metadata, q.Metadata
	}
	if q.PreviousResponseID != "" {
		m.opts = append(m.opts, agenticopenai.WithHeadPreviousResponseID(q.PreviousResponseID))
	}
	m.opts = append(m.opts, agenticopenai.WithResponsesStore(q.Store))
	return nil
}
