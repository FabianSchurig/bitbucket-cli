package workflow

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"unicode"

	"github.com/FabianSchurig/bitbucket-cli/internal/gitcontext"
)

// AnchorConfidence describes how accurately a remote review comment's file
// and line mapped onto the current local working tree.
type AnchorConfidence string

const (
	// ConfidenceExact means the file and line are unchanged at the same line
	// number (possibly at a new path after a rename).
	ConfidenceExact AnchorConfidence = "exact"
	// ConfidenceShifted means the commented line itself is untouched, moved by
	// Delta lines because of insertions or deletions above it.
	ConfidenceShifted AnchorConfidence = "shifted"
	// ConfidenceFuzzy means the line or its surrounding block was edited in
	// place; Line points to the closest matching line in the replacement hunk.
	ConfidenceFuzzy AnchorConfidence = "fuzzy"
	// ConfidenceLost means the anchor could not be mapped locally (file or line
	// deleted, binary change, missing commit, or out-of-range line).
	ConfidenceLost AnchorConfidence = "lost"
)

// ErrUnsafePath is returned by AnchorMapper.Map when a path is absolute,
// contains path traversal segments, or escapes the repository root.
var ErrUnsafePath = errors.New("unsafe repository path")

// Anchor is the mapped location of a review comment in the local working tree.
type Anchor struct {
	Path       string
	Line       int
	Confidence AnchorConfidence
	// Delta is Line - originalLine when the anchor shifted (or moved within a
	// fuzzy hunk).
	Delta int
	// Renamed reports whether the file moved from its original path.
	Renamed bool
	// Reason explains fuzzy or lost anchors (e.g. "file deleted", "line deleted",
	// "lines rewritten", "commit not found locally").
	Reason string
}

// AnchorMapper maps a (path, line) from a remote commit onto the current local
// working tree. Passing line == 0 maps a file-level anchor (follows renames
// and detects deletion without checking a line number).
type AnchorMapper interface {
	Map(ctx context.Context, filePath string, line int, fromCommit string) (Anchor, error)
}

// FeedbackHandle is a stateless reference to the pull request and source commit
// inspected by apply_pr_feedback, so a follow-up workflow can resolve threads
// against the same pull request without server-side state.
type FeedbackHandle struct {
	Workspace     string
	RepoSlug      string
	PullRequestID int
	Commit        string
}

// String formats h as "<workspace>/<repo_slug>#<pull_request_id>@<commit>".
func (h FeedbackHandle) String() string {
	return fmt.Sprintf("%s/%s#%d@%s", h.Workspace, h.RepoSlug, h.PullRequestID, h.Commit)
}

// ParseFeedbackHandle parses a handle produced by FeedbackHandle.String.
func ParseFeedbackHandle(raw string) (FeedbackHandle, error) {
	raw = strings.TrimSpace(raw)
	repoPart, rest, ok := strings.Cut(raw, "#")
	if !ok {
		return FeedbackHandle{}, fmt.Errorf("invalid feedback handle %q: expected workspace/repo#id@commit", raw)
	}
	ws, slug, ok := strings.Cut(repoPart, "/")
	if !ok || ws == "" || slug == "" || strings.Contains(slug, "/") {
		return FeedbackHandle{}, fmt.Errorf("invalid feedback handle %q: invalid workspace/repo", raw)
	}
	idStr, commit, ok := strings.Cut(rest, "@")
	if !ok || idStr == "" || commit == "" {
		return FeedbackHandle{}, fmt.Errorf("invalid feedback handle %q: expected #id@commit", raw)
	}
	id, err := strconv.Atoi(idStr)
	if err != nil || id <= 0 {
		return FeedbackHandle{}, fmt.Errorf("invalid feedback handle %q: invalid pull request id", raw)
	}
	if !isSafeGitRef(commit) {
		return FeedbackHandle{}, fmt.Errorf("invalid feedback handle %q: invalid commit", raw)
	}
	return FeedbackHandle{
		Workspace:     ws,
		RepoSlug:      slug,
		PullRequestID: id,
		Commit:        commit,
	}, nil
}

