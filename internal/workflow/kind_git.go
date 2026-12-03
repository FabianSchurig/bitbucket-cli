package workflow

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"

	"github.com/FabianSchurig/bitbucket-cli/internal/catalog"
	"github.com/FabianSchurig/bitbucket-cli/internal/gitcontext"
)

const (
	kindGit           = "git"
	gitActionStat     = "status"
	gitActionPush     = "push"
	gitActionCheckout = "checkout"
	defaultRemote     = "origin"
	maxSummaryFile    = 30
	maxLogCommits     = 20
)

// ErrDirtyWorktree is wrapped when an in-place git checkout is refused because
// the working tree has uncommitted changes.
var ErrDirtyWorktree = errors.New("working tree has uncommitted changes")

var jiraKeyPattern = regexp.MustCompile(`[A-Z]+-\d+`)

func init() {
	registerKind(kindGit, Kind{Compile: compileGit})
}

type gitConfig struct {
	Action       string `json:"action"`
	Remote       string `json:"remote"`
	Branch       string `json:"branch"`
	TargetBranch string `json:"target_branch"`
	SetUpstream  *bool  `json:"set_upstream"`
	Worktree     *bool  `json:"worktree"`
	WorktreeDir  string `json:"worktree_dir"`
}

// GitCheckoutOptions configures GitCheckout.
type GitCheckoutOptions struct {
	// Dir is the git working directory ("" for the current directory).
	Dir string
	// Remote is the git remote to fetch from (default "origin").
	Remote string
	// FetchURL pins the exact remote URL to fetch from (e.g. from a confirmed
	// workflow plan). When empty, the configured fetch URL of Remote is used.
	FetchURL string
	// Branch is the source branch name to fetch and check out.
	Branch string
	// ExpectedRepo, when non-empty ("workspace/repo_slug"), requires Remote's
	// Bitbucket URL to match this repository (catching fork PR mismatches).
	ExpectedRepo string
	// ExpectedCommit, when non-empty (full SHA or >=7-char prefix), verifies
	// the fetched revision matches before updating refs or checking out.
	ExpectedCommit string
	// Worktree creates a linked git worktree instead of switching the
	// current working tree.
	Worktree bool
	// WorktreeDir overrides the directory created when Worktree is true.
	// When empty, a sibling directory of the repository root is chosen.
	WorktreeDir string
	// Label is an optional suffix used when deriving WorktreeDir (e.g. "pr-42").
	Label string
}

// GitCheckoutResult describes the branch and location checked out by GitCheckout.
type GitCheckoutResult struct {
	Remote      string `json:"remote"`
	Branch      string `json:"branch"`
	Commit      string `json:"commit"`
	WorktreeDir string `json:"worktree_dir,omitempty"`
}

