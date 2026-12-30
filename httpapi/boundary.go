package httpapi

import (
	"errors"
	"net/http"
	"strings"
	"unicode"
	"unicode/utf8"
)

func (h handler) authorize(w http.ResponseWriter, r *http.Request, sid string) bool {
	if sid == "" || strings.TrimSpace(sid) != sid || sid == "." || sid == ".." ||
		strings.ContainsAny(sid, "/\\") || !utf8.ValidString(sid) || strings.IndexFunc(sid, unicode.IsControl) >= 0 {
		invalid(w, errors.New("invalid session ID"))
		return false
	}
	if check := h.config.Authorize; check != nil && check(r, sid) != nil {
		writeError(w, http.StatusForbidden, errors.New("session access denied"))
		return false
	}
	return true
}

func (h handler) session(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if sid := r.Header.Get("X-Session-ID"); sid != "" && sid != r.PathValue("session") {
			invalid(w, errors.New("conflicting session IDs"))
			return
		}
		if h.authorize(w, r, r.PathValue("session")) {
			next(w, r)
		}
	}
}

var errRunFailed = errors.New("agent execution failed")
