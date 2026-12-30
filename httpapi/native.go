package httpapi

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime"
	"net/http"
	"strings"

	"github.com/openai/openai-go/v3/packages/ssestream"
	"github.com/xu756/einoai"
	"github.com/xu756/einoai/openai"
	"github.com/xu756/einoai/responses"
)

// Endpoint selects a trusted, protocol-native POST endpoint. URL is the
// complete server-configured URL. No caller credentials, cookies, query
// parameters or session headers are copied to the provider.
type Endpoint struct {
	URL       string
	APIKey    string
	Transport http.RoundTripper
}

// UseOpenAI routes both OpenAI creation methods to their matching upstream.
// UseChat and any configured ADK agents remain independent.
func (c *Config) UseOpenAI(baseURL, key string) {
	baseURL = strings.TrimRight(baseURL, "/")
	if baseURL == "" {
		baseURL = "https://api.openai.com/v1"
	}
	c.ChatCompletions = &Endpoint{URL: baseURL + "/chat/completions", APIKey: key}
	c.Responses = &Endpoint{URL: baseURL + "/responses", APIKey: key}
}

func (c Config) endpoint(protocol string) *Endpoint {
	switch protocol {
	case chat:
		return c.ChatCompletions
	case response:
		return c.Responses
	default:
		return c.UseChat
	}
}

// Read only routing fields. Never round-trip the request through a union
// decoder or a map of float64 values. The upstream owns model validation.
func decodeNative(protocol string, body []byte, fallback string, endpoint Endpoint) (input, error) {
	in := input{format: format{protocol: protocol, native: true}}
	if len(bytes.TrimSpace(body)) == 0 {
		return in, io.EOF
	}
	var env struct {
		Model        string            `json:"model"`
		Stream       bool              `json:"stream"`
		ID           string            `json:"id"`
		Messages     []json.RawMessage `json:"messages"`
		Input        json.RawMessage   `json:"input"`
		Prompt       json.RawMessage   `json:"prompt"`
		Previous     string            `json:"previous_response_id"`
		Conversation json.RawMessage   `json:"conversation"`
	}
	if err := json.Unmarshal(body, &env); err != nil {
		return in, err
	}
	if protocol != response && len(env.Messages) == 0 {
		return in, errors.New("messages are required")
	}
	if protocol == response && len(env.Input) == 0 && len(env.Prompt) == 0 && env.Previous == "" && len(env.Conversation) == 0 {
		return in, errors.New("input, prompt or conversation context is required")
	}
	in.model, in.stream = env.Model, env.Stream
	if protocol == ui {
		in.session, in.stream = env.ID, true
	}
	if protocol != ui && env.Model == "" && fallback != "" && len(env.Prompt) == 0 && env.Previous == "" && len(env.Conversation) == 0 {
		var obj map[string]json.RawMessage
		if err := json.Unmarshal(body, &obj); err != nil {
			return in, err
		}
		if _, ok := obj["model"]; !ok {
			obj["model"], _ = json.Marshal(fallback)
			body, _ = json.Marshal(obj)
			in.model = fallback
		}
	}
	// Input for existing hooks is a best-effort Eino view. The original
	// request remains available to Configure even for hosted-only input.
	switch protocol {
	case chat:
		var q openai.ChatCompletionsRequest
		if json.Unmarshal(body, &q) == nil {
			in.messages, _ = openai.ToSchemaMessages(q)
		}
	case response:
		var q responses.Request
		if json.Unmarshal(body, &q) == nil {
			in.messages, _ = responses.ToSchemaMessages(responses.Request{Input: q.Input, Instructions: q.Instructions})
		}
	case ui:
		if parsed, err := decode(ui, bytes.NewReader(body), fallback); err == nil {
			in.messages = parsed.messages
		}
	}
	in.runner = endpoint.runner(in.format, body)
	return in, nil
}

var errProvider = errors.New("provider request failed")

