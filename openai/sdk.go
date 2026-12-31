package openai

import (
	"io"

	sdk "github.com/openai/openai-go/v3"
	"github.com/xu756/einoai/internal/jsonbody"
)

// SDK types follow the official Go SDK, including tool and content unions.
type SDKRequest = sdk.ChatCompletionNewParams
type SDKResponse = sdk.ChatCompletion
type SDKChunk = sdk.ChatCompletionChunk

// DecodeSDKRequest reads a full Chat Completions request for application
// validation. The HTTP adapter maps supported fields to Eino model options.
func DecodeSDKRequest(r io.Reader) (SDKRequest, bool, error) {
	return jsonbody.SDK[SDKRequest](r)
}