// GitAnchorMapper implements AnchorMapper using local git diffs.
//
// It composes committed changes (git diff -M -U0 <fromCommit> HEAD) with
// uncommitted working-tree changes (git diff -M -U0 HEAD), caching parsed
// diffs for the lifetime of the mapper (one workflow run).
type GitAnchorMapper struct {
	dir string

	mu            sync.Mutex
	rootResolved  bool
	repoRoot      string
	repoRootReal  string
	headResolved  bool
	headSHA       string
	headErr       bool
	commitCache   map[string]resolvedCommit
	stage1Cache   map[string]map[string]*fileDiffEntry
	worktreeReady bool
	worktreeDiff  map[string]*fileDiffEntry
	worktreeErr   error
}

type resolvedCommit struct {
	sha   string
	found bool
}

// NewGitAnchorMapper creates a GitAnchorMapper for the git checkout containing
// dir ("" uses the current working directory).
func NewGitAnchorMapper(dir string) *GitAnchorMapper {
	return &GitAnchorMapper{
		dir:         dir,
		commitCache: map[string]resolvedCommit{},
		stage1Cache: map[string]map[string]*fileDiffEntry{},
	}
}

// InCheckout reports whether dir is inside a local git checkout.
func (m *GitAnchorMapper) InCheckout() bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.ensureRoot() != ""
}

// Map maps (filePath, line) from fromCommit onto the current local working tree.
func (m *GitAnchorMapper) Map(ctx context.Context, filePath string, line int, fromCommit string) (Anchor, error) {
	if err := ctx.Err(); err != nil {
		return Anchor{}, err
	}
	cleanPath, err := sanitizeRepoPath(filePath)
	if err != nil {
		return Anchor{}, err
	}
	if line < 0 {
		return Anchor{Path: cleanPath, Confidence: ConfidenceLost, Reason: "invalid line number"}, nil
	}

	m.mu.Lock()
	defer m.mu.Unlock()

	root := m.ensureRoot()
	if root == "" {
		return Anchor{Path: cleanPath, Confidence: ConfidenceLost, Reason: "not in a git checkout"}, nil
	}
	if strings.TrimSpace(fromCommit) == "" {
		return Anchor{Path: cleanPath, Confidence: ConfidenceLost, Reason: "source commit unknown"}, nil
	}
	if !isSafeGitRef(fromCommit) {
		return Anchor{Path: cleanPath, Confidence: ConfidenceLost, Reason: "invalid commit reference"}, nil
	}

	headSHA, headOK, err := m.resolveHead(ctx)
	if err != nil {
		return Anchor{}, err
	}
	if !headOK {
		return Anchor{Path: cleanPath, Confidence: ConfidenceLost, Reason: "HEAD commit not found"}, nil
	}

	fromSHA, fromOK, err := m.resolveCommit(ctx, fromCommit)
	if err != nil {
		return Anchor{}, err
	}
	if !fromOK {
		return Anchor{Path: cleanPath, Confidence: ConfidenceLost, Reason: "commit not found locally"}, nil
	}

	// Stage 1: committed changes from fromCommit to HEAD.
	cur := Anchor{Path: cleanPath, Line: line, Confidence: ConfidenceExact}
	if fromSHA != headSHA {
		s1Diff, err := m.diffFromCommitToHead(ctx, fromSHA, headSHA)
		if err != nil {
			return Anchor{}, err
		}
		if entry := s1Diff[cleanPath]; entry != nil {
			cur = applyFileDiff(entry, line)
			if cur.Confidence == ConfidenceLost {
				return cur, nil
			}
		}
	}

	// Stage 2: uncommitted changes (staged + unstaged) from HEAD to working tree.
	wtDiff, err := m.diffHeadToWorktree(ctx)
	if err != nil {
		return Anchor{}, err
	}
	if entry := wtDiff[cur.Path]; entry != nil {
		s2 := applyFileDiff(entry, cur.Line)
		cur = composeAnchors(cleanPath, line, cur, s2)
		if cur.Confidence == ConfidenceLost {
			return cur, nil
		}
	}

	// Verify the final path exists inside the repository root (and line is in
	// range for line-level anchors).
	ok, reason, err := m.checkLocalTarget(cur.Path, cur.Line)
	if err != nil {
		return Anchor{}, err
	}
	if !ok {
		return Anchor{
			Path:       cur.Path,
			Line:       0,
			Confidence: ConfidenceLost,
			Renamed:    cur.Renamed,
			Reason:     reason,
		}, nil
	}
	return cur, nil
}

