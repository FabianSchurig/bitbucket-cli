package workflow_test

import (
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/FabianSchurig/bitbucket-cli/internal/catalog"
	"github.com/FabianSchurig/bitbucket-cli/internal/workflow"
)

func setupGitRepoWithRemoteBranch(t *testing.T, prBranch string) (bare, work, prCommit string) {
	t.Helper()
	bare = t.TempDir()
	work = t.TempDir()
	seeder := t.TempDir()

	run := func(dir string, args ...string) string {
		t.Helper()
		cmd := exec.Command("git", args...)
		cmd.Dir = dir
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("git %v (in %s): %v\n%s", args, dir, err, out)
		}
		return strings.TrimSpace(string(out))
	}

	run(bare, "init", "--bare", "-b", "main", "-q")

	// Seed main and prBranch on bare remote from a separate repo so work
	// does not initially have prBranch locally.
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
	if err := os.WriteFile(filepath.Join(seeder, "feature.txt"), []byte("from pr branch\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	run(seeder, "add", "feature.txt")
	run(seeder, "commit", "-q", "-m", "feat: pr work")
	prCommit = run(seeder, "rev-parse", "HEAD")
	run(seeder, "push", "-q", "-u", "origin", prBranch)

	// Initialize work checkout tracking only main, using Bitbucket URL + insteadOf.
	run(work, "init", "-b", "main", "-q")
	run(work, "config", "user.name", "Worker")
	run(work, "config", "user.email", "worker@example.com")
	run(work, "config", "url."+bare+".insteadOf", "https://bitbucket.org/acme/sample-repo.git")
	run(work, "remote", "add", "origin", "https://bitbucket.org/acme/sample-repo.git")
	run(work, "fetch", "-q", "origin", "main")
	run(work, "reset", "--hard", "-q", "origin/main")
	return bare, work, prCommit
}

func gitCurrentBranch(t *testing.T, dir string) string {
	t.Helper()
	cmd := exec.Command("git", "symbolic-ref", "--short", "HEAD")
	cmd.Dir = dir
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git symbolic-ref: %v\n%s", err, out)
	}
	return strings.TrimSpace(string(out))
}

func TestGitCheckout_CleanAndExistingFastForward(t *testing.T) {
	bare, work, prCommit := setupGitRepoWithRemoteBranch(t, "feature/login-fix")

	res, err := workflow.GitCheckout(t.Context(), workflow.GitCheckoutOptions{
		Dir:    work,
		Branch: "feature/login-fix",
	})
	if err != nil {
		t.Fatalf("GitCheckout: %v", err)
	}
	if res.Branch != "feature/login-fix" || res.Commit != prCommit || res.WorktreeDir != "" {
		t.Errorf("res = %+v, want branch=feature/login-fix commit=%s", res, prCommit)
	}
	if got := gitCurrentBranch(t, work); got != "feature/login-fix" {
		t.Errorf("checked-out branch = %q, want feature/login-fix", got)
	}
	data, err := os.ReadFile(filepath.Join(work, "feature.txt"))
	if err != nil || string(data) != "from pr branch\n" {
		t.Errorf("feature.txt = %q (%v)", data, err)
	}

	// Verify upstream tracking was configured.
	upCmd := exec.Command("git", "rev-parse", "--abbrev-ref", "feature/login-fix@{upstream}")
	upCmd.Dir = work
	if out, err := upCmd.CombinedOutput(); err != nil || strings.TrimSpace(string(out)) != "origin/feature/login-fix" {
		t.Errorf("upstream = %q (%v), want origin/feature/login-fix", strings.TrimSpace(string(out)), err)
	}

	// Push a second commit to bare on feature/login-fix from another clone, then
	// switch back to main and re-run GitCheckout to verify fast-forward.
	other := t.TempDir()
	for _, args := range [][]string{
		{"clone", "-q", "-b", "feature/login-fix", bare, other},
		{"-C", other, "config", "user.name", "Other"},
		{"-C", other, "config", "user.email", "other@example.com"},
	} {
		if out, err := exec.Command("git", args...).CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, out)
		}
	}
	if err := os.WriteFile(filepath.Join(other, "feature.txt"), []byte("updated\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	for _, args := range [][]string{
		{"-C", other, "add", "feature.txt"},
		{"-C", other, "commit", "-q", "-m", "update"},
		{"-C", other, "push", "-q", "origin", "feature/login-fix"},
		{"-C", work, "checkout", "-q", "main"},
	} {
		if out, err := exec.Command("git", args...).CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, out)
		}
	}
	res2, err := workflow.GitCheckout(t.Context(), workflow.GitCheckoutOptions{
		Dir:    work,
		Branch: "feature/login-fix",
	})
	if err != nil {
		t.Fatalf("second GitCheckout (fast-forward): %v", err)
	}
	if res2.Commit == prCommit {
		t.Errorf("expected commit to advance from %s", prCommit)
	}
	data, _ = os.ReadFile(filepath.Join(work, "feature.txt"))
	if string(data) != "updated\n" {
		t.Errorf("feature.txt = %q, want updated", data)
	}
}

