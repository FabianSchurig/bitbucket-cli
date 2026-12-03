package handlers

import (
	"context"
	"encoding/base64"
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

// ErrInvalidCursor is wrapped by Retrieve errors for a cursor that is
// malformed or points to another host than the request.
var ErrInvalidCursor = errors.New("invalid cursor")

// Budget bounds how much of a paginated list Retrieve collects. The zero
// value (Unlimited) follows every page.
type Budget struct {
	// MaxItems stops at the first page boundary at or after this many items
	// and sizes pages so that the boundary lands on MaxItems (see pageLen).
	MaxItems int
	// MaxPages stops after this many pages.
	MaxPages int
}

// Unlimited follows every page.
var Unlimited = Budget{}

func (b Budget) exhausted(items, pages int) bool {
	return (b.MaxItems > 0 && items >= b.MaxItems) || (b.MaxPages > 0 && pages >= b.MaxPages)
}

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

// Shown describes how many items Value holds: "30 of 76", or "30" when
// Bitbucket reports no total.
func (r Result) Shown() string {
	items, _ := r.Value.([]any)
	if r.Total == nil {
		return strconv.Itoa(len(items))
	}
	return fmt.Sprintf("%d of %d", len(items), *r.Total)
}

// Retrieve performs r and collects a paginated list within budget. A
// non-empty cursor (Result.Next of an earlier call) resumes the list instead
// of sending r's first page; it is rejected unless it points to the scheme
// and host r is sent to, because credentials are applied to the URL fetched.
//
// When a page after the first fails, Retrieve returns the items collected so
// far, a cursor for the failed page and the error (e.g. a
// *client.RateLimitError).
func Retrieve(ctx context.Context, c *client.BBClient, r Request, budget Budget, cursor string) (Result, error) {
	r.Body = ApplyBodyEnvelope(r.Body, r.BodyEnvelope)
	baseURL := buildURL(r.URLTemplate, r.PathParams)
	fetchURL := baseURL
	if cursor != "" {
		next, err := decodeCursor(cursor, requestOrigin(c, baseURL))
		if err != nil {
			return Result{}, err
		}
		fetchURL = next
	} else if n := pageLen(budget.MaxItems); n > 0 && r.Method == "GET" {
		r.QueryParams = withDefault(r.QueryParams, "pagelen", strconv.Itoa(n))
	}

	var res Result
	var items []any
	for pages := 0; ; pages++ {
		value, page, err := fetchResult(ctx, c, r, fetchURL, baseURL)
		if err != nil {
			if pages == 0 {
				return Result{}, err
			}
			res.Value, res.Next, res.Truncated = items, EncodeCursor(fetchURL), true
			return res, err
		}
		if page == nil {
			return Result{Value: value}, nil
		}
		items = append(items, page.values...)
		if page.total != nil {
			res.Total = page.total
		}
		if page.nextURL == "" {
			res.Value = items
			return res, nil
		}
		if budget.exhausted(len(items), pages+1) {
			res.Value, res.Next, res.Truncated = items, EncodeCursor(page.nextURL), true
			return res, nil
		}
		fetchURL = page.nextURL
	}
}

// pageLen spreads maxItems over the fewest pages of at most MaxPageLen
// items, so that whole pages add up to maxItems (or maxItems+1 when it is
// odd and above MaxPageLen). 0 means no budget.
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

// EncodeCursor turns a Bitbucket "next" URL into an opaque cursor.
func EncodeCursor(nextURL string) string {
	return base64.RawURLEncoding.EncodeToString([]byte(nextURL))
}

func decodeCursor(cursor string, origin *url.URL) (string, error) {
	raw, err := base64.RawURLEncoding.DecodeString(strings.TrimRight(cursor, "="))
	if err != nil {
		return "", fmt.Errorf("%w: not base64url", ErrInvalidCursor)
	}
	u, err := url.Parse(string(raw))
	if err != nil || (u.Scheme != "https" && u.Scheme != "http") || u.Host == "" {
		return "", fmt.Errorf("%w: not an absolute URL", ErrInvalidCursor)
	}
	if origin == nil || !strings.EqualFold(u.Scheme, origin.Scheme) || !strings.EqualFold(u.Host, origin.Host) {
		return "", fmt.Errorf("%w: points to host %q, not the configured Bitbucket API", ErrInvalidCursor, u.Host)
	}
	return u.String(), nil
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
