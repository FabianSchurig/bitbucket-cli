package main

import (
	"bytes"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/FabianSchurig/bitbucket-cli/internal/commands"
	"github.com/FabianSchurig/bitbucket-cli/internal/tokenbudget"
	"github.com/FabianSchurig/bitbucket-cli/internal/workflow"
)

// Absolute, because runWorkflowCLI changes the working directory.
var (
	workflowFixtures, _ = filepath.Abs("../../internal/workflow/testdata/triage-pr-comments")
	reviewFixtures, _   = filepath.Abs("../../internal/workflow/testdata/pr-review-context")
	workflowGolden, _   = filepath.Abs("../../internal/workflow/testdata/triage_pr_comments.golden")
)

// runWorkflowCLI runs bb-cli in a git checkout of acme/sample-repo on
// branch feature/login-fix, answering requests from the workflow fixtures.
func runWorkflowCLI(t *testing.T, args ...string) (code int, stdout, stderr string) {
	t.Helper()
	return runWorkflowCLIWithRepoFile(t, "", args...)
}

// runWorkflowCLIWithRepoFile is runWorkflowCLI with repoFile as the
// checkout's .bb-cli/workflows.yaml.
func runWorkflowCLIWithRepoFile(t *testing.T, repoFile string, args ...string) (code int, stdout, stderr string) {
	t.Helper()
	return runWorkflowCLIOn(t, workflowFixtures, repoFile, args...)
}

