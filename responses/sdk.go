package responses

import (
	"io"

	sdk "github.com/openai/openai-go/v3/responses"
	"github.com/xu756/einoai/internal/jsonbody"
)

// SDK types follow the official Go SDK, including all output item and
// event unions. Use AsAny on a SDKEvent to discriminate the event.
type SDKRequest = sdk.ResponseNewParams
type SDKResponse = sdk.Response
type SDKEvent = sdk.ResponseStreamEventUnion

// DecodeSDKRequest provides an SDK view of the full Responses request.
// The HTTP adapter maps supported fields to Eino model options.
func DecodeSDKRequest(r io.Reader) (SDKRequest, bool, error) {
	return jsonbody.SDK[SDKRequest](r)
}