func (ep Endpoint) runner(f format, body []byte) einoai.ProtocolRunner {
	return func(ctx context.Context, emit func(einoai.ProtocolFrame) error) (*einoai.StreamResult, error) {
		req, err := http.NewRequestWithContext(ctx, http.MethodPost, ep.URL, bytes.NewReader(body))
		if err != nil {
			return nil, errProvider
		}
		req.Header.Set("Content-Type", "application/json")
		if f.stream {
			req.Header.Set("Accept", "text/event-stream")
		} else {
			req.Header.Set("Accept", "application/json")
		}
		if ep.APIKey != "" {
			req.Header.Set("Authorization", "Bearer "+ep.APIKey)
		}
		client := http.Client{Transport: ep.Transport, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
		res, err := client.Do(req)
		if err != nil {
			return nil, errProvider
		}
		defer res.Body.Close()
		if res.StatusCode < 200 || res.StatusCode >= 300 {
			return nil, ep.providerError(res, emit)
		}
		summary := new(projection)
		var readErr error
		if f.stream {
			readErr = ep.readSSE(res, f.protocol, func(frame einoai.ProtocolFrame) error {
				summary.add(f.protocol, frame)
				return emit(frame)
			})
		} else {
			data, err := io.ReadAll(res.Body)
			if err != nil || !validObject(data) {
				return nil, errProvider
			}
			frame := einoai.ProtocolFrame{Status: res.StatusCode, Data: string(data), Terminal: true}
			summary.add(f.protocol, frame)
			readErr = emit(frame)
		}
		return summary.result(), readErr
	}
}

func validObject(data []byte) bool {
	data = bytes.TrimSpace(data)
	return len(data) > 0 && data[0] == '{' && json.Valid(data)
}

// Only expose documented client errors. In particular, provider credential
// failures can contain fragments of the server's key.
func (ep Endpoint) providerError(res *http.Response, emit func(einoai.ProtocolFrame) error) error {
	code := res.StatusCode
	data, _ := io.ReadAll(io.LimitReader(res.Body, 1<<20))
	var env struct {
		Error struct {
			Message string `json:"message"`
		} `json:"error"`
	}
	if code < 400 || code >= 500 || code == 401 || code == 403 ||
		json.Unmarshal(data, &env) != nil || env.Error.Message == "" ||
		(ep.APIKey != "" && (bytes.Contains(data, []byte(ep.APIKey)) || strings.Contains(env.Error.Message, ep.APIKey))) {
		if code < 400 || code == 401 || code == 403 {
			code = http.StatusBadGateway
		}
		data = []byte(`{"error":{"message":"provider request failed","type":"server_error","code":null,"param":null}}`)
	}
	if err := emit(einoai.ProtocolFrame{Status: code, Data: string(data), Terminal: true}); err != nil {
		return err
	}
	return fmt.Errorf("%w (HTTP %d)", errProvider, code)
}

func (ep Endpoint) readSSE(res *http.Response, protocol string, emit func(einoai.ProtocolFrame) error) error {
	kind, _, _ := mime.ParseMediaType(res.Header.Get("Content-Type"))
	if kind != "text/event-stream" {
		return errProvider
	}
	dec := ssestream.NewDecoder(res)
	var streamErr error
	for dec.Next() {
		event := dec.Event()
		data := bytes.TrimSpace(event.Data)
		if len(data) == 0 {
			continue
		}
		frame := einoai.ProtocolFrame{Event: event.Type, Data: string(data)}
		if bytes.Equal(data, []byte("[DONE]")) && protocol != response {
			frame.Terminal = true
		} else {
			var meta struct {
				Type  string          `json:"type"`
				Error json.RawMessage `json:"error"`
			}
			if len(data) == 0 || data[0] != '{' || json.Unmarshal(data, &meta) != nil {
				return errProvider
			}
			switch protocol {
			case response:
				if frame.Event == "" {
					frame.Event = meta.Type
				}
				switch meta.Type {
				case "response.completed", "response.incomplete":
					frame.Terminal = true
				case "response.failed", "error":
					frame.Terminal = true
					streamErr = errProvider
				case "response.cancelled":
					frame.Terminal = true
					streamErr = context.Canceled
				}
			case chat:
				if len(meta.Error) > 0 && string(meta.Error) != "null" {
					frame.Terminal = true
					streamErr = errProvider
				}
			case ui:
				if meta.Type == "error" {
					streamErr = errProvider
				}
				if meta.Type == "abort" {
					streamErr = context.Canceled
				}
			}
		}
		if streamErr != nil && ep.APIKey != "" && strings.Contains(frame.Data, ep.APIKey) {
			return errProvider
		}
		if strings.ContainsAny(frame.Event, "\r\n") {
			return errProvider
		}
		if err := emit(frame); err != nil {
			return err
		}
		if frame.Terminal {
			return streamErr
		}
	}
	// A disconnected upstream must never be mistaken for a successful turn.
	return io.ErrUnexpectedEOF
}
