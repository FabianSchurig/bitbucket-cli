package workflow_test

import (
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/FabianSchurig/bitbucket-cli/internal/catalog"
	"github.com/FabianSchurig/bitbucket-cli/internal/client"
	"github.com/FabianSchurig/bitbucket-cli/internal/config"
	"github.com/FabianSchurig/bitbucket-cli/internal/workflow"
)

// tempGitFixture creates a real local bare remote ("origin") and a working
// checkout of acme/sample-repo on branch with commits ahead of main.
// Using git's url.<bare>.insteadOf lets gitcontext.Discover infer
// acme/sample-repo from the origin URL while real git push writes to bare.
type tempGitFixture struct {
	bare string
	work string
}

func newTempGitFixture(t *testing.T, branch string) tempGitFixture {
	t.Helper()
	t.Setenv("BITBUCKET_WORKSPACE", "")
	t.Setenv("BITBUCKET_REPO_SLUG", "")

	bare := t.TempDir()
	runGit(t, bare, "init", "--bare", "-b", "main", "-q")

	work := t.TempDir()
	runGit(t, work, "init", "-b", "main", "-q")
	runGit(t, work, "config", "user.name", "Test Author")
	runGit(t, work, "config", "user.email", "test@example.com")
	runGit(t, work, "config", "url."+bare+".insteadOf", "https://bitbucket.org/acme/sample-repo.git")
	runGit(t, work, "remote", "add", "origin", "https://bitbucket.org/acme/sample-repo.git")

	writeWorkFile(t, work, "README.md", "initial line\n")
	runGit(t, work, "add", "README.md")
	runGit(t, work, "commit", "-q", "-m", "initial commit")
	runGit(t, work, "push", "-q", "-u", "origin", "main")
	// Set origin/HEAD to origin/main as git clone would.
	runGit(t, work, "symbolic-ref", "refs/remotes/origin/HEAD", "refs/remotes/origin/main")

	if branch != "" && branch != "main" {
		runGit(t, work, "checkout", "-q", "-b", branch)
		writeWorkFile(t, work, "feature.go", "package feature\n\nfunc Fix() {}\n")
		runGit(t, work, "add", "feature.go")
		runGit(t, work, "commit", "-q", "-m", "feat: implement fix")
	}
	return tempGitFixture{bare: bare, work: work}
}

func runGit(t *testing.T, dir string, args ...string) string {
	t.Helper()
	cmd := exec.Command("git", args...)
	cmd.Dir = dir
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git %v (dir %s): %v\n%s", args, dir, err, out)
	}
	return strings.TrimSpace(string(out))
}

func writeWorkFile(t *testing.T, dir, rel, content string) {
	t.Helper()
	p := filepath.Join(dir, rel)
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(p, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
}

func remoteBranchExists(bare, branch string) bool {
	cmd := exec.Command("git", "show-ref", "--verify", "--quiet", "refs/heads/"+branch)
	cmd.Dir = bare
	return cmd.Run() == nil
}

func remoteBranchSHA(t *testing.T, bare, branch string) string {
	t.Helper()
	return runGit(t, bare, "rev-parse", "--verify", "refs/heads/"+branch)
}

func TestPreparePRContext_ExtractsJiraKeyAndSummarizesWithoutLeakingDiffs(t *testing.T) {
	git := newTempGitFixture(t, "feature/PROJ-1234-fix")

	// Add a second commit and an uncommitted change with a secret sentinel line
	// that must NEVER appear verbatim in the output.
	writeWorkFile(t, git.work, "README.md", "initial line\nsecond commit line\n")
	runGit(t, git.work, "add", "README.md")
	runGit(t, git.work, "commit", "-q", "-m", "docs: update readme")

	const secretSentinel = "UNCOMMITTED_SECRET_CONTENT_DO_NOT_LEAK"
	writeWorkFile(t, git.work, "feature.go", "package feature\n\nfunc Fix() { _ = "+`"`+secretSentinel+`"`+" }\n")
	writeWorkFile(t, git.work, "notes.tmp", secretSentinel+"\n")

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/repositories/acme/sample-repo":
			_, _ = w.Write([]byte(`{"slug":"sample-repo","mainbranch":{"name":"main"}}`))
		case "/repositories/acme/sample-repo/effective-default-reviewers":
			_, _ = w.Write([]byte(`{"values":[` +
				`{"reviewer_type":"repository","user":{"display_name":"Alice Reviewer","uuid":"{00000000-0000-4000-8000-000000000001}"}},` +
				`{"reviewer_type":"project","user":{"display_name":"Bob Reviewer","uuid":"{00000000-0000-4000-8000-000000000002}"}}` +
				`]}`))
		default:
			http.Error(w, "unexpected "+r.URL.Path, http.StatusNotFound)
		}
	}))
	t.Cleanup(srv.Close)

	c, err := client.NewClientWithConfig("u", "t", srv.URL, "", "")
	if err != nil {
		t.Fatal(err)
	}
	engine, err := workflow.New(workflow.Embedded(), workflow.Deps{
		Catalog: catalog.Default(),
		Policy:  config.DefaultConfig(),
		Client:  c,
		Dir:     git.work,
	})
	if err != nil {
		t.Fatal(err)
	}

	res, err := engine.Run(t.Context(), "prepare_pr_context", workflow.Args{})
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	if res.Plan != nil {
		t.Fatalf("read workflow unexpectedly returned Plan: %+v", res.Plan)
	}
	for _, want := range []string{
		"branch: feature/PROJ-1234-fix",
		"jira_key: PROJ-1234",
		"target_branch: main",
		"ahead: 2",
		"dirty: true",
		"feature.go (+1/-1)",
		"notes.tmp (untracked)",
		"Alice Reviewer",
		"Bob Reviewer",
		"## Default reviewers",
	} {
		if !strings.Contains(res.Text, want) {
			t.Errorf("prepare_pr_context output lacks %q:\n%s", want, res.Text)
		}
	}
	if strings.Contains(res.Text, secretSentinel) {
		t.Errorf("uncommitted file content leaked into output:\n%s", res.Text)
	}
}

