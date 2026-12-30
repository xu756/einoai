package httpapi

import (
	"encoding/json"
	"io"
	"maps"
	"strings"
)

// The following conversions are used only when an explicit recovery request
// asks for a different representation. Ordinary calls always keep raw frames.
type object = map[string]any
type chatSnapshot struct {
	root    object
	choices map[json.Number]object
}

func decodeObject(data string) (object, error) {
	var obj object
	d := json.NewDecoder(strings.NewReader(data))
	d.UseNumber()
	err := d.Decode(&obj)
	if obj == nil && err == nil {
		err = io.ErrUnexpectedEOF
	}
	return obj, err
}

func (s *chatSnapshot) add(data string) bool {
	chunk, err := decodeObject(data)
	if err != nil {
		return false
	}
	if s.root == nil {
		s.root = object{"object": "chat.completion", "choices": []any{}}
		s.choices = make(map[json.Number]object)
	}
	for k, v := range chunk {
		if v != nil && k != "choices" && k != "object" && k != "obfuscation" {
			s.root[k] = v
		}
	}
	choices, _ := chunk["choices"].([]any)
	for _, raw := range choices {
		c, ok := raw.(object)
		if !ok {
			return false
		}
		i, ok := c["index"].(json.Number)
		if !ok {
			return false
		}
		dest := s.choices[i]
		if dest == nil {
			dest = object{"index": i, "message": object{"role": "assistant", "content": nil, "refusal": nil}, "logprobs": nil, "finish_reason": nil}
			s.choices[i] = dest
			s.root["choices"] = append(s.root["choices"].([]any), dest)
		}
		if c["finish_reason"] != nil {
			dest["finish_reason"] = c["finish_reason"]
		}
		if delta, ok := c["delta"].(object); ok {
			mergeDelta(dest["message"].(object), delta)
		}
		if probs, ok := c["logprobs"].(object); ok {
			if dest["logprobs"] == nil {
				dest["logprobs"] = object{}
			}
			mergeDelta(dest["logprobs"].(object), probs)
		}
	}
	return true
}

func mergeDelta(dest, delta object) {
	for k, v := range delta {
		switch x := v.(type) {
		case nil:
			continue
		case string:
			previous, _ := dest[k].(string)
			switch k {
			case "arguments", "input", "content", "refusal", "data", "transcript", "name":
				dest[k] = previous + x
			default:
				dest[k] = x
			}
		case object:
			child, _ := dest[k].(object)
			if child == nil {
				child = object{}
				dest[k] = child
			}
			mergeDelta(child, x)
		case []any:
			a, _ := dest[k].([]any)
			if k != "tool_calls" {
				dest[k] = append(a, x...)
				continue
			}
			for _, raw := range x {
				call, ok := raw.(object)
				if !ok {
					continue
				}
				idx, _ := call["index"].(json.Number)
				n, err := idx.Int64()
				if err != nil || n < 0 || n > int64(len(a)) {
					continue
				}
				if n == int64(len(a)) {
					a = append(a, object{})
				}
				delete(call, "index")
				mergeDelta(a[n].(object), call)
			}
			dest[k] = a
		default:
			dest[k] = v
		}
	}
}

func snapshotStream(protocol string, data json.RawMessage, send func(string, any) error) error {
	obj, err := decodeObject(string(data))
	if err != nil {
		return err
	}
	if protocol == response {
		status, _ := obj["status"].(string)
		switch status {
		case "completed", "incomplete", "failed", "queued", "in_progress", "cancelled":
		default:
			return errProvider
		}
		initial := maps.Clone(obj)
		initial["output"], initial["status"], initial["usage"], initial["completed_at"], initial["error"], initial["incomplete_details"] = []any{}, "in_progress", nil, nil, nil, nil
		if err := send("response.created", object{"type": "response.created", "sequence_number": 0, "response": initial}); err != nil {
			return err
		}
		sequence := 1
		emit := func(name string, fields object) error {
			fields["sequence_number"] = sequence
			sequence++
			fields["type"] = name
			return send(name, fields)
		}
		if status != "queued" && status != "in_progress" {
			if err := emit("response.in_progress", object{"response": initial}); err != nil {
				return err
			}
		}
		items, _ := obj["output"].([]any)
		for i, v := range items {
			item, ok := v.(object)
			if !ok {
				return errProvider
			}
			initial := maps.Clone(item)
			var event, field string
			switch item["type"] {
			case "message":
				initial["status"] = "in_progress"
				initial["content"] = []any{}
			case "function_call":
				event, field = "response.function_call_arguments", "arguments"
			case "custom_tool_call":
				event, field = "response.custom_tool_call_input", "input"
			}
			if event != "" {
				initial[field] = ""
				initial["status"] = "in_progress"
			}
			if err := emit("response.output_item.added", object{"output_index": i, "item": initial}); err != nil {
				return err
			}
			if event != "" {
				if err := emit(event+".delta", object{"item_id": item["id"], "output_index": i, "delta": item[field]}); err != nil {
					return err
				}
				if err := emit(event+".done", object{"item_id": item["id"], "output_index": i, field: item[field]}); err != nil {
					return err
				}
			}
			parts, _ := item["content"].([]any)
			for j, p := range parts {
				part, _ := p.(object)
				typ, _ := part["type"].(string)
				if typ != "output_text" && typ != "refusal" {
					continue
				}
				key := "text"
				empty := object{"type": typ, "text": "", "annotations": []any{}}
				if typ == "refusal" {
					key = "refusal"
					empty = object{"type": typ, key: ""}
				}
				fields := func() object { return object{"item_id": item["id"], "output_index": i, "content_index": j} }
				start, delta, end, done := fields(), fields(), fields(), fields()
				start["part"], delta["delta"], end[key], done["part"] = empty, part[key], part[key], part
				if key == "text" {
					delta["logprobs"] = []any{}
					end["logprobs"] = delta["logprobs"]
					if logs, ok := part["logprobs"].([]any); ok {
						delta["logprobs"], end["logprobs"] = logs, logs
					}
				}
				if err := emit("response.content_part.added", start); err != nil {
					return err
				}
				if err := emit("response."+typ+".delta", delta); err != nil {
					return err
				}
				if err := emit("response."+typ+".done", end); err != nil {
					return err
				}
				if err := emit("response.content_part.done", done); err != nil {
					return err
				}
			}
			if err := emit("response.output_item.done", object{"output_index": i, "item": item}); err != nil {
				return err
			}
		}
		if status == "cancelled" {
			status = "incomplete"
		}
		return emit("response."+status, object{"response": obj})
	}
	obj["object"] = "chat.completion.chunk"
	choices, _ := obj["choices"].([]any)
	for _, v := range choices {
		c, ok := v.(object)
		if !ok {
			return errProvider
		}
		msg, _ := c["message"].(object)
		calls, _ := msg["tool_calls"].([]any)
		for i, raw := range calls {
			if call, ok := raw.(object); ok {
				call["index"] = i
			}
		}
		c["delta"] = msg
		delete(c, "message")
	}
	usage := obj["usage"]
	delete(obj, "usage")
	if err := send("", obj); err != nil {
		return err
	}
	if usage != nil {
		obj["choices"], obj["usage"] = []any{}, usage
		if err := send("", obj); err != nil {
			return err
		}
	}
	return send("", nil)
}
