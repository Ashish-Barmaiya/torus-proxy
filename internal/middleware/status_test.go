package middleware

import (
	"bytes"
	"encoding/json"
	"io"
	"log"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"
)

// Use a real HTTP server as the reference for implicit commits and 1xx replies.
func TestWriterFinalStatus(t *testing.T) {
	for _, tc := range []struct {
		name  string
		want  int
		steps []int
	}{
		{"empty", 200, nil},
		{"explicit", 201, []int{201}},
		{"duplicate_final", 201, []int{201, 500}},
		{"body_then_header", 200, []int{0, 500}},
		{"flush_then_header", 200, []int{-1, 500}},
		{"early_then_final", 204, []int{103, 204}},
		{"early_then_body", 200, []int{103, 0}},
		{"early_only", 200, []int{103}},
		{"early_then_flush", 200, []int{103, -1}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var logs bytes.Buffer
			logger := slog.New(slog.NewJSONHandler(&logs, nil))
			recorded := make(chan int, 1)
			h := LoggingMiddleware(logger)(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				rec := NewStatusRecorder(w)
				for _, step := range tc.steps {
					switch step {
					case 0:
						if _, err := rec.Write([]byte("ok")); err != nil {
							t.Errorf("write: %v", err)
						}
					case -1:
						if err := http.NewResponseController(rec).Flush(); err != nil {
							t.Errorf("flush: %v", err)
						}
					default:
						rec.WriteHeader(step)
					}
				}
				recorded <- rec.Status()
			}))
			s := httptest.NewUnstartedServer(h)
			// Some cases intentionally attempt a second final header.
			s.Config.ErrorLog = log.New(io.Discard, "", 0)
			s.Start()
			defer s.Close()
			client := s.Client()
			client.Timeout = 3 * time.Second
			resp, err := client.Get(s.URL)
			if err != nil {
				t.Fatal(err)
			}
			_, err = io.Copy(io.Discard, resp.Body)
			resp.Body.Close()
			if err != nil {
				t.Fatal(err)
			}
			s.Close() // Join the handler before inspecting the log buffer.
			var entry struct {
				Status int `json:"status"`
			}
			if err := json.Unmarshal(logs.Bytes(), &entry); err != nil {
				t.Fatal(err)
			}
			got := <-recorded
			if resp.StatusCode != tc.want || got != tc.want || entry.Status != tc.want {
				t.Errorf("client=%d recorder=%d log=%d, want %d", resp.StatusCode, got, entry.Status, tc.want)
			}
		})
	}
}