// compileGit compiles a local git step. Only a closed set of actions is
// allowed: "status" (read: branch, Jira key, ahead/behind, target branch,
// path+stat diff summaries), "push" (write: push branch to remote) and
// "checkout" (write: fetch branch from remote and check it out locally or
// into a worktree).
func compileGit(s *StepConfig) (*Step, error) {
	var cfg gitConfig
	if err := s.Decode(&cfg); err != nil {
		return nil, err
	}
	if cfg.Remote == "" {
		cfg.Remote = defaultRemote
	}
	if len(refs(cfg.Remote)) == 0 {
		if err := checkGitArg("remote", cfg.Remote); err != nil {
			return nil, err
		}
	}
	if cfg.Branch != "" && len(refs(cfg.Branch)) == 0 {
		if err := checkGitArg("branch", cfg.Branch); err != nil {
			return nil, err
		}
	}
	if cfg.TargetBranch != "" && len(refs(cfg.TargetBranch)) == 0 {
		if err := checkGitArg("target_branch", cfg.TargetBranch); err != nil {
			return nil, err
		}
	}
	if cfg.WorktreeDir != "" && len(refs(cfg.WorktreeDir)) == 0 {
		if strings.HasPrefix(strings.TrimSpace(cfg.WorktreeDir), "-") {
			return nil, fmt.Errorf("worktree_dir %q must not start with '-'", cfg.WorktreeDir)
		}
	}

	switch cfg.Action {
	case gitActionStat:
		if cfg.SetUpstream != nil {
			return nil, errors.New("git status does not accept set_upstream")
		}
		if cfg.Worktree != nil || cfg.WorktreeDir != "" {
			return nil, errors.New("git status does not accept worktree or worktree_dir")
		}
		return &Step{
			Tier:    catalog.TierRead,
			Explain: fmt.Sprintf("read local git status and diff stats (remote %s)", cfg.Remote),
			Run: func(ctx context.Context, in *Input) (Output, error) {
				return runGitStatus(ctx, cfg, in)
			},
		}, nil

	case gitActionPush:
		if cfg.TargetBranch != "" {
			return nil, errors.New("git push does not accept target_branch")
		}
		if cfg.Worktree != nil || cfg.WorktreeDir != "" {
			return nil, errors.New("git push does not accept worktree or worktree_dir")
		}
		setUpstream := true
		if cfg.SetUpstream != nil {
			setUpstream = *cfg.SetUpstream
		}
		explain := fmt.Sprintf("push branch to %s", cfg.Remote)
		if setUpstream {
			explain = fmt.Sprintf("push branch to %s (set upstream)", cfg.Remote)
		}
		return &Step{
			Tier:    catalog.TierWrite,
			Explain: explain,
			Plan: func(ctx context.Context, in *Input) ([]PlannedAction, error) {
				return planGitPush(ctx, s.ID, cfg, setUpstream, in)
			},
			Run: func(ctx context.Context, in *Input) (Output, error) {
				return runGitPush(ctx, cfg, setUpstream, in)
			},
		}, nil

	case gitActionCheckout:
		if cfg.TargetBranch != "" {
			return nil, errors.New("git checkout does not accept target_branch")
		}
		if cfg.SetUpstream != nil {
			return nil, errors.New("git checkout does not accept set_upstream")
		}
		if cfg.Branch == "" {
			return nil, errors.New("git checkout requires branch")
		}
		worktree := cfg.Worktree != nil && *cfg.Worktree
		explain := fmt.Sprintf("fetch branch from %s and check it out locally", cfg.Remote)
		if worktree {
			explain = fmt.Sprintf("fetch branch from %s and check it out in a new worktree", cfg.Remote)
		}
		return &Step{
			Tier:    catalog.TierWrite,
			Explain: explain,
			Plan: func(ctx context.Context, in *Input) ([]PlannedAction, error) {
				return planGitCheckout(ctx, s.ID, cfg, worktree, in)
			},
			Run: func(ctx context.Context, in *Input) (Output, error) {
				return runGitCheckout(ctx, cfg, worktree, in)
			},
		}, nil

	default:
		return nil, fmt.Errorf("action must be %q, %q or %q, got %q", gitActionStat, gitActionPush, gitActionCheckout, cfg.Action)
	}
}

func checkGitArg(name, val string) error {
	if strings.TrimSpace(val) == "" {
		return fmt.Errorf("%s must not be empty", name)
	}
	if strings.HasPrefix(val, "-") {
		return fmt.Errorf("%s %q must not start with '-'", name, val)
	}
	if strings.ContainsAny(val, " \t\r\n\x00") {
		return fmt.Errorf("%s %q must not contain whitespace", name, val)
	}
	return nil
}

func resolveOptionalString(in *Input, raw string) (string, error) {
	if raw == "" {
		return "", nil
	}
	v, err := in.Resolve(raw)
	if err != nil {
		return "", err
	}
	if v == nil {
		return "", nil
	}
	s, ok := v.(string)
	if !ok {
		return "", fmt.Errorf("expected a string, got %s", describe(v))
	}
	return strings.TrimSpace(s), nil
}

