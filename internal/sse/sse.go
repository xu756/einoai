// Package sse encodes complete frames. A single run event may produce several
// frames, so only the final wire encoder can assign a precise resume cursor.
package sse

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
)

func Headers(h http.Header) {
	h.Set("Content-Type", "text/event-stream; charset=utf-8")
	h.Set("Cache-Control", "no-store, no-transform")
	h.Set("X-Accel-Buffering", "no")
}

type cursorWriter struct {
	io.Writer
	next, after int64
}

// WithCursor numbers frames from zero and discards the already delivered
// prefix. Replaying the encoder rebuilds tool, content and usage state.
func WithCursor(w io.Writer, after int64) io.Writer { return &cursorWriter{Writer: w, after: after} }

func Write(w io.Writer, flush func(), event string, payload any) error {
	var id string
	if c, ok := w.(*cursorWriter); ok {
		n := c.next
		c.next++
		if n <= c.after {
			return nil
		}
		id = fmt.Sprintf("id: %d\n", n)
		w = c.Writer
	}
	var data []byte
	if payload == nil {
		data = []byte("[DONE]")
	} else {
		b, err := json.Marshal(payload)
		if err != nil {
			return err
		}
		data = b
	}
	if event != "" {
		event = "event: " + event + "\n"
	}
	if _, err := fmt.Fprintf(w, "%s%sdata: %s\n\n", id, event, data); err != nil {
		return err
	}
	if flush != nil {
		flush()
	}
	return nil
}