func TestOpenPR_PlanConfirmAndRejectionGuards(t *testing.T) {
	git := newTempGitFixture(t, "feature/PROJ-1234-fix")
	head1 := runGit(t, git.work, "rev-parse", "HEAD")

	var postCount atomic.Int32
	var gotBody map[string]any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost || r.URL.Path != "/repositories/acme/sample-repo/pullrequests" {
			http.Error(w, "unexpected "+r.Method+" "+r.URL.Path, http.StatusBadRequest)
			return
		}
		postCount.Add(1)
		if err := json.NewDecoder(r.Body).Decode(&gotBody); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusCreated)
		_, _ = w.Write([]byte(`{
			"id": 42,
			"title": "Fix login timeout",
			"state": "OPEN",
			"source": {"branch": {"name": "feature/PROJ-1234-fix"}},
			"destination": {"branch": {"name": "main"}},
			"links": {"html": {"href": "https://bitbucket.org/acme/sample-repo/pull-requests/42"}}
		}`))
	}))
	t.Cleanup(srv.Close)

	c, err := client.NewClientWithConfig("u", "t", srv.URL, "", "")
	if err != nil {
		t.Fatal(err)
	}

	now := time.Date(2026, 12, 3, 18, 0, 0, 0, time.UTC)
	engine, err := workflow.New(workflow.Embedded(), workflow.Deps{
		Catalog:    catalog.Default(),
		Policy:     config.DefaultConfig(),
		Client:     c,
		Dir:        git.work,
		ConfirmKey: []byte("test-hmac-key"),
		Now:        func() time.Time { return now },
	})
	if err != nil {
		t.Fatal(err)
	}

	baseArgs := workflow.Args{
		Inputs: map[string]any{
			"title":               "Fix login timeout",
			"description":         "Resolves PROJ-1234 by bounding retries.",
			"close_source_branch": true,
		},
	}

	// 1. First call without a token: returns plan, performs NO push and NO POST.
	first, err := engine.Run(t.Context(), "open_pr", baseArgs)
	if err != nil {
		t.Fatalf("first call: %v", err)
	}
	if first.Plan == nil {
		t.Fatal("expected Plan on first call without token")
	}
	if first.Plan.Tier != catalog.TierWrite || len(first.Plan.Actions) != 2 {
		t.Fatalf("plan = %+v, want write tier with 2 actions", first.Plan)
	}
	if first.Plan.Actions[0].Kind != "git" || first.Plan.Actions[0].Branch != "feature/PROJ-1234-fix" || first.Plan.Actions[0].Commit != head1 {
		t.Errorf("push action = %+v", first.Plan.Actions[0])
	}
	if first.Plan.Actions[1].Method != "POST" || first.Plan.Actions[1].Path != "/repositories/acme/sample-repo/pullrequests" {
		t.Errorf("create_pr action = %+v", first.Plan.Actions[1])
	}
	if postCount.Load() != 0 {
		t.Fatalf("POST sent before confirmation: count=%d", postCount.Load())
	}
	if remoteBranchExists(git.bare, "feature/PROJ-1234-fix") {
		t.Fatal("branch was pushed to bare remote before confirmation")
	}

	// 2. Tampered token: rejected with a fresh plan, zero side effects.
	tampered := baseArgs
	tampered.Confirm = first.Plan.Token[:len(first.Plan.Token)-1] + "X"
	if tampered.Confirm == first.Plan.Token {
		tampered.Confirm = first.Plan.Token[:len(first.Plan.Token)-1] + "Y"
	}
	resTampered, err := engine.Run(t.Context(), "open_pr", tampered)
	if err != nil {
		t.Fatalf("tampered call: %v", err)
	}
	if resTampered.Plan == nil || resTampered.Plan.Rejected == "" || resTampered.Plan.Token == "" {
		t.Fatalf("expected rejected fresh plan for tampered token, got %+v", resTampered.Plan)
	}
	if postCount.Load() != 0 || remoteBranchExists(git.bare, "feature/PROJ-1234-fix") {
		t.Fatal("side effect occurred on tampered token")
	}

	// 3. Expired token (>10m): rejected with a fresh plan, zero side effects.
	now = now.Add(workflow.DefaultConfirmTTL + time.Second)
	expired := baseArgs
	expired.Confirm = first.Plan.Token
	resExpired, err := engine.Run(t.Context(), "open_pr", expired)
	if err != nil {
		t.Fatalf("expired call: %v", err)
	}
	if resExpired.Plan == nil || !strings.Contains(resExpired.Plan.Rejected, "expired") {
		t.Fatalf("expected expired rejection, got %+v", resExpired.Plan)
	}
	if postCount.Load() != 0 || remoteBranchExists(git.bare, "feature/PROJ-1234-fix") {
		t.Fatal("side effect occurred on expired token")
	}

	// 4. Changed args with valid unexpired token: rejected with fresh plan, zero side effects.
	changedArgs := workflow.Args{
		Inputs: map[string]any{
			"title":               "Different title",
			"description":         "Resolves PROJ-1234 by bounding retries.",
			"close_source_branch": true,
		},
		Confirm: resExpired.Plan.Token,
	}
	resChangedArgs, err := engine.Run(t.Context(), "open_pr", changedArgs)
	if err != nil {
		t.Fatalf("changed args call: %v", err)
	}
	if resChangedArgs.Plan == nil || resChangedArgs.Plan.Rejected == "" {
		t.Fatalf("expected rejection on changed args, got %+v", resChangedArgs.Plan)
	}
	if postCount.Load() != 0 || remoteBranchExists(git.bare, "feature/PROJ-1234-fix") {
		t.Fatal("side effect occurred on changed args")
	}

	// 5. Plan mismatch (new local commit changes HEAD SHA): rejected with fresh plan!
	writeWorkFile(t, git.work, "feature.go", "package feature\n\nfunc Fix() { println(1) }\n")
	runGit(t, git.work, "add", "feature.go")
	runGit(t, git.work, "commit", "-q", "-m", "fix: second commit")
	head2 := runGit(t, git.work, "rev-parse", "HEAD")

	stalePlan := baseArgs
	stalePlan.Confirm = resExpired.Plan.Token
	resStale, err := engine.Run(t.Context(), "open_pr", stalePlan)
	if err != nil {
		t.Fatalf("stale plan call: %v", err)
	}
	if resStale.Plan == nil || !strings.Contains(resStale.Plan.Rejected, "plan changed") {
		t.Fatalf("expected plan changed rejection, got %+v", resStale.Plan)
	}
	if resStale.Plan.Actions[0].Commit != head2 {
		t.Errorf("fresh plan commit = %s, want %s", resStale.Plan.Actions[0].Commit, head2)
	}
	if postCount.Load() != 0 || remoteBranchExists(git.bare, "feature/PROJ-1234-fix") {
		t.Fatal("side effect occurred on plan mismatch")
	}

	// 6. Retry with fresh token: executes git push + POST pullrequests!
	confirmed := baseArgs
	confirmed.Confirm = resStale.Plan.Token
	done, err := engine.Run(t.Context(), "open_pr", confirmed)
	if err != nil {
		t.Fatalf("confirmed run: %v", err)
	}
	if done.Plan != nil {
		t.Fatalf("expected execution, got Plan: %+v", done.Plan)
	}
	if postCount.Load() != 1 {
		t.Fatalf("POST count = %d, want 1", postCount.Load())
	}
	if gotSHA := remoteBranchSHA(t, git.bare, "feature/PROJ-1234-fix"); gotSHA != head2 {
		t.Errorf("bare remote branch SHA = %s, want %s", gotSHA, head2)
	}
	if gotBody["title"] != "Fix login timeout" || gotBody["close_source_branch"] != true {
		t.Errorf("POST body = %#v", gotBody)
	}
	srcBranch := gotBody["source"].(map[string]any)["branch"].(map[string]any)["name"]
	dstBranch := gotBody["destination"].(map[string]any)["branch"].(map[string]any)["name"]
	if srcBranch != "feature/PROJ-1234-fix" || dstBranch != "main" {
		t.Errorf("branches in POST body = %v -> %v", srcBranch, dstBranch)
	}
	if !strings.Contains(done.Text, "https://bitbucket.org/acme/sample-repo/pull-requests/42") {
		t.Errorf("result text lacks PR URL:\n%s", done.Text)
	}
}