// runWorkflowCLIOn is runWorkflowCLIWithRepoFile answering from the
// fixtures in dir.
func runWorkflowCLIOn(t *testing.T, dir, repoFile string, args ...string) (code int, stdout, stderr string) {
	t.Helper()
	fixtures, err := tokenbudget.LoadFixtures(dir)
	if err != nil {
		t.Fatal(err)
	}
	replay := tokenbudget.NewReplayTransport(fixtures)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		req, err := http.NewRequest(r.Method, "https://api.bitbucket.org/2.0"+r.URL.RequestURI(), nil)
		if err != nil {
			t.Error(err)
			return
		}
		resp, err := replay.RoundTrip(req)
		if err != nil {
			t.Error(err)
			return
		}
		w.Header().Set("Content-Type", resp.Header.Get("Content-Type"))
		w.WriteHeader(resp.StatusCode)
		var body bytes.Buffer
		_, _ = body.ReadFrom(resp.Body)
		_, _ = w.Write(body.Bytes())
	}))
	t.Cleanup(srv.Close)
	t.Setenv("BITBUCKET_TOKEN", "test-token")
	t.Setenv("BITBUCKET_USERNAME", "testuser")
	t.Setenv("BITBUCKET_BASE_URL", srv.URL)
	t.Setenv("BITBUCKET_WORKSPACE", "")
	t.Setenv("BITBUCKET_REPO_SLUG", "")
	t.Setenv(workflow.UserFileEnv, "")

	checkout := t.TempDir()
	for _, a := range [][]string{
		{"init", "-q"},
		{"remote", "add", "origin", "https://bitbucket.org/acme/sample-repo.git"},
		{"symbolic-ref", "HEAD", "refs/heads/feature/login-fix"},
	} {
		cmd := exec.Command("git", a...)
		cmd.Dir = checkout
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v\n%s", a, err, out)
		}
	}
	if repoFile != "" {
		if err := os.MkdirAll(filepath.Join(checkout, ".bb-cli"), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(checkout, workflow.RepoFileName), []byte(repoFile), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	t.Chdir(checkout)

	root := newRootCmd()
	var out, errOut bytes.Buffer
	root.SetOut(&out)
	root.SetErr(&errOut)
	root.SetArgs(args)
	err = root.Execute()
	if err != nil {
		errOut.WriteString(err.Error())
	}
	return commands.ExitCode(err), out.String(), errOut.String()
}

func TestWorkflow_RunPrintsEngineResult(t *testing.T) {
	want, err := os.ReadFile(workflowGolden)
	if err != nil {
		t.Fatal(err)
	}
	code, stdout, stderr := runWorkflowCLI(t, "wf", "triage-pr-comments", "--trace")
	if code != 0 {
		t.Fatalf("exit %d: %s", code, stderr)
	}
	if stdout != string(want) {
		t.Errorf("stdout differs from %s:\n%s", workflowGolden, stdout)
	}
	var rows []string
	for _, line := range strings.Split(strings.TrimSpace(stderr), "\n") {
		f := strings.Fields(line)
		rows = append(rows, strings.Join(f[:min(len(f), 4)], " "))
	}
	wantRows := []string{
		"STEP KIND OP REQUESTS",
		"target op listPullRequests 1",
		"tasks op listTasksOnAPullRequest 1",
		"comments op listCommentsOnAPullRequest 1",
		"human comment_filter - 0",
		"blockers rank - 0",
		"output - 0 730",
	}
	if strings.Join(rows, "\n") != strings.Join(wantRows, "\n") {
		t.Errorf("trace:\n%s\nwant rows starting with:\n%s", stderr, strings.Join(wantRows, "\n"))
	}
}

func TestWorkflow_InvalidCursorIsUsageError(t *testing.T) {
	code, _, stderr := runWorkflowCLI(t, "wf", "triage-pr-comments", "--cursor", "bogus")
	if code != commands.ExitUsage || !strings.Contains(stderr, "invalid cursor") {
		t.Errorf("exit %d, stderr %q; want a usage error about the cursor", code, stderr)
	}
}

func TestWorkflow_CursorWorksAcrossInvocations(t *testing.T) {
	narrow := "workflows:\n  triage_pr_comments: { budget: { tokens: 150 } }\n"
	code, first, stderr := runWorkflowCLIWithRepoFile(t, narrow, "wf", "triage-pr-comments")
	if code != 0 {
		t.Fatalf("exit %d: %s", code, stderr)
	}
	m := regexp.MustCompile(`pass cursor=(\S+) for more`).FindStringSubmatch(first)
	if m == nil {
		t.Fatalf("no cursor in:\n%s", first)
	}
	code, second, stderr := runWorkflowCLIWithRepoFile(t, narrow, "wf", "triage-pr-comments", "--cursor", m[1])
	if code != 0 {
		t.Fatalf("second invocation: exit %d: %s", code, stderr)
	}
	if !strings.Contains(first, "1. kind: task") || strings.Contains(second, "1. kind: task") || !strings.Contains(second, "2. kind: comment · id: 101") {
		t.Errorf("pages do not continue each other:\n--- first\n%s--- second\n%s", first, second)
	}
}

func TestWorkflow_Explain(t *testing.T) {
	code, stdout, stderr := runWorkflowCLI(t, "wf", "explain", "triage-pr-comments")
	if code != 0 {
		t.Fatalf("exit %d: %s", code, stderr)
	}
	for _, line := range []string{
		"target:  pr",
		"tier:    read",
		"  1. tasks (op listTasksOnAPullRequest: GET /repositories/{workspace}/{repo_slug}/pullrequests/{pull_request_id}/tasks)",
		`     where state eq "UNRESOLVED"`,
		"  3. human (comment_filter, from comments)",
		"     exclude authors SonarQube*, Jenkins*, *[bot]; keep replies only in kept threads",
		"output:  blockers — fields kind, id, parent, task_of, author, path, line, content; quoted content",
	} {
		if !strings.Contains(stdout, line+"\n") {
			t.Errorf("explain lacks %q:\n%s", line, stdout)
		}
	}
	if code, _, _ := runWorkflowCLI(t, "wf", "explain", "nope"); code != commands.ExitUsage {
		t.Errorf("unknown workflow: exit %d, want %d", code, commands.ExitUsage)
	}
}

func TestWorkflow_DiagnosePipelineFailureWithPipelineFlag(t *testing.T) {
	fixtures, _ := filepath.Abs("../../internal/workflow/testdata/diagnose-pipeline-failure")
	const pipeline = "{00000000-0000-4000-8000-000000000043}"
	var mu sync.Mutex
	var paths []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		paths = append(paths, r.URL.Path)
		mu.Unlock()
		base := "/repositories/acme/sample-repo/pipelines/" + pipeline
		file := map[string]string{base: "pipeline-43.json", base + "/steps": "steps.json"}[r.URL.Path]
		switch {
		case strings.HasSuffix(r.URL.Path, "/log"):
			file = "npm.log"
		case file == "":
			http.NotFound(w, r)
			return
		}
		data, err := os.ReadFile(filepath.Join(fixtures, file))
		if err != nil {
			t.Error(err)
		}
		if strings.HasSuffix(file, ".json") {
			w.Header().Set("Content-Type", "application/json")
		}
		_, _ = w.Write(data)
	}))
	defer srv.Close()
	t.Setenv("BITBUCKET_TOKEN", "test-token")
	t.Setenv("BITBUCKET_BASE_URL", srv.URL)
	t.Setenv(workflow.UserFileEnv, "")
	t.Chdir(t.TempDir())

	root := newRootCmd()
	var out, errOut bytes.Buffer
	root.SetOut(&out)
	root.SetErr(&errOut)
	root.SetArgs([]string{"wf", "diagnose-pipeline-failure", "--workspace", "acme", "--repo-slug", "sample-repo", "--pipeline", pipeline})
	if err := root.Execute(); err != nil {
		t.Fatalf("%v\n%s", err, errOut.String())
	}
	for _, want := range []string{"pipeline: #43 " + pipeline, "failed_step: Build and test", "   > npm ERR! command failed"} {
		if !strings.Contains(out.String(), want) {
			t.Errorf("stdout lacks %q:\n%s", want, out.String())
		}
	}
	mu.Lock()
	defer mu.Unlock()
	if slices.Contains(paths, "/repositories/acme/sample-repo/pipelines") {
		t.Errorf("listed pipelines although --pipeline was given: %v", paths)
	}

	code, stdout, stderr := runWorkflowCLI(t, "wf", "explain", "diagnose-pipeline-failure")
	if code != 0 {
		t.Fatalf("explain: exit %d: %s", code, stderr)
	}
	for _, line := range []string{
		"  --pipeline (string): Pipeline UUID (default: the latest FAILED or ERROR pipeline of the branch)",
		"  4. diagnosis (log_extract getPipelineStepLogForRepository: GET /repositories/{workspace}/{repo_slug}/pipelines/{pipeline_uuid}/steps/{step_uuid}/log, from failed_steps, tests)",
	} {
		if !strings.Contains(stdout, line+"\n") {
			t.Errorf("explain lacks %q:\n%s", line, stdout)
		}
	}
}

