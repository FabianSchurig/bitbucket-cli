package workflow

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"sort"
	"strconv"
	"strings"
	"unicode/utf8"

	"github.com/FabianSchurig/bitbucket-cli/internal/catalog"
	"github.com/FabianSchurig/bitbucket-cli/internal/client"
	"github.com/FabianSchurig/bitbucket-cli/internal/handlers"
	"github.com/FabianSchurig/bitbucket-cli/internal/operation"
)

func init() {
	registerKind("diff_filter", Kind{Compile: compileDiffFilter})
	registerKind("diff_split", Kind{Compile: compileDiffSplit})
}

const (
	fileContentsOp = "getFileOrDirectoryContents"
	compareDiffOp  = "compareTwoCommits"
)

// Defaults of diff_split.
const (
	defaultContext  = 3
	defaultMaxLines = 100
	defaultMaxBytes = 10000
	// headerLines is how many lines at the start of the new file are
	// searched for a generated-file header.
	headerLines = 10
	// maxSkips bounds how many generated files diff_split skips in one run
	// before it returns a part without items.
	maxSkips = 10
	// maxListed bounds how many excluded paths a note names per category.
	maxListed = 10
)

// ─── diff_filter ─────────────────────────────────────────────────────────────

type diffFilterConfig struct {
	// Exclude maps a category (e.g. lockfiles, generated) to path globs.
	Exclude map[string]any `json:"exclude"`
	// Gitattributes is the revision whose .gitattributes marks generated
	// paths (linguist-generated); "" reads none.
	Gitattributes string `json:"gitattributes"`
}

// gitattributesCategory is the category of paths .gitattributes marks.
const gitattributesCategory = "generated"

// compileDiffFilter: a diff_filter step turns diffstat entries into file
// records {path, old_path, status, added, removed} and drops the files that
// match an exclude glob or are linguist-generated, naming them by category
// in a note.
func compileDiffFilter(s *StepConfig) (*Step, error) {
	var cfg diffFilterConfig
	if err := s.Decode(&cfg); err != nil {
		return nil, err
	}
	if len(s.From) != 1 {
		return nil, errors.New("diff_filter reads exactly one step (from)")
	}
	rules := make([]pathRule, 0, len(cfg.Exclude))
	for category, v := range cfg.Exclude {
		if err := checkName(category); err != nil {
			return nil, fmt.Errorf("exclude: category: %w", err)
		}
		globs, err := stringList(v)
		if err != nil {
			return nil, fmt.Errorf("exclude.%s: %w", category, err)
		}
		rules = append(rules, pathRule{category: category, globs: globs})
	}
	sort.Slice(rules, func(i, j int) bool { return rules[i].category < rules[j].category })

	step := &Step{Explain: explainRules(rules, cfg.Gitattributes)}
	var attrsOp catalog.Operation
	if cfg.Gitattributes != "" {
		op, err := s.Operation(fileContentsOp)
		if err != nil {
			return nil, err
		}
		attrsOp = op
		step.Ops = []catalog.Operation{op}
	}
	step.Run = func(ctx context.Context, in *Input) (Output, error) {
		files := fileRecords(in.From[0])
		run := rules
		if cfg.Gitattributes != "" {
			rev, err := resolveString(in, cfg.Gitattributes, "gitattributes")
			if err != nil {
				return Output{}, err
			}
			generated, err := readGeneratedAttributes(ctx, in, attrsOp, rev)
			if err != nil {
				return Output{}, err
			}
			run = append(append([]pathRule(nil), rules...), generated...)
		}
		kept, excluded := applyRules(files, run)
		out := Output{Items: kept}
		if note := excludedNote(excluded, len(files)); note != "" {
			out.Notes = append(out.Notes, note)
		}
		return out, nil
	}
	return step, nil
}

type pathRule struct {
	category string
	globs    []string
	// attributes marks a rule from .gitattributes: its last matching line
	// wins, and a line may unset the attribute.
	attributes []gitattribute
}

