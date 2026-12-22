// Package apierr holds error types shared by the GCP and Kubernetes clients.
package apierr

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
)

// ErrAuth means the user is not signed in, or the Google session expired.
// The server maps it to HTTP 401 so the UI shows the sign-in screen.
var ErrAuth = errors.New("google sign-in required")

// Error is a non-2xx response from a remote API.
type Error struct {
	Status  int
	Message string
}

func (e *Error) Error() string {
	if e.Message == "" {
		return fmt.Sprintf("remote API returned HTTP %d", e.Status)
	}
	return e.Message
}

// FromResponse builds an Error from a failed response, reading at most 64 KiB.
// It understands both Google API errors and Kubernetes Status objects.
func FromResponse(resp *http.Response) error {
	body, _ := io.ReadAll(io.LimitReader(resp.Body, 64<<10))
	msg := Message(body)
	if msg == "" {
		msg = fmt.Sprintf("%s: %s", resp.Status, strings.TrimSpace(string(body)))
	}
	if resp.StatusCode == http.StatusUnauthorized {
		return fmt.Errorf("%w: %s", ErrAuth, msg)
	}
	return &Error{Status: resp.StatusCode, Message: msg}
}

// Message extracts a human-readable message from a JSON error body.
func Message(body []byte) string {
	var g struct {
		Error struct {
			Message string `json:"message"`
		} `json:"error"`
		Message string `json:"message"`
	}
	if json.Unmarshal(body, &g) == nil {
		if g.Error.Message != "" {
			return g.Error.Message
		}
		if g.Message != "" {
			return g.Message
		}
	}
	return ""
}
