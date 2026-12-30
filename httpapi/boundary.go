package httpapi

import (
	"errors"
	"net/http"
	"strings"
	"unicode"
	"unicode/utf8"
)

func (h handler) authorize(w http.ResponseWriter, r *http.Request, threadID string) bool {
	if threadID == "" || strings.TrimSpace(threadID) != threadID || threadID == "." || threadID == ".." ||
		strings.ContainsAny(threadID, "/\\") || !utf8.ValidString(threadID) || strings.IndexFunc(threadID, unicode.IsControl) >= 0 {
		invalid(w, errors.New("invalid threadId"))
		return false
	}
	if check := h.config.Authorize; check != nil && check(r, threadID) != nil {
		writeError(w, http.StatusForbidden, errors.New("thread access denied"))
		return false
	}
	return true
}

func (h handler) thread(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if h.authorize(w, r, r.PathValue("threadId")) {
			next(w, r)
		}
	}
}

var errRunFailed = errors.New("agent execution failed")
