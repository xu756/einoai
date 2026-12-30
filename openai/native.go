package openai

import (
	"io"

	sdk "github.com/openai/openai-go/v3"
	"github.com/xu756/einoai/internal/jsonbody"
)

// Native types follow the official Go SDK, including tool and content unions.
type NativeRequest = sdk.ChatCompletionNewParams
type NativeResponse = sdk.ChatCompletion
type NativeChunk = sdk.ChatCompletionChunk

// DecodeNativeRequest reads a full Chat Completions request for application
// validation. The HTTP provider receives the original JSON, not this view.
func DecodeNativeRequest(r io.Reader) (NativeRequest, bool, error) {
	return jsonbody.Native[NativeRequest](r)
}
