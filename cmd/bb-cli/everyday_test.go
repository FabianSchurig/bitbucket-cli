package main

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/fatih/color"
	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/FabianSchurig/bitbucket-cli/internal/catalog"
	"github.com/FabianSchurig/bitbucket-cli/internal/client"
	"github.com/FabianSchurig/bitbucket-cli/internal/commands"
	"github.com/FabianSchurig/bitbucket-cli/internal/config"
	"github.com/FabianSchurig/bitbucket-cli/internal/mcptools"
	"github.com/FabianSchurig/bitbucket-cli/internal/output"
	"github.com/FabianSchurig/bitbucket-cli/internal/workflow"
)

func execRootCLI(t *testing.T, stdin string, args ...string) (code int, stdout, stderr string) {
	t.Helper()
	output.Format = "table"
	t.Cleanup(func() { output.Format = "table" })

	root := newRootCmd()
	var out, errOut bytes.Buffer
	root.SetOut(&out)
	root.SetErr(&errOut)
	if stdin != "" {
		root.SetIn(strings.NewReader(stdin))
	}
	root.SetArgs(args)
	err := root.Execute()
	if err != nil {
		errOut.WriteString(err.Error())
	}
	return commands.ExitCode(err), out.String(), errOut.String()
}

func setupTempGitWithPRBranch(t *testing.T, prBranch string) (bare, work string) {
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

func currentBranchOf(t *testing.T, dir string) string {
	t.Helper()
	cmd := exec.Command("git", "symbolic-ref", "--short", "HEAD")
	cmd.Dir = dir
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git symbolic-ref: %v\n%s", err, out)
	}
	return strings.TrimSpace(string(out))
}