func runGitStatus(ctx context.Context, cfg gitConfig, in *Input) (Output, error) {
	remote, err := resolveOptionalString(in, cfg.Remote)
	if err != nil {
		return Output{}, err
	}
	if remote == "" {
		remote = defaultRemote
	}
	if err := checkGitArg("remote", remote); err != nil {
		return Output{}, err
	}

	branch, err := resolveOptionalString(in, cfg.Branch)
	if err != nil {
		return Output{}, err
	}
	if branch == "" {
		branch = in.Target.Branch
	}
	if branch == "" {
		if b, err := gitOutput(ctx, in.Dir, "symbolic-ref", "--short", "HEAD"); err == nil {
			branch = strings.TrimSpace(b)
		}
	}
	if branch != "" {
		if err := checkGitArg("branch", branch); err != nil {
			return Output{}, err
		}
	}

	targetBranch, err := resolveOptionalString(in, cfg.TargetBranch)
	if err != nil {
		return Output{}, err
	}
	if targetBranch == "" {
		targetBranch = fallbackTargetBranchFromSteps(in.From)
	}
	if targetBranch == "" {
		targetBranch = detectTargetBranch(ctx, in.Dir, remote)
	}
	if targetBranch != "" {
		if err := checkGitArg("target_branch", targetBranch); err != nil {
			return Output{}, err
		}
	}

	ref := "HEAD"
	if branch != "" && gitSucceeds(ctx, in.Dir, "show-ref", "--verify", "--quiet", "refs/heads/"+branch) {
		ref = "refs/heads/" + branch
	}
	head := ""
	if out, err := gitOutput(ctx, in.Dir, "rev-parse", "--verify", ref); err == nil {
		head = strings.TrimSpace(out)
	}

	upstream := ""
	if branch != "" {
		if out, err := gitOutput(ctx, in.Dir, "rev-parse", "--abbrev-ref", "--symbolic-full-name", branch+"@{upstream}"); err == nil {
			upstream = strings.TrimSpace(out)
		}
	}

	targetRef := resolveTargetRef(ctx, in.Dir, remote, targetBranch)
	compareBase := upstream
	if compareBase == "" {
		compareBase = targetRef
	}
	ahead, behind := 0, 0
	if head != "" && compareBase != "" {
		ahead, behind = aheadBehind(ctx, in.Dir, compareBase, ref)
	}

	dirty, uncommittedSummary, err := summarizeUncommitted(ctx, in.Dir, head != "")
	if err != nil {
		return Output{}, err
	}

	diffSummary := ""
	var commits []any
	if head != "" && targetRef != "" && branch != targetBranch {
		diffSummary = summarizeCommittedDiff(ctx, in.Dir, targetRef, ref)
		commits = summarizeCommits(ctx, in.Dir, targetRef, ref)
	}

	var targetBranchVal any
	if targetBranch != "" {
		targetBranchVal = targetBranch
	}

	item := map[string]any{
		"branch":              branch,
		"jira_key":            jiraKeyPattern.FindString(branch),
		"target_branch":       targetBranchVal,
		"head":                head,
		"remote":              remote,
		"upstream":            upstream,
		"ahead":               ahead,
		"behind":              behind,
		"dirty":               dirty,
		"uncommitted_summary": uncommittedSummary,
		"diff_summary":        diffSummary,
		"commits":             commits,
	}
	return Output{Items: []any{item}}, nil
}

func planGitPush(ctx context.Context, stepID string, cfg gitConfig, setUpstream bool, in *Input) ([]PlannedAction, error) {
	remote, pushURLs, branch, sha, err := resolveGitPush(ctx, cfg, in)
	if err != nil {
		return nil, err
	}
	cmdStr := fmt.Sprintf("git push %s %s", remote, branch)
	if setUpstream {
		cmdStr = fmt.Sprintf("git push -u %s %s", remote, branch)
	}
	return []PlannedAction{{
		Step:     stepID,
		Kind:     kindGit,
		Command:  cmdStr,
		Remote:   remote,
		PushURLs: pushURLs,
		Branch:   branch,
		Commit:   sha,
	}}, nil
}

func runGitPush(ctx context.Context, cfg gitConfig, setUpstream bool, in *Input) (Output, error) {
	var remote, branch, sha string
	var pushURLs []string
	if len(in.Planned) == 1 && in.Planned[0].Commit != "" && len(in.Planned[0].PushURLs) > 0 {
		p := in.Planned[0]
		remote, pushURLs, branch, sha = p.Remote, p.PushURLs, p.Branch, p.Commit
	} else {
		var err error
		remote, pushURLs, branch, sha, err = resolveGitPush(ctx, cfg, in)
		if err != nil {
			return Output{}, err
		}
	}
	refspec := sha + ":refs/heads/" + branch
	for _, pushURL := range pushURLs {
		if _, err := gitOutput(ctx, in.Dir, "push", "--", pushURL, refspec); err != nil {
			return Output{}, err
		}
	}
	if setUpstream && remote != "" {
		if _, err := gitOutput(ctx, in.Dir, "update-ref", "refs/remotes/"+remote+"/"+branch, sha); err != nil {
			return Output{}, err
		}
		if _, err := gitOutput(ctx, in.Dir, "config", "branch."+branch+".remote", remote); err != nil {
			return Output{}, err
		}
		if _, err := gitOutput(ctx, in.Dir, "config", "branch."+branch+".merge", "refs/heads/"+branch); err != nil {
			return Output{}, err
		}
	}
	return Output{Items: []any{map[string]any{
		"remote":    remote,
		"push_urls": pushURLs,
		"branch":    branch,
		"commit":    sha,
		"pushed":    true,
	}}}, nil
}