func TestWorkflow_Validate(t *testing.T) {
	code, stdout, stderr := runWorkflowCLI(t, "wf", "validate")
	if code != 0 || stdout != "ok: 7 workflows: apply_pr_feedback, diagnose_pipeline_failure, get_pr_diff_chunk, open_pr, pr_review_context, prepare_pr_context, triage_pr_comments\n" {
		t.Errorf("exit %d, stdout %q, stderr %q", code, stdout, stderr)
	}

	bad := filepath.Join(t.TempDir(), "workflows.yaml")
	yaml := "workflows:\n  mine:\n    description: x\n    steps: [{ id: a, op: listComments }]\n    output: { from: [a], fields: [id] }\n"
	if err := os.WriteFile(bad, []byte(yaml), 0o644); err != nil {
		t.Fatal(err)
	}
	code, _, stderr = runWorkflowCLI(t, "wf", "validate", bad)
	if code != commands.ExitError || !strings.Contains(stderr, `workflow mine (`+bad+`): step a: unknown operation id "listComments"`) {
		t.Errorf("exit %d, stderr %q", code, stderr)
	}

	if code, _, _ = runWorkflowCLI(t, "wf", "validate", filepath.Join(t.TempDir(), "missing.yaml")); code != commands.ExitError {
		t.Errorf("validating a missing file: exit %d, want %d", code, commands.ExitError)
	}

	t.Setenv(workflow.UserFileEnv, bad)
	root := newRootCmd()
	var out bytes.Buffer
	root.SetOut(&out)
	root.SetErr(&out)
	root.SetArgs([]string{"wf", "triage-pr-comments"})
	if err := root.Execute(); err == nil || !strings.Contains(err.Error(), "unknown operation id") {
		t.Errorf("running a workflow with an invalid user file: err = %v", err)
	}
}

func TestWorkflow_InputsAreFlags(t *testing.T) {
	code, stdout, stderr := runWorkflowCLIOn(t, reviewFixtures, "", "wf", "get-pr-diff-chunk",
		"--pull-request-id", "2", "--file", "internal/occaecat/culpa_minim.go", "--hunk", "3")
	if code != 0 {
		t.Fatalf("exit %d: %s", code, stderr)
	}
	if !strings.Contains(stdout, "1. path: internal/occaecat/culpa_minim.go · status: modified · hunk: 3 · hunks: 3 · range: @@ -210,6 +237,5 @@") ||
		strings.Contains(stdout, "hunk: 2") {
		t.Errorf("stdout is not hunk 3 only:\n%s", stdout)
	}
	code, _, stderr = runWorkflowCLIOn(t, reviewFixtures, "", "wf", "get-pr-diff-chunk", "--pull-request-id", "2", "--hunk", "3")
	if code == 0 || !strings.Contains(stderr, "hunk needs file") {
		t.Errorf("--hunk without --file: exit %d, stderr %q", code, stderr)
	}
}

