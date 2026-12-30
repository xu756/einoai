package jsonbody

import (
	"encoding/json"
	"io"
)

// The OpenAI Go SDK puts stream on the method, not in the parameters.
func Native[T any](body io.Reader) (params T, stream bool, err error) {
	var data json.RawMessage
	if err = Decode(body, &data, false); err != nil {
		return
	}
	var opts struct {
		Stream bool `json:"stream"`
	}
	if err = json.Unmarshal(data, &opts); err != nil {
		return
	}
	err = json.Unmarshal(data, &params)
	return params, opts.Stream, err
}
