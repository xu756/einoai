package sse

import (
	"context"
	"errors"
	"io"

	"github.com/xu756/einoai"
)

// Forward drives protocols that end with a [DONE] sentinel. Keep reading past
// a run error to collect partial output from its terminal finish event.
func Forward(ctx context.Context, stream einoai.EventStream, write func(*einoai.RunEvent) (bool, error), done func() error, writeError func(error) error) (*einoai.StreamResult, error) {
	result := &einoai.StreamResult{}
	var runErr error
	for {
		ev, err := stream.Next(ctx)
		switch {
		case err == io.EOF:
			if err := done(); err != nil {
				return result, err
			}
			return result, runErr
		case errors.Is(err, context.Canceled):
			return result, nil
		case err != nil:
			if e := writeError(err); e != nil {
				return result, e
			}
			return result, err
		case ev == nil:
			continue
		}
		switch ev.Type {
		case einoai.EventError:
			data, _ := einoai.DecodeEventData[einoai.ErrorData](ev)
			runErr = errors.New(data.Message)
		case einoai.EventFinish:
			if data, ok := einoai.DecodeEventData[einoai.FinishData](ev); ok && !einoai.IsToolStep(data.FinishReason) {
				result.Output, result.Usage, result.FinishReason = data.Output, data.Usage, data.FinishReason
			}
		}
		terminal, err := write(ev)
		if err != nil {
			return result, err
		}
		if terminal {
			if err := done(); err != nil {
				return result, err
			}
			return result, runErr
		}
	}
}
