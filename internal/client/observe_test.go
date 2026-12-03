package client

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"
)

func TestObserveResponses_ReportsEveryAttempt(t *testing.T) {
	calls := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		calls++
		if calls == 1 {
			w.WriteHeader(http.StatusServiceUnavailable)
			_, _ = w.Write([]byte("busy"))
			return
		}
		_, _ = w.Write([]byte(`{"ok":true}`))
	}))
	defer srv.Close()

	c, err := NewClientWithConfig("", "token", srv.URL, "", "")
	if err != nil {
		t.Fatal(err)
	}
	var sizes []int
	ctx := ObserveResponses(context.Background(), func(n int) { sizes = append(sizes, n) })
	if _, err := c.R().SetContext(ctx).Get("/x"); err != nil {
		t.Fatal(err)
	}
	if len(sizes) != 2 || sizes[0] != len("busy") || sizes[1] != len(`{"ok":true}`) {
		t.Errorf("observed %v, want [4 11]", sizes)
	}

	if _, err := c.R().SetContext(context.Background()).Get("/x"); err != nil {
		t.Fatal(err)
	}
	if len(sizes) != 2 {
		t.Errorf("a request without an observer was reported: %v", sizes)
	}
}
