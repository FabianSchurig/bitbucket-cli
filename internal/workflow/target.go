package workflow

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"strings"

	"github.com/FabianSchurig/bitbucket-cli/internal/client"
	"github.com/FabianSchurig/bitbucket-cli/internal/gitcontext"
	"github.com/FabianSchurig/bitbucket-cli/internal/handlers"
	"github.com/FabianSchurig/bitbucket-cli/internal/operation"
)

// Target types.
const (
	TargetNone = ""
	TargetRepo = "repo"
	TargetPR   = "pr"
)

// targetFields are the ${target.…} names and operation parameters each
// target type provides.
var targetFields = map[string][]string{
	TargetNone: nil,
	TargetRepo: {"workspace", "repo_slug", "branch"},
	TargetPR:   {"workspace", "repo_slug", "pull_request_id", "branch"},
}

// listPullRequestsOp finds the open pull request of a branch.
const listPullRequestsOp = "listPullRequests"

// maxCandidates bounds how many open pull requests of a branch are read
// to report an ambiguous target.
const maxCandidates = 10

// Target is what a run works on. Fields left empty in Args are inferred.
type Target struct {
	Workspace     string `json:"workspace,omitempty"`
	RepoSlug      string `json:"repo_slug,omitempty"`
	PullRequestID int    `json:"pull_request_id,omitempty"`
	Branch        string `json:"branch,omitempty"`
	// Inferred names the fields that were inferred rather than passed.
	Inferred []string `json:"inferred,omitempty"`
}

func (t Target) field(name string) (any, bool) {
	switch name {
	case "workspace":
		return t.Workspace, t.Workspace != ""
	case "repo_slug":
		return t.RepoSlug, t.RepoSlug != ""
	case "pull_request_id":
		return t.PullRequestID, t.PullRequestID != 0
	case "branch":
		return t.Branch, t.Branch != ""
	}
	return nil, false
}

// String describes the target, e.g. "acme/sample-repo pull request #1
// (branch feature/x; inferred workspace, repo_slug, pull_request_id)".
func (t Target) String() string {
	if t.Workspace == "" {
		return "no target"
	}
	s := t.Workspace + "/" + t.RepoSlug
	if t.PullRequestID != 0 {
		s += fmt.Sprintf(" pull request #%d", t.PullRequestID)
	}
	var extra []string
	if t.Branch != "" {
		extra = append(extra, "branch "+t.Branch)
	}
	if len(t.Inferred) > 0 {
		extra = append(extra, "inferred "+strings.Join(t.Inferred, ", "))
	}
	if len(extra) > 0 {
		s += " (" + strings.Join(extra, "; ") + ")"
	}
	return s
}

func (t Target) key() string {
	return fmt.Sprintf("%s/%s#%d@%s", t.Workspace, t.RepoSlug, t.PullRequestID, t.Branch)
}

// ErrNoTarget is wrapped by Run errors when the target is neither passed
// nor inferable.
var ErrNoTarget = errors.New("cannot infer the target")

// AmbiguousTargetError reports a branch with several open pull requests.
// Run never guesses; pass PullRequestID.
type AmbiguousTargetError struct {
	Branch     string
	Candidates []Candidate
}

// Candidate is one open pull request of an ambiguous branch.
type Candidate struct {
	ID     int
	Title  string
	Author string
}

func (e *AmbiguousTargetError) Error() string {
	parts := make([]string, len(e.Candidates))
	for i, c := range e.Candidates {
		parts[i] = fmt.Sprintf("#%d %q by %s", c.ID, c.Title, c.Author)
	}
	return fmt.Sprintf("branch %s has %d open pull requests (%s); pass pull_request_id", e.Branch, len(e.Candidates), strings.Join(parts, ", "))
}

