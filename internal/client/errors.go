package client

import (
	"errors"
	"fmt"
)

// ErrAuthRequired is wrapped by errors reporting that the credentials a
// request needs are not configured.
var ErrAuthRequired = errors.New("auth required")

// APIError is a non-2xx response from the Bitbucket API (after retries).
type APIError struct {
	StatusCode int
	Body       string
}

func (e *APIError) Error() string {
	return fmt.Sprintf("bitbucket API error %d: %s", e.StatusCode, e.Body)
}