func TestPRCheckout_CleanDirtyAndWorktree(t *testing.T) {
	bare, work := setupTempGitWithPRBranch(t, "feature/pr-42-fix")
	prCommitOut, err := exec.Command("git", "-C", bare, "rev-parse", "refs/heads/feature/pr-42-fix").CombinedOutput()
	if err != nil {
		t.Fatal(err)
	}
	prCommit := strings.TrimSpace(string(prCommitOut))

	var mu sync.Mutex
	var requestedPaths []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		requestedPaths = append(requestedPaths, r.Method+" "+r.URL.Path)
		mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/repositories/acme/sample-repo/pullrequests/42":
			_, _ = w.Write([]byte(`{"id":42,"title":"Fix bug","source":{"branch":{"name":"feature/pr-42-fix"},"commit":{"hash":"` + prCommit[:12] + `"},"repository":{"full_name":"acme/sample-repo"}},"destination":{"branch":{"name":"main"},"repository":{"full_name":"acme/sample-repo"}}}`))
		case "/repositories/acme/sample-repo/pullrequests/43":
			_, _ = w.Write([]byte(`{"id":43,"title":"Fork PR","source":{"branch":{"name":"feature/pr-42-fix"},"commit":{"hash":"` + prCommit[:12] + `"},"repository":{"full_name":"forker/sample-repo"}},"destination":{"branch":{"name":"main"},"repository":{"full_name":"acme/sample-repo"}}}`))
		case "/repositories/acme/sample-repo/pullrequests/44":
			_, _ = w.Write([]byte(`{"id":44,"title":"Stale commit PR","source":{"branch":{"name":"feature/pr-42-fix"},"commit":{"hash":"deadbeef1234"},"repository":{"full_name":"acme/sample-repo"}},"destination":{"branch":{"name":"main"},"repository":{"full_name":"acme/sample-repo"}}}`))
		default:
			w.WriteHeader(http.StatusNotFound)
			_, _ = w.Write([]byte(`{"type":"error","error":{"message":"Not found"}}`))
		}
	}))
	t.Cleanup(srv.Close)

	t.Setenv("BITBUCKET_TOKEN", "test-token")
	t.Setenv("BITBUCKET_USERNAME", "testuser")
	t.Setenv("BITBUCKET_BASE_URL", srv.URL)
	t.Setenv("BITBUCKET_WORKSPACE", "")
	t.Setenv("BITBUCKET_REPO_SLUG", "")
	t.Chdir(work)

	// Invalid PR ID is a usage error.
	if code, _, _ := execRootCLI(t, "", "pr", "checkout", "not-a-number"); code != commands.ExitUsage {
		t.Errorf("invalid PR id: exit %d, want %d", code, commands.ExitUsage)
	}

	// Non-existent PR returns ExitNotFound.
	if code, _, _ := execRootCLI(t, "", "pr", "checkout", "999"); code != commands.ExitNotFound {
		t.Errorf("missing PR: exit %d, want %d", code, commands.ExitNotFound)
	}

	// Fork PR with mismatched origin remote is refused.
	if code, _, stderr := execRootCLI(t, "", "pr", "checkout", "43"); code == 0 || !strings.Contains(stderr, "forker/sample-repo") {
		t.Errorf("fork PR: exit %d, stderr %q", code, stderr)
	}

	// Commit hash mismatch is refused.
	if code, _, stderr := execRootCLI(t, "", "pr", "checkout", "44"); code == 0 || !strings.Contains(stderr, "expected commit deadbeef1234") {
		t.Errorf("commit mismatch PR: exit %d, stderr %q", code, stderr)
	}

	// Clean checkout switches to the PR source branch and infers workspace/repo.
	code, stdout, stderr := execRootCLI(t, "", "pr", "checkout", "42")
	if code != 0 {
		t.Fatalf("pr checkout 42: exit %d, stderr: %s", code, stderr)
	}
	if !strings.Contains(stdout, "Checked out pull request #42 (branch feature/pr-42-fix)") {
		t.Errorf("stdout = %q", stdout)
	}
	if got := currentBranchOf(t, work); got != "feature/pr-42-fix" {
		t.Errorf("branch = %q, want feature/pr-42-fix", got)
	}
	if data, err := os.ReadFile(filepath.Join(work, "pr.txt")); err != nil || string(data) != "pr content\n" {
		t.Errorf("pr.txt = %q (%v)", data, err)
	}

	// Switch back to main and make working tree dirty; pr checkout must refuse.
	cmd := exec.Command("git", "checkout", "-q", "main")
	cmd.Dir = work
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("git checkout main: %v\n%s", err, out)
	}
	if err := os.WriteFile(filepath.Join(work, "README.md"), []byte("local edit\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	code, stdout, stderr = execRootCLI(t, "", "pr", "checkout", "42")
	if code == 0 {
		t.Fatalf("dirty pr checkout succeeded unexpectedly: stdout=%q", stdout)
	}
	if !strings.Contains(stderr, "working tree has uncommitted changes") || !strings.Contains(stderr, "--worktree") {
		t.Errorf("dirty error = %q", stderr)
	}
	if got := currentBranchOf(t, work); got != "main" {
		t.Errorf("dirty tree switched branch to %q", got)
	}

	// --worktree succeeds even with a dirty main checkout, using --worktree-dir.
	wtDir := filepath.Join(t.TempDir(), "pr-42-wt")
	code, stdout, stderr = execRootCLI(t, "", "pr", "checkout", "42", "--worktree", "--worktree-dir", wtDir)
	if code != 0 {
		t.Fatalf("pr checkout --worktree: exit %d, stderr: %s", code, stderr)
	}
	t.Cleanup(func() {
		_ = exec.Command("git", "-C", work, "worktree", "remove", "--force", wtDir).Run()
	})
	if !strings.Contains(stdout, "in worktree "+wtDir) {
		t.Errorf("worktree stdout = %q", stdout)
	}
	if got := currentBranchOf(t, wtDir); got != "feature/pr-42-fix" {
		t.Errorf("worktree branch = %q, want feature/pr-42-fix", got)
	}
	if got := currentBranchOf(t, work); got != "main" {
		t.Errorf("main checkout branch changed to %q", got)
	}

	mu.Lock()
	defer mu.Unlock()
	if !slices.Contains(requestedPaths, "GET /repositories/acme/sample-repo/pullrequests/42") {
		t.Errorf("expected GET /repositories/acme/sample-repo/pullrequests/42, got %v", requestedPaths)
	}
}

func TestPipelineLogsFailed_MatchesMCPToolData(t *testing.T) {
	fixtures, _ := filepath.Abs("../../internal/workflow/testdata/diagnose-pipeline-failure")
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

	var mu sync.Mutex
	var apiPaths []string
	api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		apiPaths = append(apiPaths, r.URL.Path)
		mu.Unlock()
		path, ok := strings.CutPrefix(r.URL.Path, "/repositories/acme/sample-repo/pipelines")
		steps := "/" + pipeline43 + "/steps"
		reports := steps + "/" + unitTestStep + "/test_reports"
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
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusNotFound)
			_, _ = w.Write([]byte(`{"type":"error","error":{"message":"Not found"}}`))
			return
		}
		data, err := os.ReadFile(filepath.Join(fixtures, file))
		if err != nil {
			t.Error(err)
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
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v\n%s", a, err, out)
		}
	}

	t.Setenv("BITBUCKET_TOKEN", "test-token")
	t.Setenv("BITBUCKET_USERNAME", "testuser")
	t.Setenv("BITBUCKET_BASE_URL", api.URL)
	t.Setenv("BITBUCKET_WORKSPACE", "")
	t.Setenv("BITBUCKET_REPO_SLUG", "")
	t.Setenv(workflow.UserFileEnv, "")
	t.Chdir(checkout)

	// 1. Call the MCP diagnose_pipeline_failure tool on the exact same fixture.
	c, err := client.NewClientWithConfig("testuser", "test-token", api.URL, "", "")
	if err != nil {
		t.Fatal(err)
	}
	wfEngine, err := workflow.New(workflow.Embedded(), workflow.Deps{
		Catalog: catalog.Default(), Policy: config.DefaultConfig(), Client: c, Dir: checkout,
	})
	if err != nil {
		t.Fatal(err)
	}
	srv := mcp.NewServer(&mcp.Implementation{Name: "test", Version: "0.0.1"}, nil)
	if _, err := mcptools.Register(srv, catalog.Default(), config.DefaultConfig(), mcptools.ModeGrouped, c, mcptools.ResultOptions{}, wfEngine); err != nil {
		t.Fatal(err)
	}
	ct, st := mcp.NewInMemoryTransports()
	if _, err := srv.Connect(t.Context(), st, nil); err != nil {
		t.Fatal(err)
	}
	mc := mcp.NewClient(&mcp.Implementation{Name: "test-client", Version: "0.0.1"}, nil)
	session, err := mc.Connect(t.Context(), ct, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = session.Close() })

	mcpRes, err := session.CallTool(t.Context(), &mcp.CallToolParams{
		Name:      "diagnose_pipeline_failure",
		Arguments: map[string]any{},
	})
	if err != nil || mcpRes.IsError {
		t.Fatalf("MCP diagnose_pipeline_failure: err=%v isError=%v", err, mcpRes.IsError)
	}
	mcpText := mcpRes.Content[0].(*mcp.TextContent).Text

	// Also fetch the structured workflow.Result.Data directly for exact JSON comparison.
	wfRes, err := wfEngine.Run(t.Context(), "diagnose_pipeline_failure", workflow.Args{})
	if err != nil {
		t.Fatal(err)
	}

	// 2. Run `bb-cli pipeline logs --failed` (human output) using the singular `pipeline` alias.
	code, humanOut, stderr := execRootCLI(t, "", "pipeline", "logs", "--failed")
	if code != 0 {
		t.Fatalf("pipeline logs --failed: exit %d, stderr: %s", code, stderr)
	}
	for _, want := range []string{
		"Pipeline #43 " + pipeline43,
		"Step: Build and test [FAILED]",
		"toolchain: go",
		"Command: go test ./...",
		"--- FAIL: TestCheckout (0.00s)",
		"checkout_test.go:27: total = 11, want 12",
		"Step: Unit tests [FAILED]",
		"Failed test: tests.test_cart.test_total_with_tax",
		"AssertionError: assert 12.0 == 12.5",
		"Failed test: tests.test_cart.test_discount_code",
		"KeyError: 'SPRING10'",
		"Note: newer pipelines on main did not fail: #44 STOPPED",
	} {
		if !strings.Contains(humanOut, want) {
			t.Errorf("CLI human output lacks %q:\n%s", want, humanOut)
		}
		// Verify the MCP tool output also contains the underlying data.
		core := strings.TrimPrefix(strings.TrimPrefix(strings.TrimPrefix(strings.TrimPrefix(want, "Pipeline "), "Step: "), "Command: "), "Failed test: ")
		core = strings.TrimPrefix(core, "Note: ")
		core = strings.TrimSuffix(core, " [FAILED]")
		if !strings.Contains(mcpText, core) {
			t.Errorf("MCP output lacks %q:\n%s", core, mcpText)
		}
	}

	// 3. Run `bb-cli pipeline logs --failed --output json` and assert exact parity with workflow Data.
	code, jsonOut, stderr := execRootCLI(t, "", "pipeline", "logs", "--failed", "--output", "json")
	if code != 0 {
		t.Fatalf("pipeline logs --failed --output json: exit %d, stderr: %s", code, stderr)
	}
	wantJSON, _ := json.Marshal(wfRes.Data)
	var gotVal, wantVal any
	if err := json.Unmarshal([]byte(jsonOut), &gotVal); err != nil {
		t.Fatalf("CLI JSON invalid: %v\n%s", err, jsonOut)
	}
	_ = json.Unmarshal(wantJSON, &wantVal)
	gb, _ := json.Marshal(gotVal)
	wb, _ := json.Marshal(wantVal)
	if string(gb) != string(wb) {
		t.Errorf("CLI JSON data != MCP workflow data:\ngot:  %s\nwant: %s", gb, wb)
	}

	// 4. Run `bb-cli pipeline logs --failed --raw`: only the raw extracted log section.
	code, rawOut, stderr := execRootCLI(t, "", "pipeline", "logs", "--failed", "--raw")
	if code != 0 {
		t.Fatalf("pipeline logs --failed --raw: exit %d, stderr: %s", code, stderr)
	}
	if !strings.Contains(rawOut, "--- FAIL: TestCheckout (0.00s)") || !strings.Contains(rawOut, "checkout_test.go:27: total = 11, want 12") {
		t.Errorf("--raw output missing extracted log lines:\n%s", rawOut)
	}
	for _, unwanted := range []string{"# diagnose_pipeline_failure", "   > ", "Pipeline #43", "Step: Build and test"} {
		if strings.Contains(rawOut, unwanted) {
			t.Errorf("--raw output should not contain %q:\n%s", unwanted, rawOut)
		}
	}

	// 5. Explicit --pipeline avoids listing pipelines.
	mu.Lock()
	apiPaths = nil
	mu.Unlock()
	code, _, stderr = execRootCLI(t, "", "pipeline", "logs", "--failed", "--pipeline", pipeline43)
	if code != 0 {
		t.Fatalf("pipeline logs --failed --pipeline: exit %d, stderr: %s", code, stderr)
	}
	mu.Lock()
	listed := slices.Contains(apiPaths, "/repositories/acme/sample-repo/pipelines")
	mu.Unlock()
	if listed {
		t.Errorf("listed pipelines despite --pipeline")
	}

	// 6. Missing --failed and --raw + --output are usage errors.
	if code, _, _ := execRootCLI(t, "", "pipeline", "logs"); code != commands.ExitUsage {
		t.Errorf("without --failed: exit %d, want %d", code, commands.ExitUsage)
	}
	if code, _, _ := execRootCLI(t, "", "pipeline", "logs", "--failed", "--raw", "--output", "json"); code != commands.ExitUsage {
		t.Errorf("--raw with --output: exit %d, want %d", code, commands.ExitUsage)
	}

	// 7. Pagination cursor hint is emitted on stderr in both --raw and --output json modes.
	if err := os.MkdirAll(filepath.Join(checkout, ".bb-cli"), 0o755); err != nil {
		t.Fatal(err)
	}
	narrow := "workflows:\n  diagnose_pipeline_failure: { budget: { tokens: 120 } }\n"
	if err := os.WriteFile(filepath.Join(checkout, workflow.RepoFileName), []byte(narrow), 0o644); err != nil {
		t.Fatal(err)
	}
	code, rawPagedOut, rawPagedErr := execRootCLI(t, "", "pipeline", "logs", "--failed", "--raw")
	if code != 0 || !strings.Contains(rawPagedErr, "pass --cursor ") || strings.Contains(rawPagedOut, "--cursor") {
		t.Errorf("paged --raw: exit=%d stdout=%q stderr=%q", code, rawPagedOut, rawPagedErr)
	}
	code, jsonPagedOut, jsonPagedErr := execRootCLI(t, "", "pipeline", "logs", "--failed", "--output", "json")
	if code != 0 || !strings.Contains(jsonPagedErr, "pass --cursor ") {
		t.Errorf("paged --output json: exit=%d stderr=%q", code, jsonPagedErr)
	}
	var pagedItems []any
	if err := json.Unmarshal([]byte(jsonPagedOut), &pagedItems); err != nil || len(pagedItems) == 0 {
		t.Errorf("paged --output json stdout not valid JSON array: err=%v out=%q", err, jsonPagedOut)
	}
}