func TestOpenPR_EnvKeyWorksStatelesslyAcrossEngines(t *testing.T) {
	git := newTempGitFixture(t, "feature/PROJ-99-key")
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusCreated)
		_, _ = w.Write([]byte(`{"id":7,"title":"T","state":"OPEN","links":{"html":{"href":"https://bitbucket.org/acme/sample-repo/pull-requests/7"}}}`))
	}))
	t.Cleanup(srv.Close)
	c, err := client.NewClientWithConfig("u", "t", srv.URL, "", "")
	if err != nil {
		t.Fatal(err)
	}

	t.Setenv(workflow.WorkflowKeyEnv, "shared-cluster-key")
	e1, err := workflow.New(workflow.Embedded(), workflow.Deps{Catalog: catalog.Default(), Policy: config.DefaultConfig(), Client: c, Dir: git.work})
	if err != nil {
		t.Fatal(err)
	}
	e2, err := workflow.New(workflow.Embedded(), workflow.Deps{Catalog: catalog.Default(), Policy: config.DefaultConfig(), Client: c, Dir: git.work})
	if err != nil {
		t.Fatal(err)
	}

	args := workflow.Args{Inputs: map[string]any{"title": "T"}}
	planRes, err := e1.Run(t.Context(), "open_pr", args)
	if err != nil || planRes.Plan == nil {
		t.Fatalf("plan on e1: res=%+v err=%v", planRes, err)
	}

	// Token issued by e1 is accepted by e2 with the same BB_MCP_WORKFLOW_KEY.
	args.Confirm = planRes.Plan.Token
	done, err := e2.Run(t.Context(), "open_pr", args)
	if err != nil || done.Plan != nil {
		t.Fatalf("confirm on e2: plan=%+v err=%v", done.Plan, err)
	}
}

