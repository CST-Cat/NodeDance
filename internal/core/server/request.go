package server

import (
	"errors"
	"io"
	"net"
	"net/http"

	"github.com/CST-Cat/NodeDance/internal/control"
	"github.com/CST-Cat/NodeDance/internal/protocol"
)

const maxJSONRequest = 16 * 1024

func decodeJSON(w http.ResponseWriter, r *http.Request, target any) bool {
	limit := int64(maxJSONRequest)
	operation, published := control.MatchRoute(r.Method, r.URL.Path)
	if published && operation.MaxBodyBytes > 0 {
		limit = operation.MaxBodyBytes
	}
	r.Body = http.MaxBytesReader(w, r.Body, limit)
	raw, err := io.ReadAll(r.Body)
	if err != nil {
		status := http.StatusBadRequest
		var timeout net.Error
		if errors.As(err, &timeout) && timeout.Timeout() {
			status = http.StatusRequestTimeout
			w.Header().Set("Connection", "close")
		}
		var tooLarge *http.MaxBytesError
		if errors.As(err, &tooLarge) {
			status = http.StatusRequestEntityTooLarge
		}
		http.Error(w, "invalid request", status)
		return false
	}
	if published {
		if err := operation.ValidateBody(raw); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return false
		}
	}
	if err := protocol.DecodeJSON(raw, target); err != nil {
		http.Error(w, "invalid request", http.StatusBadRequest)
		return false
	}
	return true
}
