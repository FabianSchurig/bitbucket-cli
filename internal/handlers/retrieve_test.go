package handlers_test

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strconv"
	"sync"
	"testing"

	"github.com/FabianSchurig/bitbucket-cli/internal/client"
	"github.com/FabianSchurig/bitbucket-cli/internal/handlers"
)

// listServer serves items {"id": 1..total} at /items with Bitbucket's page
// shape, honouring page and pagelen (default 10). rateLimitPage answers that
// page with a 429.
type listServer struct {
	*httptest.Server
	total         int
	rateLimitPage int

	mu       sync.Mutex
	requests []url.Values
}

func newListServer(t *testing.T, total int) *listServer {
	t.Helper()
	s := &listServer{total: total}
	s.Server = httptest.NewServer(http.HandlerFunc(s.serve))
	t.Cleanup(s.Close)
	return s
}

func (s *listServer) serve(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	s.mu.Lock()
	s.requests = append(s.requests, q)
	rateLimitPage := s.rateLimitPage
	s.mu.Unlock()

	page, pagelen := 1, 10
	if v, err := strconv.Atoi(q.Get("page")); err == nil {
		page = v
	}
	if v, err := strconv.Atoi(q.Get("pagelen")); err == nil {
		pagelen = v
	}
	if page == rateLimitPage {
		w.Header().Set("Retry-After", "3600")
		w.WriteHeader(http.StatusTooManyRequests)
		return
	}
	body := map[string]any{"size": s.total, "page": page, "pagelen": pagelen}
	values := []any{}
	for id := (page-1)*pagelen + 1; id <= s.total && id <= page*pagelen; id++ {
		values = append(values, map[string]any{"id": id})
	}
	body["values"] = values
	if page*pagelen < s.total {
		body["next"] = fmt.Sprintf("http://%s%s?page=%d&pagelen=%d", r.Host, r.URL.Path, page+1, pagelen)
	}
	w.Header().Set(headerContentType, contentTypeJSON)
	_ = json.NewEncoder(w).Encode(body)
}

func (s *listServer) setRateLimitPage(page int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.rateLimitPage = page
}

func (s *listServer) requestLog() []url.Values {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]url.Values(nil), s.requests...)
}

func listRequest() handlers.Request {
	return handlers.Request{Method: "GET", URLTemplate: "/items", QueryParams: map[string]string{"state": "OPEN"}}
}

func itemIDs(t *testing.T, value any) []int {
	t.Helper()
	items, ok := value.([]any)
	if !ok {
		t.Fatalf("Value = %T, want []any", value)
	}
	ids := make([]int, len(items))
	for i, item := range items {
		ids[i] = int(item.(map[string]any)["id"].(float64))
	}
	return ids
}

func wantIDs(t *testing.T, got []int, from, to int) {
	t.Helper()
	if len(got) != to-from+1 || got[0] != from || got[len(got)-1] != to {
		t.Fatalf("item ids = %v, want %d..%d", got, from, to)
	}
}

func TestRetrieve_UnlimitedFollowsEveryPage(t *testing.T) {
	srv := newListServer(t, 25)
	res, err := handlers.Retrieve(context.Background(), newTestClient(t, srv.URL), listRequest(), handlers.Unlimited, "")
	if err != nil {
		t.Fatalf("Retrieve: %v", err)
	}
	wantIDs(t, itemIDs(t, res.Value), 1, 25)
	if res.Truncated || res.Next != "" {
		t.Errorf("Truncated = %v, Next = %q, want a complete list", res.Truncated, res.Next)
	}
	if res.Total == nil || *res.Total != 25 {
		t.Errorf("Total = %v, want 25", res.Total)
	}
	reqs := srv.requestLog()
	if len(reqs) != 3 || reqs[0].Has("pagelen") {
		t.Errorf("requests = %v, want 3 pages without a pagelen", reqs)
	}
}

func TestRetrieve_BudgetAndCursorRoundTrip(t *testing.T) {
	srv := newListServer(t, 76)
	c := newTestClient(t, srv.URL)
	ctx := context.Background()

	first, err := handlers.Retrieve(ctx, c, listRequest(), handlers.Budget{MaxItems: 10}, "")
	if err != nil {
		t.Fatalf("Retrieve: %v", err)
	}
	wantIDs(t, itemIDs(t, first.Value), 1, 10)
	if !first.Truncated || first.Next == "" || first.Total == nil || *first.Total != 76 || first.Shown() != "10 of 76" {
		t.Fatalf("result = %+v, want truncated 10 of 76 with a cursor", first)
	}
	reqs := srv.requestLog()
	if len(reqs) != 1 || reqs[0].Get("pagelen") != "10" || reqs[0].Get("state") != "OPEN" {
		t.Fatalf("requests = %v, want one request with pagelen=10 and state=OPEN", reqs)
	}

	second, err := handlers.Retrieve(ctx, c, listRequest(), handlers.Budget{MaxItems: 10}, first.Next)
	if err != nil {
		t.Fatalf("Retrieve with cursor: %v", err)
	}
	wantIDs(t, itemIDs(t, second.Value), 11, 20)
	if second.Next == first.Next || !second.Truncated {
		t.Errorf("second cursor = %q, want a new cursor", second.Next)
	}
}