func TestOpenPR_MissingRequiredInput(t *testing.T) {
	git := newTempGitFixture(t, "feature/PROJ-5-req")
	c, err := client.NewClientWithConfig("u", "t", "http://127.0.0.1:1", "", "")
	if err != nil {
		t.Fatal(err)
	}
	engine, err := workflow.New(workflow.Embedded(), workflow.Deps{Catalog: catalog.Default(), Client: c, Dir: git.work})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := engine.Run(t.Context(), "open_pr", workflow.Args{}); !errors.Is(err, workflow.ErrMissingInput) {
		t.Errorf("err = %v, want ErrMissingInput", err)
	}
}

func TestPolicy_UserWriteAllowedAndDestructiveRequiresOptIn(t *testing.T) {
	userWriteYAML := `
workflows:
  post_comment:
    description: Post a comment on the pull request.
    target: pr
    inputs:
      body:
        type: string
        required: true
        description: Comment text.
    steps:
      - id: post
        op: createACommentOnAPullRequest
        body:
          content:
            raw: "${input.body}"
    output: { from: [post], fields: [id] }
`
	if e, err := build(userWriteYAML, config.DefaultConfig()); err != nil {
		t.Fatalf("user write workflow should be allowed by default: %v", err)
	} else if got := e.List()[0].Tier; got != catalog.TierWrite {
		t.Errorf("tier = %s, want write", got)
	}

	userDestructiveYAML := `
workflows:
  merge_pr:
    description: Merge the pull request.
    target: pr
    steps:
      - id: merge
        op: mergeAPullRequest
    output: { from: [merge], fields: [id, state] }
`
	if _, err := build(userDestructiveYAML, config.DefaultConfig()); err == nil || !strings.Contains(err.Error(), "allow_destructive_workflows") {
		t.Errorf("destructive workflow under default policy: err = %v, want allow_destructive_workflows error", err)
	}
	allowDestr := mustPolicy(t, "server: {allow_destructive_workflows: true}")
	if e, err := build(userDestructiveYAML, allowDestr); err != nil {
		t.Fatalf("destructive workflow with allow_destructive_workflows=true: %v", err)
	} else if got := e.List()[0].Tier; got != catalog.TierDestructive {
		t.Errorf("tier = %s, want destructive", got)
	}
}

