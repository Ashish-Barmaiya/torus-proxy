package middleware

import (
	"context"
	"log/slog"
	"net/http"
	"time"

	"torus-proxy/internal/requestid"
)

type contextKey string

const RequestIDKey contextKey = "request_id"

// LoggingMiddleware returns a middleware that logs every request as structured JSON
func LoggingMiddleware(logger *slog.Logger) func(http.Handler) http.Handler {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			reqID := requestid.FromHeader(r.Header)

			// ReqID stored in context
			ctx := context.WithValue(r.Context(), RequestIDKey, reqID)
			r = r.WithContext(ctx)

			// ReqID also set on header of request
			r.Header.Set("X-Request-ID", reqID)

			start := time.Now()
			wrapped := NewStatusRecorder(w)

			next.ServeHTTP(wrapped, r)

			logger.Info("request",
				"method", r.Method,
				"status", wrapped.Status(),
				"duration_ms", time.Since(start).Milliseconds(),
				"client_ip", r.RemoteAddr,
			)
		})
	}
}
