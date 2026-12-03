package main

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"testing"
)

type capturedRequest struct {
	method, path, query, body string
}

// sendCLI runs bb-cli against a server that records the request and answers
// with an empty JSON object.
func sendCLI(t *testing.T, args ...string) capturedRequest {
	t.Helper()
	var got capturedRequest
	code, _, stderr := runCLIWith(t, "test-token", func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		got = capturedRequest{method: r.Method, path: r.URL.Path, query: r.URL.RawQuery, body: string(b)}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{}`))
	}, args...)
	if code != 0 {
		t.Fatalf("exit code %d, stderr: %s", code, stderr)
	}
	return got
}

func TestRequestFromFlags(t *testing.T) {
	repo := []string{"--workspace", "ws", "--repo-slug", "repo"}
	with := func(args ...string) []string { return append(append([]string{}, args...), repo...) }

	tests := []struct {
		name      string
		args      []string
		wantPath  string
		wantQuery string
		wantBody  string // JSON, compared semantically; "" means no body
	}{
		{
			name:     "unset query flags are omitted",
			args:     with("commits", "compare-two-commits", "--spec", "a..b"),
			wantPath: "/repositories/ws/repo/diff/a..b",
		},
		{
			name:      "query flags set to 0 and false are sent",
			args:      with("commits", "compare-two-commits", "--spec", "a..b", "--context", "0", "--topic=false"),
			wantPath:  "/repositories/ws/repo/diff/a..b",
			wantQuery: "context=0&topic=false",
		},
		{
			name:     "int body field set to 0 is sent",
			args:     with("branch-restrictions", "create-a-branch-restriction-rule", "--kind", "push", "--value", "0"),
			wantPath: "/repositories/ws/repo/branch-restrictions",
			wantBody: `{"kind":"push","value":0}`,
		},
		{
			name:     "bool body field set to false is sent",
			args:     with("repos", "create-a-repository", "--is-private=false", "--mainbranch-name", "main"),
			wantPath: "/repositories/ws/repo",
			wantBody: `{"is_private":false,"mainbranch":{"name":"main"}}`,
		},
		{
			name:     "no body flags send no body",
			args:     with("repos", "create-a-repository"),
			wantPath: "/repositories/ws/repo",
		},
		{
			name:     "raw body replaces body fields",
			args:     with("repos", "create-a-repository", "--is-private=false", "--body", `{"scm":"git"}`),
			wantPath: "/repositories/ws/repo",
			wantBody: `{"scm":"git"}`,
		},
		{
			name: "body- prefixed flag sets the body field, not the parameter",
			args: with("commit-statuses", "update-a-build-status-for-a-commit",
				"--commit", "abc", "--key", "ci", "--body-key", "renamed", "--state", "SUCCESSFUL"),
			wantPath: "/repositories/ws/repo/commit/abc/statuses/build/ci",
			wantBody: `{"key":"renamed","state":"SUCCESSFUL"}`,
		},
		{
			name: "body envelope wraps the body fields",
			args: with("deployments", "update-environment-for-repository",
				"--environment-uuid", "{e1}", "--restrictions-admin-only=false"),
			wantPath: "/repositories/ws/repo/environments/{e1}/changes",
			wantBody: `{"change":{"restrictions":{"admin_only":false}}}`,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := sendCLI(t, tt.args...)
			if got.path != tt.wantPath {
				t.Errorf("path = %q, want %q", got.path, tt.wantPath)
			}
			if got.query != tt.wantQuery {
				t.Errorf("query = %q, want %q", got.query, tt.wantQuery)
			}
			assertJSONBody(t, got.body, tt.wantBody)
		})
	}
}

func assertJSONBody(t *testing.T, got, want string) {
	t.Helper()
	if want == "" {
		if got != "" {
			t.Errorf("body = %s, want none", got)
		}
		return
	}
	var g, w any
	if err := json.Unmarshal([]byte(got), &g); err != nil {
		t.Fatalf("body %q is not JSON: %v", got, err)
	}
	if err := json.Unmarshal([]byte(want), &w); err != nil {
		t.Fatal(err)
	}
	gb, _ := json.Marshal(g)
	wb, _ := json.Marshal(w)
	if string(gb) != string(wb) {
		t.Errorf("body = %s, want %s", gb, wb)
	}
}

func TestListBudgetFromFlags(t *testing.T) {
	const total = 76
	// Pages honour page and pagelen (default 10) like Bitbucket.
	listPage := func(queries *[]url.Values) http.HandlerFunc {
		return func(w http.ResponseWriter, r *http.Request) {
			q := r.URL.Query()
			*queries = append(*queries, q)
			page, pagelen := 1, 10
			if v, err := strconv.Atoi(q.Get("page")); err == nil {
				page = v
			}
			if v, err := strconv.Atoi(q.Get("pagelen")); err == nil {
				pagelen = v
			}
			values := []any{}
			for id := (page-1)*pagelen + 1; id <= total && id <= page*pagelen; id++ {
				values = append(values, map[string]any{"id": id})
			}
			body := map[string]any{"values": values, "size": total}
			if page*pagelen < total {
				body["next"] = fmt.Sprintf("http://%s%s?page=%d&pagelen=%d", r.Host, r.URL.Path, page+1, pagelen)
			}
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(body)
		}
	}
	for _, tt := range []struct {
		name         string
		flags        []string
		wantPagelens []string
		wantItems    int
	}{
		{"default follows every page", nil, []string{"", "10", "10", "10", "10", "10", "10", "10"}, total},
		{"--limit stops at a page boundary", []string{"--limit", "20"}, []string{"20"}, 20},
		{"--all=false fetches the first page", []string{"--all=false"}, []string{""}, 10},
	} {
		t.Run(tt.name, func(t *testing.T) {
			var queries []url.Values
			args := append([]string{"pr", "list-pull-requests", "--workspace", "ws", "--repo-slug", "repo"}, tt.flags...)
			code, stdout, stderr := runCLIWith(t, "test-token", listPage(&queries), args...)
			if code != 0 {
				t.Fatalf("exit code %d, stderr: %s", code, stderr)
			}
			var items []any
			if err := json.Unmarshal([]byte(stdout), &items); err != nil || len(items) != tt.wantItems {
				t.Fatalf("stdout has %d items (%v), want %d", len(items), err, tt.wantItems)
			}
			var pagelens []string
			for _, q := range queries {
				pagelens = append(pagelens, q.Get("pagelen"))
			}
			if fmt.Sprint(pagelens) != fmt.Sprint(tt.wantPagelens) {
				t.Errorf("pagelen per request = %q, want %q", pagelens, tt.wantPagelens)
			}
		})
	}
}
