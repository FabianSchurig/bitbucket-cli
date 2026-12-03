package handlers

import (
	"context"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"strconv"
	"strings"

	"github.com/FabianSchurig/bitbucket-cli/internal/client"
)

// MaxPageLen is the largest pagelen Retrieve requests. Bitbucket allows at
// most 100 on most endpoints and fewer on some (50 for pull requests).
const MaxPageLen = 50

// ErrInvalidCursor is wrapped by Retrieve errors for a cursor that was not
// issued for the same request by this process, and for a Bitbucket "next"
// link that points to another host than the request.
var ErrInvalidCursor = errors.New("invalid cursor")

// cursorKey signs cursors, so a cursor can only resume the request that
// issued it and only within the running process.
var cursorKey = func() []byte {
	key := make([]byte, 32)
	_, _ = rand.Read(key)
	return key
}()

// Budget bounds how much of a paginated list Retrieve collects. The zero
// value (Unlimited) follows every page.
type Budget struct {
	// MaxItems caps the number of items. Retrieve requests pages that add
	// up to MaxItems (see pageLen) and cuts a larger page, resuming inside
	// it on the next call.
	MaxItems int
	// MaxPages stops after this many pages.
	MaxPages int
}

// Unlimited follows every page.
var Unlimited = Budget{}

// Result is the outcome of Retrieve.
type Result struct {
	// Value is the response: for a Bitbucket page ({"values": [...]}) the
	// items collected across pages as []any, otherwise the object, the raw
	// text or nil for an empty body.
	Value any
	// Next is an opaque cursor for the remaining items; "" when the list is
	// complete.
	Next string
	// Total is Bitbucket's "size" of the whole list, when it reports one.
	Total *int
	// Truncated reports that items remain (Next is set).
	Truncated bool
}

// Items returns the collected items of a list result.
func (r Result) Items() []any {
	items, _ := r.Value.([]any)
	return items
}

// Shown describes how many items Value holds: "30 of 76", or "30" when
// Bitbucket reports no total.
func (r Result) Shown() string {
	if r.Total == nil {
		return strconv.Itoa(len(r.Items()))
	}
	return fmt.Sprintf("%d of %d", len(r.Items()), *r.Total)
}

// position is where a cursor resumes: the page URL and how many of its
// items were already returned.
type position struct {
	URL  string `json:"u"`
	Skip int    `json:"s,omitempty"`
}

// Retrieve performs r and, when r.Paginated, collects the list within
// budget. Responses of other requests are returned as their first page.
//
// A non-empty cursor (Result.Next of an earlier call for the same method
// and path) resumes the list instead of sending r's first page. Every
// continuation must point to the scheme and host r is sent to, because
// credentials are applied to the URL fetched.
//
// When a page after the first fails, Retrieve returns the items collected so
// far, a cursor for the failed page and the error (e.g. a
// *client.RateLimitError).
func Retrieve(ctx context.Context, c *client.BBClient, r Request, budget Budget, cursor string) (Result, error) {
	r.Body = ApplyBodyEnvelope(r.Body, r.BodyEnvelope)
	baseURL := buildURL(r.URLTemplate, r.PathParams)
	l := listing{scope: r.Method + " " + baseURL, origin: requestOrigin(c, baseURL), budget: budget}
	at := position{URL: baseURL}
	if cursor != "" {
		if !r.Paginated {
			return Result{}, fmt.Errorf("%w: %s %s does not return a list", ErrInvalidCursor, r.Method, r.URLTemplate)
		}
		var err error
		if at, err = l.decode(cursor); err != nil {
			return Result{}, err
		}
	} else if n := pageLen(budget.MaxItems); n > 0 && r.Paginated && r.Method == "GET" {
		r.QueryParams = withDefault(r.QueryParams, "pagelen", strconv.Itoa(n))
	}

	for pages := 0; ; pages++ {
		value, page, err := fetchResult(ctx, c, r, at.URL, baseURL)
		if err == nil && page == nil && (pages > 0 || cursor != "") {
			err = fmt.Errorf("%s %s: response is not a page of the list", r.Method, at.URL)
		}
		if err != nil {
			if pages == 0 {
				return Result{}, err
			}
			return l.stop(at), err
		}
		if page == nil {
			return Result{Value: value}, nil
		}
		if done, next := l.add(page, at.Skip); done {
			return l.stop(next), nil
		}
		if !r.Paginated || page.nextURL == "" {
			return l.stop(position{}), nil
		}
		if err := l.checkOrigin(page.nextURL); err != nil {
			return l.stop(position{}), err
		}
		at = position{URL: page.nextURL}
		if l.budget.MaxPages > 0 && pages+1 >= l.budget.MaxPages {
			return l.stop(at), nil
		}
	}
}

