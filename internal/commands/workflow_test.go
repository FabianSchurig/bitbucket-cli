package commands

import (
	"bytes"
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/spf13/cobra"

	"github.com/FabianSchurig/bitbucket-cli/internal/catalog"
	"github.com/FabianSchurig/bitbucket-cli/internal/handlers"
	"github.com/FabianSchurig/bitbucket-cli/internal/workflow"
)

type failingReader struct {
	err error
}

func (r failingReader) Read([]byte) (int, error) {
	return 0, r.err
}

type hookReader struct {
	onRead func()
	data   string
	done   bool
}

func (r *hookReader) Read(p []byte) (int, error) {
	if !r.done {
		r.done = true
		if r.onRead != nil {
			r.onRead()
		}
	}
	if r.data == "" {
		return 0, errors.New("unexpected second read")
	}
	n := copy(p, r.data)
	r.data = r.data[n:]
	return n, nil
}

func TestReadYesNo(t *testing.T) {
	tests := []struct {
		name string
		in   string
		want bool
	}{
		{name: "lowercase y", in: "y\n", want: true},
		{name: "uppercase yes with spaces", in: "  YES  \n", want: true},
		{name: "eof without newline", in: "y", want: true},
		{name: "no", in: "n\n", want: false},
		{name: "empty eof", in: "", want: false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := readYesNo(strings.NewReader(tt.in))
			if err != nil {
				t.Fatalf("readYesNo(%q): %v", tt.in, err)
			}
			if got != tt.want {
				t.Errorf("readYesNo(%q) = %v, want %v", tt.in, got, tt.want)
			}
		})
	}

	if _, err := readYesNo(failingReader{err: errors.New("boom")}); err == nil || !strings.Contains(err.Error(), "reading confirmation") {
		t.Errorf("failingReader err = %v, want wrapped confirmation error", err)
	}
}

func TestRunError(t *testing.T) {
	usageErrs := []error{
		&workflow.AmbiguousTargetError{Branch: "feat/x"},
		workflow.ErrNoTarget,
		workflow.ErrMissingInput,
		workflow.ErrInvalidInput,
		handlers.ErrInvalidCursor,
	}
	for _, err := range usageErrs {
		got := runError(err)
		var ue *UsageError
		if !errors.As(got, &ue) {
			t.Errorf("runError(%T) = %T, want *UsageError", err, got)
		}
	}

	plain := errors.New("network failure")
	if got := runError(plain); !errors.Is(got, plain) {
		t.Errorf("runError(plain) = %v, want plain", got)
	}
	var ue *UsageError
	if errors.As(runError(plain), &ue) {
		t.Errorf("plain error unexpectedly wrapped as UsageError")
	}
}