func (m *GitAnchorMapper) ensureRoot() string {
	if !m.rootResolved {
		m.repoRoot = gitcontext.Discover(m.dir).Root
		if m.repoRoot != "" {
			if realRoot, err := filepath.EvalSymlinks(m.repoRoot); err == nil {
				m.repoRootReal = realRoot
			} else {
				m.repoRootReal = filepath.Clean(m.repoRoot)
			}
		}
		m.rootResolved = true
	}
	return m.repoRoot
}

func (m *GitAnchorMapper) resolveHead(ctx context.Context) (string, bool, error) {
	if m.headResolved {
		return m.headSHA, !m.headErr, nil
	}
	sha, ok, err := m.revParseCommit(ctx, "HEAD")
	if err != nil {
		return "", false, err
	}
	m.headSHA = sha
	m.headErr = !ok
	m.headResolved = true
	return sha, ok, nil
}

func (m *GitAnchorMapper) resolveCommit(ctx context.Context, rev string) (string, bool, error) {
	if c, ok := m.commitCache[rev]; ok {
		return c.sha, c.found, nil
	}
	sha, ok, err := m.revParseCommit(ctx, rev)
	if err != nil {
		return "", false, err
	}
	m.commitCache[rev] = resolvedCommit{sha: sha, found: ok}
	return sha, ok, nil
}

func (m *GitAnchorMapper) revParseCommit(ctx context.Context, rev string) (string, bool, error) {
	cmd, err := gitCommand(ctx, m.repoRoot, "rev-parse", "--verify", "--quiet", rev+"^{commit}")
	if err != nil {
		return "", false, fmt.Errorf("git rev-parse %s: %w", rev, err)
	}
	out, err := cmd.Output()
	if err != nil {
		if ctx.Err() != nil {
			return "", false, ctx.Err()
		}
		var exitErr *exec.ExitError
		if errors.As(err, &exitErr) {
			return "", false, nil
		}
		return "", false, fmt.Errorf("git rev-parse %s: %w", rev, err)
	}
	return strings.TrimSpace(string(out)), true, nil
}

func (m *GitAnchorMapper) diffFromCommitToHead(ctx context.Context, fromSHA, headSHA string) (map[string]*fileDiffEntry, error) {
	if entries, ok := m.stage1Cache[fromSHA]; ok {
		return entries, nil
	}
	entries, err := m.runDiff(ctx, fromSHA, headSHA)
	if err != nil {
		return nil, err
	}
	m.stage1Cache[fromSHA] = entries
	return entries, nil
}

func (m *GitAnchorMapper) diffHeadToWorktree(ctx context.Context) (map[string]*fileDiffEntry, error) {
	if m.worktreeReady {
		return m.worktreeDiff, m.worktreeErr
	}
	entries, err := m.runDiff(ctx, "HEAD")
	if err != nil {
		// Do not cache cancellation errors so a later context can retry.
		if ctx.Err() != nil {
			return nil, err
		}
		m.worktreeErr = err
		m.worktreeReady = true
		return nil, err
	}
	m.worktreeDiff = entries
	m.worktreeReady = true
	return entries, nil
}