func TestOpenPR_PushURLChangeRejectsToken(t *testing.T) {
	git := newTempGitFixture(t, "feature/PROJ-77-pushurl")
	rogueBare := t.TempDir()
	runGit(t, rogueBare, "init", "--bare", "-b", "main", "-q")

	posts := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		posts++
		w.WriteHeader(http.StatusCreated)
	}))
	t.Cleanup(srv.Close)
	c, err := client.NewClientWithConfig("u", "t", srv.URL, "", "")
	if err != nil {
		t.Fatal(err)
	}
	engine, err := workflow.New(workflow.Embedded(), workflow.Deps{
		Catalog: catalog.Default(), Policy: config.DefaultConfig(), Client: c, Dir: git.work,
	})
	if err != nil {
		t.Fatal(err)
	}

	args := workflow.Args{Inputs: map[string]any{"title": "T"}}
	planRes, err := engine.Run(t.Context(), "open_pr", args)
	if err != nil || planRes.Plan == nil {
		t.Fatalf("plan: res=%+v err=%v", planRes, err)
	}
	if len(planRes.Plan.Actions[0].PushURLs) == 0 {
		t.Fatalf("expected PushURLs in planned git action: %+v", planRes.Plan.Actions[0])
	}

	// Mutate remote.origin.pushurl after planning; old token must be rejected
	// and rogueBare must receive no push.
	runGit(t, git.work, "remote", "set-url", "--push", "origin", rogueBare)
	args.Confirm = planRes.Plan.Token
	res, err := engine.Run(t.Context(), "open_pr", args)
	if err != nil {
		t.Fatalf("confirm after pushurl change: %v", err)
	}
	if res.Plan == nil || !strings.Contains(res.Plan.Rejected, "plan changed") {
		t.Fatalf("expected plan changed rejection after pushurl change, got %+v", res.Plan)
	}
	if posts != 0 || remoteBranchExists(rogueBare, "feature/PROJ-77-pushurl") {
		t.Fatalf("write occurred after pushurl change: posts=%d roguePushed=%v", posts, remoteBranchExists(rogueBare, "feature/PROJ-77-pushurl"))
	}
}

func TestOpenPR_PreservesLiteralTemplateSyntaxInCallerInputs(t *testing.T) {
	git := newTempGitFixture(t, "feature/PROJ-88-literal")
	var gotBody map[string]any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewDecoder(r.Body).Decode(&gotBody)
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusCreated)
		_, _ = w.Write([]byte(`{"id":88,"title":"T","state":"OPEN","links":{"html":{"href":"https://bitbucket.org/acme/sample-repo/pull-requests/88"}}}`))
	}))
	t.Cleanup(srv.Close)
	c, err := client.NewClientWithConfig("u", "t", srv.URL, "", "")
	if err != nil {
		t.Fatal(err)
	}
	engine, err := workflow.New(workflow.Embedded(), workflow.Deps{
		Catalog: catalog.Default(), Policy: config.DefaultConfig(), Client: c, Dir: git.work,
	})
	if err != nil {
		t.Fatal(err)
	}

	const literalDesc = "Document ${target.branch} and ${steps.git.head} syntax verbatim."
	args := workflow.Args{Inputs: map[string]any{"title": "Docs", "description": literalDesc}}
	planRes, err := engine.Run(t.Context(), "open_pr", args)
	if err != nil || planRes.Plan == nil {
		t.Fatalf("plan: res=%+v err=%v", planRes, err)
	}
	args.Confirm = planRes.Plan.Token
	done, err := engine.Run(t.Context(), "open_pr", args)
	if err != nil || done.Plan != nil {
		t.Fatalf("confirm: plan=%+v err=%v", done.Plan, err)
	}
	if gotBody["description"] != literalDesc {
		t.Errorf("description = %q, want %q", gotBody["description"], literalDesc)
	}
}