func TestRetrieve_PageSizing(t *testing.T) {
	for _, tc := range []struct {
		name         string
		budget       handlers.Budget
		query        map[string]string
		wantPagelens []string
		wantItems    int
	}{
		{"items above MaxPageLen are split into equal pages", handlers.Budget{MaxItems: 70}, nil, []string{"35", "35"}, 70},
		{"explicit pagelen is kept", handlers.Budget{MaxItems: 30}, map[string]string{"pagelen": "20"}, []string{"20", "20"}, 40},
		{"MaxPages stops after the first page", handlers.Budget{MaxPages: 1}, nil, []string{""}, 10},
	} {
		t.Run(tc.name, func(t *testing.T) {
			srv := newListServer(t, 200)
			req := handlers.Request{Method: "GET", URLTemplate: "/items", QueryParams: tc.query}
			res, err := handlers.Retrieve(context.Background(), newTestClient(t, srv.URL), req, tc.budget, "")
			if err != nil {
				t.Fatalf("Retrieve: %v", err)
			}
			if got := len(itemIDs(t, res.Value)); got != tc.wantItems || !res.Truncated {
				t.Errorf("items = %d (truncated %v), want %d truncated", got, res.Truncated, tc.wantItems)
			}
			var pagelens []string
			for _, q := range srv.requestLog() {
				pagelens = append(pagelens, q.Get("pagelen"))
			}
			if fmt.Sprint(pagelens) != fmt.Sprint(tc.wantPagelens) {
				t.Errorf("pagelen per request = %q, want %q", pagelens, tc.wantPagelens)
			}
		})
	}
}

func TestRetrieve_RejectsCursorForAnotherHost(t *testing.T) {
	srv := newListServer(t, 5)
	c := newTestClient(t, srv.URL)
	cursors := map[string]string{
		"foreign host":    handlers.EncodeCursor("https://attacker.example/items?page=2"),
		"other port":      handlers.EncodeCursor("http://127.0.0.1:1/items?page=2"),
		"relative URL":    handlers.EncodeCursor("/items?page=2"),
		"not base64url":   "%%%",
		"non-http scheme": base64.RawURLEncoding.EncodeToString([]byte("javascript:alert(1)")),
	}
	for name, cursor := range cursors {
		t.Run(name, func(t *testing.T) {
			_, err := handlers.Retrieve(context.Background(), c, listRequest(), handlers.Budget{MaxItems: 10}, cursor)
			if !errors.Is(err, handlers.ErrInvalidCursor) {
				t.Fatalf("err = %v, want ErrInvalidCursor", err)
			}
		})
	}
	if n := len(srv.requestLog()); n != 0 {
		t.Errorf("%d requests sent, want none", n)
	}
}

func TestRetrieve_RateLimitMidFetchKeepsCollectedItems(t *testing.T) {
	srv := newListServer(t, 100)
	srv.setRateLimitPage(2)
	c := newTestClient(t, srv.URL)

	res, err := handlers.Retrieve(context.Background(), c, listRequest(), handlers.Budget{MaxItems: 100}, "")
	var rateLimited *client.RateLimitError
	if !errors.As(err, &rateLimited) {
		t.Fatalf("err = %v, want *client.RateLimitError", err)
	}
	wantIDs(t, itemIDs(t, res.Value), 1, 50)
	if !res.Truncated || res.Next == "" {
		t.Fatalf("result = %+v, want a cursor for the failed page", res)
	}

	srv.setRateLimitPage(0)
	rest, err := handlers.Retrieve(context.Background(), c, listRequest(), handlers.Budget{MaxItems: 100}, res.Next)
	if err != nil {
		t.Fatalf("Retrieve with cursor: %v", err)
	}
	wantIDs(t, itemIDs(t, rest.Value), 51, 100)
}

func TestRetrieve_RateLimitOnFirstPageReturnsNoResult(t *testing.T) {
	srv := newListServer(t, 10)
	srv.setRateLimitPage(1)
	res, err := handlers.Retrieve(context.Background(), newTestClient(t, srv.URL), listRequest(), handlers.Budget{MaxItems: 10}, "")
	var rateLimited *client.RateLimitError
	if !errors.As(err, &rateLimited) || res.Truncated || res.Value != nil {
		t.Fatalf("Retrieve = %+v, %v; want no result and a *client.RateLimitError", res, err)
	}
}