func (m *GitAnchorMapper) runDiff(ctx context.Context, revs ...string) (map[string]*fileDiffEntry, error) {
	args := []string{
		"-c", "core.quotepath=false",
		"diff", "-M", "-U0", "--inter-hunk-context=0",
		"--no-ext-diff", "--no-textconv", "--no-color",
		"--src-prefix=a/", "--dst-prefix=b/",
	}
	args = append(args, revs...)
	args = append(args, "--")
	cmd, err := gitCommand(ctx, m.repoRoot, args...)
	if err != nil {
		return nil, fmt.Errorf("git diff %s: %w", strings.Join(revs, " "), err)
	}
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		return nil, fmt.Errorf("git diff %s: %w (%s)", strings.Join(revs, " "), err, strings.TrimSpace(stderr.String()))
	}
	return parseGitDiff(stdout.String()), nil
}

// checkLocalTarget verifies that relPath resolves inside the repository root
// and exists as a regular file, and when line > 0 that line is within the
// file's line count.
func (m *GitAnchorMapper) checkLocalTarget(relPath string, line int) (bool, string, error) {
	clean, err := sanitizeRepoPath(relPath)
	if err != nil {
		return false, "", err
	}
	full := filepath.Join(m.repoRoot, filepath.FromSlash(clean))
	if !withinDir(m.repoRoot, full) {
		return false, "", fmt.Errorf("%w: %q escapes repository root", ErrUnsafePath, relPath)
	}
	info, err := os.Stat(full)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return false, "file not found locally", nil
		}
		return false, "", err
	}
	if info.IsDir() {
		return false, "path is a directory", nil
	}
	resolved, err := filepath.EvalSymlinks(full)
	if err != nil {
		return false, "", err
	}
	if !withinDir(m.repoRootReal, resolved) {
		return false, "", fmt.Errorf("%w: %q symlink escapes repository root", ErrUnsafePath, relPath)
	}
	if line == 0 {
		return true, "", nil
	}
	lines, err := countFileLines(resolved)
	if err != nil {
		return false, "", err
	}
	if line > lines {
		return false, "line out of range", nil
	}
	return true, "", nil
}

func withinDir(root, target string) bool {
	rel, err := filepath.Rel(root, target)
	if err != nil {
		return false
	}
	return rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator)) && !filepath.IsAbs(rel)
}

// countFileLines counts the lines in a file (1-based line numbers). An empty
// file has 0 lines; a non-empty file without a trailing newline counts its
// final line.
func countFileLines(filePath string) (int, error) {
	f, err := os.Open(filePath)
	if err != nil {
		return 0, err
	}
	defer func() { _ = f.Close() }()

	r := bufio.NewReader(f)
	lines := 0
	hasBytes := false
	lastByte := byte(0)
	buf := make([]byte, 32*1024)
	for {
		n, err := r.Read(buf)
		if n > 0 {
			hasBytes = true
			lastByte = buf[n-1]
			lines += bytes.Count(buf[:n], []byte{'\n'})
		}
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return 0, err
		}
	}
	if hasBytes && lastByte != '\n' {
		lines++
	}
	return lines, nil
}