type gitattribute struct {
	pattern string
	set     bool
}

func (r pathRule) matches(path string) bool {
	if r.attributes != nil {
		set := false
		for _, a := range r.attributes {
			if matchGitAttribute(a.pattern, path) {
				set = a.set
			}
		}
		return set
	}
	for _, g := range r.globs {
		if matchPath(g, path) {
			return true
		}
	}
	return false
}

// matchGitAttribute matches path against a .gitattributes pattern: a pattern
// without "/" matches the file name; one with "/" matches the path with
// "*" and "?" restricted to one path segment and "**" matching zero or more
// segments. Trailing-slash directory patterns do not match files.
func matchGitAttribute(pattern, filePath string) bool {
	if strings.HasSuffix(pattern, "/") {
		return false
	}
	if !strings.Contains(pattern, "/") {
		return glob(pattern, filePath[strings.LastIndex(filePath, "/")+1:])
	}
	return matchPathSegments(strings.Split(strings.TrimPrefix(pattern, "/"), "/"), strings.Split(filePath, "/"))
}

func matchPathSegments(pat, segs []string) bool {
	dp := make([]bool, len(segs)+1)
	dp[0] = true
	for _, p := range pat {
		next := make([]bool, len(segs)+1)
		if p == "**" {
			for j := 0; j <= len(segs); j++ {
				if dp[j] || (j > 0 && next[j-1]) {
					next[j] = true
				}
			}
		} else {
			for j := 1; j <= len(segs); j++ {
				if dp[j-1] && glob(p, segs[j-1]) {
					next[j] = true
				}
			}
		}
		dp = next
	}
	return dp[len(segs)]
}

// matchPath matches path against a gitignore-like glob: a pattern without
// "/" matches the file name, a pattern with "/" the whole path (a leading
// "/" is dropped), and a pattern ending in "/" matches the files under a
// directory of that name. "*" matches any run of characters, "/" included.
func matchPath(pattern, path string) bool {
	if dir, ok := strings.CutSuffix(pattern, "/"); ok {
		segs := strings.Split(path, "/")
		for i := 1; i < len(segs); i++ {
			if strings.Contains(dir, "/") {
				if glob(strings.TrimPrefix(dir, "/"), strings.Join(segs[:i], "/")) {
					return true
				}
			} else if glob(dir, segs[i-1]) {
				return true
			}
		}
		return false
	}
	if strings.Contains(pattern, "/") {
		return glob(strings.TrimPrefix(pattern, "/"), path)
	}
	return glob(pattern, path[strings.LastIndex(path, "/")+1:])
}

// fileRecords turns diffstat entries into file records.
func fileRecords(items []any) []any {
	out := make([]any, 0, len(items))
	for _, item := range items {
		path, _ := lookupString(item, "new.path")
		old, _ := lookupString(item, "old.path")
		if path == "" {
			path = old
		}
		if path == "" {
			continue
		}
		rec := map[string]any{"path": path}
		if old != "" && old != path {
			rec["old_path"] = old
		}
		for key, from := range map[string]string{"status": "status", "added": "lines_added", "removed": "lines_removed"} {
			if v, ok := lookup(item, from); ok && v != nil {
				rec[key] = v
			}
		}
		out = append(out, rec)
	}
	return out
}

// applyRules splits files into kept records and the excluded paths by
// category. The first matching rule names the category.
func applyRules(files []any, rules []pathRule) (kept []any, excluded map[string][]string) {
	excluded = map[string][]string{}
	for _, f := range files {
		path, _ := lookupString(f, "path")
		old, _ := lookupString(f, "old_path")
		category := ""
		for _, r := range rules {
			if r.matches(path) || old != "" && r.matches(old) {
				category = r.category
				break
			}
		}
		if category == "" {
			kept = append(kept, f)
			continue
		}
		excluded[category] = append(excluded[category], path)
	}
	return kept, excluded
}

