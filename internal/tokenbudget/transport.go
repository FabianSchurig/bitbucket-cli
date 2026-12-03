package tokenbudget

import (
	"bytes"
	"fmt"
	"io"
	"net/http"
	"sort"
	"strconv"
	"sync"
)

// ReplayTransport is an http.RoundTripper that answers requests from
// recorded interactions and never touches the network. Requests are matched
// by method and URL (query parameter order is ignored); a request without a
// recording gets a 501 response naming it, which the client does not retry.
type ReplayTransport struct {
	mu    sync.Mutex
	byKey map[string]Interaction
	used  map[string]bool
}

// NewReplayTransport returns a transport replaying f.
func NewReplayTransport(f *Fixtures) *ReplayTransport {
	t := &ReplayTransport{byKey: map[string]Interaction{}, used: map[string]bool{}}
	for _, in := range f.Interactions {
		t.byKey[RequestKey(in.Method, in.URL)] = in
	}
	return t
}

// RoundTrip implements http.RoundTripper.
func (t *ReplayTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	if req.Body != nil {
		_ = req.Body.Close()
	}
	key := RequestKey(req.Method, req.URL.String())
	t.mu.Lock()
	in, ok := t.byKey[key]
	if ok {
		t.used[key] = true
	}
	t.mu.Unlock()
	if !ok {
		return response(req, http.StatusNotImplemented, "text/plain", "", []byte("tokenbudget: no recorded response for "+key)), nil
	}
	return response(req, in.Status, in.ContentType, in.Location, in.Body), nil
}

// Unused returns the recorded requests that were never replayed, sorted.
func (t *ReplayTransport) Unused() []string {
	t.mu.Lock()
	defer t.mu.Unlock()
	var keys []string
	for key := range t.byKey {
		if !t.used[key] {
			keys = append(keys, key)
		}
	}
	sort.Strings(keys)
	return keys
}

func response(req *http.Request, status int, contentType, location string, body []byte) *http.Response {
	h := http.Header{}
	if contentType != "" {
		h.Set("Content-Type", contentType)
	}
	if location != "" {
		h.Set("Location", location)
	}
	h.Set("Content-Length", strconv.Itoa(len(body)))
	return &http.Response{
		Status:        fmt.Sprintf("%d %s", status, http.StatusText(status)),
		StatusCode:    status,
		Proto:         "HTTP/1.1",
		ProtoMajor:    1,
		ProtoMinor:    1,
		Header:        h,
		Body:          io.NopCloser(bytes.NewReader(body)),
		ContentLength: int64(len(body)),
		Request:       req,
	}
}

// Recorder is an http.RoundTripper that forwards requests to Next and keeps
// every exchange. Only the status, Content-Type, Location and body are kept;
// request headers (credentials) are never recorded.
type Recorder struct {
	Next http.RoundTripper

	mu           sync.Mutex
	interactions []Interaction
}

// RoundTrip implements http.RoundTripper.
func (r *Recorder) RoundTrip(req *http.Request) (*http.Response, error) {
	resp, err := r.Next.RoundTrip(req)
	if err != nil {
		return nil, err
	}
	body, err := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if err != nil {
		return nil, fmt.Errorf("recording %s %s: %w", req.Method, req.URL, err)
	}
	resp.Body = io.NopCloser(bytes.NewReader(body))
	r.mu.Lock()
	r.interactions = append(r.interactions, Interaction{
		Method:      req.Method,
		URL:         req.URL.String(),
		Status:      resp.StatusCode,
		ContentType: resp.Header.Get("Content-Type"),
		Location:    resp.Header.Get("Location"),
		Body:        body,
	})
	r.mu.Unlock()
	return resp, nil
}

// Fixtures returns the recorded exchanges with params attached.
func (r *Recorder) Fixtures(params map[string]string) *Fixtures {
	r.mu.Lock()
	defer r.mu.Unlock()
	return &Fixtures{Params: params, Interactions: append([]Interaction(nil), r.interactions...)}
}
