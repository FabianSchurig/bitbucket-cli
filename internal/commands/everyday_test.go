package commands

import (
	"bytes"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/spf13/cobra"

	"github.com/FabianSchurig/bitbucket-cli/internal/output"
	"github.com/FabianSchurig/bitbucket-cli/internal/workflow"
)

func setupCommandsGitRepo(t *testing.T, prBranch string) (bare, work string) {
	t.Helper()
	bare = t.TempDir()
	work = t.TempDir()
	seeder := t.TempDir()

	run := func(dir string, args ...string) {
		t.Helper()
		cmd := exec.Command("git", args...)
		cmd.Dir = dir
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, out)
		}
	}

	run(bare, "init", "--bare", "-b", "main", "-q")

	run(seeder, "init", "-b", "main", "-q")
	run(seeder, "config", "user.name", "Seeder")
	run(seeder, "config", "user.email", "seeder@example.com")
	run(seeder, "remote", "add", "origin", bare)
	if err := os.WriteFile(filepath.Join(seeder, "README.md"), []byte("main\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	run(seeder, "add", "README.md")
	run(seeder, "commit", "-q", "-m", "init main")
	run(seeder, "push", "-q", "-u", "origin", "main")

	run(seeder, "checkout", "-q", "-b", prBranch)
	if err := os.WriteFile(filepath.Join(seeder, "pr.txt"), []byte("pr content\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	run(seeder, "add", "pr.txt")
	run(seeder, "commit", "-q", "-m", "feat: pr branch")
	run(seeder, "push", "-q", "-u", "origin", prBranch)

	run(work, "init", "-b", "main", "-q")
	run(work, "config", "user.name", "Worker")
	run(work, "config", "user.email", "worker@example.com")
	run(work, "config", "url."+bare+".insteadOf", "https://bitbucket.org/acme/sample-repo.git")
	run(work, "remote", "add", "origin", "https://bitbucket.org/acme/sample-repo.git")
	run(work, "fetch", "-q", "origin", "main")
	run(work, "reset", "--hard", "-q", "origin/main")
	return bare, work
}

func execCommandsRoot(t *testing.T, stdin string, args ...string) (string, string, error) {
	t.Helper()
	output.Format = "table"
	t.Cleanup(func() { output.Format = "table" })

	root := &cobra.Command{Use: "bb-cli", SilenceUsage: true, SilenceErrors: true}
	AddOutputFlag(root)
	root.AddCommand(NewPRCommand(), NewPipelinesCommand(), NewWorkflowCommand())

	var out, errOut bytes.Buffer
	root.SetOut(&out)
	root.SetErr(&errOut)
	if stdin != "" {
		root.SetIn(strings.NewReader(stdin))
	}
	root.SetArgs(args)
	err := root.Execute()
	return out.String(), errOut.String(), err
}

func TestFillPRFromContext(t *testing.T) {
	tests := []struct {
		name     string
		item     map[string]any
		wantTit  string
		wantDesc []string
		wantDst  string
	}{
		{
			name: "single commit with jira key",
			item: map[string]any{
				"branch":        "feature/PROJ-1234-add-login",
				"jira_key":      "PROJ-1234",
				"target_branch": "main",
				"commits": []any{
					map[string]any{"hash": "a1b2c3d", "subject": "feat: add login flow"},
				},
				"diff_summary": "2 files: login.go (+40/-0), login_test.go (+60/-0)",
			},
			wantTit:  "PROJ-1234: feat: add login flow",
			wantDesc: []string{"Issue: PROJ-1234", "## Commits", "- a1b2c3d feat: add login flow", "## Changes", "2 files: login.go"},
			wantDst:  "main",
		},
		{
			name: "commit subject containing semicolon is not split",
			item: map[string]any{
				"branch":        "fix/parsing",
				"jira_key":      "",
				"target_branch": "main",
				"commits": []any{
					map[string]any{"hash": "a1b2c3d", "subject": "fix parsing; preserve whitespace"},
				},
			},
			wantTit:  "fix parsing; preserve whitespace",
			wantDesc: []string{"- a1b2c3d fix parsing; preserve whitespace"},
			wantDst:  "main",
		},
		{
			name: "multiple commits picks earliest feature commit and avoids duplicating jira key",
			item: map[string]any{
				"branch":        "feature/PROJ-99-cache",
				"jira_key":      "PROJ-99",
				"target_branch": "develop",
				"commits": []any{
					map[string]any{"hash": "bbb2222", "subject": "test: cover cache misses"},
					map[string]any{"hash": "aaa1111", "subject": "PROJ-99 add response cache"},
				},
				"diff_summary": "1 files: cache.go (+12/-3)",
			},
			wantTit:  "PROJ-99 add response cache",
			wantDesc: []string{"Issue: PROJ-99", "- bbb2222 test: cover cache misses", "- aaa1111 PROJ-99 add response cache"},
			wantDst:  "develop",
		},
		{
			name: "truncated commit list falls back to newest complete commit",
			item: map[string]any{
				"branch":   "feature/short",
				"jira_key": "",
				"commits": []any{
					map[string]any{"hash": "ccc3333", "subject": "feat: latest complete commit"},
					map[string]any{"hash": "aaa1111", "subject": "older trun…"},
				},
			},
			wantTit: "feat: latest complete commit",
		},
		{
			name: "no commits falls back to humanized branch",
			item: map[string]any{
				"branch":        "fix/PROJ-7-token-expiry",
				"jira_key":      "PROJ-7",
				"target_branch": "main",
				"commits":       []any{},
				"diff_summary":  "no committed file changes vs origin/main",
			},
			wantTit:  "PROJ-7: token expiry",
			wantDesc: []string{"Issue: PROJ-7"},
			wantDst:  "main",
		},
		{
			name: "jira key only with empty branch and no commits",
			item: map[string]any{
				"jira_key": "PROJ-55",
			},
			wantTit:  "PROJ-55",
			wantDesc: []string{"Issue: PROJ-55"},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := fillPRFromContext([]any{tt.item})
			if got.Title != tt.wantTit {
				t.Errorf("Title = %q, want %q", got.Title, tt.wantTit)
			}
			if got.TargetBranch != tt.wantDst {
				t.Errorf("TargetBranch = %q, want %q", got.TargetBranch, tt.wantDst)
			}
			for _, sub := range tt.wantDesc {
				if !strings.Contains(got.Description, sub) {
					t.Errorf("Description lacks %q:\n%s", sub, got.Description)
				}
			}
		})
	}

	if got := fillPRFromContext(nil); got != (prDraft{}) {
		t.Errorf("nil data = %+v, want zero", got)
	}
	if got := fillPRFromContext([]any{"not-a-map"}); got != (prDraft{}) {
		t.Errorf("non-map data = %+v, want zero", got)
	}
}

func TestParseCommitEntriesAndHelpers(t *testing.T) {
	// []any with mixed map shapes and strings
	entries := parseCommitEntries([]any{
		map[string]any{"hash": "", "subject": ""},
		map[string]any{"hash": "abc1234", "subject": ""},
		map[string]any{"hash": "", "subject": "only subject"},
		"def5678 from string line",
		"   ",
	})
	if len(entries) != 3 {
		t.Fatalf("mixed []any len = %d, want 3 (%+v)", len(entries), entries)
	}
	if entries[0].raw != "abc1234" || entries[1].raw != "only subject" || entries[2].subject != "from string line" {
		t.Errorf("unexpected mixed entries: %+v", entries)
	}

	// Multiline string input and single-token line
	strEntries := parseCommitEntries("aaa1111 first commit\nsingleword\n  \n")
	if len(strEntries) != 2 || strEntries[0].subject != "first commit" || strEntries[1].subject != "singleword" {
		t.Errorf("string entries = %+v", strEntries)
	}
	if got := parseCommitEntries("   "); got != nil {
		t.Errorf("blank string = %+v, want nil", got)
	}
	if got := parseCommitEntries(42); got != nil {
		t.Errorf("int input = %+v, want nil", got)
	}

	if got := humanizeBranch("", "PROJ-1"); got != "" {
		t.Errorf("humanizeBranch('') = %q, want empty", got)
	}
	if got := humanizeBranch("my_simple_branch", ""); got != "my simple branch" {
		t.Errorf("humanizeBranch = %q", got)
	}

	// lookupPath / lookupPathScalar edge cases
	m := map[string]any{"num": float64(42), "int": 7, "str": "hi", "nilval": nil}
	if got := lookupPathScalar(m, "str"); got != "hi" {
		t.Errorf("scalar str = %q", got)
	}
	if got := lookupPathScalar(m, "num"); got != "42" {
		t.Errorf("scalar num = %q", got)
	}
	if got := lookupPathScalar(m, "int"); got != "7" {
		t.Errorf("scalar int = %q", got)
	}
	if got := lookupPathScalar(m, "nilval"); got != "" {
		t.Errorf("scalar nilval = %q", got)
	}
	if got := lookupPathScalar("not-a-map", "a.b"); got != "" {
		t.Errorf("scalar non-map = %q", got)
	}

	// formatCreatedPR
	if got := formatCreatedPR(workflow.Result{Text: "fallback"}); got != "fallback" {
		t.Errorf("empty data formatCreatedPR = %q", got)
	}
	if got := formatCreatedPR(workflow.Result{Data: []any{map[string]any{"other": "x"}}, Text: "fallback2"}); got != "fallback2" {
		t.Errorf("missing id+title formatCreatedPR = %q", got)
	}
	full := formatCreatedPR(workflow.Result{Data: []any{map[string]any{
		"id":          float64(77),
		"title":       "Add feature",
		"source":      map[string]any{"branch": map[string]any{"name": "feat/x"}},
		"destination": map[string]any{"branch": map[string]any{"name": "main"}},
		"links":       map[string]any{"html": map[string]any{"href": "https://bitbucket.org/acme/repo/pull-requests/77"}},
	}}})
	if !strings.Contains(full, "Created pull request #77: Add feature (feat/x -> main)") ||
		!strings.Contains(full, "https://bitbucket.org/acme/repo/pull-requests/77") {
		t.Errorf("full formatCreatedPR = %q", full)
	}

	// writeJSON
	var buf bytes.Buffer
	if err := writeJSON(&buf, map[string]any{"ok": true}); err != nil {
		t.Fatalf("writeJSON: %v", err)
	}
	if !strings.Contains(buf.String(), `"ok": true`) {
		t.Errorf("writeJSON output = %q", buf.String())
	}
}

func TestFormatPipelineLogs(t *testing.T) {
	res := workflow.Result{
		Target: workflow.Target{Workspace: "acme", RepoSlug: "sample-repo", Branch: "main"},
		Data: []any{
			map[string]any{
				"kind": "step", "pipeline": "#43 {p1}", "state": "FAILED",
				"failed_step": "Build and test", "image": "golang:1.26",
				"source": "log", "toolchain": "go", "scanned_bytes": 512, "log_bytes": 1024,
			},
			map[string]any{
				"kind": "error", "failed_step": "Build and test", "toolchain": "go",
				"command": "go test ./...",
				"context": "--- FAIL: TestCheckout (0.00s)\n\n    checkout_test.go:27: total = 11, want 12",
			},
			map[string]any{
				"kind": "step", "pipeline": "#43 {p1}", "state": "FAILED",
				"failed_step": "Lint", "scanned_bytes": 128,
			},
			map[string]any{
				"kind": "log_tail", "context": "line 1\nline 2\n",
			},
			map[string]any{
				"kind": "step", "pipeline": "#43 {p1}", "state": "FAILED",
				"failed_step": "Unit tests", "image": "python:3.12", "source": "test report",
			},
			map[string]any{
				"kind": "test", "failed_step": "Unit tests",
				"test": "tests.test_cart.test_total", "context": "AssertionError: 12 != 12.5",
			},
		},
		Text: "# diagnose_pipeline_failure: acme/sample-repo\n# note: newer pipelines on main did not fail: #44 STOPPED\n",
		Next: "nextcursor",
	}

	human := formatPipelineLogsHuman(res)
	for _, want := range []string{
		"Pipeline #43 {p1}",
		"Step: Build and test [FAILED] (image: golang:1.26, source: log, toolchain: go, scanned 512/1024 B)",
		"Command: go test ./...",
		"  --- FAIL: TestCheckout (0.00s)",
		"Step: Lint [FAILED] (scanned 128 B)",
		"Log tail:",
		"  line 1",
		"Step: Unit tests [FAILED] (image: python:3.12, source: test report)",
		"Failed test: tests.test_cart.test_total",
		"  AssertionError: 12 != 12.5",
		"Note: newer pipelines on main did not fail: #44 STOPPED",
		"pass --cursor nextcursor",
	} {
		if !strings.Contains(human, want) {
			t.Errorf("human output lacks %q:\n%s", want, human)
		}
	}

	raw := formatPipelineLogsRaw(res)
	if !strings.Contains(raw, "TestCheckout") || !strings.Contains(raw, "line 1\nline 2") {
		t.Errorf("raw output = %q", raw)
	}

	// Empty data renders fallback header and message, and empty raw string.
	empty := workflow.Result{Target: workflow.Target{Workspace: "acme", RepoSlug: "sample-repo"}}
	emptyHuman := formatPipelineLogsHuman(empty)
	if !strings.Contains(emptyHuman, "Pipeline diagnosis") || !strings.Contains(emptyHuman, "No failed pipeline steps found.") {
		t.Errorf("empty human = %q", emptyHuman)
	}
	if got := formatPipelineLogsRaw(empty); got != "" {
		t.Errorf("empty raw = %q, want empty", got)
	}

	// writeIndentedBlock with empty text does nothing.
	var sb strings.Builder
	writeIndentedBlock(&sb, "")
	if sb.Len() != 0 {
		t.Errorf("writeIndentedBlock('') wrote %q", sb.String())
	}

	// Test-report-only fallback in --raw mode.
	testOnly := workflow.Result{
		Data: []any{
			map[string]any{"kind": "test", "test": "t1", "context": "AssertionError: boom"},
		},
	}
	if got := formatPipelineLogsRaw(testOnly); got != "AssertionError: boom\n" {
		t.Errorf("test-only raw = %q, want %q", got, "AssertionError: boom\n")
	}
}

func TestPRCheckoutCommand_Unit(t *testing.T) {
	bare, work := setupCommandsGitRepo(t, "feature/pr-99")
	prCommitOut, err := exec.Command("git", "-C", bare, "rev-parse", "refs/heads/feature/pr-99").CombinedOutput()
	if err != nil {
		t.Fatal(err)
	}
	prCommit := strings.TrimSpace(string(prCommitOut))

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/repositories/acme/sample-repo/pullrequests/99":
			_, _ = w.Write([]byte(`{"id":99,"title":"Fix","source":{"branch":{"name":"feature/pr-99"},"commit":{"hash":"` + prCommit[:12] + `"},"repository":{"full_name":"acme/sample-repo"}}}`))
		case "/repositories/acme/sample-repo/pullrequests/100":
			_, _ = w.Write([]byte(`{"id":100,"title":"No branch","source":{}}`))
		default:
			w.WriteHeader(http.StatusNotFound)
			_, _ = w.Write([]byte(`{"type":"error","error":{"message":"Not found"}}`))
		}
	}))
	t.Cleanup(srv.Close)

	t.Setenv("BITBUCKET_TOKEN", "test-token")
	t.Setenv("BITBUCKET_USERNAME", "tester")
	t.Setenv("BITBUCKET_BASE_URL", srv.URL)
	t.Setenv("BITBUCKET_WORKSPACE", "")
	t.Setenv("BITBUCKET_REPO_SLUG", "")

	// Invalid PR ID -> UsageError.
	var ue *UsageError
	_, _, err = execCommandsRoot(t, "", "pr", "checkout", "abc")
	if !errors.As(err, &ue) {
		t.Fatalf("invalid PR ID err = %v, want *UsageError", err)
	}

	// Outside git repo with no workspace/repo flags -> MissingParamError -> UsageError.
	t.Chdir(t.TempDir())
	_, _, err = execCommandsRoot(t, "", "pr", "checkout", "99")
	if !errors.As(err, &ue) {
		t.Fatalf("missing repo context err = %v, want *UsageError", err)
	}

	t.Chdir(work)

	// Missing PR on API -> error.
	_, _, err = execCommandsRoot(t, "", "pr", "checkout", "404")
	if err == nil {
		t.Fatal("expected error for 404 PR")
	}

	// PR with no source branch -> error.
	_, _, err = execCommandsRoot(t, "", "pr", "checkout", "100", "--workspace", "acme", "--repo-slug", "sample-repo")
	if err == nil || !strings.Contains(err.Error(), "has no source branch") {
		t.Fatalf("no-branch PR err = %v", err)
	}

	// Clean checkout with human output.
	stdout, _, err := execCommandsRoot(t, "", "pr", "checkout", "99", "--workspace", "acme", "--repo-slug", "sample-repo")
	if err != nil {
		t.Fatalf("pr checkout 99: %v", err)
	}
	if !strings.Contains(stdout, "Checked out pull request #99 (branch feature/pr-99)") {
		t.Errorf("stdout = %q", stdout)
	}

	// Checkout with --output json.
	if out, cErr := exec.Command("git", "-C", work, "checkout", "-q", "main").CombinedOutput(); cErr != nil {
		t.Fatalf("git checkout main: %v\n%s", cErr, out)
	}
	stdout, _, err = execCommandsRoot(t, "", "pr", "checkout", "99", "--output", "json")
	if err != nil {
		t.Fatalf("pr checkout 99 --output json: %v", err)
	}
	var payload map[string]any
	if err := json.Unmarshal([]byte(stdout), &payload); err != nil {
		t.Fatalf("unmarshal json: %v\n%s", err, stdout)
	}
	if payload["branch"] != "feature/pr-99" || payload["commit"] != prCommit {
		t.Errorf("json payload = %+v", payload)
	}

	// Dirty worktree refuses in-place checkout.
	if out, cErr := exec.Command("git", "-C", work, "checkout", "-q", "main").CombinedOutput(); cErr != nil {
		t.Fatalf("git checkout main: %v\n%s", cErr, out)
	}
	if err := os.WriteFile(filepath.Join(work, "README.md"), []byte("dirty\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	_, _, err = execCommandsRoot(t, "", "pr", "checkout", "99")
	if !errors.Is(err, workflow.ErrDirtyWorktree) {
		t.Fatalf("dirty checkout err = %v, want ErrDirtyWorktree", err)
	}

	// --worktree-dir implies --worktree (human + JSON).
	wtDir1 := filepath.Join(t.TempDir(), "wt-human")
	stdout, _, err = execCommandsRoot(t, "", "pr", "co", "99", "--worktree-dir", wtDir1)
	if err != nil {
		t.Fatalf("pr co --worktree-dir human: %v", err)
	}
	t.Cleanup(func() { _ = exec.Command("git", "-C", work, "worktree", "remove", "--force", wtDir1).Run() })
	if !strings.Contains(stdout, "in worktree "+wtDir1) {
		t.Errorf("worktree human stdout = %q", stdout)
	}

	// Remove wtDir1 so branch isn't checked out in another worktree, then test JSON worktree output.
	if out, cErr := exec.Command("git", "-C", work, "worktree", "remove", "--force", wtDir1).CombinedOutput(); cErr != nil {
		t.Fatalf("worktree remove: %v\n%s", cErr, out)
	}
	wtDir2 := filepath.Join(t.TempDir(), "wt-json")
	stdout, _, err = execCommandsRoot(t, "", "pr", "checkout", "99", "--worktree-dir", wtDir2, "--output", "json")
	if err != nil {
		t.Fatalf("pr checkout --worktree-dir json: %v", err)
	}
	t.Cleanup(func() { _ = exec.Command("git", "-C", work, "worktree", "remove", "--force", wtDir2).Run() })
	payload = nil
	if err := json.Unmarshal([]byte(stdout), &payload); err != nil {
		t.Fatalf("unmarshal worktree json: %v\n%s", err, stdout)
	}
	if payload["worktree_dir"] != wtDir2 {
		t.Errorf("worktree json = %+v, want worktree_dir=%s", payload, wtDir2)
	}
}

func TestPRCreateCommand_Unit(t *testing.T) {
	_, work := setupCommandsGitRepo(t, "feature/other")
	run := func(args ...string) {
		t.Helper()
		cmd := exec.Command("git", args...)
		cmd.Dir = work
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, out)
		}
	}
	run("checkout", "-q", "-b", "feature/PROJ-321-fast-cache")
	if err := os.WriteFile(filepath.Join(work, "cache.go"), []byte("package cache\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	run("add", "cache.go")
	run("commit", "-q", "-m", "feat: add fast cache")
	// Add an uncommitted file to trigger the dirty-tree warning during --fill.
	if err := os.WriteFile(filepath.Join(work, "scratch.txt"), []byte("wip\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	var lastBody map[string]any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/repositories/acme/sample-repo":
			_, _ = w.Write([]byte(`{"slug":"sample-repo","mainbranch":{"name":"main"}}`))
		case r.Method == http.MethodGet && r.URL.Path == "/repositories/acme/sample-repo/effective-default-reviewers":
			_, _ = w.Write([]byte(`{"values":[]}`))
		case r.Method == http.MethodGet && r.URL.Path == "/repositories/acme/sample-repo/pullrequests":
			_, _ = w.Write([]byte(`{"values":[]}`))
		case r.Method == http.MethodPost && r.URL.Path == "/repositories/acme/sample-repo/pullrequests":
			_ = json.NewDecoder(r.Body).Decode(&lastBody)
			w.WriteHeader(http.StatusCreated)
			_, _ = w.Write([]byte(`{"id":55,"title":"` + lookupPathString(lastBody, "title") + `","source":{"branch":{"name":"feature/PROJ-321-fast-cache"}},"destination":{"branch":{"name":"main"}},"links":{"html":{"href":"https://bitbucket.org/acme/sample-repo/pull-requests/55"}}}`))
		default:
			w.WriteHeader(http.StatusNotFound)
			_, _ = w.Write([]byte(`{"type":"error","error":{"message":"Not found"}}`))
		}
	}))
	t.Cleanup(srv.Close)

	t.Setenv("BITBUCKET_TOKEN", "test-token")
	t.Setenv("BITBUCKET_USERNAME", "tester")
	t.Setenv("BITBUCKET_BASE_URL", srv.URL)
	t.Setenv("BB_WORKFLOWS", filepath.Join(t.TempDir(), "nonexistent.yaml"))
	t.Chdir(work)

	// Missing both --title and --fill -> UsageError.
	var ue *UsageError
	_, _, err := execCommandsRoot(t, "", "pr", "create")
	if !errors.As(err, &ue) {
		t.Fatalf("missing title/fill err = %v, want *UsageError", err)
	}

	// --fill with dirty tree warning, --destination, --close-source-branch, --draft, --yes, --trace.
	stdout, stderr, err := execCommandsRoot(t, "", "pr", "create", "--fill", "--destination", "main", "--close-source-branch", "--draft", "--yes", "--trace")
	if err != nil {
		t.Fatalf("pr create --fill --yes: %v\nstderr=%s", err, stderr)
	}
	if !strings.Contains(stderr, "Warning: working tree has uncommitted changes") {
		t.Errorf("expected dirty warning in stderr:\n%s", stderr)
	}
	if !strings.Contains(stdout, "Created pull request #55: PROJ-321: feat: add fast cache") {
		t.Errorf("stdout = %q", stdout)
	}
	if lastBody["close_source_branch"] != true || lastBody["draft"] != true {
		t.Errorf("POST body = %+v", lastBody)
	}

	// --fill with explicit --title / --description overrides and --output json + interactive y.
	stdout, stderr, err = execCommandsRoot(t, "y\n", "pr", "create", "--fill", "--title", "Custom title", "--description", "Custom body", "--output", "json")
	if err != nil {
		t.Fatalf("pr create --output json: %v\nstderr=%s", err, stderr)
	}
	if !strings.Contains(stderr, "Proceed? [y/N]: ") {
		t.Errorf("expected confirmation prompt in stderr:\n%s", stderr)
	}
	var created map[string]any
	if err := json.Unmarshal([]byte(stdout), &created); err != nil {
		t.Fatalf("unmarshal created PR json: %v\n%s", err, stdout)
	}
	if created["title"] != "Custom title" {
		t.Errorf("created json = %+v", created)
	}

	// Interactive decline aborts.
	_, stderr, err = execCommandsRoot(t, "n\n", "pr", "create", "--title", "Declined")
	if err == nil || err.Error() != "aborted" {
		t.Fatalf("declined pr create err = %v, want aborted", err)
	}
	if !strings.Contains(stderr, "Aborted.") {
		t.Errorf("declined stderr = %q", stderr)
	}
}

