// Package gitcontext infers Bitbucket workspace and repository slug from the
// current directory's git remote URL. It checks environment variables first,
// then falls back to parsing the git config for the "origin" remote.
package gitcontext

import (
	"bufio"
	"net/url"
	"os"
	"path/filepath"
	"strings"
)

// InferDefaults returns workspace and repo slug values inferred from
// environment variables (BITBUCKET_WORKSPACE, BITBUCKET_REPO_SLUG) and
// the "origin" remote of the current directory's git repository.
//
// Precedence: environment variables > git remote URL.
// CLI flags (checked by the caller) take the highest precedence.
func InferDefaults() (workspace, repoSlug string) {
	r := Discover("")
	return r.Workspace, r.RepoSlug
}

// Repo is what the environment and the git checkout containing a directory
// say about the Bitbucket repository being worked on.
type Repo struct {
	// Root is the top directory of the checkout; "" outside a checkout.
	Root string
	// Workspace and RepoSlug come from BITBUCKET_WORKSPACE and
	// BITBUCKET_REPO_SLUG, else from the "origin" remote; "" when unknown.
	Workspace string
	RepoSlug  string
	// Branch is the checked-out branch; "" for a detached HEAD or outside a
	// checkout.
	Branch string
}

// Discover inspects the environment and the git checkout containing dir
// ("" for the current directory). Linked worktrees read the remote from the
// main repository's config and the branch from their own HEAD.
func Discover(dir string) Repo {
	r := Repo{
		Workspace: os.Getenv("BITBUCKET_WORKSPACE"),
		RepoSlug:  os.Getenv("BITBUCKET_REPO_SLUG"),
	}
	root, gitDir := findCheckout(dir)
	if gitDir == "" {
		return r
	}
	r.Root = root
	r.Branch = currentBranch(gitDir)
	if r.Workspace != "" && r.RepoSlug != "" {
		return r
	}
	ws, slug := ParseBitbucketURL(parseGitConfigRemoteURL(filepath.Join(commonDir(gitDir), "config"), "origin"))
	if r.Workspace == "" {
		r.Workspace = ws
	}
	if r.RepoSlug == "" {
		r.RepoSlug = slug
	}
	return r
}

// currentBranch reads the branch HEAD points to.
func currentBranch(gitDir string) string {
	data, err := os.ReadFile(filepath.Join(gitDir, "HEAD"))
	if err != nil {
		return ""
	}
	ref, ok := strings.CutPrefix(strings.TrimSpace(string(data)), "ref: refs/heads/")
	if !ok {
		return ""
	}
	return ref
}

// commonDir returns the directory holding the shared config of gitDir: the
// main repository's git directory for a linked worktree, else gitDir.
func commonDir(gitDir string) string {
	data, err := os.ReadFile(filepath.Join(gitDir, "commondir"))
	if err != nil {
		return gitDir
	}
	dir := strings.TrimSpace(string(data))
	if !filepath.IsAbs(dir) {
		dir = filepath.Join(gitDir, dir)
	}
	return filepath.Clean(dir)
}

// findGitDir walks up from the current working directory looking for a .git
// directory (or .git file for worktrees/submodules).
func findGitDir() string {
	return findGitDirFrom("")
}

// findGitDirFrom is findGitDir starting at dir ("" for the current
// directory).
func findGitDirFrom(dir string) string {
	_, gitDir := findCheckout(dir)
	return gitDir
}

// findCheckout walks up from dir ("" for the current directory) and returns
// the top directory of the checkout and its git directory.
func findCheckout(dir string) (root, gitDir string) {
	if dir == "" {
		wd, err := os.Getwd()
		if err != nil {
			return "", ""
		}
		dir = wd
	}
	dir, err := filepath.Abs(dir)
	if err != nil {
		return "", ""
	}

	for {
		gitPath := filepath.Join(dir, ".git")
		info, err := os.Stat(gitPath)
		if err == nil {
			if info.IsDir() {
				return dir, gitPath
			}
			// .git may be a file (worktrees/submodules) with "gitdir: <path>"
			if resolved := resolveGitFile(gitPath); resolved != "" {
				return dir, resolved
			}
		}

		parent := filepath.Dir(dir)
		if parent == dir {
			return "", ""
		}
		dir = parent
	}
}

// resolveGitFile reads a .git file (used by worktrees and submodules) and
// resolves the gitdir path it points to.
func resolveGitFile(path string) string {
	data, err := os.ReadFile(path)
	if err != nil {
		return ""
	}
	line := strings.TrimSpace(string(data))
	if !strings.HasPrefix(line, "gitdir: ") {
		return ""
	}
	gitdir := strings.TrimPrefix(line, "gitdir: ")
	if !filepath.IsAbs(gitdir) {
		gitdir = filepath.Join(filepath.Dir(path), gitdir)
	}
	if info, err := os.Stat(gitdir); err == nil && info.IsDir() {
		return gitdir
	}
	return ""
}

// parseGitConfigRemoteURL reads a git config file and extracts the URL for
// the named remote. It does minimal INI-style parsing — enough for standard
// git config files.
func parseGitConfigRemoteURL(configPath, remoteName string) string {
	f, err := os.Open(configPath)
	if err != nil {
		return ""
	}
	defer func() { _ = f.Close() }()

	scanner := bufio.NewScanner(f)
	inRemote := false
	target := `[remote "` + remoteName + `"]`

	for scanner.Scan() {
		line := strings.TrimSpace(scanner.Text())

		if line == target {
			inRemote = true
			continue
		}
		if inRemote {
			if strings.HasPrefix(line, "[") {
				return ""
			}
			if strings.HasPrefix(line, "url = ") {
				return strings.TrimPrefix(line, "url = ")
			}
		}
	}
	return ""
}

// ParseBitbucketURL extracts the workspace and repository slug from a
// Bitbucket remote URL. It supports:
//   - SSH:   git@bitbucket.org:workspace/repo.git
//   - HTTPS: https://bitbucket.org/workspace/repo.git
//   - HTTPS with user: https://user@bitbucket.org/workspace/repo.git
//
// Returns empty strings if the URL is not a recognised Bitbucket format.
func ParseBitbucketURL(rawURL string) (workspace, repoSlug string) {
	// SCP-style SSH format: git@bitbucket.org:workspace/repo.git
	if !strings.Contains(rawURL, "://") {
		parts := strings.SplitN(rawURL, ":", 2)
		if len(parts) == 2 {
			host := parts[0]
			if at := strings.LastIndex(host, "@"); at >= 0 {
				host = host[at+1:]
			}
			if host == "bitbucket.org" {
				return extractFromPath(parts[1])
			}
		}
		return "", ""
	}

	// Also handle ssh://git@bitbucket.org/workspace/repo.git and HTTPS forms.
	u, err := url.Parse(rawURL)
	if err != nil {
		return "", ""
	}

	host := u.Hostname()
	if host != "bitbucket.org" {
		return "", ""
	}
	return extractFromPath(u.Path)
}

// extractFromPath splits a "workspace/repo.git" path into workspace and slug.
func extractFromPath(path string) (workspace, repoSlug string) {
	path = strings.TrimSuffix(path, ".git")
	path = strings.TrimPrefix(path, "/")
	path = strings.TrimSuffix(path, "/")

	parts := strings.SplitN(path, "/", 3)
	if len(parts) < 2 || parts[0] == "" || parts[1] == "" {
		return "", ""
	}
	return parts[0], parts[1]
}