func TestGitCheckout_RefusesDirtyTreeAndAllowsWorktree(t *testing.T) {
	_, work, prCommit := setupGitRepoWithRemoteBranch(t, "feature/dirty-check")

	// Dirty tracked file.
	if err := os.WriteFile(filepath.Join(work, "README.md"), []byte("dirty\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	_, err := workflow.GitCheckout(t.Context(), workflow.GitCheckoutOptions{
		Dir:    work,
		Branch: "feature/dirty-check",
	})
	if !errors.Is(err, workflow.ErrDirtyWorktree) {
		t.Fatalf("dirty tree err = %v, want ErrDirtyWorktree", err)
	}
	if got := gitCurrentBranch(t, work); got != "main" {
		t.Errorf("branch changed to %q despite dirty tree", got)
	}

	// --worktree works even when the current working tree is dirty.
	wtRes, err := workflow.GitCheckout(t.Context(), workflow.GitCheckoutOptions{
		Dir:      work,
		Branch:   "feature/dirty-check",
		Worktree: true,
		Label:    "pr-42",
	})
	if err != nil {
		t.Fatalf("GitCheckout worktree: %v", err)
	}
	t.Cleanup(func() {
		_ = exec.Command("git", "-C", work, "worktree", "remove", "--force", wtRes.WorktreeDir).Run()
	})
	if wtRes.Commit != prCommit || !strings.HasSuffix(wtRes.WorktreeDir, "-pr-42") {
		t.Errorf("wtRes = %+v", wtRes)
	}
	if got := gitCurrentBranch(t, wtRes.WorktreeDir); got != "feature/dirty-check" {
		t.Errorf("worktree branch = %q, want feature/dirty-check", got)
	}
	if got := gitCurrentBranch(t, work); got != "main" {
		t.Errorf("main worktree branch changed to %q", got)
	}
}

func TestGitCheckout_RefusesInvalidBranchAndDiverged(t *testing.T) {
	_, work, _ := setupGitRepoWithRemoteBranch(t, "feature/diverge")

	for _, bad := range []string{"", "-evil", "a..b", "bad branch"} {
		if _, err := workflow.GitCheckout(t.Context(), workflow.GitCheckoutOptions{Dir: work, Branch: bad}); err == nil {
			t.Errorf("branch %q: expected error", bad)
		}
	}

	// Create a local branch with the same name and an unrelated commit.
	for _, args := range [][]string{
		{"checkout", "-q", "-b", "feature/diverge"},
		{"commit", "--allow-empty", "-q", "-m", "local diverged commit"},
		{"checkout", "-q", "main"},
	} {
		cmd := exec.Command("git", args...)
		cmd.Dir = work
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, out)
		}
	}
	_, err := workflow.GitCheckout(t.Context(), workflow.GitCheckoutOptions{
		Dir:    work,
		Branch: "feature/diverge",
	})
	if err == nil || !strings.Contains(err.Error(), "diverged") {
		t.Fatalf("diverged branch err = %v, want diverged error", err)
	}
	if got := gitCurrentBranch(t, work); got != "main" {
		t.Errorf("branch changed to %q after diverged error", got)
	}
}

func TestGitCheckout_ValidatesExpectedRepoAndCommit(t *testing.T) {
	_, work, prCommit := setupGitRepoWithRemoteBranch(t, "feature/verify-commit")

	// Mismatched source repository (fork PR) is refused before fetching/checking out.
	_, err := workflow.GitCheckout(t.Context(), workflow.GitCheckoutOptions{
		Dir:          work,
		Branch:       "feature/verify-commit",
		ExpectedRepo: "forker/sample-repo",
	})
	if err == nil || !strings.Contains(err.Error(), "forker/sample-repo") {
		t.Fatalf("fork mismatch err = %v, want source repository error", err)
	}

	// Mismatched expected commit is refused without switching branches or updating refs.
	_, err = workflow.GitCheckout(t.Context(), workflow.GitCheckoutOptions{
		Dir:            work,
		Branch:         "feature/verify-commit",
		ExpectedRepo:   "acme/sample-repo",
		ExpectedCommit: "deadbeef1234",
	})
	if err == nil || !strings.Contains(err.Error(), "expected commit deadbeef1234") {
		t.Fatalf("commit mismatch err = %v, want commit mismatch error", err)
	}
	if got := gitCurrentBranch(t, work); got != "main" {
		t.Errorf("branch changed to %q after commit mismatch", got)
	}

	// Matching 12-char prefix (Bitbucket short hash) succeeds.
	res, err := workflow.GitCheckout(t.Context(), workflow.GitCheckoutOptions{
		Dir:            work,
		Branch:         "feature/verify-commit",
		ExpectedRepo:   "acme/sample-repo",
		ExpectedCommit: prCommit[:12],
	})
	if err != nil {
		t.Fatalf("matching repo + short commit: %v", err)
	}
	if res.Commit != prCommit {
		t.Errorf("commit = %q, want %q", res.Commit, prCommit)
	}
}