func TestPRCreateFill_PlanConfirmAndCreate(t *testing.T) {
	bare, work := setupTempGitForCLI(t, "feature/PROJ-1234-cli")

	var mu sync.Mutex
	var postedBodies []map[string]any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/repositories/acme/sample-repo":
			_, _ = w.Write([]byte(`{"slug":"sample-repo","mainbranch":{"name":"main"}}`))
		case r.Method == http.MethodGet && r.URL.Path == "/repositories/acme/sample-repo/effective-default-reviewers":
			_, _ = w.Write([]byte(`{"values":[{"reviewer_type":"repository","user":{"display_name":"Dana","uuid":"{u1}"}}]}`))
		case r.Method == http.MethodPost && r.URL.Path == "/repositories/acme/sample-repo/pullrequests":
			bodyBytes, _ := io.ReadAll(r.Body)
			var parsed map[string]any
			_ = json.Unmarshal(bodyBytes, &parsed)
			mu.Lock()
			postedBodies = append(postedBodies, parsed)
			mu.Unlock()
			w.WriteHeader(http.StatusCreated)
			title, _ := parsed["title"].(string)
			dst := "main"
			if d, ok := parsed["destination"].(map[string]any); ok {
				if b, ok := d["branch"].(map[string]any); ok {
					if n, ok := b["name"].(string); ok && n != "" {
						dst = n
					}
				}
			}
			resp, _ := json.Marshal(map[string]any{
				"id":          19,
				"title":       title,
				"state":       "OPEN",
				"source":      map[string]any{"branch": map[string]any{"name": "feature/PROJ-1234-cli"}},
				"destination": map[string]any{"branch": map[string]any{"name": dst}},
				"links":       map[string]any{"html": map[string]any{"href": "https://bitbucket.org/acme/sample-repo/pull-requests/19"}},
			})
			_, _ = w.Write(resp)
		default:
			http.Error(w, "unexpected "+r.Method+" "+r.URL.Path, http.StatusNotFound)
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

	// Without --title or --fill is a usage error.
	if code, _, _ := execRootCLI(t, "", "pr", "create"); code != commands.ExitUsage {
		t.Errorf("missing --title/--fill: exit %d, want %d", code, commands.ExitUsage)
	}

	// Declining confirmation shows the plan with pre-filled title/description and makes no changes.
	code, stdout, stderr := execRootCLI(t, "n\n", "pr", "create", "--fill")
	if code != commands.ExitError {
		t.Fatalf("declined --fill: exit %d, want %d (stderr: %s)", code, commands.ExitError, stderr)
	}
	for _, want := range []string{
		"git push -u origin feature/PROJ-1234-cli",
		"POST /repositories/acme/sample-repo/pullrequests",
		"PROJ-1234: feat: add app",
		"Proceed? [y/N]: ",
	} {
		if !strings.Contains(stderr, want) {
			t.Errorf("declined stderr lacks %q:\n%s", want, stderr)
		}
	}
	mu.Lock()
	postsAfterDecline := len(postedBodies)
	mu.Unlock()
	if stdout != "" || postsAfterDecline != 0 || bareHasBranch(bare, "feature/PROJ-1234-cli") {
		t.Fatalf("declined performed side effects: stdout=%q posts=%d pushed=%v", stdout, postsAfterDecline, bareHasBranch(bare, "feature/PROJ-1234-cli"))
	}

	// Confirming with "y" pushes the branch and creates the PR with pre-filled title and description.
	code, stdout, stderr = execRootCLI(t, "y\n", "pr", "create", "--fill")
	if code != 0 {
		t.Fatalf("confirmed --fill: exit %d, stderr: %s", code, stderr)
	}
	if !strings.Contains(stdout, "Created pull request #19: PROJ-1234: feat: add app (feature/PROJ-1234-cli -> main)") ||
		!strings.Contains(stdout, "https://bitbucket.org/acme/sample-repo/pull-requests/19") {
		t.Errorf("confirmed stdout = %q", stdout)
	}
	if !bareHasBranch(bare, "feature/PROJ-1234-cli") {
		t.Errorf("branch was not pushed to bare remote")
	}
	mu.Lock()
	if len(postedBodies) != 1 {
		mu.Unlock()
		t.Fatalf("expected 1 POST, got %d", len(postedBodies))
	}
	firstBody := postedBodies[0]
	mu.Unlock()
	if firstBody["title"] != "PROJ-1234: feat: add app" {
		t.Errorf("posted title = %v", firstBody["title"])
	}
	desc, _ := firstBody["description"].(string)
	if !strings.Contains(desc, "Issue: PROJ-1234") || !strings.Contains(desc, "feat: add app") || !strings.Contains(desc, "app.go") {
		t.Errorf("posted description = %q", desc)
	}

	// --yes skips prompt and explicit flags override --fill.
	code, stdout, stderr = execRootCLI(t, "", "pr", "create", "--fill", "--yes", "--title", "Override title", "--destination", "develop", "--draft")
	if code != 0 {
		t.Fatalf("--yes override: exit %d, stderr: %s", code, stderr)
	}
	if strings.Contains(stderr, "Proceed? [y/N]") {
		t.Errorf("--yes still prompted: %s", stderr)
	}
	if !strings.Contains(stdout, "Override title (feature/PROJ-1234-cli -> develop)") {
		t.Errorf("override stdout = %q", stdout)
	}
	mu.Lock()
	secondBody := postedBodies[1]
	mu.Unlock()
	if secondBody["title"] != "Override title" || secondBody["draft"] != true {
		t.Errorf("override body = %v", secondBody)
	}
}

