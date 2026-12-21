// Package requestid defines the correlation ID policy shared by ingress and forwarding.
package requestid

import (
	"net/http"

	"github.com/google/uuid"
)

// FromHeader accepts one bounded ASCII token or generates a new UUID.
// The returned value is for request correlation only.
func FromHeader(h http.Header) string {
	values := h.Values("X-Request-ID")
	if len(values) != 1 || len(values[0]) == 0 || len(values[0]) > 128 {
		return uuid.NewString()
	}
	id := values[0]
	for i := 0; i < len(id); i++ {
		c := id[i]
		if ('a' <= c && c <= 'z') || ('A' <= c && c <= 'Z') ||
			('0' <= c && c <= '9') || c == '.' || c == '_' || c == '-' {
			continue
		}
		return uuid.NewString()
	}
	return id
}
