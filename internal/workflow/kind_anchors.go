package workflow

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"sort"
	"strconv"
	"strings"

	"github.com/FabianSchurig/bitbucket-cli/internal/handlers"
)

func init() {
	registerKind("map_anchors", Kind{Compile: compileMapAnchors})
}

type mapAnchorsConfig struct {
	// Commit is the PR's source commit hash, used as fallback when a comment
	// has no commit in links.code.href and recorded in the stateless handle.
	Commit string `json:"commit"`
	// BaseCommit is the PR's destination commit hash, used as fallback for
	// comments anchored only on deleted lines (inline.from without inline.to).
	BaseCommit string `json:"base_commit"`
}

// compileMapAnchors: a map_anchors step maps unresolved PR comments onto
// current local file paths and line numbers using git diffs (committed changes
// since the comment's commit plus uncommitted working-tree edits), groups
// replies with their root comment, orders threads by local file and line, and
// emits a stateless PR/commit handle in Output.Notes.
func compileMapAnchors(s *StepConfig) (*Step, error) {
	var cfg mapAnchorsConfig
	if err := s.Decode(&cfg); err != nil {
		return nil, err
	}
	if len(s.From) != 1 {
		return nil, errors.New("map_anchors reads exactly one step (from)")
	}
	if strings.TrimSpace(cfg.Commit) == "" {
		return nil, errors.New("commit: source commit expression is required")
	}
	explain := "map inline comments from " + cfg.Commit + " onto the local checkout (commits, renames, working tree); group by local file"
	return &Step{
		Explain: explain,
		Pages:   true,
		Run: func(ctx context.Context, in *Input) (Output, error) {
			commit, err := resolveString(in, cfg.Commit, "commit")
			if err != nil {
				return Output{}, err
			}
			var baseCommit string
			if cfg.BaseCommit != "" {
				baseCommit, err = resolveString(in, cfg.BaseCommit, "base_commit")
				if err != nil {
					return Output{}, err
				}
			}
			mapper := in.Anchors
			if mapper == nil {
				mapper = NewGitAnchorMapper(in.Dir)
			}
			return mapCommentAnchors(ctx, in.From[0], mapper, in.Target, commit, baseCommit, in.Cursor)
		},
	}, nil
}

type anchoredItem struct {
	record   map[string]any
	id       string
	parent   string
	path     string
	hasPath  bool
	line     int
	origLine int
	created  string
}

func mapCommentAnchors(ctx context.Context, items []any, mapper AnchorMapper, target Target, defaultCommit, baseCommit, cursorPart string) (Output, error) {
	byID := map[string]*anchoredItem{}
	entries := make([]*anchoredItem, 0, len(items))
	rawByID := map[string]any{}

	// First pass: index raw items by id so replies can find their root.
	for _, item := range items {
		if id, ok := lookup(item, "id"); ok && id != nil {
			rawByID[fmt.Sprint(id)] = item
		}
	}

	// Build entries and map inline anchors on root comments.
	inlineCount := 0
	for _, item := range items {
		ai := newBaseAnchoredItem(item)
		if _, hasParent := rawByID[ai.parent]; ai.parent == "" || !hasParent {
			if origPath, ok := lookupString(item, "inline.path"); ok && origPath != "" {
				inlineCount++
				if err := mapInlineAnchor(ctx, item, origPath, mapper, defaultCommit, baseCommit, ai); err != nil {
					return Output{}, err
				}
			}
		}
		entries = append(entries, ai)
		if ai.id != "" {
			byID[ai.id] = ai
		}
	}

	// Resolve root for every item; replies inherit their root's local path so
	// group_by: path keeps each thread together under one file heading.
	rootOf := func(a *anchoredItem) *anchoredItem {
		cur := a
		for i := 0; i < len(entries) && cur.parent != ""; i++ {
			p, ok := byID[cur.parent]
			if !ok {
				break
			}
			cur = p
		}
		return cur
	}
	for _, ai := range entries {
		r := rootOf(ai)
		if ai != r && r.hasPath {
			ai.path = r.path
			ai.hasPath = true
			ai.record["path"] = r.path
		}
	}

	sort.SliceStable(entries, func(i, j int) bool {
		a, b := entries[i], entries[j]
		ra, rb := rootOf(a), rootOf(b)
		if ra != rb {
			return anchorRootBefore(ra, rb)
		}
		if (a == ra) != (b == rb) {
			return a == ra
		}
		if a.created != b.created {
			return a.created < b.created
		}
		return a.id < b.id
	})

	part := anchorOrderFingerprint(entries)
	if cursorPart != "" && cursorPart != part {
		return Output{}, fmt.Errorf("%w: mapped feedback changed since the cursor was issued; start again without cursor", handlers.ErrInvalidCursor)
	}

	out := Output{Items: make([]any, len(entries)), Part: part}
	for i, e := range entries {
		out.Items[i] = e.record
	}
	if note := handleNote(target, defaultCommit); note != "" {
		out.Notes = append(out.Notes, note)
	}
	if inlineCount > 0 {
		if gm, ok := mapper.(*GitAnchorMapper); ok && !gm.InCheckout() {
			out.Notes = append(out.Notes, "not in a git checkout; inline anchors could not be mapped locally")
		}
	}
	return out, nil
}