func resolveGitPush(ctx context.Context, cfg gitConfig, in *Input) (remote string, pushURLs []string, branch, sha string, err error) {
	remote, err = resolveOptionalString(in, cfg.Remote)
	if err != nil {
		return "", nil, "", "", err
	}
	if remote == "" {
		remote = defaultRemote
	}
	if err := checkGitArg("remote", remote); err != nil {
		return "", nil, "", "", err
	}
	urlsOut, err := gitOutput(ctx, in.Dir, "remote", "get-url", "--push", "--all", "--", remote)
	if err != nil {
		return "", nil, "", "", fmt.Errorf("remote %q push URL: %w", remote, err)
	}
	for _, line := range strings.Split(strings.TrimSpace(urlsOut), "\n") {
		u := strings.TrimSpace(line)
		if u == "" {
			continue
		}
		if strings.HasPrefix(u, "-") {
			return "", nil, "", "", fmt.Errorf("remote %q push URL %q must not start with '-'", remote, u)
		}
		pushURLs = append(pushURLs, u)
	}
	if len(pushURLs) == 0 {
		return "", nil, "", "", fmt.Errorf("remote %q has no push URL", remote)
	}
	branch, err = resolveOptionalString(in, cfg.Branch)
	if err != nil {
		return "", nil, "", "", err
	}
	if branch == "" {
		branch = in.Target.Branch
	}
	if branch == "" {
		if b, err := gitOutput(ctx, in.Dir, "symbolic-ref", "--short", "HEAD"); err == nil {
			branch = strings.TrimSpace(b)
		}
	}
	if branch == "" {
		return "", nil, "", "", errors.New("cannot push: no branch is checked out; checkout a branch or pass branch")
	}
	if err := checkGitArg("branch", branch); err != nil {
		return "", nil, "", "", err
	}
	out, err := gitOutput(ctx, in.Dir, "rev-parse", "--verify", "refs/heads/"+branch)
	if err != nil {
		return "", nil, "", "", fmt.Errorf("branch %q does not exist locally: %w", branch, err)
	}
	return remote, pushURLs, branch, strings.TrimSpace(out), nil
}

// GitCheckout fetches opts.Branch from opts.Remote (default "origin") and
// checks it out locally, or into a new linked worktree when opts.Worktree is
// true. In-place checkouts refuse when the working tree has uncommitted
// changes (wrapping ErrDirtyWorktree). When opts.ExpectedRepo or
// opts.ExpectedCommit are set, they are validated before modifying local refs
// or the working tree.
func GitCheckout(ctx context.Context, opts GitCheckoutOptions) (GitCheckoutResult, error) {
	resolved, err := resolveGitCheckout(ctx, opts)
	if err != nil {
		return GitCheckoutResult{}, err
	}

	if _, err := gitOutput(ctx, resolved.topLevel, "fetch", "--", resolved.fetchURL, "refs/heads/"+resolved.branch); err != nil {
		return GitCheckoutResult{}, fmt.Errorf("fetching branch %q from %s: %w", resolved.branch, resolved.remote, err)
	}
	commitOut, err := gitOutput(ctx, resolved.topLevel, "rev-parse", "--verify", "FETCH_HEAD")
	if err != nil {
		return GitCheckoutResult{}, fmt.Errorf("resolving fetched commit for %s: %w", resolved.branch, err)
	}
	commit := strings.TrimSpace(commitOut)
	if !commitMatches(commit, opts.ExpectedCommit) {
		return GitCheckoutResult{}, fmt.Errorf("fetched %s/%s is at %s, expected commit %s",
			resolved.remote, resolved.branch, commit, strings.TrimSpace(opts.ExpectedCommit))
	}

	remoteRef := "refs/remotes/" + resolved.remote + "/" + resolved.branch
	if _, err := gitOutput(ctx, resolved.topLevel, "update-ref", remoteRef, commit); err != nil {
		return GitCheckoutResult{}, fmt.Errorf("updating remote ref %s: %w", remoteRef, err)
	}

	localRef := "refs/heads/" + resolved.branch
	localExists := gitSucceeds(ctx, resolved.topLevel, "show-ref", "--verify", "--quiet", localRef)
	if localExists {
		behindOrSame := gitSucceeds(ctx, resolved.topLevel, "merge-base", "--is-ancestor", localRef, remoteRef)
		aheadOrSame := gitSucceeds(ctx, resolved.topLevel, "merge-base", "--is-ancestor", remoteRef, localRef)
		if !behindOrSame && !aheadOrSame {
			return GitCheckoutResult{}, fmt.Errorf("local branch %q has diverged from %s/%s; reconcile it before checking out",
				resolved.branch, resolved.remote, resolved.branch)
		}
	}

	if opts.Worktree {
		if !localExists {
			if _, err := gitOutput(ctx, resolved.topLevel, "worktree", "add", "--track", "-b", resolved.branch, "--", resolved.worktreeDir, remoteRef); err != nil {
				return GitCheckoutResult{}, err
			}
		} else {
			if _, err := gitOutput(ctx, resolved.topLevel, "worktree", "add", "--", resolved.worktreeDir, resolved.branch); err != nil {
				return GitCheckoutResult{}, err
			}
			if _, err := gitOutput(ctx, resolved.worktreeDir, "merge", "--ff-only", remoteRef); err != nil {
				return GitCheckoutResult{}, fmt.Errorf("fast-forwarding %q to %s/%s: %w", resolved.branch, resolved.remote, resolved.branch, err)
			}
		}
		if headOut, err := gitOutput(ctx, resolved.worktreeDir, "rev-parse", "--verify", "HEAD"); err == nil {
			commit = strings.TrimSpace(headOut)
		}
		return GitCheckoutResult{
			Remote:      resolved.remote,
			Branch:      resolved.branch,
			Commit:      commit,
			WorktreeDir: resolved.worktreeDir,
		}, nil
	}

	if !localExists {
		if _, err := gitOutput(ctx, resolved.topLevel, "checkout", "--track", "-b", resolved.branch, remoteRef); err != nil {
			return GitCheckoutResult{}, err
		}
	} else {
		if _, err := gitOutput(ctx, resolved.topLevel, "checkout", resolved.branch); err != nil {
			return GitCheckoutResult{}, err
		}
		if _, err := gitOutput(ctx, resolved.topLevel, "merge", "--ff-only", remoteRef); err != nil {
			return GitCheckoutResult{}, fmt.Errorf("fast-forwarding %q to %s/%s: %w", resolved.branch, resolved.remote, resolved.branch, err)
		}
	}
	if headOut, err := gitOutput(ctx, resolved.topLevel, "rev-parse", "--verify", "HEAD"); err == nil {
		commit = strings.TrimSpace(headOut)
	}
	return GitCheckoutResult{
		Remote: resolved.remote,
		Branch: resolved.branch,
		Commit: commit,
	}, nil
}

