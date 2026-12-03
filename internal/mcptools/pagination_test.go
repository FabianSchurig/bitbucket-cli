package mcptools_test

import (
	"encoding/base64"
	"encoding/csv"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"testing"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/FabianSchurig/bitbucket-cli/internal/client"
	"github.com/FabianSchurig/bitbucket-cli/internal/mcptools"
)

const itemsPath = "/2.0/repositories/myws/myrepo/items"

// itemServer serves items {"id": 1..total} at itemsPath with Bitbucket's
// page shape, honouring page and pagelen (default 10). Page rateLimitPage
// answers with a 429 whose Retry-After exceeds client.MaxRetryAfter, page
// errorPage with a 500 and an HTML body.
type itemServer struct {
	*httptest.Server
	total         int
	rateLimitPage int
	errorPage     int

	mu       sync.Mutex
	requests []url.Values
}

func newItemServer(t *testing.T, total int) *itemServer {
	t.Helper()
	s := &itemServer{total: total}
	s.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != itemsPath {
			http.NotFound(w, r)
			return
		}
		q := r.URL.Query()
		s.mu.Lock()
		s.requests = append(s.requests, q)
		rateLimitPage, errorPage := s.rateLimitPage, s.errorPage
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
		if page == errorPage {
			w.Header().Set(headerContentType, "text/html")
			w.WriteHeader(http.StatusInternalServerError)
			_, _ = w.Write([]byte("<html>\n<body>Internal, error</body>\n</html>\n"))
			return
		}
		values := []any{}
		for id := (page-1)*pagelen + 1; id <= s.total && id <= page*pagelen; id++ {
			values = append(values, map[string]any{"id": id})
		}
		body := map[string]any{"values": values, "size": s.total}
		if page*pagelen < s.total {
			body["next"] = fmt.Sprintf("http://%s%s?page=%d&pagelen=%d", r.Host, itemsPath, page+1, pagelen)
		}
		w.Header().Set(headerContentType, contentTypeJSON)
		_ = json.NewEncoder(w).Encode(body)
	}))
	t.Cleanup(s.Close)
	return s
}

func (s *itemServer) setRateLimitPage(page int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.rateLimitPage = page
}

func (s *itemServer) requestLog() []url.Values {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]url.Values(nil), s.requests...)
}

func listItemsArgs(extra ...any) map[string]any {
	args := map[string]any{"operation": "listItems", "workspace": "myws", "repo_slug": "myrepo"}
	for i := 0; i+1 < len(extra); i += 2 {
		args[extra[i].(string)] = extra[i+1]
	}
	return args
}

// listResult returns the item ids and the footer of a list tool result.
func listResult(t *testing.T, res *mcp.CallToolResult) ([]int, string) {
	t.Helper()
	if res.IsError {
		t.Fatalf(unexpectedErrorErrFmt, textContent(t, res))
	}
	var items []map[string]any
	if err := json.Unmarshal([]byte(textContent(t, res)), &items); err != nil {
		t.Fatalf(invalidJSONResponseErrFmt, err)
	}
	ids := make([]int, len(items))
	for i, item := range items {
		ids[i] = int(item["id"].(float64))
	}
	footer := ""
	if len(res.Content) > 1 {
		footer = res.Content[1].(*mcp.TextContent).Text
	}
	return ids, footer
}

var cursorPattern = regexp.MustCompile(`cursor=(\S+)`)

func footerCursor(t *testing.T, footer string) string {
	t.Helper()
	m := cursorPattern.FindStringSubmatch(footer)
	if m == nil {
		t.Fatalf("footer %q has no cursor", footer)
	}
	return m[1]
}

func wantItemRange(t *testing.T, ids []int, from, to int) {
	t.Helper()
	if len(ids) != to-from+1 || ids[0] != from || ids[len(ids)-1] != to {
		t.Fatalf("item ids = %v, want %d..%d", ids, from, to)
	}
}

func TestToolHandler_ListDefaultsToLimit(t *testing.T) {
	srv := newItemServer(t, 76)

	ids, footer := listResult(t, callTool(t, testToolGroup(), newTestClient(t, srv.URL+"/2.0"), listItemsArgs()))
	wantItemRange(t, ids, 1, mcptools.DefaultLimit)
	if !strings.HasPrefix(footer, "# showing 30 of 76 — pass cursor=") {
		t.Errorf("footer = %q", footer)
	}
	reqs := srv.requestLog()
	if len(reqs) != 1 || reqs[0].Get("pagelen") != "30" {
		t.Errorf("requests = %v, want one with pagelen=30", reqs)
	}
}

