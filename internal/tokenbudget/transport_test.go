package tokenbudget_test

import (
	"io"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"

	"github.com/FabianSchurig/bitbucket-cli/internal/tokenbudget"
)

func get(t *testing.T, c *http.Client, url string) (int, string) {
	t.Helper()
	resp, err := c.Get(url)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = resp.Body.Close() }()
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatal(err)
	}
	return resp.StatusCode, string(body)
}

func TestReplayTransport(t *testing.T) {
	replay := tokenbudget.NewReplayTransport(&tokenbudget.Fixtures{Interactions: []tokenbudget.Interaction{
		{Method: "GET", URL: "https://api.example/pr?b=2&a=1", Status: 200, ContentType: "application/json", Body: []byte(`{"id":1}`)},
		{Method: "GET", URL: "https://api.example/pr/diffstat", Status: 302, Location: "https://api.example/diffstat/x%0Dy?from=1"},
		{Method: "GET", URL: "https://api.example/diffstat/x%0Dy?from=1", Status: 200, ContentType: "application/json", Body: []byte(`{"size":0}`)},
		{Method: "GET", URL: "https://api.example/never", Status: 200},
	}})
	c := &http.Client{Transport: replay}

	if status, body := get(t, c, "https://api.example/pr?a=1&b=2"); status != 200 || body != `{"id":1}` {
		t.Errorf("query in another order: %d %q", status, body)
	}
	if status, body := get(t, c, "https://api.example/pr/diffstat"); status != 200 || body != `{"size":0}` {
		t.Errorf("redirect: %d %q", status, body)
	}
	status, body := get(t, c, "https://api.example/missing")
	if status != http.StatusNotImplemented || !strings.Contains(body, "no recorded response for GET https://api.example/missing") {
		t.Errorf("unrecorded request: %d %q", status, body)
	}
	if got, want := replay.Unused(), []string{"GET https://api.example/never"}; !reflect.DeepEqual(got, want) {
		t.Errorf("Unused() = %v, want %v", got, want)
	}
}

func TestRecorder_SaveAndLoad(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/patch":
			http.Redirect(w, r, "/patch/raw", http.StatusFound)
		case "/patch/raw":
			w.Header().Set("Content-Type", "text/plain")
			_, _ = io.WriteString(w, "diff --git a/x b/x\n")
		default:
			w.Header().Set("Content-Type", "application/json")
			_, _ = io.WriteString(w, `{"values":[1]}`)
		}
	}))
	defer srv.Close()

	rec := &tokenbudget.Recorder{Next: http.DefaultTransport}
	c := &http.Client{Transport: rec}
	req, err := http.NewRequest(http.MethodGet, srv.URL+"/repositories/w/r/pullrequests?state=OPEN", nil)
	if err != nil {
		t.Fatal(err)
	}
	req.SetBasicAuth("user", "secret-token")
	resp, err := c.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	_ = resp.Body.Close()
	if status, body := get(t, c, srv.URL+"/patch"); status != 200 || body != "diff --git a/x b/x\n" {
		t.Fatalf("recorded passthrough: %d %q", status, body)
	}

	dir := t.TempDir()
	if err := tokenbudget.SaveFixtures(dir, rec.Fixtures(map[string]string{"workspace": "w"})); err != nil {
		t.Fatal(err)
	}
	loaded, err := tokenbudget.LoadFixtures(dir)
	if err != nil {
		t.Fatal(err)
	}
	if loaded.Params["workspace"] != "w" || len(loaded.Interactions) != 3 {
		t.Fatalf("loaded %+v", loaded)
	}
	list, redirect, patch := loaded.Interactions[0], loaded.Interactions[1], loaded.Interactions[2]
	if list.BodyFile != "01-pullrequests.json" || string(list.Body) != "{\n  \"values\": [\n    1\n  ]\n}\n" {
		t.Errorf("JSON body: %s %q", list.BodyFile, list.Body)
	}
	if redirect.Status != http.StatusFound || redirect.Location != "/patch/raw" {
		t.Errorf("redirect: %+v", redirect)
	}
	if patch.BodyFile != "03-patch-raw.txt" || string(patch.Body) != "diff --git a/x b/x\n" {
		t.Errorf("text body: %s %q", patch.BodyFile, patch.Body)
	}

	replay := tokenbudget.NewReplayTransport(loaded)
	if status, body := get(t, &http.Client{Transport: replay}, srv.URL+"/patch"); status != 200 || body != "diff --git a/x b/x\n" {
		t.Errorf("replay of recording: %d %q", status, body)
	}
}
