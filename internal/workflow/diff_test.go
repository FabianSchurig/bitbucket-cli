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
// diffs replaces the diff of a file.
func walkFixtures(t *testing.T, source string, diffs map[string]string) *tokenbudget.Fixtures {
	t.Helper()
	pr := map[string]any{"id": 2, "source": map[string]any{"commit": map[string]any{"hash": source}},
		"destination": map[string]any{"commit": map[string]any{"hash": "63a16b82c546"}}}
	paths := []string{"go.sum", "a.go", "zz_generated.go", "b.go"}
	var stat []any
	for _, p := range paths {
		stat = append(stat, map[string]any{"status": "modified", "lines_added": 1, "lines_removed": 1,
			"new": map[string]any{"path": p}, "old": map[string]any{"path": p}})
	}
	body := map[string]string{
		"a.go":            "@@ -1,2 +1,2 @@\n package a\n-old\n+new\n@@ -20,2 +20,2 @@ func a() {\n-\treturn 1\n+\treturn 2\n }\n",
		"zz_generated.go": "@@ -1,2 +1,2 @@\n+// Code generated by deepcopy-gen. DO NOT EDIT.\n-old\n+new\n",
		"b.go":            "@@ -1,2 +1,2 @@\n package b\n-old\n+new\n",
	}
	for p, d := range diffs {
		body[p] = d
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
	f := &tokenbudget.Fixtures{Interactions: []tokenbudget.Interaction{
		ok("/pullrequests/2", "application/json", jsonBody(pr)),
		ok("/diffstat/"+spec+"?pagelen=50&topic=true", "application/json", jsonBody(map[string]any{"values": stat})),
	}}
	for _, p := range paths[1:] {
		diff := "diff --git a/" + p + " b/" + p + "\nindex 63a16b8..3ff1574 100644\n--- a/" + p + "\n+++ b/" + p + "\n" + body[p]
		f.Interactions = append(f.Interactions, ok("/diff/"+spec+"?context=3&path="+p+"&topic=true", "text/plain", []byte(diff)))
	}
	return f
}

// runChunks runs get_pr_diff_chunk with budget tokens, a fresh engine per
// call, following cursors, and returns every page.
func runChunks(t *testing.T, f *tokenbudget.Fixtures, tokens int, args workflow.Args) []workflow.Result {
	t.Helper()
	var pages []workflow.Result
	for page := 0; page < 10; page++ {
		e := newEngine(t, chunkDefs(tokens), tokenbudget.NewReplayTransport(f), t.TempDir())
		res, err := e.Run(context.Background(), "get_pr_diff_chunk", args)
		if err != nil {
			t.Fatal(err)
		}
		pages = append(pages, res)
		if res.Next == "" {
			return pages
		}
		args.Cursor = res.Next
	}
	t.Fatal("more than 10 pages")
	return nil
}

func TestRun_GetPRDiffChunk_WalksFilesSkippingExcludedAndGenerated(t *testing.T) {
	pages := runChunks(t, walkFixtures(t, "3ff1574135c6", nil), 4000, pr2)
	var items, notes []string
	for i, res := range pages {
		for _, item := range res.Data {
			m := item.(map[string]any)
			items = append(items, m["path"].(string)+" "+jsonText(m["hunk"]))
		}
		notes = append(notes, regexp.MustCompile(`# note: (file|skipped)[^\n]*`).FindAllString(res.Text, -1)...)
		if i < len(pages)-1 && !strings.Contains(res.Text, "# more follows — pass cursor="+res.Next+" for the next part\n") {
			t.Errorf("no cursor line:\n%s", res.Text)
		}
	}
	if got := strings.Join(items, ", "); got != "a.go 1, a.go 2, b.go 1" {
		t.Errorf("items = %s, want a.go then b.go (go.sum excluded, zz_generated.go skipped)", got)
	}
	want := []string{
		"# note: file 1 of 3: a.go, 2 hunks (pass file=<path> to read one file)",
		`# note: skipped zz_generated.go: generated ("// Code generated by deepcopy-gen. DO NOT EDIT.")`,
		"# note: file 3 of 3: b.go, 1 hunks (pass file=<path> to read one file)",
	}
	if strings.Join(notes, "\n") != strings.Join(want, "\n") {
		t.Errorf("notes:\n%s\nwant:\n%s", strings.Join(notes, "\n"), strings.Join(want, "\n"))
	}
}

func TestRun_GetPRDiffChunk_GeneratedHeaderOnlyAtTheTopOfTheNewFile(t *testing.T) {
	for name, diff := range map[string]string{
		"marker far down":   "@@ -200,2 +200,2 @@\n // see @generated docs\n-old\n+new\n",
		"marker removed":    "@@ -1,2 +1,1 @@\n-// Code generated by x. DO NOT EDIT.\n package z\n",
		"marker on line 11": "@@ -1,12 +1,12 @@\n" + strings.Repeat(" x\n", 10) + "+// @generated\n-old\n x\n",
	} {
		t.Run(name, func(t *testing.T) {
			pages := runChunks(t, walkFixtures(t, "3ff1574135c6", map[string]string{"zz_generated.go": diff}), 4000, pr2)
			if len(pages) != 3 || len(pages[1].Data) == 0 || strings.Contains(pages[1].Text, "skipped") {
				t.Errorf("zz_generated.go was skipped:\n%s", pages[1].Text)
			}
		})
	}
}

func TestRun_GetPRDiffChunk_KeepsFileMetadataLongLinesAndWhitespace(t *testing.T) {
	long := strings.Repeat("x", 30000)
	f := walkFixtures(t, "3ff1574135c6", map[string]string{
		"a.go": "old mode 100644\nnew mode 100755\n@@ -1,3 +1,3 @@\n-value \n+value\n+" + long + "\n \n",
	})
	args := pr2
	args.Inputs = map[string]any{"file": "a.go"}
	pages := runChunks(t, f, 4000, args)
	var items []map[string]any
	for _, res := range pages {
		for _, item := range res.Data {
			items = append(items, item.(map[string]any))
		}
		if tokens := tokenbudget.EstimateTokens([]byte(res.Text)); tokens > 4000 {
			t.Errorf("page costs %d tokens, budget 4000", tokens)
		}
	}
	if len(items) != 4 {
		t.Fatalf("items = %v", items)
	}
	if items[0]["hunk"] != 0 || items[0]["range"] != "file header" || items[0]["text"] != "old mode 100644\nnew mode 100755" {
		t.Errorf("metadata item = %v", items[0])
	}
	if items[1]["part"] != "1/3" || items[1]["text"] != "-value \n+value" || items[1]["range"] != "@@ -1,1 +1,1 @@" {
		t.Errorf("part 1 = %v", items[1])
	}
	// The long line is a part of its own, cut, and still one line.
	if text := items[2]["text"].(string); !strings.HasSuffix(text, "…[20001 bytes cut]") || len(text) > 10100 || items[2]["range"] != "@@ -2,0 +2,1 @@" {
		t.Errorf("part 2 is %d bytes, range %v, ends %q", len(text), items[2]["range"], text[max(0, len(text)-40):])
	}
	if items[3]["text"] != " " || items[3]["range"] != "@@ -2,1 +3,1 @@" {
		t.Errorf("part 3 = %v", items[3])
	}
	if !strings.Contains(pages[0].Text, "   > -value \n   > +value\n") {
		t.Errorf("the trailing space of -value is lost:\n%s", pages[0].Text[:min(len(pages[0].Text), 600)])
	}
}

func TestRun_GetPRDiffChunk_CursorWithinAFileFailsWhenThePullRequestChanges(t *testing.T) {
	args := pr2
	args.Inputs = map[string]any{"file": "a.go"}
	e := newEngine(t, chunkDefs(60), tokenbudget.NewReplayTransport(walkFixtures(t, "3ff1574135c6", nil)), t.TempDir())
	res, err := e.Run(context.Background(), "get_pr_diff_chunk", args)
	if err != nil || len(res.Data) != 1 || res.Next == "" {
		t.Fatalf("err = %v, %d items, Next = %q; want hunk 1 and a cursor to hunk 2", err, len(res.Data), res.Next)
	}
	args.Cursor = res.Next
	e = newEngine(t, chunkDefs(60), tokenbudget.NewReplayTransport(walkFixtures(t, "4aa2685246d7", nil)), t.TempDir())
	if _, err := e.Run(context.Background(), "get_pr_diff_chunk", args); !errors.Is(err, handlers.ErrInvalidCursor) ||
		!strings.Contains(err.Error(), "the diff changed") {
		t.Errorf("err = %v, want ErrInvalidCursor", err)
	}
}

func TestRun_GetPRDiffChunk_CursorFailsWhenThePullRequestChanges(t *testing.T) {
	e := newEngine(t, workflow.Embedded(), tokenbudget.NewReplayTransport(walkFixtures(t, "3ff1574135c6", nil)), t.TempDir())
	res, err := e.Run(context.Background(), "get_pr_diff_chunk", pr2)
	if err != nil || res.Next == "" {
		t.Fatalf("err = %v, Next = %q", err, res.Next)
	}
	args := pr2
	args.Cursor = res.Next
	e = newEngine(t, workflow.Embedded(), tokenbudget.NewReplayTransport(walkFixtures(t, "4aa2685246d7", nil)), t.TempDir())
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
			f := walkFixtures(t, "3ff1574135c6", nil)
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

func TestRun_DiffFilterGitattributesUsesGitMatching(t *testing.T) {
	yaml := `
workflows:
  files:
    description: Changed files filtered by .gitattributes.
    target: pr
    steps:
      - { id: pr, op: getAPullRequest }
      - id: diffstat
        op: compareTwoCommitDiffStats
        params: { spec: "${steps.pr.source.commit.hash}..${steps.pr.destination.commit.hash}", topic: true }
      - id: files
        kind: diff_filter
        from: diffstat
        gitattributes: "${steps.pr.source.commit.hash}"
    output: { from: [files], fields: [path] }
`
	defs, err := workflow.Parse([]byte(yaml), "user.yaml")
	if err != nil {
		t.Fatal(err)
	}
	diffstat := `{"values":[` +
		`{"status":"modified","new":{"path":"src/top.go"}},` +
		`{"status":"modified","new":{"path":"src/manual/main.go"}},` +
		`{"status":"modified","new":{"path":"api/v1/gen.go"}}` +
		`]}`
	for _, tt := range []struct {
		name, attrs, kept string
	}{
		{"single star does not cross slash", "src/*.go linguist-generated\n", "src/manual/main.go, api/v1/gen.go"},
		{"double star crosses directories", "src/**/*.go linguist-generated\n", "api/v1/gen.go"},
		{"trailing slash does not match files", "src/manual/ linguist-generated\n", "src/top.go, src/manual/main.go, api/v1/gen.go"},
		{"double star at end matches subtree", "api/** linguist-generated\n", "src/top.go, src/manual/main.go"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			f := walkFixtures(t, "3ff1574135c6", nil)
			f.Interactions[1].Body = []byte(diffstat)
			f.Interactions = append(f.Interactions[:2:2], tokenbudget.Interaction{
				Method: "GET", URL: apiBase + "/src/3ff1574135c6/.gitattributes", Status: 200,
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
				t.Errorf("kept = %q, want %q", got, tt.kept)
			}
		})
	}
}

func TestRun_GetPRDiffChunk_BinaryPatchMetadataIsBounded(t *testing.T) {
	var sb strings.Builder
	sb.WriteString("old mode 100644\nnew mode 100755\nGIT binary patch\nliteral 20000\n")
	for range 250 {
		sb.WriteString("z" + strings.Repeat("A", 64) + "\n")
	}
	f := walkFixtures(t, "3ff1574135c6", map[string]string{"a.go": sb.String()})
	args := pr2
	args.Inputs = map[string]any{"file": "a.go"}
	pages := runChunks(t, f, 4000, args)
	var items []map[string]any
	for _, res := range pages {
		if tokens := tokenbudget.EstimateTokens([]byte(res.Text)); tokens > 4000 {
			t.Errorf("binary metadata page costs %d tokens, budget 4000", tokens)
		}
		for _, item := range res.Data {
			items = append(items, item.(map[string]any))
		}
	}
	if len(items) < 3 {
		t.Fatalf("expected binary patch metadata to split into at least 3 parts, got %d", len(items))
	}
	if items[0]["hunk"] != 0 || items[0]["range"] != "file header" || items[0]["part"] != "1/3" {
		t.Errorf("first binary metadata part = %v", items[0])
	}
	if text := items[0]["text"].(string); !strings.HasPrefix(text, "old mode 100644\nnew mode 100755\nGIT binary patch\n") {
		t.Errorf("mode metadata missing from first part: %q", text[:min(len(text), 80)])
	}
}

func TestRun_CursorEscapesInputDelimiters(t *testing.T) {
	yaml := `
workflows:
  pair:
    description: Two inputs that could collide without escaping.
    target: pr
    budget: { tokens: 40 }
    inputs:
      a: { type: string, description: First input. }
      b: { type: string, description: Second input. }
    steps:
      - id: comments
        op: listCommentsOnAPullRequest
    output: { from: [comments], fields: [id, content.raw] }
`
	defs, err := workflow.Parse([]byte(yaml), "user.yaml")
	if err != nil {
		t.Fatal(err)
	}
	f := reviewFixturesFor(t, "/pullrequests/2/comments")
	e := newEngine(t, defs, tokenbudget.NewReplayTransport(f), t.TempDir())
	args1 := pr2
	args1.Inputs = map[string]any{"a": "x&b=y"}
	res, err := e.Run(context.Background(), "pair", args1)
	if err != nil || res.Next == "" {
		t.Fatalf("first page: err = %v, next = %q", err, res.Next)
	}

	args2 := pr2
	args2.Inputs = map[string]any{"a": "x", "b": "y"}
	args2.Cursor = res.Next
	e = newEngine(t, defs, tokenbudget.NewReplayTransport(f), t.TempDir())
	if _, err := e.Run(context.Background(), "pair", args2); !errors.Is(err, handlers.ErrInvalidCursor) {
		t.Errorf("cursor accepted for colliding inputs: err = %v, want ErrInvalidCursor", err)
	}
}