func TestAliases_InvokeHelpAndShellCompletion(t *testing.T) {
	noColor := color.NoColor
	color.NoColor = true
	t.Cleanup(func() { color.NoColor = noColor })

	// 1. Invoking short aliases builds the exact same requests as canonical commands.
	for _, tc := range []struct {
		name     string
		args     []string
		wantPath string
	}{
		{"pr list", []string{"pr", "list", "--workspace", "ws", "--repo-slug", "repo"}, "/repositories/ws/repo/pullrequests"},
		{"pr view", []string{"pr", "view", "--workspace", "ws", "--repo-slug", "repo", "--pull-request-id", "7"}, "/repositories/ws/repo/pullrequests/7"},
		{"pipeline list", []string{"pipeline", "list", "--workspace", "ws", "--repo-slug", "repo"}, "/repositories/ws/repo/pipelines"},
		{"repo view", []string{"repo", "view", "--workspace", "ws", "--repo-slug", "repo"}, "/repositories/ws/repo"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := sendCLI(t, tc.args...)
			if got.path != tc.wantPath {
				t.Errorf("path = %q, want %q", got.path, tc.wantPath)
			}
		})
	}

	// 2. Aliases appear in --help (both parent group help and subcommand help).
	for _, tc := range []struct {
		args []string
		want []string
	}{
		{[]string{"--help"}, []string{"(alias: pipeline)", "(alias: repo)", "(alias: workflow)"}},
		{[]string{"pr", "--help"}, []string{"(aliases: list, ls)", "(aliases: view, get)", "(alias: merge)", "checkout", "create"}},
		{[]string{"pr", "list-pull-requests", "--help"}, []string{"Aliases: list-pull-requests, list, ls"}},
		{[]string{"pipelines", "--help"}, []string{"Aliases: pipelines, pipeline", "(aliases: list, ls)", "logs"}},
	} {
		code, stdout, stderr := execRootCLI(t, "", tc.args...)
		if code != 0 {
			t.Fatalf("%v: exit %d, stderr: %s", tc.args, code, stderr)
		}
		for _, want := range tc.want {
			if !strings.Contains(stdout, want) {
				t.Errorf("%v help lacks %q:\n%s", tc.args, want, stdout)
			}
		}
	}

	// 3. Aliases appear in Cobra shell completion (__complete).
	for _, tc := range []struct {
		args []string
		want []string
	}{
		{[]string{"__complete", "pr", ""}, []string{"list\t", "ls\t", "view\t", "merge\t", "checkout\t", "create\t", "list-pull-requests\t"}},
		{[]string{"__complete", "pr", "li"}, []string{"list\t", "list-pull-requests\t"}},
		{[]string{"__complete", "pipe"}, []string{"pipeline\t", "pipelines\t"}},
		{[]string{"__complete", "pipeline", "l"}, []string{"logs\t", "list\t", "ls\t"}},
		{[]string{"__complete", "pr", "list", "--"}, []string{"--workspace\t", "--repo-slug\t", "--limit\t"}},
	} {
		code, stdout, stderr := execRootCLI(t, "", tc.args...)
		if code != 0 {
			t.Fatalf("%v: exit %d, stderr: %s", tc.args, code, stderr)
		}
		for _, want := range tc.want {
			if !strings.Contains(stdout, want) {
				t.Errorf("%v completion lacks %q:\n%s", tc.args, want, stdout)
			}
		}
	}
}