func commitMatches(actual, expected string) bool {
	expected = strings.ToLower(strings.TrimSpace(expected))
	if expected == "" {
		return true
	}
	actual = strings.ToLower(strings.TrimSpace(actual))
	if actual == expected {
		return true
	}
	return len(expected) >= 7 && strings.HasPrefix(actual, expected)
}

type resolvedCheckout struct {
	topLevel    string
	remote      string
	fetchURL    string
	branch      string
	worktreeDir string
}

func resolveGitCheckout(ctx context.Context, opts GitCheckoutOptions) (resolvedCheckout, error) {
	remote := strings.TrimSpace(opts.Remote)
	if remote == "" {
		remote = defaultRemote
	}
	if err := checkGitArg("remote", remote); err != nil {
		return resolvedCheckout{}, err
	}
	branch := strings.TrimSpace(opts.Branch)
	if err := checkGitArg("branch", branch); err != nil {
		return resolvedCheckout{}, err
	}
	if _, err := gitOutput(ctx, opts.Dir, "check-ref-format", "refs/heads/"+branch); err != nil {
		return resolvedCheckout{}, fmt.Errorf("invalid branch name %q: %w", branch, err)
	}

	topOut, err := gitOutput(ctx, opts.Dir, "rev-parse", "--show-toplevel")
	if err != nil {
		return resolvedCheckout{}, fmt.Errorf("not inside a git repository: %w", err)
	}
	topLevel := strings.TrimSpace(topOut)

	fetchURL := strings.TrimSpace(opts.FetchURL)
	if fetchURL == "" {
		uOut, err := gitOutput(ctx, topLevel, "remote", "get-url", "--", remote)
		if err != nil {
			return resolvedCheckout{}, fmt.Errorf("remote %q not found: %w", remote, err)
		}
		fetchURL = strings.TrimSpace(uOut)
	}
	if fetchURL == "" {
		return resolvedCheckout{}, fmt.Errorf("remote %q has no fetch URL", remote)
	}
	if strings.HasPrefix(fetchURL, "-") {
		return resolvedCheckout{}, fmt.Errorf("remote %q fetch URL %q must not start with '-'", remote, fetchURL)
	}

	if expectedRepo := strings.TrimSpace(opts.ExpectedRepo); expectedRepo != "" {
		rawURL, _ := gitOutput(ctx, topLevel, "config", "--get", "remote."+remote+".url")
		ws, slug := gitcontext.ParseBitbucketURL(strings.TrimSpace(rawURL))
		if ws == "" || slug == "" {
			ws, slug = gitcontext.ParseBitbucketURL(fetchURL)
		}
		if ws != "" && slug != "" && !strings.EqualFold(ws+"/"+slug, expectedRepo) {
			return resolvedCheckout{}, fmt.Errorf("remote %q points to %s/%s, but pull request source repository is %s; add a remote for the source repository and pass --remote",
				remote, ws, slug, expectedRepo)
		}
	}

	if !opts.Worktree {
		hasHead := gitSucceeds(ctx, topLevel, "rev-parse", "--verify", "HEAD")
		dirty, summary, err := summarizeUncommitted(ctx, topLevel, hasHead)
		if err != nil {
			return resolvedCheckout{}, err
		}
		if dirty {
			return resolvedCheckout{}, fmt.Errorf("cannot checkout %q: %w (%s); commit or stash your changes, or pass --worktree",
				branch, ErrDirtyWorktree, summary)
		}
		return resolvedCheckout{topLevel: topLevel, remote: remote, fetchURL: fetchURL, branch: branch}, nil
	}

	wtDir := strings.TrimSpace(opts.WorktreeDir)
	if wtDir != "" {
		if strings.HasPrefix(wtDir, "-") {
			return resolvedCheckout{}, fmt.Errorf("worktree directory %q must not start with '-'", wtDir)
		}
		if !filepath.IsAbs(wtDir) {
			base := opts.Dir
			if base == "" {
				var wdErr error
				base, wdErr = os.Getwd()
				if wdErr != nil {
					return resolvedCheckout{}, wdErr
				}
			}
			wtDir = filepath.Join(base, wtDir)
		}
		wtDir = filepath.Clean(wtDir)
	} else {
		suffix := sanitizeWorktreeSuffix(opts.Label)
		if suffix == "" {
			suffix = sanitizeWorktreeSuffix(branch)
		}
		wtDir = filepath.Join(filepath.Dir(topLevel), filepath.Base(topLevel)+"-"+suffix)
	}
	if _, err := os.Stat(wtDir); err == nil {
		return resolvedCheckout{}, fmt.Errorf("worktree directory %q already exists; remove it or pass --worktree-dir", wtDir)
	} else if !errors.Is(err, os.ErrNotExist) {
		return resolvedCheckout{}, fmt.Errorf("checking worktree directory %q: %w", wtDir, err)
	}
	return resolvedCheckout{topLevel: topLevel, remote: remote, fetchURL: fetchURL, branch: branch, worktreeDir: wtDir}, nil
}