func TestPipelineLogsCommand_Unit(t *testing.T) {
	fixtures, _ := filepath.Abs("../workflow/testdata/diagnose-pipeline-failure")
	const (
		pipeline43   = "{00000000-0000-4000-8000-000000000043}"
		unitTestStep = "{00000000-0000-4000-8000-000000000103}"
	)
	logBytes, err := os.ReadFile(filepath.Join(fixtures, "go.log"))
	if err != nil {
		t.Fatal(err)
	}

	storage := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/octet-stream")
		http.ServeContent(w, r, "", time.Time{}, bytes.NewReader(logBytes))
	}))
	t.Cleanup(storage.Close)

	emptyPipelines := false
	api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		path, ok := strings.CutPrefix(r.URL.Path, "/repositories/acme/sample-repo/pipelines")
		steps := "/" + pipeline43 + "/steps"
		reports := steps + "/" + unitTestStep + "/test_reports"
		if ok && path == "" && emptyPipelines {
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"values":[{"uuid":"{00000000-0000-4000-8000-000000000044}","build_number":44,"state":{"name":"COMPLETED","result":{"name":"SUCCESSFUL"}},"target":{"ref_name":"main"}}]}`))
			return
		}
		file := ""
		switch {
		case !ok:
		case path == "":
			file = "pipelines.json"
		case path == "/"+pipeline43:
			file = "pipeline-43.json"
		case path == steps:
			file = "steps.json"
		case strings.HasPrefix(path, steps+"/") && strings.HasSuffix(path, "/log"):
			http.Redirect(w, r, storage.URL+"/logs/step.txt", http.StatusTemporaryRedirect)
			return
		case path == reports:
			file = "test-reports.json"
		case path == reports+"/test_cases":
			file = "test-cases.json"
		case path == reports+"/test_cases/{00000000-0000-4000-8000-000000000201}/test_case_reasons":
			file = "test-case-reasons-201.json"
		case path == reports+"/test_cases/{00000000-0000-4000-8000-000000000203}/test_case_reasons":
			file = "test-case-reasons-203.json"
		}
		if file == "" {
			w.WriteHeader(http.StatusNotFound)
			_, _ = w.Write([]byte(`{"type":"error","error":{"message":"Not found"}}`))
			return
		}
		data, rErr := os.ReadFile(filepath.Join(fixtures, file))
		if rErr != nil {
			t.Error(rErr)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write(data)
	}))
	t.Cleanup(api.Close)

	checkout := t.TempDir()
	for _, a := range [][]string{
		{"init", "-b", "main", "-q"},
		{"remote", "add", "origin", "https://bitbucket.org/acme/sample-repo.git"},
	} {
		cmd := exec.Command("git", a...)
		cmd.Dir = checkout
		if out, cErr := cmd.CombinedOutput(); cErr != nil {
			t.Fatalf("git %v: %v\n%s", a, cErr, out)
		}
	}

	t.Setenv("BITBUCKET_TOKEN", "test-token")
	t.Setenv("BITBUCKET_USERNAME", "tester")
	t.Setenv("BITBUCKET_BASE_URL", api.URL)
	t.Setenv("BB_WORKFLOWS", filepath.Join(t.TempDir(), "nonexistent.yaml"))
	t.Chdir(checkout)

	// Missing --failed -> UsageError.
	var ue *UsageError
	_, _, err = execCommandsRoot(t, "", "pipeline", "logs")
	if !errors.As(err, &ue) {
		t.Fatalf("missing --failed err = %v, want *UsageError", err)
	}

	// --raw + --output -> UsageError.
	_, _, err = execCommandsRoot(t, "", "pipeline", "logs", "--failed", "--raw", "--output", "json")
	if !errors.As(err, &ue) {
		t.Fatalf("--raw + --output err = %v, want *UsageError", err)
	}

	// Human output with --pipeline and --trace.
	stdout, stderr, err := execCommandsRoot(t, "", "pipeline", "logs", "--failed", "--pipeline", pipeline43, "--trace")
	if err != nil {
		t.Fatalf("pipeline logs --failed: %v\nstderr=%s", err, stderr)
	}
	if !strings.Contains(stdout, "Pipeline #43") || !strings.Contains(stderr, "STEP") {
		t.Errorf("human stdout=%q\nstderr=%q", stdout, stderr)
	}

	// --raw output.
	stdout, _, err = execCommandsRoot(t, "", "pipeline", "logs", "--failed", "--raw")
	if err != nil {
		t.Fatalf("pipeline logs --failed --raw: %v", err)
	}
	if !strings.Contains(stdout, "FAIL:") {
		t.Errorf("raw stdout = %q", stdout)
	}

	// --output json.
	stdout, _, err = execCommandsRoot(t, "", "pipeline", "logs", "--failed", "--output", "json")
	if err != nil {
		t.Fatalf("pipeline logs --failed --output json: %v", err)
	}
	var items []any
	if err := json.Unmarshal([]byte(stdout), &items); err != nil || len(items) == 0 {
		t.Fatalf("json output err=%v len=%d\n%s", err, len(items), stdout)
	}

	// Tiny budget override via BB_WORKFLOWS to trigger res.Next != "" in both --raw and --output json.
	tinyWF := filepath.Join(t.TempDir(), "tiny.yaml")
	tinyYAML := `
