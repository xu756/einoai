// Package sse writes AG-UI JSON frames with an optional replay cursor.
package sse

import (
	"encoding/json"
	"fmt"
	"net/http"
)

type Writer struct {
	w           http.ResponseWriter
	after, next int64
}

func New(w http.ResponseWriter, after int64) *Writer {
	h := w.Header()
	h.Set("Content-Type", "text/event-stream; charset=utf-8")
	h.Set("Cache-Control", "no-store, no-transform")
	h.Set("X-Accel-Buffering", "no")
	return &Writer{w: w, after: after}
}

// Count even the previous exchanges suppressed during a resume, keeping
// cursors stable across both incremental and whole-task replay.
func (s *Writer) Write(value any, visible bool) error {
	id := s.next
	s.next++
	if !visible || id <= s.after {
		return nil
	}
	data, err := json.Marshal(value)
	if err != nil {
		return err
	}
	if _, err = fmt.Fprintf(s.w, "id: %d\ndata: %s\n\n", id, data); err != nil {
		return err
	}
	return http.NewResponseController(s.w).Flush()
}