// sanitizeRepoPath validates a repository-relative POSIX path from Bitbucket.
func sanitizeRepoPath(p string) (string, error) {
	if p == "" || strings.ContainsRune(p, 0) || strings.ContainsRune(p, '\\') {
		return "", fmt.Errorf("%w: %q", ErrUnsafePath, p)
	}
	if strings.HasPrefix(p, "/") {
		return "", fmt.Errorf("%w: absolute path %q", ErrUnsafePath, p)
	}
	// Reject Windows drive prefixes like "C:foo".
	if len(p) >= 2 && p[1] == ':' && ((p[0] >= 'a' && p[0] <= 'z') || (p[0] >= 'A' && p[0] <= 'Z')) {
		return "", fmt.Errorf("%w: drive-prefixed path %q", ErrUnsafePath, p)
	}
	for _, seg := range strings.Split(p, "/") {
		if seg == ".." {
			return "", fmt.Errorf("%w: traversal in %q", ErrUnsafePath, p)
		}
	}
	cleaned := path.Clean(p)
	if cleaned == "." || cleaned == ".." || strings.HasPrefix(cleaned, "../") || strings.HasPrefix(cleaned, "/") {
		return "", fmt.Errorf("%w: %q", ErrUnsafePath, p)
	}
	return cleaned, nil
}

// isSafeGitRef checks that rev cannot be interpreted as a git option or range
// expression.
func isSafeGitRef(rev string) bool {
	if rev == "" || strings.HasPrefix(rev, "-") || strings.Contains(rev, "..") || strings.Contains(rev, "@{") {
		return false
	}
	for _, r := range rev {
		switch {
		case r >= 'a' && r <= 'z', r >= 'A' && r <= 'Z', r >= '0' && r <= '9':
		case r == '_', r == '-', r == '.', r == '/', r == '~', r == '^':
		default:
			return false
		}
	}
	return true
}

// ─── Unified diff parsing & hunk walking ─────────────────────────────────────

type fileDiffEntry struct {
	oldPath string
	newPath string
	renamed bool
	deleted bool
	binary  bool
	hunks   []diffHunk
}

type diffHunk struct {
	oldStart int
	oldCount int
	newStart int
	newCount int
	oldLines []string
	newLines []string
}

// parseGitDiff parses `git diff -M -U0 --src-prefix=a/ --dst-prefix=b/` output
// into a map keyed by each file's old (pre-diff) path.
func parseGitDiff(text string) map[string]*fileDiffEntry {
	entries := map[string]*fileDiffEntry{}
	if text == "" {
		return entries
	}
	var cur *fileDiffEntry
	flush := func() {
		if cur == nil {
			return
		}
		if cur.oldPath != "" {
			entries[cur.oldPath] = cur
		}
	}
	for _, line := range strings.Split(strings.TrimSuffix(text, "\n"), "\n") {
		if strings.HasPrefix(line, "diff --git ") {
			flush()
			oldP, newP := parseDiffGitHeader(strings.TrimPrefix(line, "diff --git "))
			cur = &fileDiffEntry{oldPath: oldP, newPath: newP}
			continue
		}
		if cur == nil {
			continue
		}
		if strings.HasPrefix(line, "@@ ") {
			if os, oc, ns, nc, ok := parseHunkRange(line); ok {
				cur.hunks = append(cur.hunks, diffHunk{
					oldStart: os, oldCount: oc, newStart: ns, newCount: nc,
				})
				continue
			}
		}
		if len(cur.hunks) > 0 {
			h := &cur.hunks[len(cur.hunks)-1]
			switch {
			case strings.HasPrefix(line, "-"):
				h.oldLines = append(h.oldLines, line[1:])
			case strings.HasPrefix(line, "+"):
				h.newLines = append(h.newLines, line[1:])
			}
			continue
		}
		// Extended headers before the first hunk.
		switch {
		case strings.HasPrefix(line, "rename from "):
			cur.oldPath = unquoteGitPath(strings.TrimPrefix(line, "rename from "))
			cur.renamed = true
		case strings.HasPrefix(line, "rename to "):
			cur.newPath = unquoteGitPath(strings.TrimPrefix(line, "rename to "))
			cur.renamed = true
		case strings.HasPrefix(line, "deleted file mode "):
			cur.deleted = true
		case strings.HasPrefix(line, "Binary files ") || line == "GIT binary patch":
			cur.binary = true
		case strings.HasPrefix(line, "--- "):
			p := strings.TrimRight(strings.TrimPrefix(line, "--- "), "\t")
			if p != "/dev/null" {
				cur.oldPath = strings.TrimPrefix(unquoteGitPath(p), "a/")
			}
		case strings.HasPrefix(line, "+++ "):
			p := strings.TrimRight(strings.TrimPrefix(line, "+++ "), "\t")
			if p == "/dev/null" {
				cur.deleted = true
			} else {
				cur.newPath = strings.TrimPrefix(unquoteGitPath(p), "b/")
			}
		}
	}
	flush()
	return entries
}