func setupTempGitForCLI(t *testing.T, branch string) (bare, work string) {
	t.Helper()
	bare = t.TempDir()
	work = t.TempDir()
	run := func(dir string, args ...string) {
		t.Helper()
		cmd := exec.Command("git", args...)
		cmd.Dir = dir
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, out)
		}
	}
	run(bare, "init", "--bare", "-b", "main", "-q")
	run(work, "init", "-b", "main", "-q")
	run(work, "config", "user.name", "Test")
	run(work, "config", "user.email", "test@example.com")
	run(work, "config", "url."+bare+".insteadOf", "https://bitbucket.org/acme/sample-repo.git")
	run(work, "remote", "add", "origin", "https://bitbucket.org/acme/sample-repo.git")
	if err := os.WriteFile(filepath.Join(work, "README.md"), []byte("init\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	run(work, "add", "README.md")
	run(work, "commit", "-q", "-m", "init")
	run(work, "push", "-q", "-u", "origin", "main")
	run(work, "symbolic-ref", "refs/remotes/origin/HEAD", "refs/remotes/origin/main")
	run(work, "checkout", "-q", "-b", branch)
	if err := os.WriteFile(filepath.Join(work, "app.go"), []byte("package app\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	run(work, "add", "app.go")
	run(work, "commit", "-q", "-m", "feat: add app")
	return bare, work
}

func bareHasBranch(bare, branch string) bool {
	cmd := exec.Command("git", "show-ref", "--verify", "--quiet", "refs/heads/"+branch)
	cmd.Dir = bare
	return cmd.Run() == nil
}

func TestWorkflow_OpenPR_ConfirmationPromptAndYes(t *testing.T) {
	bare, work := setupTempGitForCLI(t, "feature/PROJ-1234-cli")

	posts := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPost && r.URL.Path == "/repositories/acme/sample-repo/pullrequests" {
			posts++
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusCreated)
			_, _ = w.Write([]byte(`{"id":12,"title":"CLI PR","state":"OPEN","source":{"branch":{"name":"feature/PROJ-1234-cli"}},"destination":{"branch":{"name":"main"}},"links":{"html":{"href":"https://bitbucket.org/acme/sample-repo/pull-requests/12"}}}`))
			return
		}
		http.Error(w, "unexpected "+r.Method+" "+r.URL.Path, http.StatusBadRequest)
	}))
	t.Cleanup(srv.Close)
	t.Setenv("BITBUCKET_TOKEN", "test-token")
	t.Setenv("BITBUCKET_USERNAME", "testuser")
	t.Setenv("BITBUCKET_BASE_URL", srv.URL)
	t.Setenv("BITBUCKET_WORKSPACE", "")
	t.Setenv("BITBUCKET_REPO_SLUG", "")
	t.Setenv(workflow.UserFileEnv, "")
	t.Chdir(work)

	execCLI := func(stdin string, args ...string) (int, string, string) {
		root := newRootCmd()
		var out, errOut bytes.Buffer
		root.SetOut(&out)
		root.SetErr(&errOut)
		root.SetIn(strings.NewReader(stdin))
		root.SetArgs(args)
		err := root.Execute()
		if err != nil {
			errOut.WriteString(err.Error())
		}
		return commands.ExitCode(err), out.String(), errOut.String()
	}

	// Missing required --title is a usage error.
	if code, _, _ := execCLI("", "wf", "open-pr"); code != commands.ExitUsage {
		t.Errorf("missing --title: exit %d, want %d", code, commands.ExitUsage)
	}

	// Declining the prompt shows the plan, asks y/N, and performs no side effects.
	code, stdout, stderr := execCLI("n\n", "wf", "open-pr", "--title", "CLI PR", "--description", "Body")
	if code != commands.ExitError {
		t.Fatalf("declined: exit %d, want %d (stderr: %s)", code, commands.ExitError, stderr)
	}
	if !strings.Contains(stderr, "git push -u origin feature/PROJ-1234-cli") ||
		!strings.Contains(stderr, "POST /repositories/acme/sample-repo/pullrequests") ||
		!strings.Contains(stderr, "Proceed? [y/N]: ") {
		t.Errorf("prompt stderr missing plan or question:\n%s", stderr)
	}
	if stdout != "" || posts != 0 || bareHasBranch(bare, "feature/PROJ-1234-cli") {
		t.Fatalf("declined performed side effects: stdout=%q posts=%d pushed=%v", stdout, posts, bareHasBranch(bare, "feature/PROJ-1234-cli"))
	}

	// Answering "y" proceeds with push and PR creation.
	code, stdout, stderr = execCLI("y\n", "wf", "open-pr", "--title", "CLI PR", "--description", "Body")
	if code != 0 {
		t.Fatalf("confirmed y: exit %d, stderr: %s", code, stderr)
	}
	if !strings.Contains(stdout, "pull-requests/12") || posts != 1 || !bareHasBranch(bare, "feature/PROJ-1234-cli") {
		t.Errorf("confirmed y: stdout=%q posts=%d pushed=%v", stdout, posts, bareHasBranch(bare, "feature/PROJ-1234-cli"))
	}

	// --yes skips the prompt and executes directly.
	code, stdout, stderr = execCLI("", "wf", "open-pr", "--title", "CLI PR", "--yes")
	if code != 0 {
		t.Fatalf("--yes: exit %d, stderr: %s", code, stderr)
	}
	if strings.Contains(stderr, "Proceed? [y/N]") || !strings.Contains(stdout, "pull-requests/12") || posts != 2 {
		t.Errorf("--yes: stdout=%q stderr=%q posts=%d", stdout, stderr, posts)
	}
}