workflows:
  diagnose_pipeline_failure:
    description: Tiny budget override for pagination test
    target: repo
    expose: [cli]
    budget:
      tokens: 80
    inputs:
      pipeline:
        type: string
        description: Pipeline UUID
    steps:
      - id: p
        kind: pipeline_select
        uuid: "${input.pipeline}"
      - id: steps
        kind: pipeline_steps
        from: [p]
      - id: reports
        kind: test_reports
        from: [steps]
      - id: logs
        kind: log_extract
        from: [steps, reports]
    output:
      from: [steps, reports, logs]
      fields: [kind, pipeline, failed_step, state, command, test, context]
`
	if err := os.WriteFile(tinyWF, []byte(tinyYAML), 0o644); err != nil {
		t.Fatal(err)
	}
	t.Setenv("BB_WORKFLOWS", tinyWF)

	_, stderr, err = execCommandsRoot(t, "", "pipeline", "logs", "--failed", "--raw")
	if err != nil {
		t.Fatalf("paginated --raw: %v", err)
	}
	if !strings.Contains(stderr, "# more output available — pass --cursor ") {
		t.Errorf("paginated --raw missing cursor hint in stderr: %q", stderr)
	}

	_, stderr, err = execCommandsRoot(t, "", "pipeline", "logs", "--failed", "--output", "json")
	if err != nil {
		t.Fatalf("paginated --output json: %v", err)
	}
	if !strings.Contains(stderr, "# more output available — pass --cursor ") {
		t.Errorf("paginated --output json missing cursor hint in stderr: %q", stderr)
	}

	// Empty failed pipelines in --raw mode prints workflow notes to stderr.
	t.Setenv("BB_WORKFLOWS", filepath.Join(t.TempDir(), "nonexistent.yaml"))
	emptyPipelines = true
	stdout, stderr, err = execCommandsRoot(t, "", "pipeline", "logs", "--failed", "--raw")
	if err != nil {
		t.Fatalf("empty pipelines --raw: %v", err)
	}
	if stdout != "" {
		t.Errorf("empty --raw stdout = %q, want empty", stdout)
	}
	if !strings.Contains(stderr, "Note:") {
		t.Errorf("empty --raw expected Note in stderr, got %q", stderr)
	}
}