func TestToolHandler_ListCursorRoundTrip(t *testing.T) {
	srv := newItemServer(t, 76)
	c := newTestClient(t, srv.URL+"/2.0")

	ids, footer := listResult(t, callTool(t, testToolGroup(), c, listItemsArgs("limit", 10)))
	wantItemRange(t, ids, 1, 10)
	if !strings.HasPrefix(footer, "# showing 10 of 76") {
		t.Errorf("footer = %q", footer)
	}
	if reqs := srv.requestLog(); len(reqs) != 1 || reqs[0].Get("pagelen") != "10" {
		t.Fatalf("requests = %v, want one with pagelen=10", reqs)
	}

	ids, _ = listResult(t, callTool(t, testToolGroup(), c, listItemsArgs("limit", 10, "cursor", footerCursor(t, footer))))
	wantItemRange(t, ids, 11, 20)
}

func TestToolHandler_ListCompleteHasNoFooter(t *testing.T) {
	srv := newItemServer(t, 5)
	ids, footer := listResult(t, callTool(t, testToolGroup(), newTestClient(t, srv.URL+"/2.0"), listItemsArgs()))
	wantItemRange(t, ids, 1, 5)
	if footer != "" {
		t.Errorf("footer = %q, want none", footer)
	}
}

func TestToolHandler_ListRejectsInvalidArguments(t *testing.T) {
	srv := newItemServer(t, 5)
	c := newTestClient(t, srv.URL+"/2.0")
	for name, tc := range map[string]struct {
		args    map[string]any
		errText string
	}{
		"cursor for another host": {listItemsArgs("cursor", base64.RawURLEncoding.EncodeToString([]byte(`{"u":"https://attacker.example`+itemsPath+`?page=2"}`))), "invalid cursor"},
		"limit above maximum":     {listItemsArgs("limit", 101), "invalid limit"},
		"limit below one":         {listItemsArgs("limit", 0), "invalid limit"},
		"cursor for a non-list":   {map[string]any{"operation": "getItem", "workspace": "myws", "repo_slug": "myrepo", "item_id": 1, "cursor": "abc"}, "accepts no cursor"},
	} {
		t.Run(name, func(t *testing.T) {
			res := callTool(t, testToolGroup(), c, tc.args)
			if !res.IsError || !strings.Contains(textContent(t, res), tc.errText) {
				t.Fatalf("result = %q (isError %v), want an error containing %q", textContent(t, res), res.IsError, tc.errText)
			}
		})
	}
	if n := len(srv.requestLog()); n != 0 {
		t.Errorf("%d requests sent, want none", n)
	}
}

func TestToolHandler_ListRateLimitedMidFetchReturnsPartialResult(t *testing.T) {
	srv := newItemServer(t, 100)
	srv.setRateLimitPage(2)
	c := newTestClient(t, srv.URL+"/2.0")

	ids, footer := listResult(t, callTool(t, testToolGroup(), c, listItemsArgs("limit", 100)))
	wantItemRange(t, ids, 1, 50)
	if !strings.Contains(footer, "stopped early") || !strings.Contains(footer, "429") {
		t.Errorf("footer = %q, want a rate-limit note", footer)
	}
	srv.setRateLimitPage(0)
	// A fresh client: c waits out the server's Retry-After.
	ids, _ = listResult(t, callTool(t, testToolGroup(), newTestClient(t, srv.URL+"/2.0"), listItemsArgs("limit", 100, "cursor", footerCursor(t, footer))))
	wantItemRange(t, ids, 51, 100)
}

func TestToolHandler_ListRateLimitedOnFirstPageIsError(t *testing.T) {
	srv := newItemServer(t, 100)
	srv.setRateLimitPage(1)
	res := callTool(t, testToolGroup(), newTestClient(t, srv.URL+"/2.0"), listItemsArgs())
	if !res.IsError || !strings.Contains(textContent(t, res), "429") {
		t.Fatalf("result = %q (isError %v), want a rate-limit error", textContent(t, res), res.IsError)
	}
}

