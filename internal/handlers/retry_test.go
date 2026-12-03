package handlers_test

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/go-resty/resty/v2"

	"github.com/FabianSchurig/bitbucket-cli/internal/client"
	"github.com/FabianSchurig/bitbucket-cli/internal/handlers"
	"github.com/FabianSchurig/bitbucket-cli/internal/output"
)

// newRetryTestClient creates a BBClient with retry configured, pointing at the test server.
// Retry wait times are overridden to very small durations so tests run fast.
func newRetryTestClient(t *testing.T, serverURL string) *client.BBClient {
	t.Helper()
	r := resty.New().SetBaseURL(serverURL)
	client.ConfigureRetry(r)
	r.SetRetryWaitTime(1 * time.Millisecond).SetRetryMaxWaitTime(5 * time.Millisecond)
	return &client.BBClient{Client: r, Token: "test-token"}
}

func TestRetry_429_SucceedsOnSecondAttempt(t *testing.T) {
	output.Format = "json"
	var attempts int32

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n := atomic.AddInt32(&attempts, 1)
		if n == 1 {
			w.WriteHeader(http.StatusTooManyRequests)
			_, _ = w.Write([]byte(`{"error":{"message":"rate limited"}}`))
			return
		}
		w.Header().Set(headerContentType, contentTypeJSON)
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"id":1}`))
	}))
	defer srv.Close()

	c := newRetryTestClient(t, srv.URL)
	_, err := handlers.DispatchRaw(context.Background(), c, handlers.Request{
		Method:      "GET",
		URLTemplate: "/test",
	})
	if err != nil {
		t.Fatalf("expected success after retry, got: %v", err)
	}
	if got := atomic.LoadInt32(&attempts); got != 2 {
		t.Errorf("expected 2 attempts, got %d", got)
	}
}

func TestRetry_503_SucceedsOnThirdAttempt(t *testing.T) {
	output.Format = "json"
	var attempts int32

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n := atomic.AddInt32(&attempts, 1)
		if n <= 2 {
			w.WriteHeader(http.StatusServiceUnavailable)
			_, _ = w.Write([]byte(`{"error":{"message":"service unavailable"}}`))
			return
		}
		w.Header().Set(headerContentType, contentTypeJSON)
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"id":1}`))
	}))
	defer srv.Close()

	c := newRetryTestClient(t, srv.URL)
	_, err := handlers.DispatchRaw(context.Background(), c, handlers.Request{
		Method:      "GET",
		URLTemplate: "/test",
	})
	if err != nil {
		t.Fatalf("expected success after retry, got: %v", err)
	}
	if got := atomic.LoadInt32(&attempts); got != 3 {
		t.Errorf("expected 3 attempts, got %d", got)
	}
}

func TestRetry_502_Retried(t *testing.T) {
	output.Format = "json"
	var attempts int32

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n := atomic.AddInt32(&attempts, 1)
		if n == 1 {
			w.WriteHeader(http.StatusBadGateway)
			_, _ = w.Write([]byte(`bad gateway`))
			return
		}
		w.Header().Set(headerContentType, contentTypeJSON)
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"id":1}`))
	}))
	defer srv.Close()

	c := newRetryTestClient(t, srv.URL)
	_, err := handlers.DispatchRaw(context.Background(), c, handlers.Request{
		Method:      "GET",
		URLTemplate: "/test",
	})
	if err != nil {
		t.Fatalf("expected success after retry, got: %v", err)
	}
	if got := atomic.LoadInt32(&attempts); got != 2 {
		t.Errorf("expected 2 attempts, got %d", got)
	}
}

func TestRetry_504_Retried(t *testing.T) {
	output.Format = "json"
	var attempts int32

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n := atomic.AddInt32(&attempts, 1)
		if n == 1 {
			w.WriteHeader(http.StatusGatewayTimeout)
			_, _ = w.Write([]byte(`gateway timeout`))
			return
		}
		w.Header().Set(headerContentType, contentTypeJSON)
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"id":1}`))
	}))
	defer srv.Close()

	c := newRetryTestClient(t, srv.URL)
	_, err := handlers.DispatchRaw(context.Background(), c, handlers.Request{
		Method:      "GET",
		URLTemplate: "/test",
	})
	if err != nil {
		t.Fatalf("expected success after retry, got: %v", err)
	}
	if got := atomic.LoadInt32(&attempts); got != 2 {
		t.Errorf("expected 2 attempts, got %d", got)
	}
}

