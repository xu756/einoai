package responses

import (
	"io"

	sdk "github.com/openai/openai-go/v3/responses"
	"github.com/xu756/einoai/internal/jsonbody"
)

// Native types follow the official Go SDK, including all output item and
// event unions. Use AsAny on a NativeEvent to discriminate the event.
type NativeRequest = sdk.ResponseNewParams
type NativeResponse = sdk.Response
type NativeEvent = sdk.ResponseStreamEventUnion

// DecodeNativeRequest provides an SDK view of the full Responses request.
// The HTTP provider receives the original JSON, including newer fields.
func DecodeNativeRequest(r io.Reader) (NativeRequest, bool, error) {
	return jsonbody.Native[NativeRequest](r)
}
