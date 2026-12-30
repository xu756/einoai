package httpapi

import (
	"encoding/json"
	"errors"
	"net/http"
	"strings"

	"github.com/xu756/einoai"
	"github.com/xu756/einoai/aisdk"
	"github.com/xu756/einoai/internal/sse"
)

// renderNative never passes run lifecycle events to an SDK. Defer even a
// successful terminal payload until the atomic Redis finish is observable.
func renderNative(w http.ResponseWriter, r *http.Request, f format, after int64, events einoai.EventStream) {
	out := sse.WithCursor(w, after)
	started := false
	flush := func() { _ = http.NewResponseController(w).Flush() }
	seq := 0
	send := func(name string, payload any) error {
		if strings.ContainsAny(name, "\r\n") {
			return errProvider
		}
		if !started {
			if f.protocol == ui {
				aisdk.SetEventStreamHeaders(w.Header())
			} else {
				sse.Headers(w.Header())
			}
			started = true
		}
		seq++
		return sse.Write(out, flush, name, payload)
	}
	fail := func() {
		if r.Context().Err() != nil {
			return
		}
		if !started {
			writeError(w, http.StatusBadGateway, errProvider)
			return
		}
		switch f.protocol {
		case response:
			_ = send("error", map[string]any{"type": "error", "sequence_number": seq, "code": "server_error", "message": errProvider.Error(), "param": nil})
		case chat:
			_ = send("", map[string]any{"error": map[string]any{"type": "server_error", "message": errProvider.Error(), "code": nil, "param": nil}})
			_ = send("", nil)
		case ui:
			_ = send("", map[string]any{"type": "error", "errorText": errProvider.Error()})
			_ = send("", nil)
		}
	}
	var terminal *einoai.ProtocolFrame
	var chatResult chatSnapshot
	for {
		ev, err := events.Next(r.Context())
		if err != nil {
			if !started && errors.Is(err, einoai.ErrRunNotFound) {
				failure(w, err)
			} else {
				fail()
			}
			return
		}
		if ev == nil {
			continue
		}
		switch ev.Type {
		case einoai.EventProtocol:
			frame, ok := einoai.DecodeEventData[einoai.ProtocolFrame](ev)
			if !ok || terminal != nil {
				fail()
				return
			}
			if frame.Terminal {
				terminal = &frame
				continue
			}
			if !f.stream {
				if f.protocol == chat && !chatResult.add(frame.Data) {
					fail()
					return
				}
				continue
			}
			if err := send(frame.Event, json.RawMessage(frame.Data)); err != nil {
				return
			}
		case einoai.EventFinish:
			if terminal == nil {
				fail()
				return
			}
			data := json.RawMessage(terminal.Data)
			if terminal.Status != 0 {
				if started || terminal.Status < 200 || terminal.Status > 599 || !validObject(data) {
					fail()
					return
				}
				if terminal.Status >= 400 || !f.stream {
					w.Header().Set("Content-Type", "application/json; charset=utf-8")
					w.WriteHeader(terminal.Status)
					_, _ = w.Write(data)
				} else if err := snapshotStream(f.protocol, data, send); err != nil && !started {
					fail()
				}
				return
			}
			if !f.stream {
				if f.protocol == chat && terminal.Data == "[DONE]" && chatResult.root != nil {
					writeJSON(w, 200, chatResult.root)
				} else if f.protocol == response {
					var end struct {
						Response json.RawMessage `json:"response"`
					}
					if json.Unmarshal(data, &end) != nil || !validObject(end.Response) {
						fail()
						return
					}
					writeJSON(w, 200, end.Response)
				} else {
					fail()
				}
				return
			}
			if terminal.Data == "[DONE]" {
				_ = send("", nil)
			} else {
				_ = send(terminal.Event, data)
			}
			return
		}
	}
}
