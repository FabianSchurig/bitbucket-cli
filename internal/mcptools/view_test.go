package mcptools_test

import (
	"context"
	"encoding/json"
	"math"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/FabianSchurig/bitbucket-cli/internal/catalog"
	"github.com/FabianSchurig/bitbucket-cli/internal/config"
	"github.com/FabianSchurig/bitbucket-cli/internal/mcptools"
	"github.com/FabianSchurig/bitbucket-cli/internal/workflow"
)

const prFixtures = "../view/testdata"

// prSession serves the pull request fixtures and connects a client to the
// default tool surface with the given result options.
func prSession(t *testing.T, results mcptools.ResultOptions) (context.Context, *mcp.ClientSession) {
	t.Helper()
	routes := map[string]string{
		"/2.0/repositories/acme/sample-repo/pullrequests":   "pullrequests.json",
		"/2.0/repositories/acme/sample-repo/pullrequests/1": "pullrequest.json",
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		name, ok := routes[r.URL.Path]
		if !ok {
			http.NotFound(w, r)
			return
		}
		body, err := os.ReadFile(filepath.Join(prFixtures, name))
		if err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		w.Header().Set(headerContentType, contentTypeJSON)
		_, _ = w.Write(body)
	}))
	t.Cleanup(srv.Close)

	server := mcp.NewServer(&mcp.Implementation{Name: "test", Version: testVersion}, nil)
	if _, err := mcptools.Register(server, catalog.Default(), config.DefaultConfig(), mcptools.ModeGrouped, newTestClient(t, srv.URL+"/2.0"), results, nil); err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	ct, st := mcp.NewInMemoryTransports()
	ss, err := server.Connect(ctx, st, nil)
	if err != nil {
		t.Fatalf(serverConnectErrFmt, err)
	}
	cs, err := mcp.NewClient(&mcp.Implementation{Name: testClientName, Version: testVersion}, nil).Connect(ctx, ct, nil)
	if err != nil {
		t.Fatalf(clientConnectErrFmt, err)
	}
	t.Cleanup(func() { _ = cs.Close(); _ = ss.Close() })
	return ctx, cs
}

func callPR(t *testing.T, ctx context.Context, cs *mcp.ClientSession, args map[string]any) (*mcp.CallToolResult, string) {
	t.Helper()
	full := map[string]any{"workspace": "acme", "repo_slug": "sample-repo"}
	for k, v := range args {
		full[k] = v
	}
	res, err := cs.CallTool(ctx, &mcp.CallToolParams{Name: "bitbucket_pr", Arguments: full})
	if err != nil {
		t.Fatalf("CallTool: %v", err)
	}
	var parts []string
	for _, c := range res.Content {
		parts = append(parts, c.(*mcp.TextContent).Text)
	}
	return res, strings.Join(parts, "\n")
}

// estimateTokens matches the token-budget harness: bytes / 3.5, rounded up.
func estimateTokens(s string) int {
	return int(math.Ceil(float64(len(s)) / 3.5))
}

func TestPRView_ConciseWithinTokenBudget(t *testing.T) {
	ctx, cs := prSession(t, mcptools.ResultOptions{})
	tests := []struct {
		name   string
		args   map[string]any
		budget int
		want   []string
	}{
		{
			name:   "get",
			args:   map[string]any{"operation": "getAPullRequest", "pull_request_id": 1},
			budget: 1200,
			want:   []string{"id: 1\n", "author.display_name: User A\n", "description: |\n  ## Aliquip\n", "# truncated: description"},
		},
		{
			name:   "list of 10",
			args:   map[string]any{"operation": "listPullRequests"},
			budget: 1000,
			want:   []string{"id,title,state,author.display_name,", "\n10,fix(client): fix retry handling for rate limits,OPEN,User A,feature/pr-10,main,0,0,2026-12-01T10:15Z,"},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			res, text := callPR(t, ctx, cs, tt.args)
			if res.IsError {
				t.Fatalf("error result: %s", text)
			}
			got := estimateTokens(text)
			t.Logf("%d tokens (budget %d)", got, tt.budget)
			if got > tt.budget {
				t.Errorf("%d tokens, budget %d:\n%s", got, tt.budget, text)
			}
			for _, w := range tt.want {
				if !strings.Contains(text, w) {
					t.Errorf("missing %q in:\n%s", w, text)
				}
			}
			for _, noise := range []string{"avatar", "rendered", "<p>", "api.bitbucket.org"} {
				if strings.Contains(text, noise) {
					t.Errorf("concise view contains %q:\n%s", noise, text)
				}
			}
		})
	}
}