func resolveRemoteBranchCommit(ctx context.Context, dir, fetchURL, branch string) (string, error) {
	ref := "refs/heads/" + branch
	out, err := gitOutput(ctx, dir, "ls-remote", "--heads", "--", fetchURL, ref)
	if err != nil {
		return "", fmt.Errorf("inspecting %s on %s: %w", branch, fetchURL, err)
	}
	for _, line := range strings.Split(strings.TrimSpace(out), "\n") {
		fields := strings.Fields(line)
		if len(fields) >= 2 && fields[1] == ref {
			return fields[0], nil
		}
	}
	return "", fmt.Errorf("branch %q not found on %s", branch, fetchURL)
}

func sanitizeWorktreeSuffix(s string) string {
	s = strings.TrimSpace(s)
	if s == "" {
		return ""
	}
	var b strings.Builder
	prevDash := false
	for _, r := range s {
		if (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') || r == '_' || r == '-' {
			b.WriteRune(r)
			prevDash = r == '-'
		} else if !prevDash {
			b.WriteByte('-')
			prevDash = true
		}
	}
	out := strings.Trim(b.String(), "-")
	if out == "" {
		return "branch"
	}
	return out
}

func resolveGitCheckoutStep(ctx context.Context, cfg gitConfig, worktree bool, in *Input) (GitCheckoutOptions, resolvedCheckout, error) {
	remote, err := resolveOptionalString(in, cfg.Remote)
	if err != nil {
		return GitCheckoutOptions{}, resolvedCheckout{}, err
	}
	branch, err := resolveOptionalString(in, cfg.Branch)
	if err != nil {
		return GitCheckoutOptions{}, resolvedCheckout{}, err
	}
	wtDir, err := resolveOptionalString(in, cfg.WorktreeDir)
	if err != nil {
		return GitCheckoutOptions{}, resolvedCheckout{}, err
	}
	opts := GitCheckoutOptions{
		Dir:         in.Dir,
		Remote:      remote,
		Branch:      branch,
		Worktree:    worktree,
		WorktreeDir: wtDir,
	}
	resolved, err := resolveGitCheckout(ctx, opts)
	return opts, resolved, err
}

func planGitCheckout(ctx context.Context, stepID string, cfg gitConfig, worktree bool, in *Input) ([]PlannedAction, error) {
	_, resolved, err := resolveGitCheckoutStep(ctx, cfg, worktree, in)
	if err != nil {
		return nil, err
	}
	sha, err := resolveRemoteBranchCommit(ctx, resolved.topLevel, resolved.fetchURL, resolved.branch)
	if err != nil {
		return nil, err
	}
	cmdStr := fmt.Sprintf("git fetch %s %s && git checkout %s", resolved.remote, resolved.branch, resolved.branch)
	if worktree {
		cmdStr = fmt.Sprintf("git fetch %s %s && git worktree add %s %s", resolved.remote, resolved.branch, resolved.worktreeDir, resolved.branch)
	}
	return []PlannedAction{{
		Step:     stepID,
		Kind:     kindGit,
		Command:  cmdStr,
		Remote:   resolved.remote,
		FetchURL: resolved.fetchURL,
		Branch:   resolved.branch,
		Commit:   sha,
	}}, nil
}