// anchorOrderFingerprint returns a short digest of the sorted comment IDs and
// their mapped locations so a pagination cursor fails closed when local edits
// or new comments change the item order.
func anchorOrderFingerprint(entries []*anchoredItem) string {
	h := sha256.New()
	for _, e := range entries {
		conf, _ := e.record["confidence"].(string)
		_, _ = fmt.Fprintf(h, "%s\x00%s\x00%d\x00%s\n", e.id, e.path, e.line, conf)
	}
	return hex.EncodeToString(h.Sum(nil)[:8])
}

func newBaseAnchoredItem(item any) *anchoredItem {
	get := func(p string) any {
		v, _ := lookup(item, p)
		return v
	}
	rec := map[string]any{
		"id":         get("id"),
		"author":     get("user.display_name"),
		"content":    get("content.raw"),
		"created_on": get("created_on"),
	}
	if link, ok := lookupString(item, "links.html.href"); ok && link != "" {
		rec["link"] = link
	}
	ai := &anchoredItem{record: rec}
	if id := get("id"); id != nil {
		ai.id = fmt.Sprint(id)
	}
	ai.created, _ = get("created_on").(string)
	if p := get("parent.id"); p != nil {
		rec["parent"] = p
		ai.parent = fmt.Sprint(p)
	}
	return ai
}

func mapInlineAnchor(ctx context.Context, item any, origPath string, mapper AnchorMapper, defaultCommit, baseCommit string, ai *anchoredItem) error {
	toLine := lookupPositiveInt(item, "inline.to")
	fromLine := lookupPositiveInt(item, "inline.from")
	codeHref, _ := lookupString(item, "links.code.href")

	var origLine int
	var fromCommit string
	var anchor Anchor
	var err error

	switch {
	case toLine > 0:
		origLine = toLine
		fromCommit = commitFromCodeLink(codeHref, false)
		if fromCommit == "" {
			fromCommit = defaultCommit
		}
		anchor, err = mapper.Map(ctx, origPath, origLine, fromCommit)
	case fromLine > 0:
		origLine = fromLine
		fromCommit = commitFromCodeLink(codeHref, true)
		if fromCommit == "" {
			fromCommit = baseCommit
		}
		if fromCommit == "" {
			cleanPath, pathErr := sanitizeRepoPath(origPath)
			if pathErr != nil {
				anchor = Anchor{Path: "", Confidence: ConfidenceLost, Reason: "invalid path"}
			} else {
				anchor = Anchor{Path: cleanPath, Confidence: ConfidenceLost, Reason: "comment on deleted line"}
			}
		} else {
			anchor, err = mapper.Map(ctx, origPath, origLine, fromCommit)
		}
	default:
		// File-level inline comment without a line number.
		fromCommit = commitFromCodeLink(codeHref, false)
		if fromCommit == "" {
			fromCommit = defaultCommit
		}
		anchor, err = mapper.Map(ctx, origPath, 0, fromCommit)
	}

	if errors.Is(err, ErrUnsafePath) {
		anchor = Anchor{Path: "", Confidence: ConfidenceLost, Reason: "invalid path"}
		err = nil
	}
	if err != nil {
		return err
	}

	ai.origLine = origLine
	if anchor.Path != "" {
		ai.path = anchor.Path
		ai.hasPath = true
		ai.record["path"] = anchor.Path
	}
	if anchor.Line > 0 {
		ai.line = anchor.Line
		ai.record["line"] = anchor.Line
	}
	ai.record["confidence"] = string(anchor.Confidence)
	if anchor.Confidence == ConfidenceShifted && anchor.Delta != 0 {
		ai.record["shift"] = fmt.Sprintf("%+d", anchor.Delta)
	}
	if anchor.Renamed && anchor.Path != "" && anchor.Path != origPath {
		ai.record["old_path"] = origPath
	}
	if (anchor.Confidence == ConfidenceFuzzy || anchor.Confidence == ConfidenceLost) && origLine > 0 {
		ai.record["original_line"] = origLine
	}
	if anchor.Reason != "" {
		ai.record["reason"] = anchor.Reason
	}
	return nil
}