func TestPRView_FieldsReturnExactlyThoseFields(t *testing.T) {
	ctx, cs := prSession(t, mcptools.ResultOptions{Format: "json"})
	for name, fields := range map[string]any{
		"array":  []any{"id", "title", "author.display_name"},
		"string": "id, title,author.display_name",
	} {
		t.Run(name, func(t *testing.T) {
			res, text := callPR(t, ctx, cs, map[string]any{"operation": "getAPullRequest", "pull_request_id": 1, "fields": fields})
			if res.IsError {
				t.Fatalf("error result: %s", text)
			}
			var got map[string]any
			if err := json.Unmarshal([]byte(text), &got); err != nil {
				t.Fatalf(invalidJSONResponseErrFmt, err)
			}
			want := map[string]any{
				"id":     float64(1),
				"title":  "enim(consequat): vel consectetur, irure-adipiscing & consectetur lorem ut Pariatur Cupidatat EST o2",
				"author": map[string]any{"display_name": "User A"},
			}
			if !reflect.DeepEqual(got, want) {
				t.Errorf("got %v, want %v", got, want)
			}
		})
	}
}

func TestPRView_FieldsOnListApplyToEveryItem(t *testing.T) {
	ctx, cs := prSession(t, mcptools.ResultOptions{Format: "json"})
	res, text := callPR(t, ctx, cs, map[string]any{"operation": "listPullRequests", "limit": 2, "fields": []any{"id"}})
	if res.IsError {
		t.Fatalf("error result: %s", text)
	}
	body, footer, _ := strings.Cut(text, "\n# showing")
	if body != `[{"id":10},{"id":9}]`+"\n" || !strings.HasPrefix(footer, " 2 of 10") {
		t.Errorf("got %q", text)
	}
}

func TestPRView_UnknownFieldListsValidKeys(t *testing.T) {
	ctx, cs := prSession(t, mcptools.ResultOptions{})
	tests := map[string]string{
		"titel":       `unknown field "titel" (valid: author, close_source_branch, closed_by, comment_count, created_on, description, destination, draft, id, links, merge_commit, participants, queued, reason, rendered, reviewers, source, state, summary, task_count, title, type, updated_on)`,
		"author.nick": `unknown field "author.nick" (valid under author: account_id, display_name, links, nickname, type, uuid)`,
		"id.value":    `unknown field "id.value": id has no fields`,
	}
	for field, want := range tests {
		t.Run(field, func(t *testing.T) {
			res, text := callPR(t, ctx, cs, map[string]any{"operation": "getAPullRequest", "pull_request_id": 1, "fields": []any{field}})
			if !res.IsError || text != want {
				t.Errorf("got error=%v %q, want %q", res.IsError, text, want)
			}
		})
	}
}

func TestPRView_FullAndDetailed(t *testing.T) {
	ctx, cs := prSession(t, mcptools.ResultOptions{Format: "json"})
	raw, err := os.ReadFile(filepath.Join(prFixtures, "pullrequest.json"))
	if err != nil {
		t.Fatal(err)
	}
	var want, got any
	if err := json.Unmarshal(raw, &want); err != nil {
		t.Fatal(err)
	}
	_, text := callPR(t, ctx, cs, map[string]any{"operation": "getAPullRequest", "pull_request_id": 1, "view": "full"})
	if err := json.Unmarshal([]byte(text), &got); err != nil {
		t.Fatalf(invalidJSONResponseErrFmt, err)
	}
	if !reflect.DeepEqual(got, want) {
		t.Error("view=full does not return the response as received")
	}

	_, text = callPR(t, ctx, cs, map[string]any{"operation": "getAPullRequest", "pull_request_id": 1, "view": "detailed"})
	var detailed map[string]any
	if err := json.Unmarshal([]byte(text), &detailed); err != nil {
		t.Fatalf(invalidJSONResponseErrFmt, err)
	}
	if detailed["description"] != want.(map[string]any)["description"] {
		t.Error("view=detailed truncated the description")
	}
	if reviewers := detailed["reviewers"]; !reflect.DeepEqual(reviewers, []any{map[string]any{"display_name": "User B"}}) {
		t.Errorf("reviewers = %v", reviewers)
	}
}

// TestPRView_PresetFieldsExist guards x-bb-view against typos: every preset
// field of the pull request operations must exist in the fixture.
func TestPRView_PresetFieldsExist(t *testing.T) {
	ctx, cs := prSession(t, mcptools.ResultOptions{})
	checked := 0
	for _, g := range catalog.Default().Groups {
		for _, op := range g.Operations {
			if op.View == nil || op.ID != "getAPullRequest" {
				continue
			}
			for _, fields := range [][]string{op.View.Concise, op.View.Detailed} {
				list := make([]any, len(fields))
				for i, f := range fields {
					list[i] = f
				}
				if res, text := callPR(t, ctx, cs, map[string]any{"operation": op.ID, "pull_request_id": 1, "fields": list}); res.IsError {
					t.Errorf("%s preset: %s", op.ID, text)
				}
				checked++
			}
		}
	}
	if checked != 2 {
		t.Fatalf("checked %d presets, want concise and detailed of getAPullRequest", checked)
	}
}

func TestPRView_InvalidViewIsError(t *testing.T) {
	ctx, cs := prSession(t, mcptools.ResultOptions{})
	res, text := callPR(t, ctx, cs, map[string]any{"operation": "getAPullRequest", "pull_request_id": 1, "view": "brief"})
	if !res.IsError || text != `unknown view "brief" (valid: concise, detailed, full)` {
		t.Errorf("got error=%v %q", res.IsError, text)
	}
}

