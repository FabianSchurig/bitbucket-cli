package handlers

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"net/http"
	"strconv"
	"strings"

	"github.com/FabianSchurig/bitbucket-cli/internal/client"
)

// TailResult is the end of a text response.
type TailResult struct {
	// Text holds whole lines: a line cut by the range is dropped.
	Text string
	// Bytes is the size of the tail read: n, or the whole resource when
	// it is shorter.
	Bytes int
	// Total is the size of the whole resource from Content-Range; 0 when
	// unknown.
	Total int
	// Partial reports that Text does not start at the beginning of the
	// resource.
	Partial bool
}

// Tail fetches the last n bytes of r's text response with a Range request
// (Bitbucket's step logs redirect to storage, which honours it). It asks
// for one byte more, to tell whether the first line was cut, and limits the
// body to that. A server that answers 416 is asked again without Range,
// within the same limit; a server that ignores Range and sends more fails
// with ErrResponseTooLarge.
func Tail(ctx context.Context, c *client.BBClient, r Request, n int) (TailResult, error) {
	if n <= 0 {
		return TailResult{}, fmt.Errorf("tail size must be positive, got %d", n)
	}
	if c == nil {
		return TailResult{}, client.ErrNoCredentials
	}
	url := buildURL(r.URLTemplate, r.PathParams)
	r.Headers = maps.Clone(r.Headers)
	if r.Headers == nil {
		r.Headers = map[string]string{}
	}
	r.Headers["Range"] = "bytes=-" + strconv.Itoa(n+1)
	r.MaxBytes = n + 1
	resp, err := send(ctx, c, r, url, url)
	var apiErr *client.APIError
	if errors.As(err, &apiErr) && apiErr.StatusCode == http.StatusRequestedRangeNotSatisfiable {
		delete(r.Headers, "Range")
		resp, err = send(ctx, c, r, url, url)
	}
	if err != nil {
		return TailResult{}, err
	}
	body := string(resp.Body())
	res := TailResult{Total: len(body)}
	if resp.StatusCode() == http.StatusPartialContent {
		var start int
		start, res.Total = contentRange(resp.Header().Get("Content-Range"))
		res.Partial = start > 0
	}
	if res.Partial {
		// body[0] is the byte before the tail: the first line is whole
		// only when it is a newline.
		if _, rest, ok := strings.Cut(body, "\n"); ok {
			body = rest
		} else {
			body = ""
		}
		res.Bytes = len(resp.Body()) - 1
	} else {
		res.Bytes = len(body)
	}
	res.Text = body
	return res, nil
}

// contentRange parses "bytes <start>-<end>/<total>"; total is 0 when it is
// "*" or the header is malformed.
func contentRange(h string) (start, total int) {
	spec, ok := strings.CutPrefix(h, "bytes ")
	if !ok {
		return 0, 0
	}
	rng, size, _ := strings.Cut(spec, "/")
	first, _, _ := strings.Cut(rng, "-")
	start, _ = strconv.Atoi(first)
	total, _ = strconv.Atoi(size)
	return start, total
}
