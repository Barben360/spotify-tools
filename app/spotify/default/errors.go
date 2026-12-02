package spotifydefault

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"

	"github.com/Barben360/spotify-tools/app/spotify/default/spotifyclient"
)

// APIError is a failed Spotify API call, named after what it was doing.
type APIError struct {
	Op         string
	StatusCode int // 0 when no answer was received
	Status     string
	Message    string // Spotify's error message, when it sent one
	Err        error
}

func (e *APIError) Error() string {
	if e.StatusCode == 0 {
		return fmt.Sprintf("%s: %v", e.Op, e.Err)
	}
	if e.Message != "" {
		return fmt.Sprintf("%s: %s: %s", e.Op, e.Status, e.Message)
	}
	return fmt.Sprintf("%s: %s", e.Op, e.Status)
}

func (e *APIError) Unwrap() error { return e.Err }

const maxErrorMessageLength = 300

func newAPIError(op string, resp *http.Response, err error) error {
	apiErr := &APIError{Op: op, Err: err}
	if resp == nil {
		return apiErr
	}
	apiErr.StatusCode = resp.StatusCode
	apiErr.Status = resp.Status
	var openAPIErr *spotifyclient.GenericOpenAPIError
	if errors.As(err, &openAPIErr) {
		apiErr.Message = spotifyErrorMessage(openAPIErr.Body())
	}
	return apiErr
}

// spotifyErrorMessage extracts the message of a Spotify error body
// ({"error": {"status": 404, "message": "..."}}); empty when it is not one.
func spotifyErrorMessage(body []byte) string {
	var payload struct {
		Error struct {
			Message string `json:"message"`
		} `json:"error"`
	}
	if json.Unmarshal(body, &payload) != nil {
		return ""
	}
	msg := payload.Error.Message
	if len(msg) > maxErrorMessageLength {
		msg = msg[:maxErrorMessageLength] + "…"
	}
	return msg
}