func TestWriteWorkflow_ReviewGuards(t *testing.T) {
	t.Run("write workflow rejects cursor and never emits Next", func(t *testing.T) {
		yaml := `
workflows:
  many_items:
    description: Create PR with tiny budget.
    target: repo
    budget: { tokens: 10 }
    steps:
      - id: create
        op: createAPullRequest
        body: { title: "Long title for testing budget truncation without cursor" }
    output: { from: [create], fields: [id, title] }
`
		defs, err := workflow.Parse([]byte(yaml), "user.yaml")
		if err != nil {
			t.Fatal(err)
		}
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"values":[{"id":1,"title":"item one with plenty of text"},{"id":2,"title":"item two with plenty of text"}]}`))
		}))
		t.Cleanup(srv.Close)
		c, err := client.NewClientWithConfig("u", "t", srv.URL, "", "")
		if err != nil {
			t.Fatal(err)
		}
		e, err := workflow.New(defs, workflow.Deps{Catalog: catalog.Default(), Policy: config.DefaultConfig(), Client: c})
		if err != nil {
			t.Fatal(err)
		}
		base := workflow.Args{Workspace: "acme", RepoSlug: "sample-repo"}
		if _, err := e.Run(t.Context(), "many_items", workflow.Args{Workspace: "acme", RepoSlug: "sample-repo", Cursor: "abc"}); err == nil || !strings.Contains(err.Error(), "cursor") {
			t.Errorf("cursor on write workflow: err = %v", err)
		}
		p, err := e.Run(t.Context(), "many_items", base)
		if err != nil || p.Plan == nil {
			t.Fatalf("plan: %+v %v", p, err)
		}
		base.Confirm = p.Plan.Token
		res, err := e.Run(t.Context(), "many_items", base)
		if err != nil {
			t.Fatal(err)
		}
		if res.Next != "" || strings.Contains(res.Text, "pass cursor=") {
			t.Errorf("write workflow emitted cursor: Next=%q Text=%q", res.Next, res.Text)
		}
	})

	t.Run("rejects write-step output reference at compile time", func(t *testing.T) {
		yaml := `
workflows:
  chained_writes:
    description: Chained writes referencing first write.
    target: repo
    steps:
      - id: create
        op: createAPullRequest
        body: { title: "T" }
      - id: comment
        op: createACommentOnAPullRequest
        params: { pull_request_id: "${steps.create.id}" }
        body: { content: { raw: "hi" } }
    output: { from: [comment], fields: [id] }
`
		if _, err := build(yaml, config.DefaultConfig()); err == nil || !strings.Contains(err.Error(), "steps may only reference earlier read steps") {
			t.Errorf("err = %v, want write-step reference error", err)
		}
	})

	t.Run("preserves explicit empty strings in YAML and optional inputs while omitting nil", func(t *testing.T) {
		yaml := `
workflows:
  clear_desc:
    description: Update PR clearing description.
    target: pr
    inputs:
      title: { type: string, description: Optional title. }
      summary_note: { type: string, description: Optional note. }
    steps:
      - id: upd
        op: updateAPullRequest
        body:
          title: "${input.title}"
          description: ""
          reason: "${input.summary_note}"
    output: { from: [upd], fields: [id] }
`
		defs, err := workflow.Parse([]byte(yaml), "user.yaml")
		if err != nil {
			t.Fatal(err)
		}
		c, err := client.NewClientWithConfig("u", "t", "http://127.0.0.1:1", "", "")
		if err != nil {
			t.Fatal(err)
		}
		e, err := workflow.New(defs, workflow.Deps{Catalog: catalog.Default(), Policy: config.DefaultConfig(), Client: c})
		if err != nil {
			t.Fatal(err)
		}
		res, err := e.Run(t.Context(), "clear_desc", workflow.Args{
			Workspace: "acme", RepoSlug: "sample-repo", PullRequestID: 1,
			Inputs: map[string]any{"summary_note": ""},
		})
		if err != nil || res.Plan == nil {
			t.Fatalf("plan: %+v %v", res, err)
		}
		var body map[string]any
		if err := json.Unmarshal([]byte(res.Plan.Actions[0].Body), &body); err != nil {
			t.Fatalf("body JSON %q: %v", res.Plan.Actions[0].Body, err)
		}
		if v, ok := body["description"]; !ok || v != "" {
			t.Errorf("literal empty description missing: %#v", body)
		}
		if v, ok := body["reason"]; !ok || v != "" {
			t.Errorf("explicit empty input reason missing: %#v", body)
		}
		if _, ok := body["title"]; ok {
			t.Errorf("omitted input title should not be in body: %#v", body)
		}
	})

	t.Run("rejects wrong body value types at compile and plan time", func(t *testing.T) {
		badStatic := `
workflows:
  bad_bool:
    description: Wrong static bool.
    target: repo
    steps:
      - id: create
        op: createAPullRequest
        body: { title: "T", close_source_branch: "false" }
    output: { from: [create], fields: [id] }
`
		if _, err := build(badStatic, config.DefaultConfig()); err == nil || !strings.Contains(err.Error(), "expected a boolean") {
			t.Errorf("static string bool: err = %v", err)
		}

		badRuntime := `
workflows:
  bad_runtime_bool:
    description: String input wired to boolean body field.
    target: repo
    inputs:
      close_flag: { type: string, description: Flag. }
    steps:
      - id: create
        op: createAPullRequest
        body: { title: "T", close_source_branch: "${input.close_flag}" }
    output: { from: [create], fields: [id] }
`
		defs, err := workflow.Parse([]byte(badRuntime), "user.yaml")
		if err != nil {
			t.Fatal(err)
		}
		c, err := client.NewClientWithConfig("u", "t", "http://127.0.0.1:1", "", "")
		if err != nil {
			t.Fatal(err)
		}
		e, err := workflow.New(defs, workflow.Deps{Catalog: catalog.Default(), Policy: config.DefaultConfig(), Client: c})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := e.Run(t.Context(), "bad_runtime_bool", workflow.Args{
			Workspace: "acme", RepoSlug: "sample-repo",
			Inputs: map[string]any{"close_flag": "false"},
		}); err == nil || !strings.Contains(err.Error(), "expected a boolean") {
			t.Errorf("runtime string bool: err = %v", err)
		}
	})

	t.Run("planned escaped URL matches dispatched request path", func(t *testing.T) {
		yaml := `
workflows:
  del_branch:
    description: Delete branch with special chars.
    target: repo
    inputs:
      name: { type: string, required: true, description: Branch name. }
    steps:
      - id: del
        op: deleteABranch
        params: { name: "${input.name}" }
    output: { from: [del], fields: [id] }
`
		defs, err := workflow.Parse([]byte(yaml), "user.yaml")
		if err != nil {
			t.Fatal(err)
		}
		var gotEscapedPath string
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			gotEscapedPath = r.URL.EscapedPath()
			w.WriteHeader(http.StatusNoContent)
		}))
		t.Cleanup(srv.Close)
		c, err := client.NewClientWithConfig("u", "t", srv.URL, "", "")
		if err != nil {
			t.Fatal(err)
		}
		policy := mustPolicy(t, `server: {allowed_methods: ["GET", "DELETE"], allow_destructive_workflows: true}`)
		e, err := workflow.New(defs, workflow.Deps{Catalog: catalog.Default(), Policy: policy, Client: c})
		if err != nil {
			t.Fatal(err)
		}
		args := workflow.Args{Workspace: "acme", RepoSlug: "sample-repo", Inputs: map[string]any{"name": "feature/#fix"}}
		planRes, err := e.Run(t.Context(), "del_branch", args)
		if err != nil || planRes.Plan == nil {
			t.Fatalf("plan: %+v %v", planRes, err)
		}
		args.Confirm = planRes.Plan.Token
		if _, err := e.Run(t.Context(), "del_branch", args); err != nil {
			t.Fatalf("confirm: %v", err)
		}
		if gotEscapedPath != planRes.Plan.Actions[0].Path {
			t.Errorf("dispatched path %q != planned path %q", gotEscapedPath, planRes.Plan.Actions[0].Path)
		}
	})
}
