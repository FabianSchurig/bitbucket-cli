package workflow_test

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"regexp"
	"strings"
	"testing"

	"github.com/FabianSchurig/bitbucket-cli/internal/handlers"
	"github.com/FabianSchurig/bitbucket-cli/internal/tokenbudget"
	"github.com/FabianSchurig/bitbucket-cli/internal/workflow"
)

const (
	reviewFixtures = "testdata/pr-review-context"
	reviewGolden   = "testdata/pr_review_context.golden"
	diffSpec       = "3ff1574135c6..63a16b82c546"
	bigFile        = "internal/occaecat/culpa_minim.go"
)

var pr2 = workflow.Args{Workspace: "acme", RepoSlug: "sample-repo", PullRequestID: 2}

// reviewFixturesFor returns the pr-review-context fixtures of the paths
// below apiBase, with any query; a path ending in "/" is a prefix.
func reviewFixturesFor(t *testing.T, paths ...string) *tokenbudget.Fixtures {
	t.Helper()
	f, err := tokenbudget.LoadFixtures(reviewFixtures)
	if err != nil {
		t.Fatal(err)
	}
	var keep []tokenbudget.Interaction
	for _, in := range f.Interactions {
		path, _, _ := strings.Cut(strings.TrimPrefix(in.URL, apiBase), "?")
		for _, p := range paths {
			if path == p || strings.HasSuffix(p, "/") && strings.HasPrefix(path, p) {
				keep = append(keep, in)
				break
			}
		}
	}
	f.Interactions = keep
	return f
}

// chunkFixtures are the responses get_pr_diff_chunk reads for bigFile.
func chunkFixtures(t *testing.T) *tokenbudget.Fixtures {
	t.Helper()
	return reviewFixturesFor(t, "/pullrequests/2", "/diffstat/", "/diff/")
}