// resolveTarget fills what args leave empty from the git checkout in dir
// and, for pull request targets, from the open pull request of the branch.
func (e *Engine) resolveTarget(ctx context.Context, kind string, args Args, trace *[]StepTrace) (Target, error) {
	t := Target{Workspace: args.Workspace, RepoSlug: args.RepoSlug, PullRequestID: args.PullRequestID, Branch: args.Branch}
	if kind == TargetNone {
		return Target{}, nil
	}
	needPR := kind == TargetPR && t.PullRequestID == 0
	needBranch := (kind == TargetRepo || needPR) && t.Branch == ""
	if t.Workspace == "" || t.RepoSlug == "" || needBranch {
		repo := gitcontext.Discover(e.deps.Dir)
		infer := func(dst *string, v, name string) {
			if *dst == "" && v != "" {
				*dst = v
				t.Inferred = append(t.Inferred, name)
			}
		}
		infer(&t.Workspace, repo.Workspace, "workspace")
		infer(&t.RepoSlug, repo.RepoSlug, "repo_slug")
		infer(&t.Branch, repo.Branch, "branch")
	}
	if t.Workspace == "" || t.RepoSlug == "" {
		return t, fmt.Errorf("%w: no Bitbucket origin remote (or BITBUCKET_WORKSPACE and BITBUCKET_REPO_SLUG); pass workspace and repo_slug", ErrNoTarget)
	}
	if !needPR {
		return t, nil
	}
	if t.Branch == "" {
		return t, fmt.Errorf("%w: no branch is checked out; pass pull_request_id or branch", ErrNoTarget)
	}
	id, err := e.findPullRequest(ctx, t, trace)
	if err != nil {
		return t, err
	}
	t.PullRequestID = id
	t.Inferred = append(t.Inferred, "pull_request_id")
	return t, nil
}

func (e *Engine) findPullRequest(ctx context.Context, t Target, trace *[]StepTrace) (int, error) {
	def := operationDef(e.listPRs)
	req, err := operation.Build(def, operation.Args{Values: map[string]operation.Arg{
		"workspace": operation.Value(t.Workspace),
		"repo_slug": operation.Value(t.RepoSlug),
	}}, operation.Options{})
	if err != nil {
		return 0, err
	}
	req.QueryParams["q"] = fmt.Sprintf(`source.branch.name="%s" AND state="OPEN"`, bbqlEscape.Replace(t.Branch))
	var out Output
	tr, err := traced(ctx, "target", kindOp, def.ID, func(ctx context.Context) (int, error) {
		var err error
		out, err = retrieve(ctx, e.deps.Client, def.ID, req, handlers.Budget{MaxItems: maxCandidates})
		return len(out.Items), err
	})
	*trace = append(*trace, tr)
	if err != nil {
		return 0, err
	}
	var candidates []Candidate
	for _, item := range out.Items {
		c := Candidate{}
		if v, ok := lookup(item, "id"); ok {
			c.ID, _ = strconv.Atoi(fmt.Sprint(v))
		}
		c.Title, _ = lookupString(item, "title")
		c.Author, _ = lookupString(item, "author.display_name")
		candidates = append(candidates, c)
	}
	switch len(candidates) {
	case 0:
		return 0, fmt.Errorf("%w: branch %s has no open pull request in %s/%s; pass pull_request_id", ErrNoTarget, t.Branch, t.Workspace, t.RepoSlug)
	case 1:
		if candidates[0].ID == 0 {
			return 0, fmt.Errorf("%s: pull request without an id", def.ID)
		}
		return candidates[0].ID, nil
	}
	return 0, &AmbiguousTargetError{Branch: t.Branch, Candidates: candidates}
}

var bbqlEscape = strings.NewReplacer(`\`, `\\`, `"`, `\"`)

func lookupString(item any, path string) (string, bool) {
	v, ok := lookup(item, path)
	s, isString := v.(string)
	return s, ok && isString
}

// requireClient fails before any request when there are no credentials.
func requireClient(c *client.BBClient) error {
	if c == nil {
		return fmt.Errorf("authentication error: %w", client.ErrNoCredentials)
	}
	return nil
}