func TestGitStep_CheckoutActionInWorkflow(t *testing.T) {
	bare, work, prCommit := setupGitRepoWithRemoteBranch(t, "feature/wf-checkout")

	yamlDef := `
workflows:
  checkout_branch:
    description: Check out a branch via git step kind
    target: repo
    expose: [cli]
    inputs:
      source_branch:
        type: string
        required: true
        description: Branch to check out
    steps:
      - id: co
        kind: git
        action: checkout
        branch: "${input.source_branch}"
    output:
      from: [co]
      fields: [remote, branch, commit]
`
	defs, err := workflow.Parse([]byte(yamlDef), "test")
	if err != nil {
		t.Fatal(err)
	}
	e, err := workflow.New(defs, workflow.Deps{Catalog: catalog.Default(), Dir: work})
	if err != nil {
		t.Fatal(err)
	}

	// First call returns a write plan bound to the resolved fetch URL and remote commit.
	args := workflow.Args{Inputs: map[string]any{"source_branch": "feature/wf-checkout"}}
	planRes, err := e.Run(t.Context(), "checkout_branch", args)
	if err != nil {
		t.Fatalf("plan run: %v", err)
	}
	if planRes.Plan == nil || len(planRes.Plan.Actions) != 1 {
		t.Fatalf("unexpected plan: %+v", planRes.Plan)
	}
	act := planRes.Plan.Actions[0]
	if !strings.Contains(act.Command, "git checkout feature/wf-checkout") || act.FetchURL == "" || act.Commit != prCommit {
		t.Fatalf("plan action not bound to fetch URL and commit: %+v (want commit %s)", act, prCommit)
	}
	if got := gitCurrentBranch(t, work); got != "main" {
		t.Fatalf("plan run switched branch to %q", got)
	}

	// Advance the remote branch between planning and confirmation; the stale
	// token must be rejected and a fresh plan issued.
	other := t.TempDir()
	for _, a := range [][]string{
		{"clone", "-q", "-b", "feature/wf-checkout", bare, other},
		{"-C", other, "config", "user.name", "Other"},
		{"-C", other, "config", "user.email", "other@example.com"},
		{"-C", other, "commit", "--allow-empty", "-q", "-m", "remote moved"},
		{"-C", other, "push", "-q", "origin", "feature/wf-checkout"},
	} {
		if out, err := exec.Command("git", a...).CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v\n%s", a, err, out)
		}
	}
	newCommitOut, err := exec.Command("git", "-C", other, "rev-parse", "HEAD").CombinedOutput()
	if err != nil {
		t.Fatal(err)
	}
	newCommit := strings.TrimSpace(string(newCommitOut))

	args.Confirm = planRes.Plan.Token
	rejectedRes, err := e.Run(t.Context(), "checkout_branch", args)
	if err != nil {
		t.Fatalf("stale confirm run: %v", err)
	}
	if rejectedRes.Plan == nil || rejectedRes.Plan.Rejected == "" || rejectedRes.Plan.Actions[0].Commit != newCommit {
		t.Fatalf("expected stale token rejection with new commit %s, got %+v", newCommit, rejectedRes.Plan)
	}
	if got := gitCurrentBranch(t, work); got != "main" {
		t.Fatalf("rejected run switched branch to %q", got)
	}

	// Confirming the fresh token executes the checkout of the newly planned commit.
	args.Confirm = rejectedRes.Plan.Token
	res, err := e.Run(t.Context(), "checkout_branch", args)
	if err != nil {
		t.Fatalf("confirmed run: %v", err)
	}
	if res.Plan != nil || !strings.Contains(res.Text, newCommit) {
		t.Errorf("unexpected result: plan=%v text=%q", res.Plan, res.Text)
	}
	if got := gitCurrentBranch(t, work); got != "feature/wf-checkout" {
		t.Errorf("checked-out branch = %q, want feature/wf-checkout", got)
	}
}
