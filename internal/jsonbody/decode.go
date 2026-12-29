// Package jsonbody decodes exactly one request value, including the end of
// the stream so that a size limit also applies to trailing data.
package jsonbody

import (
	"encoding/json"
	"errors"
	"io"
)

func Decode(r io.Reader, dst any, strict bool) error {
	d := json.NewDecoder(r)
	if strict {
		d.DisallowUnknownFields()
	}
	if err := d.Decode(dst); err != nil {
		return err
	}
	err := d.Decode(new(json.RawMessage))
	if err == io.EOF {
		return nil
	}
	if err != nil {
		return err
	}
	return errors.New("expected one JSON request")
}
