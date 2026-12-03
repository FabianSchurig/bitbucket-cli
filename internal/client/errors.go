package client

import (
	"errors"
	"fmt"
)

// ErrAuthRequired is returned when neither public-API nor internal-API
// credentials are configured.
var ErrAuthRequired = errors.New(
	"auth required: set BITBUCKET_TOKEN for the public API, " +
		"or set BITBUCKET_CSRF_TOKEN and BITBUCKET_CLOUD_SESSION_TOKEN " +
		"to access the internal API (basic auth is not supported there)",
)

// APIError is a non-2xx response from the Bitbucket API (after retries).
type APIError struct {
	StatusCode int
	Body       string
}

func (e *APIError) Error() string {
	return fmt.Sprintf("bitbucket API error %d: %s", e.StatusCode, e.Body)
}