// parseDiffGitHeader extracts a/old and b/new paths from the remainder of a
// "diff --git " line. For renames with spaces, subsequent "rename from"/"rename
// to" and "---"/"+++" headers overwrite these values with exact paths.
func parseDiffGitHeader(rest string) (oldPath, newPath string) {
	a, b, ok := splitTwoGitPaths(rest)
	if !ok {
		return "", ""
	}
	return strings.TrimPrefix(a, "a/"), strings.TrimPrefix(b, "b/")
}

func splitTwoGitPaths(s string) (string, string, bool) {
	if s == "" {
		return "", "", false
	}
	if s[0] == '"' {
		first, rest, ok := consumeQuoted(s)
		if !ok {
			return "", "", false
		}
		rest = strings.TrimPrefix(rest, " ")
		return first, unquoteGitPath(rest), true
	}
	// If unquoted and identical (common case, including spaces in filename):
	// "a/foo bar b/foo bar" has len = 2*len(p)+5.
	if strings.HasPrefix(s, "a/") {
		if idx := strings.Index(s, " b/"); idx >= 0 {
			for pos := idx; pos >= 0; {
				candA := s[:pos]
				candB := s[pos+1:]
				if strings.HasPrefix(candB, "b/") && candA[2:] == candB[2:] {
					return candA, candB, true
				}
				next := strings.Index(s[pos+3:], " b/")
				if next < 0 {
					break
				}
				pos += 3 + next
			}
			return s[:idx], unquoteGitPath(s[idx+1:]), true
		}
	}
	a, b, ok := strings.Cut(s, " ")
	if !ok {
		return "", "", false
	}
	return a, unquoteGitPath(b), true
}

func consumeQuoted(s string) (string, string, bool) {
	escaped := false
	for i := 1; i < len(s); i++ {
		if escaped {
			escaped = false
			continue
		}
		if s[i] == '\\' {
			escaped = true
			continue
		}
		if s[i] == '"' {
			return unquoteGitPath(s[:i+1]), s[i+1:], true
		}
	}
	return "", "", false
}

// unquoteGitPath decodes git's C-style quoted path (if surrounded by double
// quotes) and leaves unquoted paths unchanged.
func unquoteGitPath(s string) string {
	if len(s) < 2 || s[0] != '"' || s[len(s)-1] != '"' {
		return s
	}
	inner := s[1 : len(s)-1]
	var out []byte
	for i := 0; i < len(inner); i++ {
		if inner[i] != '\\' || i+1 >= len(inner) {
			out = append(out, inner[i])
			continue
		}
		i++
		switch inner[i] {
		case '\\', '"':
			out = append(out, inner[i])
		case 'a':
			out = append(out, '\a')
		case 'b':
			out = append(out, '\b')
		case 'f':
			out = append(out, '\f')
		case 'n':
			out = append(out, '\n')
		case 'r':
			out = append(out, '\r')
		case 't':
			out = append(out, '\t')
		case 'v':
			out = append(out, '\v')
		default:
			if inner[i] >= '0' && inner[i] <= '7' && i+2 < len(inner) &&
				inner[i+1] >= '0' && inner[i+1] <= '7' &&
				inner[i+2] >= '0' && inner[i+2] <= '7' {
				v, err := strconv.ParseUint(inner[i:i+3], 8, 8)
				if err == nil {
					out = append(out, byte(v))
					i += 2
					continue
				}
			}
			out = append(out, '\\', inner[i])
		}
	}
	return string(out)
}