func runGitCheckout(ctx context.Context, cfg gitConfig, worktree bool, in *Input) (Output, error) {
	opts, _, err := resolveGitCheckoutStep(ctx, cfg, worktree, in)
	if err != nil {
		return Output{}, err
	}
	if len(in.Planned) == 1 {
		p := in.Planned[0]
		if p.FetchURL != "" {
			opts.FetchURL = p.FetchURL
		}
		if p.Commit != "" {
			opts.ExpectedCommit = p.Commit
		}
	}
	res, err := GitCheckout(ctx, opts)
	if err != nil {
		return Output{}, err
	}
	item := map[string]any{
		"remote": res.Remote,
		"branch": res.Branch,
		"commit": res.Commit,
	}
	if res.WorktreeDir != "" {
		item["worktree_dir"] = res.WorktreeDir
	}
	return Output{Items: []any{item}}, nil
}

func fallbackTargetBranchFromSteps(from [][]any) string {
	for _, items := range from {
		if len(items) == 0 {
			continue
		}
		if v, ok := lookupString(items[0], "mainbranch.name"); ok && strings.TrimSpace(v) != "" {
			return strings.TrimSpace(v)
		}
	}
	return ""
}

func detectTargetBranch(ctx context.Context, dir, remote string) string {
	if out, err := gitOutput(ctx, dir, "symbolic-ref", "--short", "refs/remotes/"+remote+"/HEAD"); err == nil {
		name := strings.TrimSpace(out)
		if stripped, ok := strings.CutPrefix(name, remote+"/"); ok && stripped != "" {
			return stripped
		}
	}
	for _, candidate := range []string{"main", "master"} {
		if gitSucceeds(ctx, dir, "show-ref", "--verify", "--quiet", "refs/remotes/"+remote+"/"+candidate) {
			return candidate
		}
	}
	for _, candidate := range []string{"main", "master"} {
		if gitSucceeds(ctx, dir, "show-ref", "--verify", "--quiet", "refs/heads/"+candidate) {
			return candidate
		}
	}
	return ""
}

func resolveTargetRef(ctx context.Context, dir, remote, targetBranch string) string {
	if targetBranch == "" {
		return ""
	}
	remoteRef := "refs/remotes/" + remote + "/" + targetBranch
	if gitSucceeds(ctx, dir, "show-ref", "--verify", "--quiet", remoteRef) {
		return remote + "/" + targetBranch
	}
	if gitSucceeds(ctx, dir, "show-ref", "--verify", "--quiet", "refs/heads/"+targetBranch) {
		return targetBranch
	}
	return ""
}

func aheadBehind(ctx context.Context, dir, base, ref string) (ahead, behind int) {
	out, err := gitOutput(ctx, dir, "rev-list", "--left-right", "--count", base+"..."+ref)
	if err != nil {
		return 0, 0
	}
	fields := strings.Fields(out)
	if len(fields) != 2 {
		return 0, 0
	}
	behind, _ = strconv.Atoi(fields[0])
	ahead, _ = strconv.Atoi(fields[1])
	return ahead, behind
}

// summarizeUncommitted returns paths and line-count stats for uncommitted
// changes only — never raw diff hunks or file contents.
func summarizeUncommitted(ctx context.Context, dir string, hasHead bool) (bool, string, error) {
	statusOut, err := gitOutput(ctx, dir, "status", "--porcelain=v1")
	if err != nil {
		return false, "", err
	}
	rawLines := strings.Split(strings.TrimRight(statusOut, "\r\n"), "\n")
	var tracked, untracked []string
	for _, line := range rawLines {
		if len(line) < 4 {
			continue
		}
		code := line[:2]
		path := strings.TrimSpace(line[3:])
		if code == "??" {
			untracked = append(untracked, path)
		} else {
			tracked = append(tracked, path)
		}
	}
	if len(tracked) == 0 && len(untracked) == 0 {
		return false, "clean", nil
	}

	stats := map[string]string{}
	if hasHead {
		if out, err := gitOutput(ctx, dir, "diff", "--numstat", "HEAD"); err == nil {
			parseNumstat(out, stats)
		}
	} else {
		if out, err := gitOutput(ctx, dir, "diff", "--cached", "--numstat"); err == nil {
			parseNumstat(out, stats)
		}
		if out, err := gitOutput(ctx, dir, "diff", "--numstat"); err == nil {
			parseNumstat(out, stats)
		}
	}

	var entries []string
	for _, p := range tracked {
		if st, ok := stats[p]; ok {
			entries = append(entries, fmt.Sprintf("%s (%s)", p, st))
		} else {
			entries = append(entries, p)
		}
	}
	for _, p := range untracked {
		entries = append(entries, fmt.Sprintf("%s (untracked)", p))
	}

	var counts []string
	if len(tracked) > 0 {
		counts = append(counts, fmt.Sprintf("%d modified", len(tracked)))
	}
	if len(untracked) > 0 {
		counts = append(counts, fmt.Sprintf("%d untracked", len(untracked)))
	}
	return true, strings.Join(counts, ", ") + ": " + joinCapped(entries, maxSummaryFile), nil
}

