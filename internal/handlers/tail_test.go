package handlers_test

import (
	"bytes"
	"context"
	"errors"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/FabianSchurig/bitbucket-cli/internal/client"
	"github.com/FabianSchurig/bitbucket-cli/internal/handlers"
)

func tailClient(t *testing.T, baseURL string) *client.BBClient {
	t.Helper()
	c, err := client.NewClientWithConfig("user", "secret", baseURL, "", "")
	if err != nil {
		t.Fatal(err)
	}
	return c
}

var stepLog = handlers.Request{
	Method:      http.MethodGet,
	URLTemplate: "/repositories/{workspace}/{repo_slug}/pipelines/{pipeline_uuid}/steps/{step_uuid}/log",
	PathParams:  map[string]string{"workspace": "acme", "repo_slug": "repo", "pipeline_uuid": "p1", "step_uuid": "s1"},
}

// TestTail_RangeSurvivesRedirectToStorage: Bitbucket answers a finished
// step log with 307 to a storage host; the Range header must reach it,
// the credentials must not.
func TestTail_RangeSurvivesRedirectToStorage(t *testing.T) {
	log := strings.Repeat("filler line\n", 1000) + "last line\n"
	var storageRange, storageAuth atomic.Value
	var storageHost string
	storage := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		storageRange.Store(r.Header.Get("Range"))
		storageAuth.Store(r.Header.Get("Authorization"))
		w.Header().Set("Content-Type", "text/plain")
		http.ServeContent(w, r, "log", time.Time{}, strings.NewReader(log))
	}))
	defer storage.Close()
	api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if user, _, ok := r.BasicAuth(); !ok || user != "user" {
			t.Errorf("API request without credentials: %q", r.Header.Get("Authorization"))
		}
		if got := r.Header.Get("Range"); got != "bytes=-101" {
			t.Errorf("API Range = %q", got)
		}
		http.Redirect(w, r, storageHost+"/logs/s1", http.StatusTemporaryRedirect)
	}))
	defer api.Close()

	// Distinct host names, as for api.bitbucket.org and its storage, both
	// dialled to the local test servers.
	apiHost := strings.Replace(api.URL, "127.0.0.1", "api.bitbucket.test", 1)
	storageHost = strings.Replace(storage.URL, "127.0.0.1", "storage.test", 1)
	c := tailClient(t, apiHost)
	c.SetTransport(&http.Transport{DialContext: func(ctx context.Context, network, addr string) (net.Conn, error) {
		host, port, _ := net.SplitHostPort(addr)
		if host == "api.bitbucket.test" || host == "storage.test" {
			addr = net.JoinHostPort("127.0.0.1", port)
		}
		return (&net.Dialer{}).DialContext(ctx, network, addr)
	}})

	res, err := handlers.Tail(t.Context(), c, stepLog, 100)
	if err != nil {
		t.Fatal(err)
	}
	if got := storageRange.Load(); got != "bytes=-101" {
		t.Errorf("storage Range = %v, want bytes=-101 (one byte to see whether the first line is cut) to survive the 307", got)
	}
	if got := storageAuth.Load(); got != "" {
		t.Errorf("storage got Authorization %q; credentials must not follow a redirect to another host", got)
	}
	if res.Bytes != 100 || res.Total != len(log) || !res.Partial {
		t.Errorf("Tail = {Bytes: %d, Total: %d, Partial: %v}, want 100 of %d, partial", res.Bytes, res.Total, res.Partial, len(log))
	}
	if !strings.HasPrefix(res.Text, "filler line\n") || !strings.HasSuffix(res.Text, "last line\n") {
		t.Errorf("Text = %q, want whole lines ending with the last one", res.Text)
	}
}

func TestTail_WholeResourceWhenShorterThanRange(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.ServeContent(w, r, "log.txt", time.Time{}, strings.NewReader("only line\n"))
	}))
	defer srv.Close()

	res, err := handlers.Tail(t.Context(), tailClient(t, srv.URL), stepLog, 100)
	if err != nil {
		t.Fatal(err)
	}
	if res.Text != "only line\n" || res.Partial || res.Total != 10 {
		t.Errorf("Tail = %+v, want the whole log", res)
	}
}

func TestTail_DropsOnlyAFirstLineTheRangeCut(t *testing.T) {
	const last = "error: the only failure\n"
	for log, want := range map[string]string{
		"build output\n" + last: last, // the tail starts a line
		"build output" + last:   "",   // the tail starts mid-line
	} {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			http.ServeContent(w, r, "log.txt", time.Time{}, strings.NewReader(log))
		}))
		res, err := handlers.Tail(t.Context(), tailClient(t, srv.URL), stepLog, len(last))
		srv.Close()
		if err != nil {
			t.Fatal(err)
		}
		if res.Text != want || res.Bytes != len(last) || !res.Partial {
			t.Errorf("Tail of %q = %+v, want Text %q", log, res, want)
		}
	}
}

func TestTail_416RefetchesWithoutRange(t *testing.T) {
	var ranges []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		ranges = append(ranges, r.Header.Get("Range"))
		if r.Header.Get("Range") != "" {
			w.WriteHeader(http.StatusRequestedRangeNotSatisfiable)
			return
		}
		w.Header().Set("Content-Type", "text/plain")
		_, _ = w.Write([]byte("short log\n"))
	}))
	defer srv.Close()

	res, err := handlers.Tail(t.Context(), tailClient(t, srv.URL), stepLog, 100)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Join(ranges, ",") != "bytes=-101," {
		t.Errorf("Range headers = %q, want a ranged request then one without Range", ranges)
	}
	if res.Text != "short log\n" || res.Partial {
		t.Errorf("Tail = %+v", res)
	}
}

func TestTail_ServerIgnoringRangeHitsTheByteCeiling(t *testing.T) {
	var requests atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		requests.Add(1)
		w.Header().Set("Content-Type", "text/plain")
		_, _ = w.Write(bytes.Repeat([]byte("x"), 1000))
	}))
	defer srv.Close()

	_, err := handlers.Tail(t.Context(), tailClient(t, srv.URL), stepLog, 100)
	if !errors.Is(err, handlers.ErrResponseTooLarge) {
		t.Fatalf("err = %v, want ErrResponseTooLarge", err)
	}
	if n := requests.Load(); n != 1 {
		t.Errorf("%d requests, want 1: a body over the limit is not retried", n)
	}
}

func TestDispatchRaw_HeadersCarryNoCredentials(t *testing.T) {
	var auths []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		auths = append(auths, r.Header.Get("Authorization"))
		if r.Header.Get("X-Trace") != "1" || r.Header.Get("Cookie") != "" {
			t.Errorf("X-Trace = %q, Cookie = %q", r.Header.Get("X-Trace"), r.Header.Get("Cookie"))
		}
		if r.Header.Get("Authorization") != "" {
			w.WriteHeader(http.StatusForbidden)
			_, _ = w.Write([]byte("This resource does not support authentication using the provided token"))
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"ok":true}`))
	}))
	defer srv.Close()

	_, err := handlers.DispatchRaw(t.Context(), tailClient(t, srv.URL), handlers.Request{
		Method: http.MethodGet, URLTemplate: "/x",
		Headers: map[string]string{"authorization": "Bearer forged", "Cookie": "session=forged", "X-Trace": "1"},
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(auths) != 2 || !strings.HasPrefix(auths[0], "Basic ") || auths[1] != "" {
		t.Errorf("Authorization per request = %q, want the client's credentials, then none on the anonymous retry", auths)
	}
}