// parseHunkRange parses "@@ -oldStart[,oldCount] +newStart[,newCount] @@..."
// into line starts and counts. When a count is omitted in unified diff, it
// defaults to 1.
func parseHunkRange(header string) (oldStart, oldCount, newStart, newCount int, ok bool) {
	rest, found := strings.CutPrefix(header, "@@ ")
	if !found {
		return 0, 0, 0, 0, false
	}
	ranges, _, found := strings.Cut(rest, " @@")
	if !found {
		return 0, 0, 0, 0, false
	}
	fields := strings.Fields(ranges)
	if len(fields) < 2 {
		return 0, 0, 0, 0, false
	}
	var err error
	oldStart, oldCount, err = parseRangeToken(fields[0], '-')
	if err != nil {
		return 0, 0, 0, 0, false
	}
	newStart, newCount, err = parseRangeToken(fields[1], '+')
	if err != nil {
		return 0, 0, 0, 0, false
	}
	return oldStart, oldCount, newStart, newCount, true
}

func parseRangeToken(tok string, prefix byte) (start, count int, err error) {
	if len(tok) < 2 || tok[0] != prefix {
		return 0, 0, errors.New("bad range prefix")
	}
	startStr, countStr, hasComma := strings.Cut(tok[1:], ",")
	start, err = strconv.Atoi(startStr)
	if err != nil {
		return 0, 0, err
	}
	if !hasComma {
		return start, 1, nil
	}
	count, err = strconv.Atoi(countStr)
	if err != nil {
		return 0, 0, err
	}
	return start, count, nil
}

// applyFileDiff maps oldLine through one file's diff entry.
func applyFileDiff(entry *fileDiffEntry, oldLine int) Anchor {
	targetPath := entry.newPath
	if targetPath == "" {
		targetPath = entry.oldPath
	}
	if entry.deleted {
		return Anchor{Path: entry.oldPath, Line: 0, Confidence: ConfidenceLost, Reason: "file deleted"}
	}
	if entry.binary {
		return Anchor{Path: targetPath, Line: 0, Confidence: ConfidenceLost, Renamed: entry.renamed, Reason: "binary file changed"}
	}
	if oldLine == 0 {
		return Anchor{Path: targetPath, Line: 0, Confidence: ConfidenceExact, Renamed: entry.renamed}
	}

	delta := 0
	for _, h := range entry.hunks {
		if h.oldCount == 0 {
			// Pure insertion after h.oldStart (or before line 1 when oldStart == 0).
			if oldLine > h.oldStart {
				delta += h.newCount
				continue
			}
			break
		}
		hunkEnd := h.oldStart + h.oldCount - 1
		if oldLine < h.oldStart {
			break
		}
		if oldLine > hunkEnd {
			delta += h.newCount - h.oldCount
			continue
		}
		// oldLine falls inside [h.oldStart, hunkEnd].
		if h.newCount == 0 {
			return Anchor{Path: targetPath, Line: 0, Confidence: ConfidenceLost, Renamed: entry.renamed, Reason: "line deleted"}
		}
		matched := matchLineInHunk(h, oldLine)
		return Anchor{
			Path:       targetPath,
			Line:       matched,
			Confidence: ConfidenceFuzzy,
			Delta:      matched - oldLine,
			Renamed:    entry.renamed,
			Reason:     "lines rewritten",
		}
	}

	newLine := oldLine + delta
	if newLine < 1 {
		return Anchor{Path: targetPath, Line: 0, Confidence: ConfidenceLost, Renamed: entry.renamed, Reason: "line out of range"}
	}
	if delta == 0 {
		return Anchor{Path: targetPath, Line: newLine, Confidence: ConfidenceExact, Renamed: entry.renamed}
	}
	return Anchor{Path: targetPath, Line: newLine, Confidence: ConfidenceShifted, Delta: delta, Renamed: entry.renamed}
}