func anchorRootBefore(a, b *anchoredItem) bool {
	if a.hasPath != b.hasPath {
		return a.hasPath
	}
	if a.path != b.path {
		return a.path < b.path
	}
	// Positive mapped lines come before unmapped/lost anchors (line == 0).
	aHasLine, bHasLine := a.line > 0, b.line > 0
	if aHasLine != bHasLine {
		return aHasLine
	}
	if a.line != b.line {
		return a.line < b.line
	}
	if a.origLine != b.origLine {
		return a.origLine < b.origLine
	}
	if a.created != b.created {
		return a.created < b.created
	}
	return a.id < b.id
}

func handleNote(target Target, commit string) string {
	if commit == "" {
		return ""
	}
	if target.Workspace != "" && target.RepoSlug != "" && target.PullRequestID > 0 {
		h := FeedbackHandle{
			Workspace:     target.Workspace,
			RepoSlug:      target.RepoSlug,
			PullRequestID: target.PullRequestID,
			Commit:        commit,
		}
		return fmt.Sprintf("handle: %s (PR #%d, commit %s)", h, h.PullRequestID, h.Commit)
	}
	if target.PullRequestID > 0 {
		return fmt.Sprintf("handle: #%d@%s (PR #%d, commit %s)", target.PullRequestID, commit, target.PullRequestID, commit)
	}
	return fmt.Sprintf("handle: commit=%s", commit)
}

func lookupPositiveInt(item any, path string) int {
	v, ok := lookup(item, path)
	if !ok || v == nil {
		return 0
	}
	switch t := v.(type) {
	case int:
		if t > 0 {
			return t
		}
	case int64:
		if t > 0 {
			return int(t)
		}
	case float64:
		if t >= 1 && t == float64(int(t)) {
			return int(t)
		}
	case json.Number:
		if n, err := t.Int64(); err == nil && n > 0 {
			return int(n)
		}
	case string:
		if n, err := strconv.Atoi(t); err == nil && n > 0 {
			return n
		}
	}
	return 0
}

// commitFromCodeLink extracts the source (wantDest=false) or destination
// (wantDest=true) commit hash from a Bitbucket comment's links.code.href URL,
// e.g. ".../diff/acme/repo:3ff1574135c6%0D63a16b82c546?path=...".
func commitFromCodeLink(href string, wantDest bool) string {
	if href == "" {
		return ""
	}
	u, err := url.Parse(href)
	if err != nil {
		return ""
	}
	_, spec, ok := strings.Cut(u.Path, "/diff/")
	if !ok || spec == "" {
		return ""
	}
	var srcPart, dstPart string
	switch {
	case strings.Contains(spec, "\r"):
		srcPart, dstPart, _ = strings.Cut(spec, "\r")
	case strings.Contains(spec, ".."):
		srcPart, dstPart, _ = strings.Cut(spec, "..")
	default:
		srcPart = spec
	}
	part := srcPart
	if wantDest {
		part = dstPart
	}
	if i := strings.LastIndex(part, ":"); i >= 0 {
		part = part[i+1:]
	}
	part = strings.TrimSpace(part)
	if !isHexCommit(part) {
		return ""
	}
	return part
}

func isHexCommit(s string) bool {
	if len(s) < 7 || len(s) > 64 {
		return false
	}
	for i := 0; i < len(s); i++ {
		c := s[i]
		if (c < '0' || c > '9') && (c < 'a' || c > 'f') && (c < 'A' || c > 'F') {
			return false
		}
	}
	return true
}