func TestRun_PRReviewContext(t *testing.T) {
	replay := tokenbudget.NewReplayTransport(reviewFixturesFor(t, "/pullrequests/2", "/pullrequests/2/statuses",
		"/pullrequests/2/tasks", "/pullrequests/2/comments", "/diffstat/"))
	e := newEngine(t, workflow.Embedded(), replay, t.TempDir())

	res, err := e.Run(context.Background(), "pr_review_context", pr2)
	if err != nil {
		t.Fatal(err)
	}
	if tokens := tokenbudget.EstimateTokens([]byte(res.Text)); tokens > 4000 {
		t.Errorf("output costs %d tokens, budget 4000", tokens)
	}
	if res.Next != "" {
		t.Errorf("Next = %q, want the whole overview on one page", res.Next)
	}
	for _, want := range []string{
		"## Pull request (1)\n1. title: aliqua irure officia voluptate minim reprehenderit · state: OPEN",
		"## Files (46)\npath,status,added,removed,old_path\ninternal/non/cillum_id.go,modified,59,13,\n",
		"## Build statuses (2)\nstate,key,name\nSUCCESSFUL,ci-build,Build and test\nFAILED,ci-lint,Lint\n",
		"## Open blockers (",
		"# note: excluded 5 of 51 files: 2 generated (internal/api/client.gen.go, api/v1/service.pb.go), " +
			"3 lockfiles (go.sum, web/package-lock.json, web/yarn.lock)\n",
	} {
		if !strings.Contains(res.Text, want) {
			t.Errorf("output lacks %q:\n%s", want, res.Text)
		}
	}
	for _, hidden := range []string{"\ngo.sum,", "\ninternal/api/client.gen.go,", "diff --git", "@@ "} {
		if strings.Contains(res.Text, hidden) {
			t.Errorf("output contains %q:\n%s", hidden, res.Text)
		}
	}
	if unused := replay.Unused(); len(unused) > 0 {
		t.Errorf("recorded responses not requested: %v", unused)
	}

	if *update {
		if err := os.WriteFile(reviewGolden, []byte(res.Text), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	golden, err := os.ReadFile(reviewGolden)
	if err != nil {
		t.Fatalf("%v (run go test ./internal/workflow -run TestRun_PRReviewContext -update)", err)
	}
	if res.Text != string(golden) {
		t.Errorf("output differs from %s:\n%s", reviewGolden, res.Text)
	}
}

// chunkDefs is get_pr_diff_chunk with a token budget of tokens.
func chunkDefs(tokens int) workflow.Defs {
	defs := workflow.Embedded()
	d := defs["get_pr_diff_chunk"]
	d.Budget.Tokens = tokens
	defs["get_pr_diff_chunk"] = d
	return defs
}

func chunkItems(res workflow.Result) []string {
	var out []string
	for _, item := range res.Data {
		m := item.(map[string]any)
		s := jsonText(m["hunk"])
		if p, ok := m["part"]; ok {
			s += " part " + p.(string)
		}
		out = append(out, s)
	}
	return out
}

func TestRun_GetPRDiffChunk_PagesThroughOneFileHunkByHunk(t *testing.T) {
	f := chunkFixtures(t)
	raw, err := os.ReadFile(reviewFixtures + "/06-diff-culpa-minim.txt")
	if err != nil {
		t.Fatal(err)
	}
	args := pr2
	args.Inputs = map[string]any{"file": bigFile}

	var pages [][]string
	var text []string
	for page := 0; page < 10; page++ {
		// A new engine per page: the cursor is all the state there is.
		e := newEngine(t, chunkDefs(900), tokenbudget.NewReplayTransport(f), t.TempDir())
		res, err := e.Run(context.Background(), "get_pr_diff_chunk", args)
		if err != nil {
			t.Fatal(err)
		}
		if tokens := tokenbudget.EstimateTokens([]byte(res.Text)); tokens > 900 && len(res.Data) > 1 {
			t.Errorf("page %d costs %d tokens, budget 900", page, tokens)
		}
		pages = append(pages, chunkItems(res))
		for _, item := range res.Data {
			m := item.(map[string]any)
			if m["path"] != bigFile || m["status"] != "modified" || m["hunks"] != 3 {
				t.Errorf("item = %v", m)
			}
			text = append(text, m["text"].(string))
		}
		if !strings.Contains(res.Text, "   > +\t") {
			t.Errorf("diff lines are not quoted:\n%s", res.Text)
		}
		if res.Next == "" {
			break
		}
		args.Cursor = res.Next
	}
	got, _ := json.Marshal(pages)
	if string(got) != `[["1"],["2 part 1/2"],["2 part 2/2","3"]]` {
		t.Errorf("pages = %s", got)
	}
	// Every diff line of the file is returned exactly once, unchanged.
	var want []string
	for _, l := range strings.Split(strings.TrimSuffix(string(raw), "\n"), "\n") {
		if !strings.HasPrefix(l, "@@") && !strings.HasPrefix(l, "diff --git") && !strings.HasPrefix(l, "index ") &&
			!strings.HasPrefix(l, "--- ") && !strings.HasPrefix(l, "+++ ") {
			want = append(want, l)
		}
	}
	if strings.Join(text, "\n") != strings.Join(want, "\n") {
		t.Errorf("the chunks do not add up to the diff")
	}
}

func TestRun_GetPRDiffChunk_HunkAndPartRanges(t *testing.T) {
	e := newEngine(t, workflow.Embedded(), tokenbudget.NewReplayTransport(chunkFixtures(t)), t.TempDir())
	args := pr2
	args.Inputs = map[string]any{"file": bigFile, "hunk": "2"}

	res, err := e.Run(context.Background(), "get_pr_diff_chunk", args)
	if err != nil {
		t.Fatal(err)
	}
	if got := strings.Join(chunkItems(res), ", "); got != "2 part 1/2, 2 part 2/2, 3" {
		t.Fatalf("items = %s", got)
	}
	// The hunk "@@ -40,78 +41,104 @@" has 130 lines repeating context,
	// deletion, addition, addition, context; part 1 is the first 100.
	ranges := []string{
		"@@ -40,60 +41,80 @@ func ullamcoSed(r io.Reader) (int, error) {",
		"@@ -100,18 +121,24 @@ func ullamcoSed(r io.Reader) (int, error) {",
	}
	for i, want := range ranges {
		if got := res.Data[i].(map[string]any)["range"]; got != want {
			t.Errorf("part %d range = %v, want %s", i+1, got, want)
		}
	}
	if !strings.Contains(res.Text, "# note: "+bigFile+": 3 hunks, 3 context lines\n") {
		t.Errorf("no file note:\n%s", res.Text)
	}

	args.Inputs["hunk"] = 4
	if _, err := e.Run(context.Background(), "get_pr_diff_chunk", args); err == nil || !strings.Contains(err.Error(), "has 3 hunks, not 4") {
		t.Errorf("hunk out of range: err = %v", err)
	}
	if _, err := e.Run(context.Background(), "get_pr_diff_chunk", workflow.Args{Workspace: "acme", RepoSlug: "sample-repo", PullRequestID: 2,
		Inputs: map[string]any{"hunk": 2}}); err == nil || !strings.Contains(err.Error(), "hunk needs file") {
		t.Errorf("hunk without file: err = %v", err)
	}
	if _, err := e.Run(context.Background(), "get_pr_diff_chunk", workflow.Args{Workspace: "acme", RepoSlug: "sample-repo", PullRequestID: 2,
		Inputs: map[string]any{"hunk": "two"}}); err == nil || !strings.Contains(err.Error(), `input hunk: expected an integer, got "two"`) {
		t.Errorf("hunk not a number: err = %v", err)
	}
	if _, err := e.Run(context.Background(), "get_pr_diff_chunk", workflow.Args{Workspace: "acme", RepoSlug: "sample-repo", PullRequestID: 2,
		Inputs: map[string]any{"line": 2}}); err == nil || !strings.Contains(err.Error(), `unknown input "line" (valid: file, hunk)`) {
		t.Errorf("unknown input: err = %v", err)
	}
}

// walkFixtures is a pull request with four changed files: a lockfile, a
// source file, a file with a generated-code header and another source file.
func walkFixtures(t *testing.T, source string) *tokenbudget.Fixtures {
	t.Helper()
	pr := map[string]any{"id": 2, "source": map[string]any{"commit": map[string]any{"hash": source}},
		"destination": map[string]any{"commit": map[string]any{"hash": "63a16b82c546"}}}
	var stat []any
	for _, p := range []string{"go.sum", "a.go", "zz_generated.go", "b.go"} {
		stat = append(stat, map[string]any{"status": "modified", "lines_added": 1, "lines_removed": 1,
			"new": map[string]any{"path": p}, "old": map[string]any{"path": p}})
	}
	diff := func(path, first string) []byte {
		return []byte("diff --git a/" + path + " b/" + path + "\n--- a/" + path + "\n+++ b/" + path + "\n@@ -1,2 +1,2 @@\n" + first + "\n-old\n+new\n")
	}
	jsonBody := func(v any) []byte {
		b, err := json.Marshal(v)
		if err != nil {
			t.Fatal(err)
		}
		return b
	}
	spec := source + "..63a16b82c546"
	ok := func(url, contentType string, body []byte) tokenbudget.Interaction {
		return tokenbudget.Interaction{Method: "GET", URL: apiBase + url, Status: 200, ContentType: contentType, Body: body}
	}
	return &tokenbudget.Fixtures{Interactions: []tokenbudget.Interaction{
		ok("/pullrequests/2", "application/json", jsonBody(pr)),
		ok("/diffstat/"+spec+"?pagelen=50&topic=true", "application/json", jsonBody(map[string]any{"values": stat})),
		ok("/diff/"+spec+"?context=3&path=a.go&topic=true", "text/plain", diff("a.go", " package a")),
		ok("/diff/"+spec+"?context=3&path=zz_generated.go&topic=true", "text/plain", diff("zz_generated.go", "+// Code generated by deepcopy-gen. DO NOT EDIT.")),
		ok("/diff/"+spec+"?context=3&path=b.go&topic=true", "text/plain", diff("b.go", " package b")),
	}}
}

func TestRun_GetPRDiffChunk_WalksFilesSkippingExcludedAndGenerated(t *testing.T) {
	f := walkFixtures(t, "3ff1574135c6")
	args := pr2
	var files []string
	var notes []string
	for page := 0; page < 5; page++ {
		e := newEngine(t, workflow.Embedded(), tokenbudget.NewReplayTransport(f), t.TempDir())
		res, err := e.Run(context.Background(), "get_pr_diff_chunk", args)
		if err != nil {
			t.Fatal(err)
		}
		for _, item := range res.Data {
			files = append(files, item.(map[string]any)["path"].(string))
		}
		notes = append(notes, regexp.MustCompile(`# note: (file|skipped)[^\n]*`).FindAllString(res.Text, -1)...)
		if res.Next == "" {
			break
		}
		if !strings.Contains(res.Text, "# more follows — pass cursor="+res.Next+" for the next part\n") {
			t.Errorf("no cursor line:\n%s", res.Text)
		}
		args.Cursor = res.Next
	}
	if got := strings.Join(files, ", "); got != "a.go, b.go" {
		t.Errorf("files = %s, want a.go then b.go (go.sum excluded, zz_generated.go skipped)", got)
	}
	want := []string{
		"# note: file 1 of 3: a.go, 1 hunks (pass file=<path> to read one file)",
		`# note: skipped zz_generated.go: generated ("// Code generated by deepcopy-gen. DO NOT EDIT.")`,
		"# note: file 3 of 3: b.go, 1 hunks (pass file=<path> to read one file)",
	}
	if strings.Join(notes, "\n") != strings.Join(want, "\n") {
		t.Errorf("notes:\n%s\nwant:\n%s", strings.Join(notes, "\n"), strings.Join(want, "\n"))
	}
}

func TestRun_GetPRDiffChunk_CursorFailsWhenThePullRequestChanges(t *testing.T) {
	e := newEngine(t, workflow.Embedded(), tokenbudget.NewReplayTransport(walkFixtures(t, "3ff1574135c6")), t.TempDir())
	res, err := e.Run(context.Background(), "get_pr_diff_chunk", pr2)
	if err != nil || res.Next == "" {
		t.Fatalf("err = %v, Next = %q", err, res.Next)
	}
	args := pr2
	args.Cursor = res.Next
	e = newEngine(t, workflow.Embedded(), tokenbudget.NewReplayTransport(walkFixtures(t, "4aa2685246d7")), t.TempDir())
	if _, err := e.Run(context.Background(), "get_pr_diff_chunk", args); !errors.Is(err, handlers.ErrInvalidCursor) ||
		!strings.Contains(err.Error(), "the diff changed (3ff1574135c6..63a16b82c546, now 4aa2685246d7..63a16b82c546)") {
		t.Errorf("err = %v, want ErrInvalidCursor naming both commit ranges", err)
	}

	args.Inputs = map[string]any{"file": "a.go"}
	if _, err := e.Run(context.Background(), "get_pr_diff_chunk", args); !errors.Is(err, handlers.ErrInvalidCursor) ||
		!strings.Contains(err.Error(), "issued for the inputs (none), not file=a.go") {
		t.Errorf("cursor of other inputs: err = %v", err)
	}
}

func TestRun_DiffFilterReadsGitattributes(t *testing.T) {
	yaml := `
workflows:
  files:
    description: Changed files without generated ones.
    target: pr
    steps:
      - { id: pr, op: getAPullRequest }
      - id: diffstat
        op: compareTwoCommitDiffStats
        params: { spec: "${steps.pr.source.commit.hash}..${steps.pr.destination.commit.hash}", topic: true }
      - id: files
        kind: diff_filter
        from: diffstat
        exclude: { lockfiles: [go.sum], vendored: ["vendor/"] }
        gitattributes: "${steps.pr.source.commit.hash}"
    output: { from: [files], fields: [path] }
`
	defs, err := workflow.Parse([]byte(yaml), "user.yaml")
	if err != nil {
		t.Fatal(err)
	}
	for _, tt := range []struct {
		name, attrs string
		status      int
		kept, note  string
	}{
		{"linguist-generated", "# the last matching line wins\nb.go linguist-generated\n*.go linguist-generated=true\na.go -linguist-generated\nb.go !linguist-generated\n", 200,
			"a.go, b.go", "excluded 2 of 4 files: 1 generated (zz_generated.go), 1 lockfiles (go.sum)"},
		{"no .gitattributes", "", 404,
			"a.go, zz_generated.go, b.go", "excluded 1 of 4 files: 1 lockfiles (go.sum)"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			f := walkFixtures(t, "3ff1574135c6")
			f.Interactions = append(f.Interactions[:2:2], tokenbudget.Interaction{
				Method: "GET", URL: apiBase + "/src/3ff1574135c6/.gitattributes", Status: tt.status,
				ContentType: "text/plain", Body: []byte(tt.attrs),
			})
			e := newEngine(t, defs, tokenbudget.NewReplayTransport(f), t.TempDir())
			res, err := e.Run(context.Background(), "files", pr2)
			if err != nil {
				t.Fatal(err)
			}
			var kept []string
			for _, item := range res.Data {
				kept = append(kept, item.(map[string]any)["path"].(string))
			}
			if got := strings.Join(kept, ", "); got != tt.kept {
				t.Errorf("kept = %s, want %s", got, tt.kept)
			}
			if !strings.Contains(res.Text, "# note: "+tt.note+"\n") {
				t.Errorf("output lacks note %q:\n%s", tt.note, res.Text)
			}
		})
	}
}

func TestNew_StepReferencesAndPaging(t *testing.T) {
	twoPagers := `
workflows:
  chunks:
    description: Two paging steps.
    target: pr
    steps:
      - { id: pr, op: getAPullRequest }
      - { id: a, kind: diff_split, from: pr, spec: "${steps.pr.source.commit.hash}..x" }
      - { id: b, kind: diff_split, from: pr, spec: "${steps.pr.source.commit.hash}..x" }
    output: { from: [a], fields: [text] }
`
	if _, err := build(twoPagers, nil); err == nil || !strings.Contains(err.Error(), "step b: only one step may return its items in parts, and a does") {
		t.Errorf("err = %v", err)
	}
	noSpec := strings.Replace(twoPagers, `, spec: "${steps.pr.source.commit.hash}..x" }`, " }", 1)
	if _, err := build(noSpec, nil); err == nil || !strings.Contains(err.Error(), `step a: spec: the commit range "<source>..<destination>" is required`) {
		t.Errorf("err = %v", err)
	}
}