// composeAnchors combines a stage-1 anchor (fromCommit..HEAD) with a stage-2
// anchor (HEAD..worktree) relative to the original path and line.
func composeAnchors(origPath string, origLine int, s1, s2 Anchor) Anchor {
	renamed := s1.Renamed || s2.Renamed || (s2.Path != "" && s2.Path != origPath)
	if s2.Confidence == ConfidenceLost {
		p := s2.Path
		if p == "" {
			p = s1.Path
		}
		return Anchor{Path: p, Line: 0, Confidence: ConfidenceLost, Renamed: renamed, Reason: s2.Reason}
	}
	if origLine == 0 {
		return Anchor{Path: s2.Path, Line: 0, Confidence: ConfidenceExact, Renamed: renamed}
	}
	delta := s2.Line - origLine
	if s1.Confidence == ConfidenceFuzzy || s2.Confidence == ConfidenceFuzzy {
		reason := s2.Reason
		if reason == "" {
			reason = s1.Reason
		}
		return Anchor{
			Path:       s2.Path,
			Line:       s2.Line,
			Confidence: ConfidenceFuzzy,
			Delta:      delta,
			Renamed:    renamed,
			Reason:     reason,
		}
	}
	if delta == 0 {
		return Anchor{Path: s2.Path, Line: s2.Line, Confidence: ConfidenceExact, Renamed: renamed}
	}
	return Anchor{Path: s2.Path, Line: s2.Line, Confidence: ConfidenceShifted, Delta: delta, Renamed: renamed}
}

// matchLineInHunk picks the closest replacement line in h for oldLine.
func matchLineInHunk(h diffHunk, oldLine int) int {
	idx := oldLine - h.oldStart
	if idx < 0 || idx >= len(h.oldLines) || len(h.newLines) == 0 {
		return h.newStart + min(max(idx, 0), max(h.newCount-1, 0))
	}
	orig := strings.TrimSpace(h.oldLines[idx])
	if orig != "" {
		best, bestDist := -1, len(h.newLines)+1
		for i, nl := range h.newLines {
			if strings.TrimSpace(nl) == orig {
				if d := absInt(i - idx); d < bestDist {
					best, bestDist = i, d
				}
			}
		}
		if best >= 0 {
			return h.newStart + best
		}

		origToks := lineTokens(orig)
		if len(origToks) > 0 {
			bestScore, bestIdx, bestDist := 0.0, -1, len(h.newLines)+1
			for i, nl := range h.newLines {
				score := tokenOverlap(origToks, lineTokens(nl))
				d := absInt(i - idx)
				if score >= 0.3 && (score > bestScore || (score == bestScore && d < bestDist)) {
					bestScore, bestIdx, bestDist = score, i, d
				}
			}
			if bestIdx >= 0 {
				return h.newStart + bestIdx
			}
		}
	}
	offset := (idx * h.newCount) / max(h.oldCount, 1)
	if offset >= h.newCount {
		offset = h.newCount - 1
	}
	return h.newStart + offset
}

func lineTokens(s string) map[string]struct{} {
	toks := map[string]struct{}{}
	fields := strings.FieldsFunc(strings.ToLower(s), func(r rune) bool {
		return !unicode.IsLetter(r) && !unicode.IsDigit(r) && r != '_'
	})
	for _, f := range fields {
		toks[f] = struct{}{}
	}
	return toks
}

func tokenOverlap(a, b map[string]struct{}) float64 {
	if len(a) == 0 || len(b) == 0 {
		return 0
	}
	shared := 0
	for k := range a {
		if _, ok := b[k]; ok {
			shared++
		}
	}
	return float64(2*shared) / float64(len(a)+len(b))
}

func absInt(x int) int {
	if x < 0 {
		return -x
	}
	return x
}
