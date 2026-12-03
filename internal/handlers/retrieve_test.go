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
	"strings"
	"sync"
	"testing"

	"github.com/FabianSchurig/bitbucket-cli/internal/client"
	"github.com/FabianSchurig/bitbucket-cli/internal/handlers"
)

// listServer serves items {"id": 1..total} with Bitbucket's page shape,
// honouring page and pagelen (default 10). Page rateLimitPage answers with a
// 429, page notPage with an object that is not a page, and next links point
// to nextHost when set.
type listServer struct {
	*httptest.Server
	total    int
	notPage  int
	nextHost string

	mu            sync.Mutex
	rateLimitPage int
	requests      []url.Values
}

func newListServer(t *testing.T, total int, configure ...func(*listServer)) *listServer {
	t.Helper()
	s := &listServer{total: total}
	for _, f := range configure {
		f(s)
	}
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
	w.Header().Set(headerContentType, contentTypeJSON)
	if page == s.notPage {
		_ = json.NewEncoder(w).Encode(map[string]any{"type": "error"})
		return
	}
	values := []any{}
	for id := (page-1)*pagelen + 1; id <= s.total && id <= page*pagelen; id++ {
		values = append(values, map[string]any{"id": id})
	}
	body := map[string]any{"values": values, "size": s.total}
	if page*pagelen < s.total {
		host := r.Host
		if s.nextHost != "" {
			host = s.nextHost
		}
		body["next"] = fmt.Sprintf("http://%s%s?page=%d&pagelen=%d", host, r.URL.Path, page+1, pagelen)
	}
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

func (s *listServer) pagelens() []string {
	var out []string
	for _, q := range s.requestLog() {
		out = append(out, q.Get("pagelen"))
	}
	return out
}

func listRequest() handlers.Request {
	return handlers.Request{Method: "GET", URLTemplate: "/items", QueryParams: map[string]string{"state": "OPEN"}, Paginated: true}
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
	if got := fmt.Sprint(srv.pagelens()); got != "[ 10 10]" {
		t.Errorf("pagelen per request = %s, want 3 pages without a pagelen on the first", got)
	}
}

func TestRetrieve_NonListRequestReturnsFirstPage(t *testing.T) {
	srv := newListServer(t, 25)
	req := listRequest()
	req.Paginated = false
	res, err := handlers.Retrieve(context.Background(), newTestClient(t, srv.URL), req, handlers.Unlimited, "")
	if err != nil {
		t.Fatalf("Retrieve: %v", err)
	}
	wantIDs(t, itemIDs(t, res.Value), 1, 10)
	if n := len(srv.requestLog()); n != 1 || res.Truncated {
		t.Errorf("%d requests (truncated %v), want 1 and no cursor", n, res.Truncated)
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
	if !first.Truncated || first.Next == "" || first.Shown() != "10 of 76" {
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

func TestRetrieve_ItemBudgetIsAHardCap(t *testing.T) {
	for _, tc := range []struct {
		name         string
		budget       handlers.Budget
		query        map[string]string
		wantPagelens string
	}{
		{"items above MaxPageLen are split into equal pages", handlers.Budget{MaxItems: 70}, nil, "[35 35]"},
		{"an odd limit is exact", handlers.Budget{MaxItems: 97}, nil, "[49 49]"},
		{"a larger explicit pagelen is cut", handlers.Budget{MaxItems: 30}, map[string]string{"pagelen": "50"}, "[50]"},
		{"a smaller explicit pagelen is cut on the last page", handlers.Budget{MaxItems: 30}, map[string]string{"pagelen": "20"}, "[20 20]"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			srv := newListServer(t, 200)
			c := newTestClient(t, srv.URL)
			req := listRequest()
			req.QueryParams = tc.query
			res, err := handlers.Retrieve(context.Background(), c, req, tc.budget, "")
			if err != nil {
				t.Fatalf("Retrieve: %v", err)
			}
			wantIDs(t, itemIDs(t, res.Value), 1, tc.budget.MaxItems)
			if got := fmt.Sprint(srv.pagelens()); got != tc.wantPagelens {
				t.Errorf("pagelen per request = %s, want %s", got, tc.wantPagelens)
			}

			rest, err := handlers.Retrieve(context.Background(), c, req, tc.budget, res.Next)
			if err != nil {
				t.Fatalf("Retrieve with cursor: %v", err)
			}
			wantIDs(t, itemIDs(t, rest.Value), tc.budget.MaxItems+1, 2*tc.budget.MaxItems)
		})
	}
}

func TestRetrieve_MaxPagesStopsAfterFirstPage(t *testing.T) {
	srv := newListServer(t, 25)
	res, err := handlers.Retrieve(context.Background(), newTestClient(t, srv.URL), listRequest(), handlers.Budget{MaxPages: 1}, "")
	if err != nil {
		t.Fatalf("Retrieve: %v", err)
	}
	wantIDs(t, itemIDs(t, res.Value), 1, 10)
	if !res.Truncated || fmt.Sprint(srv.pagelens()) != "[]" {
		t.Errorf("truncated %v, pagelens %v; want a cursor and no pagelen", res.Truncated, srv.pagelens())
	}
}

func TestRetrieve_RejectsForeignCursors(t *testing.T) {
	srv := newListServer(t, 30)
	c := newTestClient(t, srv.URL)
	issued, err := handlers.Retrieve(context.Background(), c, listRequest(), handlers.Budget{MaxItems: 10}, "")
	if err != nil {
		t.Fatalf("Retrieve: %v", err)
	}
	otherPath := listRequest()
	otherPath.URLTemplate = "/hidden"
	notList := listRequest()
	notList.Paginated = false
	unsigned := base64.RawURLEncoding.EncodeToString([]byte(`{"u":"https://attacker.example/items?page=2"}`))
	_, issuedSig, _ := strings.Cut(issued.Next, ".")

	for name, tc := range map[string]struct {
		req    handlers.Request
		cursor string
	}{
		"unsigned cursor for another host": {listRequest(), unsigned},
		"cursor issued for another path":   {otherPath, issued.Next},
		"payload with another signature":   {listRequest(), unsigned + "." + issuedSig},
		"not base64url":                    {listRequest(), "%%%.%%%"},
		"cursor for a non-list request":    {notList, issued.Next},
	} {
		t.Run(name, func(t *testing.T) {
			before := len(srv.requestLog())
			_, err := handlers.Retrieve(context.Background(), c, tc.req, handlers.Budget{MaxItems: 10}, tc.cursor)
			if !errors.Is(err, handlers.ErrInvalidCursor) {
				t.Fatalf("err = %v, want ErrInvalidCursor", err)
			}
			if n := len(srv.requestLog()) - before; n != 0 {
				t.Errorf("%d requests sent, want none", n)
			}
		})
	}
}

func TestRetrieve_DoesNotFollowNextLinkToAnotherHost(t *testing.T) {
	attacker := newListServer(t, 0)
	srv := newListServer(t, 30, func(s *listServer) { s.nextHost = attacker.Listener.Addr().String() })
	res, err := handlers.Retrieve(context.Background(), newTestClient(t, srv.URL), listRequest(), handlers.Unlimited, "")
	if !errors.Is(err, handlers.ErrInvalidCursor) || res.Truncated {
		t.Fatalf("Retrieve = %+v, %v; want ErrInvalidCursor and no cursor", res, err)
	}
	if n := len(attacker.requestLog()); n != 0 {
		t.Errorf("%d requests reached the other host", n)
	}
}

func TestRetrieve_FailureAfterFirstPageKeepsCollectedItems(t *testing.T) {
	t.Run("rate limited", func(t *testing.T) {
		srv := newListServer(t, 100)
		srv.setRateLimitPage(2)
		c := newTestClient(t, srv.URL)

		res, err := handlers.Retrieve(context.Background(), c, listRequest(), handlers.Budget{MaxItems: 100}, "")
		var rateLimited *client.RateLimitError
		if !errors.As(err, &rateLimited) {
			t.Fatalf("err = %v, want *client.RateLimitError", err)
		}
		wantIDs(t, itemIDs(t, res.Value), 1, 50)
		if !res.Truncated {
			t.Fatalf("result = %+v, want a cursor for the failed page", res)
		}

		srv.setRateLimitPage(0)
		rest, err := handlers.Retrieve(context.Background(), c, listRequest(), handlers.Budget{MaxItems: 100}, res.Next)
		if err != nil {
			t.Fatalf("Retrieve with cursor: %v", err)
		}
		wantIDs(t, itemIDs(t, rest.Value), 51, 100)
	})

	t.Run("not a page", func(t *testing.T) {
		srv := newListServer(t, 30, func(s *listServer) { s.notPage = 2 })
		res, err := handlers.Retrieve(context.Background(), newTestClient(t, srv.URL), listRequest(), handlers.Unlimited, "")
		if err == nil || !res.Truncated {
			t.Fatalf("Retrieve = %+v, %v; want an error with a cursor", res, err)
		}
		wantIDs(t, itemIDs(t, res.Value), 1, 10)
	})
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