// excludedNote reads e.g. "excluded 5 of 51 files: 3 lockfiles (go.sum,
// …), 2 generated (…)".
func excludedNote(excluded map[string][]string, total int) string {
	if len(excluded) == 0 {
		return ""
	}
	categories := make([]string, 0, len(excluded))
	n := 0
	for c, paths := range excluded {
		categories = append(categories, c)
		n += len(paths)
	}
	sort.Strings(categories)
	parts := make([]string, len(categories))
	for i, c := range categories {
		paths := excluded[c]
		listed := paths
		more := ""
		if len(listed) > maxListed {
			listed, more = listed[:maxListed], fmt.Sprintf(" and %d more", len(paths)-maxListed)
		}
		parts[i] = fmt.Sprintf("%d %s (%s%s)", len(paths), c, strings.Join(listed, ", "), more)
	}
	return fmt.Sprintf("excluded %d of %d files: %s", n, total, strings.Join(parts, ", "))
}

func explainRules(rules []pathRule, gitattributes string) string {
	var parts []string
	for _, r := range rules {
		parts = append(parts, r.category+" "+strings.Join(r.globs, ", "))
	}
	if gitattributes != "" {
		parts = append(parts, "linguist-generated in .gitattributes at "+gitattributes)
	}
	if len(parts) == 0 {
		return "file records, nothing excluded"
	}
	return "file records; exclude " + strings.Join(parts, "; ")
}