func TestRegister_RejectsUnknownFormat(t *testing.T) {
	server := mcp.NewServer(&mcp.Implementation{Name: "test", Version: testVersion}, nil)
	_, err := mcptools.Register(server, catalog.Default(), config.DefaultConfig(), mcptools.ModeGrouped, nil, mcptools.ResultOptions{Format: "xml"}, nil)
	if err == nil || !strings.Contains(err.Error(), "unknown output format: xml") {
		t.Errorf("err = %v", err)
	}
}

func TestPRView_LongPatchIsCutWithHint(t *testing.T) {
	line := "+" + strings.Repeat("x", 98) + "\n"
	patch := strings.Repeat(line, 500)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set(headerContentType, "text/plain")
		_, _ = w.Write([]byte(patch))
	}))
	t.Cleanup(srv.Close)

	start := func(policy *config.Config, wf *workflow.Engine) (context.Context, *mcp.ClientSession) {
		server := mcp.NewServer(&mcp.Implementation{Name: "test", Version: testVersion}, nil)
		if _, err := mcptools.Register(server, catalog.Default(), policy, mcptools.ModeGrouped, newTestClient(t, srv.URL+"/2.0"), mcptools.ResultOptions{}, wf); err != nil {
			t.Fatal(err)
		}
		ctx, cs, ss := connectServer(t, server)
		t.Cleanup(func() { _ = cs.Close(); _ = ss.Close() })
		return ctx, cs
	}

	engine, err := workflow.New(workflow.Embedded(), workflow.Deps{Catalog: catalog.Default(), Policy: config.DefaultConfig()})
	if err != nil {
		t.Fatal(err)
	}
	ctx, cs := start(config.DefaultConfig(), engine)

	res, _ := callPR(t, ctx, cs, map[string]any{"operation": "getThePatchForAPullRequest", "pull_request_id": 1})
	if res.IsError || len(res.Content) != 2 {
		t.Fatalf("result = %+v", res)
	}
	body := res.Content[0].(*mcp.TextContent).Text
	if !strings.HasPrefix(patch, body) || len(body) != 320*len(line) {
		t.Errorf("body is %d bytes, want the first 320 lines byte for byte", len(body))
	}
	wantChunk := "# truncated: showing lines 1-320 of 500 (32000 of 50000 bytes) — use get_pr_diff_chunk per file"
	if note := res.Content[1].(*mcp.TextContent).Text; note != wantChunk {
		t.Errorf("note = %q, want %q", note, wantChunk)
	}

	res, _ = callPR(t, ctx, cs, map[string]any{"operation": "listChangesInAPullRequest", "pull_request_id": 1})
	if res.IsError || len(res.Content) != 2 || res.Content[1].(*mcp.TextContent).Text != wantChunk {
		t.Errorf("listChangesInAPullRequest: result = %+v, want note %q", res.Content, wantChunk)
	}

	res, _ = callPR(t, ctx, cs, map[string]any{"operation": "getThePatchForAPullRequest", "pull_request_id": 1, "view": "full"})
	if len(res.Content) != 1 || res.Content[0].(*mcp.TextContent).Text != patch {
		t.Error("view=full does not return the whole patch byte for byte")
	}

	// Non-PR text responses (such as commit patches or pipeline logs) still point at view=full.
	wantFull := "# truncated: showing lines 1-320 of 500 (32000 of 50000 bytes) — pass view=full for the whole text"
	otherRes, err := cs.CallTool(ctx, &mcp.CallToolParams{
		Name: "bitbucket_commits",
		Arguments: map[string]any{
			"operation": "getAPatchForTwoCommits",
			"workspace": "acme",
			"repo_slug": "sample-repo",
			"spec":      "a..b",
		},
	})
	if err != nil {
		t.Fatalf("CallTool: %v", err)
	}
	if otherRes.IsError || len(otherRes.Content) != 2 || otherRes.Content[1].(*mcp.TextContent).Text != wantFull {
		t.Errorf("non-PR text op: result = %+v, want note %q", otherRes.Content, wantFull)
	}

	// When get_pr_diff_chunk is hidden (e.g. excluded or toolsets: [pr]), fall back to view=full.
	for name, yaml := range map[string]string{
		"excluded":    "server: {exclude_tools: [get_pr_diff_chunk]}",
		"pr toolset":  "server: {toolsets: [pr]}",
		"no workflow": "",
	} {
		t.Run(name, func(t *testing.T) {
			wf := engine
			if name == "no workflow" {
				wf = nil
			}
			cctx, ccs := start(parsePolicy(t, yaml), wf)
			r, _ := callPR(t, cctx, ccs, map[string]any{"operation": "getThePatchForAPullRequest", "pull_request_id": 1})
			if r.IsError || len(r.Content) != 2 || r.Content[1].(*mcp.TextContent).Text != wantFull {
				t.Errorf("note = %+v, want %q", r.Content, wantFull)
			}
		})
	}
}