func summarizeCommittedDiff(ctx context.Context, dir, base, ref string) string {
	out, err := gitOutput(ctx, dir, "diff", "--numstat", base+"..."+ref)
	if err != nil {
		return ""
	}
	var entries []string
	for _, line := range strings.Split(strings.TrimSpace(out), "\n") {
		if line == "" {
			continue
		}
		parts := strings.SplitN(line, "\t", 3)
		if len(parts) != 3 {
			continue
		}
		entries = append(entries, fmt.Sprintf("%s (%s)", parts[2], formatStat(parts[0], parts[1])))
	}
	if len(entries) == 0 {
		return "no committed file changes vs " + base
	}
	return fmt.Sprintf("%d files: %s", len(entries), joinCapped(entries, maxSummaryFile))
}

func summarizeCommits(ctx context.Context, dir, base, ref string) []any {
	out, err := gitOutput(ctx, dir, "log", "--format=%h%x00%s", "-n", strconv.Itoa(maxLogCommits), base+".."+ref)
	if err != nil {
		return nil
	}
	var commits []any
	for _, line := range strings.Split(strings.TrimRight(out, "\r\n"), "\n") {
		if line == "" {
			continue
		}
		hash, subject, ok := strings.Cut(line, "\x00")
		if !ok {
			continue
		}
		commits = append(commits, map[string]any{
			"hash":    strings.TrimSpace(hash),
			"subject": strings.TrimSpace(subject),
		})
	}
	return commits
}

func parseNumstat(out string, dst map[string]string) {
	for _, line := range strings.Split(strings.TrimSpace(out), "\n") {
		if line == "" {
			continue
		}
		parts := strings.SplitN(line, "\t", 3)
		if len(parts) != 3 {
			continue
		}
		dst[parts[2]] = formatStat(parts[0], parts[1])
	}
}

func formatStat(added, deleted string) string {
	if added == "-" || deleted == "-" {
		return "binary"
	}
	return fmt.Sprintf("+%s/-%s", added, deleted)
}

func joinCapped(items []string, limit int) string {
	if len(items) <= limit {
		return strings.Join(items, ", ")
	}
	return fmt.Sprintf("%s (+%d more)", strings.Join(items[:limit], ", "), len(items)-limit)
}

// gitCommand builds an exec.Cmd for git using an absolute executable path
// resolved via exec.LookPath, avoiding bare PATH lookups at command execution
// time and rejecting relative paths even when GODEBUG=execerrdot=0 is set.
func gitCommand(ctx context.Context, dir string, args ...string) (*exec.Cmd, error) {
	bin, err := exec.LookPath("git")
	if err != nil {
		return nil, fmt.Errorf("resolve git executable: %w", err)
	}
	if err := requireAbsoluteExecutable(bin); err != nil {
		return nil, err
	}
	cmd := exec.CommandContext(ctx, bin, args...)
	if dir != "" {
		cmd.Dir = dir
	}
	return cmd, nil
}

func requireAbsoluteExecutable(bin string) error {
	if !filepath.IsAbs(bin) {
		return fmt.Errorf("resolve git executable %q: %w", bin, exec.ErrDot)
	}
	return nil
}

func gitOutput(ctx context.Context, dir string, args ...string) (string, error) {
	cmd, err := gitCommand(ctx, dir, args...)
	if err != nil {
		return "", fmt.Errorf("git %s: %w", strings.Join(args, " "), err)
	}
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		msg := strings.TrimSpace(stderr.String())
		if msg == "" {
			msg = err.Error()
		}
		return "", fmt.Errorf("git %s: %s", strings.Join(args, " "), msg)
	}
	return stdout.String(), nil
}

func gitSucceeds(ctx context.Context, dir string, args ...string) bool {
	_, err := gitOutput(ctx, dir, args...)
	return err == nil
}