// readGeneratedAttributes reads .gitattributes at rev and returns its
// linguist-generated lines as a rule; a missing file has none.
func readGeneratedAttributes(ctx context.Context, in *Input, op catalog.Operation, rev string) ([]pathRule, error) {
	args := operation.Args{Values: map[string]operation.Arg{
		"commit": operation.Value(rev),
		"path":   operation.Value(".gitattributes"),
	}}
	for _, name := range []string{"workspace", "repo_slug"} {
		if v, ok := in.Target.field(name); ok {
			args.Values[name] = operation.Value(v)
		}
	}
	text, err := fetchText(ctx, in.Client, operationDef(op), args)
	var apiErr *client.APIError
	if errors.As(err, &apiErr) && apiErr.StatusCode == http.StatusNotFound {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var attrs []gitattribute
	for _, line := range strings.Split(text, "\n") {
		fields := strings.Fields(line)
		if len(fields) < 2 || strings.HasPrefix(fields[0], "#") {
			continue
		}
		for _, a := range fields[1:] {
			switch a {
			case "linguist-generated", "linguist-generated=true":
				attrs = append(attrs, gitattribute{pattern: fields[0], set: true})
			case "-linguist-generated", "!linguist-generated", "linguist-generated=false":
				attrs = append(attrs, gitattribute{pattern: fields[0]})
			}
		}
	}
	if len(attrs) == 0 {
		return nil, nil
	}
	return []pathRule{{category: gitattributesCategory, attributes: attrs}}, nil
}

// fetchText sends one operation and returns its text response.
func fetchText(ctx context.Context, c *client.BBClient, def operation.Def, args operation.Args) (string, error) {
	if c == nil {
		return "", client.ErrNoCredentials
	}
	req, err := operation.Build(def, args, operation.Options{})
	if err != nil {
		return "", err
	}
	res, err := handlers.Retrieve(ctx, c, req, handlers.Budget{MaxPages: 1}, "")
	if err != nil {
		return "", fmt.Errorf("%s: %w", def.ID, err)
	}
	switch v := res.Value.(type) {
	case nil:
		return "", nil
	case string:
		return v, nil
	}
	return "", fmt.Errorf("%s: expected a text response, got JSON", def.ID)
}

func resolveString(in *Input, v any, key string) (string, error) {
	r, err := in.Resolve(v)
	if err != nil {
		return "", fmt.Errorf("%s: %w", key, err)
	}
	switch t := r.(type) {
	case nil:
		return "", nil
	case string:
		return t, nil
	}
	return "", fmt.Errorf("%s: expected a string, got %s", key, describe(r))
}

// ─── diff_split ──────────────────────────────────────────────────────────────

type diffSplitConfig struct {
	// Spec is the commit range "<source>..<destination>" of the diff.
	Spec string `json:"spec"`
	// File and Hunk select one file and its first hunk (1-based); without
	// File every file of the input is read in turn.
	File any `json:"file"`
	Hunk any `json:"hunk"`
	// Context is the number of context lines around each change.
	Context int `json:"context"`
	// MaxLines and MaxBytes bound the text of one item; a line longer than
	// MaxBytes is cut.
	MaxLines int `json:"max_lines"`
	MaxBytes int `json:"max_bytes"`
	// GeneratedHeaders are globs matched against the first lines of the
	// new file; matching files are skipped when reading every file.
	GeneratedHeaders any `json:"generated_headers"`
}

// splitState is the part of the diff a diff_split run returns.
type splitState struct {
	// Spec is the commit range, so a cursor fails once the pull request
	// has new commits.
	Spec string `json:"c"`
	File string `json:"f"`
	// Hunk is the 0-based index of the first hunk.
	Hunk int `json:"h,omitempty"`
}

// compileDiffSplit: a diff_split step reads the diff of one file at a time
// (compare diff with path= and context=), splits it into hunks, and hunks
// longer than max_lines or max_bytes into parts, each one item:
// {path, status, hunk, hunks, part, range, text}. File metadata such as
// mode changes and renames is item hunk 0. Without file it walks the files
// of its input in order, one file per part, and its cursor continues with
// the next file.
func compileDiffSplit(s *StepConfig) (*Step, error) {
	var cfg diffSplitConfig
	if err := s.Decode(&cfg); err != nil {
		return nil, err
	}
	if len(s.From) != 1 {
		return nil, errors.New("diff_split reads exactly one step (from): the files to walk")
	}
	if cfg.Spec == "" {
		return nil, errors.New(`spec: the commit range "<source>..<destination>" is required`)
	}
	if cfg.Context < 0 || cfg.MaxLines < 0 || cfg.MaxBytes < 0 {
		return nil, errors.New("context, max_lines and max_bytes must not be negative")
	}
	if cfg.Context == 0 {
		cfg.Context = defaultContext
	}
	if cfg.MaxLines == 0 {
		cfg.MaxLines = defaultMaxLines
	}
	if cfg.MaxBytes == 0 {
		cfg.MaxBytes = defaultMaxBytes
	}
	var headers []string
	if cfg.GeneratedHeaders != nil {
		var err error
		if headers, err = stringList(cfg.GeneratedHeaders); err != nil {
			return nil, fmt.Errorf("generated_headers: %w", err)
		}
	}
	op, err := s.Operation(compareDiffOp)
	if err != nil {
		return nil, err
	}
	sp := &splitter{cfg: cfg, headers: headers, def: operationDef(op)}
	explain := fmt.Sprintf("one file per part, hunks of at most %d lines and %d bytes, %d context lines", cfg.MaxLines, cfg.MaxBytes, cfg.Context)
	if len(headers) > 0 {
		explain += fmt.Sprintf("; skip files whose first %d lines contain %s", headerLines, strings.Join(headers, ", "))
	}
	return &Step{Ops: []catalog.Operation{op}, Explain: explain, Pages: true, Run: sp.run}, nil
}

type splitter struct {
	cfg     diffSplitConfig
	headers []string
	def     operation.Def
}

func (sp *splitter) run(ctx context.Context, in *Input) (Output, error) {
	spec, err := resolveString(in, sp.cfg.Spec, "spec")
	if err != nil {
		return Output{}, err
	}
	if spec == "" {
		return Output{}, errors.New("spec: resolved to an empty commit range")
	}
	file, err := resolveString(in, sp.cfg.File, "file")
	if err != nil {
		return Output{}, err
	}
	hunk, err := sp.hunk(in)
	if err != nil {
		return Output{}, err
	}
	if hunk > 0 && file == "" {
		return Output{}, errors.New("hunk needs file")
	}
	files := in.From[0]
	st := splitState{Spec: spec, File: file}
	if hunk > 0 {
		st.Hunk = hunk - 1
	}
	if in.Cursor != "" {
		if st, err = decodeSplit(in.Cursor, spec, file, files); err != nil {
			return Output{}, err
		}
	}
	if st.File == "" {
		if len(files) == 0 {
			return Output{Notes: []string{"no files to read"}}, nil
		}
		st.File, _ = lookupString(files[0], "path")
	}

	var out Output
	for skips := 0; ; skips++ {
		text, err := fetchText(ctx, in.Client, sp.def, sp.args(in, spec, st.File))
		if err != nil {
			return Output{}, err
		}
		d := parseDiff(text)
		header, generated := d.generatedHeader(sp.headers)
		chunks := d.chunks(sp.cfg.MaxLines, sp.cfg.MaxBytes)
		out.Part = encodeSplit(st)
		if file != "" {
			if len(chunks) == 0 {
				return Output{}, fmt.Errorf("%s has no changes between %s", file, spec)
			}
			if generated {
				out.Notes = append(out.Notes, fmt.Sprintf("%s looks generated (%q)", file, header))
			}
			if out.Items, err = fileItems(chunks, st, statusOf(files, file)); err != nil {
				return Output{}, err
			}
			out.Notes = append(out.Notes, fmt.Sprintf("%s: %d hunks, %d context lines", file, len(d.hunks), sp.cfg.Context))
			return out, nil
		}
		i := indexOf(files, st.File)
		nextFile := ""
		if i+1 < len(files) {
			nextFile, _ = lookupString(files[i+1], "path")
		}
		out.Next = ""
		if nextFile != "" {
			out.Next = encodeSplit(splitState{Spec: spec, File: nextFile})
		}
		if generated {
			out.Notes = append(out.Notes, fmt.Sprintf("skipped %s: generated (%q)", st.File, header))
			if skips < maxSkips && nextFile != "" {
				st = splitState{Spec: spec, File: nextFile}
				continue
			}
			return out, nil
		}
		if out.Items, err = fileItems(chunks, st, statusOf(files, st.File)); err != nil {
			return Output{}, err
		}
		out.Notes = append(out.Notes, fmt.Sprintf("file %d of %d: %s, %d hunks (pass file=<path> to read one file)", i+1, len(files), st.File, len(d.hunks)))
		return out, nil
	}
}

func (sp *splitter) hunk(in *Input) (int, error) {
	v, err := in.Resolve(sp.cfg.Hunk)
	if err != nil || v == nil {
		return 0, err
	}
	n, err := strconv.Atoi(fmt.Sprint(v))
	if err != nil || n < 1 {
		return 0, fmt.Errorf("hunk: expected a positive integer, got %s", describe(v))
	}
	return n, nil
}

func (sp *splitter) args(in *Input, spec, path string) operation.Args {
	args := operation.Args{Values: map[string]operation.Arg{
		"spec":    operation.Value(spec),
		"path":    operation.Value(path),
		"context": operation.Value(sp.cfg.Context),
		"topic":   operation.Value(true),
	}}
	for _, name := range []string{"workspace", "repo_slug"} {
		if v, ok := in.Target.field(name); ok {
			args.Values[name] = operation.Value(v)
		}
	}
	return args
}

func encodeSplit(st splitState) string {
	b, _ := json.Marshal(st)
	return base64.RawURLEncoding.EncodeToString(b)
}

// decodeSplit checks a part against the run: the same commit range, the
// same file when one is passed, else a file of the walk.
func decodeSplit(raw, spec, file string, files []any) (splitState, error) {
	var st splitState
	b, err := base64.RawURLEncoding.DecodeString(raw)
	if err != nil || json.Unmarshal(b, &st) != nil || st.File == "" || st.Hunk < 0 {
		return st, fmt.Errorf("%w: malformed part", handlers.ErrInvalidCursor)
	}
	if st.Spec != spec {
		return st, fmt.Errorf("%w: the diff changed (%s, now %s); start again without cursor", handlers.ErrInvalidCursor, st.Spec, spec)
	}
	if file != "" && st.File != file {
		return st, fmt.Errorf("%w: issued for file %s, not %s", handlers.ErrInvalidCursor, st.File, file)
	}
	if file == "" && indexOf(files, st.File) < 0 {
		return st, fmt.Errorf("%w: %s is not one of the files to read", handlers.ErrInvalidCursor, st.File)
	}
	return st, nil
}

func indexOf(files []any, path string) int {
	for i, f := range files {
		if p, _ := lookupString(f, "path"); p == path {
			return i
		}
	}
	return -1
}

func statusOf(files []any, path string) any {
	if i := indexOf(files, path); i >= 0 {
		v, _ := lookup(files[i], "status")
		return v
	}
	return nil
}

// fileDiff is the diff of one file.
type fileDiff struct {
	// meta are the extended header lines (mode changes, renames, binary
	// notices), without the diff --git, index, --- and +++ lines.
	meta  []string
	hunks []hunkLines
}

type hunkLines struct {
	header string
	lines  []string
}

// chunk is one hunk, or one part of a long hunk, of a file's diff; hunk 0
// is the file metadata.
type chunk struct {
	hunk, part, parts int
	// rng is the hunk header with line numbers for this part.
	rng   string
	lines []string
}

func parseDiff(text string) fileDiff {
	var d fileDiff
	if strings.TrimSpace(text) == "" {
		return d
	}
	for _, line := range strings.Split(strings.TrimSuffix(text, "\n"), "\n") {
		if strings.HasPrefix(line, "@@") {
			d.hunks = append(d.hunks, hunkLines{header: line})
			continue
		}
		if len(d.hunks) > 0 {
			h := &d.hunks[len(d.hunks)-1]
			h.lines = append(h.lines, line)
			continue
		}
		switch {
		case strings.HasPrefix(line, "diff --git"), strings.HasPrefix(line, "index "),
			strings.HasPrefix(line, "--- "), strings.HasPrefix(line, "+++ "):
		default:
			d.meta = append(d.meta, line)
		}
	}
	return d
}

// chunks returns the metadata (if any) and the hunks, cut into parts of at
// most maxLines lines and maxBytes bytes.
func (d fileDiff) chunks(maxLines, maxBytes int) []chunk {
	var out []chunk
	if len(d.meta) > 0 {
		groups := splitLines(d.meta, maxLines, maxBytes)
		for p, g := range groups {
			out = append(out, chunk{hunk: 0, part: p + 1, parts: len(groups), rng: "file header", lines: g})
		}
	} else if len(d.hunks) == 0 {
		return nil
	}
	for i, h := range d.hunks {
		out = append(out, h.parts(i+1, maxLines, maxBytes)...)
	}
	return out
}

// parts cuts the hunk into parts of at most maxLines lines and maxBytes
// bytes, each with a header whose line numbers and counts describe the
// part. A line longer than maxBytes is cut and marked, so it still counts
// as one line.
func (h hunkLines) parts(n, maxLines, maxBytes int) []chunk {
	groups := splitLines(h.lines, maxLines, maxBytes)
	if len(groups) == 1 {
		return []chunk{{hunk: n, part: 1, parts: 1, rng: h.header, lines: groups[0]}}
	}
	oldLine, newLine, heading := parseHunkHeader(h.header)
	out := make([]chunk, 0, len(groups))
	for p, g := range groups {
		oldCount, newCount := countLines(g)
		rng := fmt.Sprintf("@@ -%d,%d +%d,%d @@%s", oldLine, oldCount, newLine, newCount, heading)
		out = append(out, chunk{hunk: n, part: p + 1, parts: len(groups), rng: rng, lines: g})
		oldLine += oldCount
		newLine += newCount
	}
	return out
}

func splitLines(raw []string, maxLines, maxBytes int) [][]string {
	lines := make([]string, len(raw))
	for i, l := range raw {
		lines[i] = cutLine(l, maxBytes)
	}
	var groups [][]string
	start, size := 0, 0
	for i, l := range lines {
		if i > start && (i-start == maxLines || size+len(l)+1 > maxBytes) {
			groups = append(groups, lines[start:i])
			start, size = i, 0
		}
		size += len(l) + 1
	}
	groups = append(groups, lines[start:])
	return groups
}

// cutLine cuts l to at most max bytes at a character boundary.
func cutLine(l string, max int) string {
	if len(l) <= max {
		return l
	}
	marker := fmt.Sprintf("…[%d bytes cut]", len(l)-max)
	end := max
	for end > 0 && !utf8.RuneStart(l[end]) {
		end--
	}
	return l[:end] + marker
}

// countLines returns how many lines of the old and the new file a part of
// a hunk covers.
func countLines(lines []string) (oldCount, newCount int) {
	for _, l := range lines {
		switch {
		case strings.HasPrefix(l, "-"):
			oldCount++
		case strings.HasPrefix(l, "+"):
			newCount++
		case strings.HasPrefix(l, `\`):
		default:
			oldCount++
			newCount++
		}
	}
	return oldCount, newCount
}

// parseHunkHeader reads "@@ -a,b +c,d @@ heading" into a, c and " heading".
func parseHunkHeader(h string) (oldLine, newLine int, heading string) {
	rest := strings.TrimPrefix(h, "@@ ")
	ranges, heading, _ := strings.Cut(rest, " @@")
	for _, r := range strings.Fields(ranges) {
		start, _, _ := strings.Cut(r[1:], ",")
		n, _ := strconv.Atoi(start)
		switch r[0] {
		case '-':
			oldLine = n
		case '+':
			newLine = n
		}
	}
	return oldLine, newLine, heading
}

// fileItems returns the items of the chunks from st.Hunk on; the metadata
// comes with the first hunk only.
func fileItems(chunks []chunk, st splitState, status any) ([]any, error) {
	hunks := chunks[len(chunks)-1].hunk
	if st.Hunk > 0 && st.Hunk >= hunks {
		return nil, fmt.Errorf("%s has %d hunks, not %d", st.File, hunks, st.Hunk+1)
	}
	var items []any
	for _, c := range chunks {
		if st.Hunk > 0 && c.hunk <= st.Hunk {
			continue
		}
		item := map[string]any{
			"path":  st.File,
			"hunk":  c.hunk,
			"hunks": hunks,
			"range": c.rng,
			"text":  strings.Join(c.lines, "\n"),
		}
		if status != nil {
			item["status"] = status
		}
		if c.parts > 1 {
			item["part"] = fmt.Sprintf("%d/%d", c.part, c.parts)
		}
		items = append(items, item)
	}
	return items, nil
}

// generatedHeader reports whether one of the first headerLines lines of the
// new file, as far as the diff shows them, contains a header glob, and
// returns that line. Deleted lines do not count.
func (d fileDiff) generatedHeader(globs []string) (string, bool) {
	if len(globs) == 0 || len(d.hunks) == 0 {
		return "", false
	}
	h := d.hunks[0]
	_, line, _ := parseHunkHeader(h.header)
	for _, l := range h.lines {
		if line > headerLines {
			break
		}
		if strings.HasPrefix(l, "-") || strings.HasPrefix(l, `\`) {
			continue
		}
		text := strings.TrimSpace(l[min(1, len(l)):])
		for _, g := range globs {
			if glob("*"+g+"*", text) {
				return text, true
			}
		}
		line++
	}
	return "", false
}