func TestLoadWorkflowEngine(t *testing.T) {
	t.Run("success with valid env", func(t *testing.T) {
		t.Setenv("BB_WORKFLOWS", filepath.Join(t.TempDir(), "nonexistent.yaml"))
		t.Setenv("BITBUCKET_TOKEN", "test-token")
		t.Setenv("BITBUCKET_USERNAME", "tester")
		t.Setenv("BITBUCKET_BASE_URL", "http://127.0.0.1:1")

		e, err := loadWorkflowEngine()
		if err != nil {
			t.Fatalf("loadWorkflowEngine: %v", err)
		}
		if len(e.List()) == 0 {
			t.Fatal("expected embedded workflows")
		}
	})

	t.Run("invalid workflow file returns load error", func(t *testing.T) {
		badFile := filepath.Join(t.TempDir(), "bad.yaml")
		if err := os.WriteFile(badFile, []byte("workflows: [not-a-map\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		t.Setenv("BB_WORKFLOWS", badFile)
		if _, err := loadWorkflowEngine(); err == nil {
			t.Fatal("expected error for invalid workflow file")
		}
	})

	t.Run("missing auth returns client error", func(t *testing.T) {
		empty := t.TempDir()
		t.Setenv("HOME", empty)
		t.Setenv("XDG_CONFIG_HOME", empty)
		t.Setenv("BB_WORKFLOWS", filepath.Join(empty, "nonexistent.yaml"))
		t.Setenv("BITBUCKET_TOKEN", "")
		t.Setenv("BITBUCKET_USERNAME", "")
		t.Setenv("BITBUCKET_PASSWORD", "")
		t.Setenv("BITBUCKET_OAUTH_TOKEN", "")
		if _, err := loadWorkflowEngine(); err == nil {
			t.Fatal("expected client error when auth is missing")
		}
	})
}

func TestRunWorkflowWithConfirm_PathsAndTrace(t *testing.T) {
	bare, work := setupCommandsGitRepo(t, "feature/wf-confirm")

	yamlDef := `
workflows:
  co_branch:
    description: Check out a branch via git step kind
    target: repo
    expose: [cli]
    inputs:
      source_branch:
        type: string
        required: true
        description: Branch name
    steps:
      - id: co
        kind: git
        action: checkout
        branch: "${input.source_branch}"
    output:
      from: [co]
      fields: [remote, branch, commit]
  git_info:
    description: Read local git status
    target: repo
    expose: [cli]
    steps:
      - id: st
        kind: git
        action: status
    output:
      from: [st]
      fields: [branch]
`
	defs, err := workflow.Parse([]byte(yamlDef), "test")
	if err != nil {
		t.Fatal(err)
	}
	e, err := workflow.New(defs, workflow.Deps{Catalog: catalog.Default(), Dir: work})
	if err != nil {
		t.Fatal(err)
	}

	newCmd := func(in any) (*cobra.Command, *bytes.Buffer) {
		cmd := &cobra.Command{Use: "test"}
		cmd.SetContext(context.Background())
		var errBuf bytes.Buffer
		cmd.SetErr(&errBuf)
		switch r := in.(type) {
		case string:
			cmd.SetIn(strings.NewReader(r))
		case *hookReader:
			cmd.SetIn(r)
		case failingReader:
			cmd.SetIn(r)
		}
		return cmd, &errBuf
	}

	// 1. Read-only workflow with trace=true outputs trace table including output row.
	cmd, errBuf := newCmd("")
	res, err := runWorkflowWithConfirm(cmd, e, "git_info", workflow.Args{}, false, true)
	if err != nil {
		t.Fatalf("git_info: %v", err)
	}
	if res.Text == "" || !strings.Contains(errBuf.String(), "STEP") || !strings.Contains(errBuf.String(), "output") {
		t.Errorf("unexpected trace output:\n%s", errBuf.String())
	}

	// 2. Missing required input wraps as UsageError.
	cmd, _ = newCmd("")
	_, err = runWorkflowWithConfirm(cmd, e, "co_branch", workflow.Args{}, false, false)
	var ue *UsageError
	if !errors.As(err, &ue) {
		t.Fatalf("missing input err = %v, want *UsageError", err)
	}

	// 3. Stdin read error aborts confirmation.
	cmd, _ = newCmd(failingReader{err: errors.New("stdin closed")})
	_, err = runWorkflowWithConfirm(cmd, e, "co_branch", workflow.Args{Inputs: map[string]any{"source_branch": "feature/wf-confirm"}}, false, false)
	if err == nil || !strings.Contains(err.Error(), "reading confirmation") {
		t.Fatalf("stdin read err = %v", err)
	}

	// 4. User answers "n" -> prints plan, prompts, prints Aborted.
	cmd, errBuf = newCmd("n\n")
	_, err = runWorkflowWithConfirm(cmd, e, "co_branch", workflow.Args{Inputs: map[string]any{"source_branch": "feature/wf-confirm"}}, false, false)
	if err == nil || err.Error() != "aborted" {
		t.Fatalf("decline err = %v, want aborted", err)
	}
	if !strings.Contains(errBuf.String(), "Proceed? [y/N]: ") || !strings.Contains(errBuf.String(), "Aborted.") {
		t.Errorf("decline stderr = %q", errBuf.String())
	}

	// 5. Remote moves while user is answering "y" -> confirmation rejected.
	moved := &hookReader{
		data: "y\n",
		onRead: func() {
			other := t.TempDir()
			for _, a := range [][]string{
				{"clone", "-q", "-b", "feature/wf-confirm", bare, other},
				{"-C", other, "config", "user.name", "Other"},
				{"-C", other, "config", "user.email", "other@example.com"},
				{"-C", other, "commit", "--allow-empty", "-q", "-m", "remote moved"},
				{"-C", other, "push", "-q", "origin", "feature/wf-confirm"},
			} {
				if out, cErr := exec.Command("git", a...).CombinedOutput(); cErr != nil {
					t.Fatalf("git %v: %v\n%s", a, cErr, out)
				}
			}
		},
	}
	cmd, errBuf = newCmd(moved)
	_, err = runWorkflowWithConfirm(cmd, e, "co_branch", workflow.Args{Inputs: map[string]any{"source_branch": "feature/wf-confirm"}}, false, false)
	if err == nil || !strings.Contains(err.Error(), "confirmation rejected") {
		t.Fatalf("stale confirm err = %v, want confirmation rejected", err)
	}
	if errBuf.Len() == 0 {
		t.Error("expected rejected plan output on stderr")
	}

	// 6. User answers "y" -> succeeds and checks out branch.
	cmd, _ = newCmd("y\n")
	res, err = runWorkflowWithConfirm(cmd, e, "co_branch", workflow.Args{Inputs: map[string]any{"source_branch": "feature/wf-confirm"}}, false, true)
	if err != nil {
		t.Fatalf("confirm y: %v", err)
	}
	if res.Plan != nil || !strings.Contains(res.Text, "feature/wf-confirm") {
		t.Errorf("unexpected result: plan=%v text=%q", res.Plan, res.Text)
	}

	// 7. yes=true skips prompt on subsequent checkout (switch back to main first).
	if out, cErr := exec.Command("git", "-C", work, "checkout", "-q", "main").CombinedOutput(); cErr != nil {
		t.Fatalf("git checkout main: %v\n%s", cErr, out)
	}
	cmd, errBuf = newCmd("")
	res, err = runWorkflowWithConfirm(cmd, e, "co_branch", workflow.Args{Inputs: map[string]any{"source_branch": "feature/wf-confirm"}}, true, false)
	if err != nil {
		t.Fatalf("confirm --yes: %v", err)
	}
	if strings.Contains(errBuf.String(), "Proceed?") {
		t.Errorf("--yes should not prompt: %q", errBuf.String())
	}
}

func TestWorkflowCommand_ValidateExplainAndRun(t *testing.T) {
	t.Setenv("BB_WORKFLOWS", filepath.Join(t.TempDir(), "nonexistent.yaml"))

	// wf validate (default sources)
	wf := NewWorkflowCommand()
	var out bytes.Buffer
	wf.SetOut(&out)
	wf.SetArgs([]string{"validate"})
	if err := wf.Execute(); err != nil {
		t.Fatalf("wf validate: %v", err)
	}
	if !strings.Contains(out.String(), "ok:") {
		t.Errorf("validate stdout = %q", out.String())
	}

	// wf validate <missing-file>
	wf = NewWorkflowCommand()
	wf.SilenceUsage = true
	wf.SilenceErrors = true
	wf.SetArgs([]string{"validate", filepath.Join(t.TempDir(), "missing.yaml")})
	if err := wf.Execute(); err == nil {
		t.Fatal("expected error for missing file")
	}

	// wf explain <valid> (both sectioned and non-sectioned workflows)
	for _, name := range []string{"diagnose-pipeline-failure", "triage-pr-comments", "open-pr"} {
		wf = NewWorkflowCommand()
		out.Reset()
		wf.SetOut(&out)
		wf.SetArgs([]string{"explain", name})
		if err := wf.Execute(); err != nil {
			t.Fatalf("wf explain %s: %v", name, err)
		}
		if !strings.Contains(out.String(), "steps:") {
			t.Errorf("explain %s output missing steps:\n%s", name, out.String())
		}
	}

	// wf explain <unknown> -> UsageError
	wf = NewWorkflowCommand()
	wf.SilenceUsage = true
	wf.SilenceErrors = true
	wf.SetArgs([]string{"explain", "no-such-workflow"})
	var ue *UsageError
	if err := wf.Execute(); !errors.As(err, &ue) {
		t.Fatalf("wf explain unknown err = %v, want *UsageError", err)
	}

	// wf prepare-pr-context executed directly via Cobra with mock server
	_, work := setupCommandsGitRepo(t, "feature/wf-run-cmd")
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/repositories/acme/sample-repo":
			_, _ = w.Write([]byte(`{"slug":"sample-repo","mainbranch":{"name":"main"}}`))
		default:
			_, _ = w.Write([]byte(`{"values":[]}`))
		}
	}))
	t.Cleanup(srv.Close)

	t.Setenv("BITBUCKET_TOKEN", "test-token")
	t.Setenv("BITBUCKET_USERNAME", "tester")
	t.Setenv("BITBUCKET_BASE_URL", srv.URL)
	t.Chdir(work)

	wf = NewWorkflowCommand()
	out.Reset()
	wf.SetOut(&out)
	wf.SetArgs([]string{"prepare-pr-context", "--target-branch", "main"})
	if err := wf.Execute(); err != nil {
		t.Fatalf("wf prepare-pr-context: %v", err)
	}
	if !strings.Contains(out.String(), "prepare_pr_context") {
		t.Errorf("prepare-pr-context stdout = %q", out.String())
	}
}

func TestDashHelper(t *testing.T) {
	if got := dash(""); got != "-" {
		t.Errorf("dash('') = %q, want '-'", got)
	}
	if got := dash("listPullRequests"); got != "listPullRequests" {
		t.Errorf("dash('listPullRequests') = %q", got)
	}
}