func TestRegisterToolGroup_AdvertisesLimitAndCursorForLists(t *testing.T) {
	for name, tc := range map[string]struct {
		group mcptools.ToolGroup
		want  bool
	}{
		"group with a list operation":    {testToolGroup(), true},
		"group without a list operation": {mcptools.ToolGroup{Name: "test_tool", Operations: testToolGroup().Operations[1:]}, false},
	} {
		t.Run(name, func(t *testing.T) {
			ctx, clientSession, serverSession := newConnectedServerClient(t, tc.group)
			defer func() { _ = serverSession.Close() }()
			defer func() { _ = clientSession.Close() }()

			props := schemaProperties(t, listTools(t, clientSession, ctx)[0])
			_, hasCursor := props["cursor"]
			if got := advertisedType(props, "limit") == "integer" && hasCursor; got != tc.want {
				t.Errorf("limit/cursor advertised = %v, want %v (properties %v)", got, tc.want, props)
			}
		})
	}
}

func TestToolHandler_ListRateLimitedWithNothingCollectedIsError(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Query().Get("page") == "2" {
			w.Header().Set("Retry-After", "3600")
			w.WriteHeader(http.StatusTooManyRequests)
			return
		}
		w.Header().Set(headerContentType, contentTypeJSON)
		_ = json.NewEncoder(w).Encode(map[string]any{"values": []any{}, "next": "http://" + r.Host + itemsPath + "?page=2"})
	}))
	defer srv.Close()

	res := callTool(t, testToolGroup(), newTestClient(t, srv.URL+"/2.0"), listItemsArgs())
	if !res.IsError || !strings.Contains(textContent(t, res), "429") {
		t.Fatalf("result = %q (isError %v), want a rate-limit error", textContent(t, res), res.IsError)
	}
}

// csvPage calls listItems with csv results and returns the parsed rows (the
// header first) and the "# key: value" metadata lines of the result.
func csvPage(t *testing.T, c *client.BBClient, args map[string]any) ([][]string, map[string]string) {
	t.Helper()
	ctx, cs, ss := newConnectedServerClientOpts(t, testToolGroup(), c, mcptools.ResultOptions{Format: "csv"})
	defer func() { _ = ss.Close(); _ = cs.Close() }()
	res, err := cs.CallTool(ctx, &mcp.CallToolParams{Name: testToolGroup().Name, Arguments: args})
	if err != nil || res.IsError {
		t.Fatalf("CallTool: %v %v", err, res)
	}
	var text strings.Builder
	for _, c := range res.Content {
		text.WriteString(c.(*mcp.TextContent).Text + "\n")
	}
	r := csv.NewReader(strings.NewReader(text.String()))
	r.Comment = '#'
	rows, err := r.ReadAll()
	if err != nil {
		t.Fatalf("result is not csv: %v\n%s", err, text.String())
	}
	meta := map[string]string{}
	for _, line := range strings.Split(text.String(), "\n") {
		if k, v, ok := strings.Cut(strings.TrimPrefix(line, "# "), ": "); ok && strings.HasPrefix(line, "# ") {
			meta[k] = v
		}
	}
	return rows, meta
}

func TestToolHandler_CSVListCarriesPagingMetadata(t *testing.T) {
	srv := newItemServer(t, 76)
	c := newTestClient(t, srv.URL+"/2.0")

	rows, meta := csvPage(t, c, listItemsArgs("limit", 10))
	if len(rows) != 11 || rows[0][0] != "id" || rows[1][0] != "1" || rows[10][0] != "10" {
		t.Fatalf("rows = %v", rows)
	}
	if meta["total"] != "76" || meta["next"] == "" {
		t.Fatalf("metadata = %v, want total and next", meta)
	}

	rows, meta = csvPage(t, c, listItemsArgs("limit", 10, "cursor", meta["next"]))
	if len(rows) != 11 || rows[1][0] != "11" || rows[10][0] != "20" || meta["next"] == "" {
		t.Errorf("second page rows = %v, metadata %v", rows, meta)
	}

	if _, meta := csvPage(t, newTestClient(t, newItemServer(t, 5).URL+"/2.0"), listItemsArgs()); len(meta) != 0 {
		t.Errorf("complete list has metadata %v", meta)
	}
}

func TestToolHandler_CSVStoppedEarlyStaysOneMetadataLine(t *testing.T) {
	srv := newItemServer(t, 100)
	srv.mu.Lock()
	srv.errorPage = 2
	srv.mu.Unlock()

	rows, meta := csvPage(t, newTestClient(t, srv.URL+"/2.0"), listItemsArgs("limit", 100))
	if len(rows) != 51 {
		t.Fatalf("got %d rows, want the header and the 50 items of page 1", len(rows))
	}
	if !strings.Contains(meta["stopped"], "500") || !strings.Contains(meta["stopped"], "<html> <body>") || meta["next"] == "" {
		t.Errorf("metadata = %v, want a one-line stopped note and next", meta)
	}
}
