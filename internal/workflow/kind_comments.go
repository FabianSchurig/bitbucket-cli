package workflow

import (
	"context"
	"errors"
	"fmt"
	"sort"
	"strings"
)

func init() {
	registerKind("comment_filter", Kind{Compile: compileCommentFilter})
	registerKind("rank", Kind{Compile: compileRank})
}

type commentFilterConfig struct {
	// ExcludeAuthors are globs matched against user.display_name and
	// user.nickname.
	ExcludeAuthors any `json:"exclude_authors"`
}

// compileCommentFilter: a comment_filter step drops comments by excluded
// authors and replies whose parent is not among its input, so a thread
// whose root was filtered out (resolved, deleted, written by a bot) is
// dropped as a whole.
func compileCommentFilter(s *StepConfig) (*Step, error) {
	var cfg commentFilterConfig
	if err := s.Decode(&cfg); err != nil {
		return nil, err
	}
	if len(s.From) != 1 {
		return nil, errors.New("comment_filter reads exactly one step (from)")
	}
	var authors []string
	if cfg.ExcludeAuthors != nil {
		var err error
		if authors, err = stringList(cfg.ExcludeAuthors); err != nil {
			return nil, fmt.Errorf("exclude_authors: %w", err)
		}
	}
	explain := "keep replies only in kept threads"
	if len(authors) > 0 {
		explain = "exclude authors " + strings.Join(authors, ", ") + "; " + explain
	}
	return &Step{
		Explain: explain,
		Run: func(_ context.Context, in *Input) (Output, error) {
			resolved := make([]string, len(authors))
			for i, a := range authors {
				v, err := in.Resolve(a)
				if err != nil {
					return Output{}, fmt.Errorf("exclude_authors: %w", err)
				}
				resolved[i] = fmt.Sprint(v)
			}
			return Output{Items: filterComments(in.From[0], resolved)}, nil
		},
	}, nil
}

func filterComments(items []any, excludeAuthors []string) []any {
	byID := map[string]any{}
	for _, item := range items {
		if id, ok := lookup(item, "id"); ok {
			byID[fmt.Sprint(id)] = item
		}
	}
	memo := map[string]bool{}
	var keep func(item any, depth int) bool
	keep = func(item any, depth int) bool {
		if depth > len(items) || authoredBy(item, excludeAuthors) {
			return false
		}
		parent, ok := lookup(item, "parent.id")
		if !ok || parent == nil {
			return true
		}
		key := fmt.Sprint(parent)
		if k, seen := memo[key]; seen {
			return k
		}
		p, found := byID[key]
		k := found && keep(p, depth+1)
		memo[key] = k
		return k
	}
	var out []any
	for _, item := range items {
		if keep(item, 0) {
			out = append(out, item)
		}
	}
	return out
}

func authoredBy(item any, globs []string) bool {
	for _, path := range []string{"user.display_name", "user.nickname"} {
		if s, ok := lookup(item, path); ok {
			if name, _ := s.(string); name != "" && globAny(globs, name) {
				return true
			}
		}
	}
	return false
}

// compileRank: a rank step merges tasks and comments into one list of
// blockers — open tasks first, then inline comments, then general
// comments, oldest first, each thread's replies right after its root —
// and gives every item the same fields: kind, id, parent, task_of, author,
// path, line, content, created_on.
func compileRank(s *StepConfig) (*Step, error) {
	var cfg struct{}
	if err := s.Decode(&cfg); err != nil {
		return nil, err
	}
	if len(s.From) == 0 {
		return nil, errors.New("rank reads at least one step (from)")
	}
	return &Step{
		Explain: "tasks, then inline comments, then general comments; oldest first; replies after their thread",
		Run: func(_ context.Context, in *Input) (Output, error) {
			var all []any
			for _, items := range in.From {
				all = append(all, items...)
			}
			return Output{Items: rankBlockers(all)}, nil
		},
	}, nil
}

type blocker struct {
	record  map[string]any
	id      string
	parent  string
	order   int
	created string
}

func rankBlockers(items []any) []any {
	blockers := make([]*blocker, 0, len(items))
	byID := map[string]*blocker{}
	for _, item := range items {
		b := newBlocker(item)
		blockers = append(blockers, b)
		if b.record["kind"] != "task" {
			byID[b.id] = b
		}
	}
	root := func(b *blocker) *blocker {
		for i := 0; i < len(blockers) && b.parent != ""; i++ {
			p, ok := byID[b.parent]
			if !ok {
				break
			}
			b = p
		}
		return b
	}
	sort.SliceStable(blockers, func(i, j int) bool {
		a, b := blockers[i], blockers[j]
		ra, rb := root(a), root(b)
		if ra != rb {
			return before(ra, rb)
		}
		if (a == ra) != (b == rb) {
			return a == ra
		}
		return before(a, b)
	})
	out := make([]any, len(blockers))
	for i, b := range blockers {
		out[i] = b.record
	}
	return out
}

func before(a, b *blocker) bool {
	if a.order != b.order {
		return a.order < b.order
	}
	if a.created != b.created {
		return a.created < b.created
	}
	return a.id < b.id
}

func newBlocker(item any) *blocker {
	get := func(path string) any {
		v, _ := lookup(item, path)
		return v
	}
	rec := map[string]any{
		"id":         get("id"),
		"content":    get("content.raw"),
		"created_on": get("created_on"),
	}
	b := &blocker{record: rec, id: fmt.Sprint(get("id"))}
	b.created, _ = get("created_on").(string)
	switch {
	case get("type") == "pullrequest_comment" || get("user") != nil:
		rec["kind"] = "comment"
		rec["author"] = get("user.display_name")
		rec["path"] = get("inline.path")
		line := get("inline.to")
		if line == nil {
			line = get("inline.from")
		}
		rec["line"] = line
		b.order = 2
		if rec["path"] != nil {
			b.order = 1
		}
		if p := get("parent.id"); p != nil {
			rec["parent"] = p
			b.parent = fmt.Sprint(p)
		}
	default:
		rec["kind"] = "task"
		rec["author"] = get("creator.display_name")
		rec["task_of"] = get("comment.id")
		b.order = 0
	}
	return b
}
