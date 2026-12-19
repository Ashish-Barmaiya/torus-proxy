package health

import (
	"context"
	"fmt"
	"io"
	"net/http"
)

// Allow one additional byte to detect EOF at the limit on chunked responses.
const maxProbeBodyBytes = 8 << 10

// HTTPChecker performs a GET to the health endpoint.
type HTTPChecker struct {
	URL    string
	Client *http.Client
	Path   string
}

func (h *HTTPChecker) Check(ctx context.Context) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, h.URL+h.Path, nil)
	if err != nil {
		return err
	}
	resp, err := h.Client.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()

	// Draining is best effort. Avoid waiting on a stalled body when the
	// caller supplies no context deadline. StartProber sets a deadline per check.
	_, bounded := ctx.Deadline()
	if resp.ContentLength <= maxProbeBodyBytes && bounded {
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, maxProbeBodyBytes+1))
	}

	if err := ctx.Err(); err != nil {
		return err
	}
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("health check returned %d", resp.StatusCode)
	}
	return nil
}

func (h *HTTPChecker) Target() string {
	return h.URL
}
