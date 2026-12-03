package client

import (
	"context"
	"errors"
	"fmt"
	"math"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/go-resty/resty/v2"
)

// MaxRetryAfter is the longest Retry-After the client waits for before giving
// up with a *RateLimitError. The request context can shorten it further.
const MaxRetryAfter = 30 * time.Second

// RateLimitError reports that Bitbucket rate-limited the request (HTTP 429)
// and the client did not wait it out: Retry-After exceeded MaxRetryAfter or
// the request context deadline, or retries were exhausted. RetryAfter is the
// remaining wait, or zero when Bitbucket did not say.
//
// Callers detect it with errors.As, also through wrapped errors.
type RateLimitError struct {
	RetryAfter time.Duration
}

func (e *RateLimitError) Error() string {
	if e.RetryAfter <= 0 {
		return "bitbucket API error 429: rate limited, retry later"
	}
	return fmt.Sprintf("bitbucket API error 429: rate limited, retry in %d s", int64(math.Ceil(e.RetryAfter.Seconds())))
}

// cooldown is the rate-limit state shared by every request sent through one
// resty client: once a 429 with Retry-After arrives, all requests wait until
// the cooldown ends.
type cooldown struct {
	mu    sync.Mutex
	until time.Time
}

func (cd *cooldown) remaining() time.Duration {
	cd.mu.Lock()
	defer cd.mu.Unlock()
	return time.Until(cd.until)
}

func (cd *cooldown) extend(d time.Duration) {
	cd.mu.Lock()
	defer cd.mu.Unlock()
	if until := time.Now().Add(d); until.After(cd.until) {
		cd.until = until
	}
}

// wait blocks until the cooldown is over. It fails fast with a
// *RateLimitError when the wait would exceed MaxRetryAfter or ctx's deadline.
func (cd *cooldown) wait(ctx context.Context) error {
	for {
		d := cd.remaining()
		if d <= 0 {
			return nil
		}
		if !fitsWait(ctx, d) {
			return &RateLimitError{RetryAfter: d}
		}
		t := time.NewTimer(d)
		select {
		case <-t.C:
		case <-ctx.Done():
			t.Stop()
			return ctx.Err()
		}
	}
}

// fitsWait reports whether waiting d stays within MaxRetryAfter and ctx's deadline.
func fitsWait(ctx context.Context, d time.Duration) bool {
	if d > MaxRetryAfter {
		return false
	}
	if deadline, ok := ctx.Deadline(); ok && time.Until(deadline) < d {
		return false
	}
	return true
}

func (cd *cooldown) beforeRequest(_ *resty.Client, req *resty.Request) error {
	return cd.wait(req.Context())
}

func (cd *cooldown) afterResponse(_ *resty.Client, resp *resty.Response) error {
	if resp.StatusCode() != http.StatusTooManyRequests {
		return nil
	}
	if d, ok := retryAfter(resp); ok {
		cd.extend(d)
	}
	return nil
}

// retryWait makes resty's backoff sleep for the shared cooldown after a 429;
// beforeRequest covers whatever resty's max wait cuts off. The shared
// cooldown can be longer than this response's own Retry-After, so it is
// checked against the cap and deadline again.
func (cd *cooldown) retryWait(_ *resty.Client, resp *resty.Response) (time.Duration, error) {
	if resp == nil || resp.StatusCode() != http.StatusTooManyRequests {
		return 0, nil
	}
	d := cd.remaining()
	if d <= 0 {
		return 0, nil
	}
	if !fitsWait(resp.Request.Context(), d) {
		return 0, &RateLimitError{RetryAfter: d}
	}
	return d, nil
}

// maxRetryAfterSeconds is the largest delay-seconds value a time.Duration holds.
const maxRetryAfterSeconds = math.MaxInt64 / int64(time.Second)

// retryAfter parses the Retry-After header (delay-seconds or HTTP-date).
func retryAfter(resp *resty.Response) (time.Duration, bool) {
	v := strings.TrimSpace(resp.Header().Get("Retry-After"))
	if v == "" {
		return 0, false
	}
	// ParseInt saturates out-of-range values, which then saturate to the
	// largest Duration instead of overflowing.
	if secs, err := strconv.ParseInt(v, 10, 64); err == nil || errors.Is(err, strconv.ErrRange) {
		if secs < 0 {
			return 0, false
		}
		return time.Duration(min(secs, maxRetryAfterSeconds)) * time.Second, true
	}
	if t, err := http.ParseTime(v); err == nil {
		return max(time.Until(t), 0), true
	}
	return 0, false
}

// rateLimitError converts a 429 response into a *RateLimitError.
func rateLimitError(resp *resty.Response) *RateLimitError {
	d, _ := retryAfter(resp)
	return &RateLimitError{RetryAfter: d}
}