func TestRetry_PermanentError_NoRetry(t *testing.T) {
	output.Format = "json"
	var attempts int32

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		atomic.AddInt32(&attempts, 1)
		w.WriteHeader(http.StatusNotFound)
		_, _ = w.Write([]byte(`{"error":{"message":"not found"}}`))
	}))
	defer srv.Close()

	c := newRetryTestClient(t, srv.URL)
	_, err := handlers.DispatchRaw(context.Background(), c, handlers.Request{
		Method:      "GET",
		URLTemplate: "/test",
	})
	if err == nil {
		t.Fatal("expected error for 404, got nil")
	}
	if got := atomic.LoadInt32(&attempts); got != 1 {
		t.Errorf("expected 1 attempt (no retry for 404), got %d", got)
	}
}

func TestRetry_200_NoRetry(t *testing.T) {
	output.Format = "json"
	var attempts int32

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		atomic.AddInt32(&attempts, 1)
		w.Header().Set(headerContentType, contentTypeJSON)
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"id":1}`))
	}))
	defer srv.Close()

	c := newRetryTestClient(t, srv.URL)
	_, err := handlers.DispatchRaw(context.Background(), c, handlers.Request{
		Method:      "GET",
		URLTemplate: "/test",
	})
	if err != nil {
		t.Fatalf("expected no error, got: %v", err)
	}
	if got := atomic.LoadInt32(&attempts); got != 1 {
		t.Errorf("expected 1 attempt (no retry needed), got %d", got)
	}
}

func TestRetry_ExhaustedRetries_ReturnsError(t *testing.T) {
	output.Format = "json"
	var attempts int32

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		atomic.AddInt32(&attempts, 1)
		w.WriteHeader(http.StatusServiceUnavailable)
		_, _ = w.Write([]byte(`{"error":{"message":"service unavailable"}}`))
	}))
	defer srv.Close()

	c := newRetryTestClient(t, srv.URL)
	_, err := handlers.DispatchRaw(context.Background(), c, handlers.Request{
		Method:      "GET",
		URLTemplate: "/test",
	})
	if err == nil {
		t.Fatal("expected error after exhausted retries, got nil")
	}
	// Initial attempt + 3 retries = 4 total attempts
	if got := atomic.LoadInt32(&attempts); got != 4 {
		t.Errorf("expected 4 attempts (1 + 3 retries), got %d", got)
	}
}

func TestRetry_429_RetryAfterBeyondDeadline_ReturnsRateLimitError(t *testing.T) {
	output.Format = "json"
	var attempts int32

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		atomic.AddInt32(&attempts, 1)
		w.Header().Set("Retry-After", "10")
		w.WriteHeader(http.StatusTooManyRequests)
	}))
	defer srv.Close()

	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	c := newRetryTestClient(t, srv.URL)
	start := time.Now()
	_, err := handlers.DispatchRaw(ctx, c, handlers.Request{Method: "GET", URLTemplate: "/test"})

	var rle *client.RateLimitError
	if !errors.As(err, &rle) {
		t.Fatalf("expected *client.RateLimitError, got %v", err)
	}
	if rle.RetryAfter != 10*time.Second {
		t.Errorf("expected RetryAfter 10s, got %v", rle.RetryAfter)
	}
	if elapsed := time.Since(start); elapsed > time.Second {
		t.Errorf("expected an immediate failure, waited %v", elapsed)
	}
	if got := atomic.LoadInt32(&attempts); got != 1 {
		t.Errorf("expected 1 attempt, got %d", got)
	}

	// The cooldown is shared: the next request fails fast without being sent.
	_, err = handlers.DispatchRaw(ctx, c, handlers.Request{Method: "GET", URLTemplate: "/other"})
	if !errors.As(err, &rle) || !strings.Contains(err.Error(), "retry in") {
		t.Fatalf("expected cooldown rate-limit error, got %v", err)
	}
	if got := atomic.LoadInt32(&attempts); got != 1 {
		t.Errorf("expected no request during the cooldown, got %d attempts", got)
	}
}

func TestRetry_429_HonoursRetryAfter(t *testing.T) {
	output.Format = "json"
	var attempts int32

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if atomic.AddInt32(&attempts, 1) == 1 {
			w.Header().Set("Retry-After", "1")
			w.WriteHeader(http.StatusTooManyRequests)
			return
		}
		w.Header().Set(headerContentType, contentTypeJSON)
		_, _ = w.Write([]byte(`{"id":1}`))
	}))
	defer srv.Close()

	c := newRetryTestClient(t, srv.URL)
	start := time.Now()
	if _, err := handlers.DispatchRaw(context.Background(), c, handlers.Request{Method: "GET", URLTemplate: "/test"}); err != nil {
		t.Fatalf("expected success after Retry-After, got: %v", err)
	}
	if elapsed := time.Since(start); elapsed < 900*time.Millisecond {
		t.Errorf("expected to wait ~1s for Retry-After, waited %v", elapsed)
	}
}

func TestRetry_429_ExhaustedRetries_ReturnsRateLimitError(t *testing.T) {
	output.Format = "json"

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusTooManyRequests)
	}))
	defer srv.Close()

	c := newRetryTestClient(t, srv.URL)
	_, err := handlers.DispatchRaw(context.Background(), c, handlers.Request{Method: "GET", URLTemplate: "/test"})
	var rle *client.RateLimitError
	if !errors.As(err, &rle) {
		t.Fatalf("expected *client.RateLimitError, got %v", err)
	}
	if !strings.Contains(err.Error(), "bitbucket API error 429") {
		t.Errorf("expected status code in error, got %v", err)
	}
}

func TestRetry_429_SharedCooldownBeyondDeadline_ReturnsRateLimitError(t *testing.T) {
	output.Format = "json"
	arrived := make(chan struct{})
	release := make(chan struct{})

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/long" {
			w.Header().Set("Retry-After", "60")
		} else {
			close(arrived)
			<-release
			w.Header().Set("Retry-After", "1")
		}
		w.WriteHeader(http.StatusTooManyRequests)
	}))
	defer srv.Close()

	// Production retry waits: a capped backoff sleep would outlast the deadline.
	r := resty.New().SetBaseURL(srv.URL)
	client.ConfigureRetry(r)
	c := &client.BBClient{Client: r, Token: "test-token"}

	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	done := make(chan error, 1)
	go func() {
		_, err := handlers.DispatchRaw(ctx, c, handlers.Request{Method: "GET", URLTemplate: "/short"})
		done <- err
	}()

	// While /short is in flight, /long installs a 60 s shared cooldown.
	<-arrived
	if _, err := handlers.DispatchRaw(context.Background(), c, handlers.Request{Method: "GET", URLTemplate: "/long"}); err == nil {
		t.Fatal("expected /long to be rate limited")
	}
	start := time.Now()
	close(release)
	err := <-done

	var rle *client.RateLimitError
	if !errors.As(err, &rle) {
		t.Fatalf("expected *client.RateLimitError, got %v", err)
	}
	if rle.RetryAfter <= 30*time.Second {
		t.Errorf("expected the shared 60s cooldown, got RetryAfter %v", rle.RetryAfter)
	}
	if elapsed := time.Since(start); elapsed > time.Second {
		t.Errorf("expected an immediate failure, waited %v", elapsed)
	}
}

func TestRetry_429_OverflowingRetryAfter_ReturnsRateLimitError(t *testing.T) {
	output.Format = "json"

	for _, v := range []string{"9223372037", "99999999999999999999"} {
		t.Run(v, func(t *testing.T) {
			var attempts int32
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				atomic.AddInt32(&attempts, 1)
				w.Header().Set("Retry-After", v)
				w.WriteHeader(http.StatusTooManyRequests)
			}))
			defer srv.Close()

			c := newRetryTestClient(t, srv.URL)
			_, err := handlers.DispatchRaw(context.Background(), c, handlers.Request{Method: "GET", URLTemplate: "/test"})
			var rle *client.RateLimitError
			if !errors.As(err, &rle) {
				t.Fatalf("expected *client.RateLimitError, got %v", err)
			}
			if rle.RetryAfter <= client.MaxRetryAfter {
				t.Errorf("expected RetryAfter beyond the cap, got %v", rle.RetryAfter)
			}
			if got := atomic.LoadInt32(&attempts); got != 1 {
				t.Errorf("expected 1 attempt, got %d", got)
			}
		})
	}
}