// listing accumulates the pages of one Retrieve call.
type listing struct {
	scope  string
	origin *url.URL
	budget Budget
	items  []any
	total  *int
}

// add appends the items of page after the first skip and reports whether
// the item budget is used up. next is where the list resumes when it is.
func (l *listing) add(page *pageResult, skip int) (done bool, next position) {
	if page.total != nil {
		l.total = page.total
	}
	values := page.values[min(skip, len(page.values)):]
	if l.budget.MaxItems <= 0 {
		l.items = append(l.items, values...)
		return false, position{}
	}
	room := l.budget.MaxItems - len(l.items)
	if len(values) > room {
		l.items = append(l.items, values[:room]...)
		return true, position{URL: page.url, Skip: len(page.values) - len(values) + room}
	}
	l.items = append(l.items, values...)
	if len(l.items) < l.budget.MaxItems || page.nextURL == "" {
		return false, position{}
	}
	return true, position{URL: page.nextURL}
}

// stop returns the collected items, with a cursor for next when set.
func (l *listing) stop(next position) Result {
	res := Result{Value: l.items, Total: l.total}
	if next.URL != "" && l.checkOrigin(next.URL) == nil {
		res.Next, res.Truncated = l.encode(next), true
	}
	return res
}

func (l *listing) encode(p position) string {
	payload, _ := json.Marshal(p)
	return base64.RawURLEncoding.EncodeToString(payload) + "." + base64.RawURLEncoding.EncodeToString(l.sign(payload))
}

func (l *listing) decode(cursor string) (position, error) {
	data, sig, _ := strings.Cut(cursor, ".")
	payload, err1 := base64.RawURLEncoding.DecodeString(data)
	mac, err2 := base64.RawURLEncoding.DecodeString(sig)
	if err1 != nil || err2 != nil || !hmac.Equal(mac, l.sign(payload)) {
		return position{}, fmt.Errorf("%w: not issued for this operation and parameters by this server", ErrInvalidCursor)
	}
	var p position
	if err := json.Unmarshal(payload, &p); err != nil || p.Skip < 0 {
		return position{}, fmt.Errorf("%w: malformed", ErrInvalidCursor)
	}
	if err := l.checkOrigin(p.URL); err != nil {
		return position{}, err
	}
	return p, nil
}

func (l *listing) sign(payload []byte) []byte {
	m := hmac.New(sha256.New, cursorKey)
	m.Write([]byte(l.scope))
	m.Write([]byte{0})
	m.Write(payload)
	return m.Sum(nil)
}

// checkOrigin rejects a continuation URL that is not absolute http(s) on the
// request's scheme and host.
func (l *listing) checkOrigin(raw string) error {
	u, err := url.Parse(raw)
	if err != nil || (u.Scheme != "https" && u.Scheme != "http") || u.Host == "" {
		return fmt.Errorf("%w: next link %q is not an absolute URL", ErrInvalidCursor, raw)
	}
	if l.origin == nil || !strings.EqualFold(u.Scheme, l.origin.Scheme) || !strings.EqualFold(u.Host, l.origin.Host) {
		return fmt.Errorf("%w: next link points to host %q, not the configured Bitbucket API", ErrInvalidCursor, u.Host)
	}
	return nil
}

// pageLen spreads maxItems over the fewest pages of at most MaxPageLen
// items. 0 means no budget.
func pageLen(maxItems int) int {
	if maxItems <= 0 {
		return 0
	}
	pages := (maxItems + MaxPageLen - 1) / MaxPageLen
	return (maxItems + pages - 1) / pages
}

func withDefault(m map[string]string, key, value string) map[string]string {
	if _, ok := m[key]; ok {
		return m
	}
	out := make(map[string]string, len(m)+1)
	for k, v := range m {
		out[k] = v
	}
	out[key] = value
	return out
}

// requestOrigin returns the URL a request for target is sent to: target
// itself when absolute, else the client's base URL.
func requestOrigin(c *client.BBClient, target string) *url.URL {
	if u, err := url.Parse(target); err == nil && u.IsAbs() {
		return u
	}
	u, err := url.Parse(c.BaseURL)
	if err != nil || !u.IsAbs() {
		return nil
	}
	return u
}
