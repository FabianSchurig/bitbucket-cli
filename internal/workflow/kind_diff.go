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
	defaultMaxLines = 120
	// headerLines is how many lines at the start of a file's diff are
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
			if matchPath(a.pattern, path) {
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
	Context  int `json:"context"`
	MaxLines int `json:"max_lines"`
	// GeneratedHeaders are globs matched against the first lines of each
	// file's diff; matching files are skipped when reading every file.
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
// longer than max_lines into parts, each one item:
// {path, status, hunk, hunks, part, range, text}. Without file it walks
// the files of its input in order, one file per part, and its cursor
// continues with the next file.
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
	if cfg.Context < 0 || cfg.MaxLines < 0 {
		return nil, errors.New("context and max_lines must not be negative")
	}
	if cfg.Context == 0 {
		cfg.Context = defaultContext
	}
	if cfg.MaxLines == 0 {
		cfg.MaxLines = defaultMaxLines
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
	explain := fmt.Sprintf("one file per part, hunks of at most %d lines, %d context lines", cfg.MaxLines, cfg.Context)
	if len(headers) > 0 {
		explain += "; skip files whose diff starts with " + strings.Join(headers, ", ")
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
		chunks := splitDiff(text, sp.cfg.MaxLines)
		header, generated := generatedHeader(chunks, sp.headers)
		if file != "" {
			if len(chunks) == 0 {
				return Output{}, fmt.Errorf("%s has no changes between %s", file, spec)
			}
			if generated {
				out.Notes = append(out.Notes, fmt.Sprintf("%s looks generated (%q)", file, header))
			}
			out.Items, err = fileItems(chunks, st, statusOf(files, file))
			if err != nil {
				return Output{}, err
			}
			out.Notes = append(out.Notes, fmt.Sprintf("%s: %d hunks, %d context lines", file, hunkCount(chunks), sp.cfg.Context))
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
		if generated && skips < maxSkips && nextFile != "" {
			out.Notes = append(out.Notes, fmt.Sprintf("skipped %s: generated (%q)", st.File, header))
			st = splitState{Spec: spec, File: nextFile}
			continue
		}
		if generated {
			out.Notes = append(out.Notes, fmt.Sprintf("skipped %s: generated (%q)", st.File, header))
			return out, nil
		}
		if out.Items, err = fileItems(chunks, st, statusOf(files, st.File)); err != nil {
			return Output{}, err
		}
		out.Notes = append(out.Notes, fmt.Sprintf("file %d of %d: %s, %d hunks (pass file=<path> to read one file)", i+1, len(files), st.File, hunkCount(chunks)))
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

// chunk is one hunk, or one part of a long hunk, of a file's diff.
type chunk struct {
	hunk, part, parts int
	// rng is the hunk header with line numbers for this part.
	rng   string
	lines []string
}

// splitDiff splits the diff of one file into hunks of at most maxLines
// lines. A diff without hunks (binary file, rename, mode change) is one
// chunk with hunk 0 holding its header lines.
func splitDiff(text string, maxLines int) []chunk {
	if strings.TrimSpace(text) == "" {
		return nil
	}
	var head []string
	var hunks []hunkLines
	for _, line := range strings.Split(strings.TrimSuffix(text, "\n"), "\n") {
		if strings.HasPrefix(line, "@@") {
			hunks = append(hunks, hunkLines{header: line})
			continue
		}
		if len(hunks) == 0 {
			if !strings.HasPrefix(line, "diff --git") && !strings.HasPrefix(line, "index ") {
				head = append(head, line)
			}
			continue
		}
		h := &hunks[len(hunks)-1]
		h.lines = append(h.lines, line)
	}
	if len(hunks) == 0 {
		return []chunk{{rng: "no hunks", lines: head}}
	}
	var out []chunk
	for i, h := range hunks {
		out = append(out, h.parts(i+1, maxLines)...)
	}
	return out
}

type hunkLines struct {
	header string
	lines  []string
}

// parts cuts the hunk into parts of at most maxLines lines, each with a
// header whose line numbers and counts describe the part.
func (h hunkLines) parts(n, maxLines int) []chunk {
	if len(h.lines) <= maxLines {
		return []chunk{{hunk: n, part: 1, parts: 1, rng: h.header, lines: h.lines}}
	}
	oldLine, newLine, heading := parseHunkHeader(h.header)
	count := (len(h.lines) + maxLines - 1) / maxLines
	out := make([]chunk, 0, count)
	for p := 0; p < count; p++ {
		lines := h.lines[p*maxLines : min((p+1)*maxLines, len(h.lines))]
		oldCount, newCount := 0, 0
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
		rng := fmt.Sprintf("@@ -%d,%d +%d,%d @@%s", oldLine, oldCount, newLine, newCount, heading)
		out = append(out, chunk{hunk: n, part: p + 1, parts: count, rng: rng, lines: lines})
		oldLine += oldCount
		newLine += newCount
	}
	return out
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

func hunkCount(chunks []chunk) int {
	if len(chunks) == 0 {
		return 0
	}
	return chunks[len(chunks)-1].hunk
}

// fileItems returns the items of the chunks from st.Hunk on.
func fileItems(chunks []chunk, st splitState, status any) ([]any, error) {
	hunks := hunkCount(chunks)
	if st.Hunk > 0 && st.Hunk >= hunks {
		return nil, fmt.Errorf("%s has %d hunks, not %d", st.File, hunks, st.Hunk+1)
	}
	var items []any
	for _, c := range chunks {
		if c.hunk > 0 && c.hunk <= st.Hunk {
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

// generatedHeader reports whether one of the first lines of the diff
// contains a header glob, and returns that line.
func generatedHeader(chunks []chunk, globs []string) (string, bool) {
	if len(globs) == 0 || len(chunks) == 0 {
		return "", false
	}
	seen := 0
	for _, c := range chunks {
		for _, l := range c.lines {
			if seen++; seen > headerLines {
				return "", false
			}
			text := strings.TrimSpace(strings.TrimLeft(l, "+- "))
			for _, g := range globs {
				if glob("*"+g+"*", text) {
					return text, true
				}
			}
		}
	}
	return "", false
}