func TestWorkflow_PreparePRContext_CLI(t *testing.T) {
	_, work := setupTempGitForCLI(t, "feature/PROJ-1234-fix")
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/repositories/acme/sample-repo":
			_, _ = w.Write([]byte(`{"slug":"sample-repo","mainbranch":{"name":"main"}}`))
		case "/repositories/acme/sample-repo/effective-default-reviewers":
			_, _ = w.Write([]byte(`{"values":[{"reviewer_type":"repository","user":{"display_name":"Dana","uuid":"{00000000-0000-4000-8000-000000000003}"}}]}`))
		default:
			http.Error(w, "unexpected "+r.URL.Path, http.StatusNotFound)
		}
	}))
	t.Cleanup(srv.Close)
	t.Setenv("BITBUCKET_TOKEN", "test-token")
	t.Setenv("BITBUCKET_USERNAME", "testuser")
	t.Setenv("BITBUCKET_BASE_URL", srv.URL)
	t.Setenv("BITBUCKET_WORKSPACE", "")
	t.Setenv("BITBUCKET_REPO_SLUG", "")
	t.Setenv(workflow.UserFileEnv, "")
	t.Chdir(work)

	root := newRootCmd()
	var out, errOut bytes.Buffer
	root.SetOut(&out)
	root.SetErr(&errOut)
	root.SetArgs([]string{"wf", "prepare-pr-context"})
	if err := root.Execute(); err != nil {
		t.Fatalf("execute: %v (stderr: %s)", err, errOut.String())
	}
	got := out.String()
	for _, want := range []string{"jira_key: PROJ-1234", "target_branch: main", "Dana"} {
		if !strings.Contains(got, want) {
			t.Errorf("prepare-pr-context output lacks %q:\n%s", want, got)
		}
	}
}

func TestWorkflow_ApplyPRFeedbackCLI(t *testing.T) {
	code, stdout, stderr := runWorkflowCLIOn(t, reviewFixtures, "", "wf", "explain", "apply-pr-feedback")
	if code != 0 {
		t.Fatalf("explain exit %d: %s", code, stderr)
	}
	for _, want := range []string{
		"target:  pr",
		"tier:    read",
		"4. anchored (map_anchors, from human)",
		"; grouped by path; quoted content",
	} {
		if !strings.Contains(stdout, want) {
			t.Errorf("explain missing %q:\n%s", want, stdout)
		}
	}

	code, stdout, stderr = runWorkflowCLIOn(t, reviewFixtures, "", "wf", "apply-pr-feedback", "--pull-request-id", "2")
	if code != 0 {
		t.Fatalf("apply-pr-feedback exit %d: %s", code, stderr)
	}
	for _, want := range []string{
		"# apply_pr_feedback: acme/sample-repo pull request #2",
		"## docs/occaecat_sint.md\n",
		"# note: handle: acme/sample-repo#2@3ff1574135c6",
	} {
		if !strings.Contains(stdout, want) {
			t.Errorf("apply-pr-feedback output missing %q:\n%s", want, stdout)
		}
	}
}
