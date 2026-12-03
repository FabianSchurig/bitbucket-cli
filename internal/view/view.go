// Package view decides what of an API response is shown and encodes it.
//
// Shape applies a preset (concise, detailed, full) or an explicit list of
// dot-path fields to a decoded JSON response; Encode writes the result as
// csv, markdown, table, json or ids. The full preset leaves the response
// untouched, so its encodings other than csv are exactly those of the output
// package. Raw text responses (diffs, patches, logs) pass through byte for
// byte; the concise preset keeps only the lines that fit the budget.
package view

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/FabianSchurig/bitbucket-cli/internal/output"
)

// Preset names how much of a response is kept.
type Preset string

const (
	// Concise keeps the preset's concise fields, or every field minus the
	// strip rules, and truncates long text.
	Concise Preset = "concise"
	// Detailed keeps the preset's detailed fields, or every field minus the
	// strip rules.
	Detailed Preset = "detailed"
	// Full is the response as returned by Bitbucket.
	Full Preset = "full"
)

// Presets lists the valid presets.
var Presets = []Preset{Concise, Detailed, Full}

// ParsePreset returns the preset named s.
func ParsePreset(s string) (Preset, error) {
	for _, p := range Presets {
		if string(p) == s {
			return p, nil
		}
	}
	return "", fmt.Errorf("unknown view %q (valid: concise, detailed, full)", s)
}

// Spec holds the dot-path fields of a resource's presets, as declared by the
// x-bb-view extension of its response schema. A path traverses arrays, so
// "reviewers.display_name" selects the name of every reviewer.
type Spec struct {
	Concise  []string `json:"concise,omitempty"`
	Detailed []string `json:"detailed,omitempty"`
	// ID are the identifier keys of the id encoding, in priority order:
	// each item is identified by the first that has a value.
	ID []string `json:"id,omitempty"`
	// FullText are text fields that the concise preset never cuts (e.g.
	// the body of a comment).
	FullText []string `json:"full_text,omitempty"`
}

func (s Spec) fields(p Preset) []string {
	switch p {
	case Concise:
		return s.Concise
	case Detailed:
		return s.Detailed
	}
	return nil
}

// Budget caps the length of text in the concise preset.
type Budget struct {
	// Text caps each text value of a single object, in characters.
	Text int
	// ListText caps each text value of the items of a list shaped by
	// preset fields, in characters; a list without preset fields keeps the
	// full text it needs up to Text.
	ListText int
	// Raw caps a text response (diff, patch, log), in bytes. The text is
	// cut at the end of the last line that fits.
	Raw int
}

// DefaultBudget is used when Options.Budget is zero.
var DefaultBudget = Budget{Text: 2000, ListText: 80, Raw: 32000}

// Encodings lists the valid encodings of Encode.
var Encodings = []string{"csv", "markdown", "table", "json", "id"}

// CheckEncoding returns an error when encoding is not one of Encodings.
func CheckEncoding(encoding string) error {
	if slices.Contains(Encodings, encoding) {
		return nil
	}
	return fmt.Errorf("unknown output format: %s (valid: %s)", encoding, strings.Join(Encodings, ", "))
}

// TextCut describes how much of a text response is kept.
type TextCut struct {
	Bytes, TotalBytes int
	Lines, TotalLines int
}

// Options select what Shape keeps.
type Options struct {
	// Preset defaults to Concise.
	Preset Preset
	// Fields, when set, replace the preset: exactly these dot paths are
	// kept, nothing is truncated, and a path that matches nothing is an
	// *UnknownFieldError.
	Fields []string
	// Budget defaults to DefaultBudget.
	Budget Budget
}

// UnknownFieldError reports a requested field that the response does not
// have, with the keys that exist where the path stopped matching.
type UnknownFieldError struct {
	Field  string
	Parent string   // path of the object that lacks the key; "" for the top level
	Valid  []string // keys of that object, sorted
}

func (e *UnknownFieldError) Error() string {
	switch {
	case e.Valid == nil:
		return fmt.Sprintf("unknown field %q: %s has no fields", e.Field, e.Parent)
	case e.Parent == "":
		return fmt.Sprintf("unknown field %q (valid: %s)", e.Field, strings.Join(e.Valid, ", "))
	default:
		return fmt.Sprintf("unknown field %q (valid under %s: %s)", e.Field, e.Parent, strings.Join(e.Valid, ", "))
	}
}

// ErrTextFields is returned when fields are requested for a text response.
var ErrTextFields = errors.New("fields apply to JSON responses only; this operation returns text")

// Response is a shaped response, ready to encode.
type Response struct {
	raw    any
	value  any
	shaped bool
	// columns are the dot paths of a projection, in order; nil when the
	// whole (stripped) response is kept.
	columns []string
	elided  []string
	ids     []string
	cut     *TextCut
}

// Shape applies opts to raw, a decoded JSON response (map, list of items,
// text or nil), using the preset fields of spec.
func Shape(raw any, spec Spec, opts Options) (*Response, error) {
	preset := opts.Preset
	if preset == "" {
		preset = Concise
	}
	if _, err := ParsePreset(string(preset)); err != nil {
		return nil, err
	}
	budget := opts.Budget
	if budget == (Budget{}) {
		budget = DefaultBudget
	}
	r := &Response{raw: raw, value: raw}
	items, isList := raw.([]any)
	if _, isObject := raw.(map[string]any); !isObject && !isList {
		if len(opts.Fields) > 0 && raw != nil {
			return nil, ErrTextFields
		}
		if s, ok := raw.(string); ok && preset == Concise {
			r.value, r.cut = cutText(s, budget.Raw)
		}
		return r, nil
	}
	r.ids = spec.ID
	explicit := len(opts.Fields) > 0
	if preset == Full && !explicit {
		return r, nil
	}

	paths := opts.Fields
	if explicit {
		if err := checkFields(raw, paths); err != nil {
			return nil, err
		}
	} else {
		paths = spec.fields(preset)
	}

	s := shaper{keepEmpty: explicit}
	if preset == Concise && !explicit {
		s.full = spec.FullText
		s.limit = budget.Text
		if isList && len(paths) > 0 {
			s.limit = budget.ListText
		}
	}
	shapeItem := func(item any) any {
		m, ok := item.(map[string]any)
		if !ok {
			return s.clean(item, "")
		}
		if len(paths) > 0 {
			return s.clean(project(m, paths), "")
		}
		return s.clean(strip(m), "")
	}
	if isList {
		out := make([]any, len(items))
		for i, item := range items {
			out[i] = shapeItem(item)
		}
		r.value = out
	} else {
		r.value = shapeItem(raw)
	}
	r.shaped = true
	r.elided = s.elided
	if len(paths) > 0 {
		r.columns = paths
		sort.SliceStable(r.elided, func(i, j int) bool {
			return columnIndex(paths, r.elided[i]) < columnIndex(paths, r.elided[j])
		})
	}
	return r, nil
}

// columnIndex returns the position of path in columns, or len(columns).
func columnIndex(columns []string, path string) int {
	if i := slices.Index(columns, path); i >= 0 {
		return i
	}
	return len(columns)
}

// Value returns the shaped response.
func (r *Response) Value() any { return r.value }

// Elided returns the dot paths of text values that were truncated, in
// column order (key order without preset fields).
func (r *Response) Elided() []string { return r.elided }

// Cut reports how much of a text response is kept, or nil when it is whole.
func (r *Response) Cut() *TextCut { return r.cut }

// Encode writes the response to w in encoding (see Encodings).
//
// Shaped responses are encoded compactly: json without indentation, and a
// projection as "field: value" lines, or as an unpadded markdown table for a
// list. csv writes a list as CSV with dot-path column headers and any other
// shaped object as "field: value" lines, joining array values with ";"; a
// text response is written byte for byte and a full response as markdown.
// Identifiers (id) always come from the response as returned, using the
// spec's identifier keys when it declares them.
func (r *Response) Encode(w io.Writer, encoding string) error {
	if err := CheckEncoding(encoding); err != nil {
		return err
	}
	if encoding == "id" && len(r.ids) > 0 {
		return writeIDs(w, r.raw, r.ids)
	}
	if encoding == "csv" {
		return r.encodeCSV(w)
	}
	if !r.shaped {
		return output.RenderToFormat(w, r.value, encoding)
	}
	switch {
	case encoding == "id":
		return output.RenderToFormat(w, r.raw, encoding)
	case encoding == "json":
		enc := json.NewEncoder(w)
		enc.SetEscapeHTML(false)
		return enc.Encode(r.value)
	case r.columns == nil:
		return output.RenderToFormat(w, r.value, encoding)
	}
	if items, ok := r.value.([]any); ok {
		if encoding == "markdown" {
			return writeRecordTable(w, items, pathColumns(r.columns))
		}
		return writeRecordBlocks(w, items, pathColumns(r.columns))
	}
	return writeRecord(w, r.value, pathColumns(r.columns), ", ")
}

func (r *Response) encodeCSV(w io.Writer) error {
	if s, ok := r.value.(string); ok {
		_, err := io.WriteString(w, s)
		return err
	}
	if !r.shaped {
		return output.RenderToFormat(w, r.value, "markdown")
	}
	value := r.value
	if items, ok := value.([]any); ok && r.columns == nil && !allObjects(items) {
		value = scalarItems(items)
	}
	columns := pathColumns(r.columns)
	if r.columns == nil {
		columns = leafColumns(value)
	}
	if items, ok := value.([]any); ok {
		return writeCSV(w, items, columns)
	}
	return writeRecord(w, value, columns, csvArraySep)
}

// cutText keeps the lines of s that fit into limit bytes (0: no limit); a
// first line longer than limit is cut at a character boundary.
func cutText(s string, limit int) (string, *TextCut) {
	if limit <= 0 || len(s) <= limit {
		return s, nil
	}
	end := strings.LastIndexByte(s[:limit], '\n') + 1
	if end == 0 {
		end = limit
		for end > 0 && !utf8.RuneStart(s[end]) {
			end--
		}
	}
	shown := s[:end]
	return shown, &TextCut{
		Bytes:      len(shown),
		TotalBytes: len(s),
		Lines:      lineCount(shown),
		TotalLines: lineCount(s),
	}
}

func lineCount(s string) int {
	n := strings.Count(s, "\n")
	if s != "" && !strings.HasSuffix(s, "\n") {
		n++
	}
	return n
}

// ─── Projection and strip rules ──────────────────────────────────────────────

func project(m map[string]any, paths []string) map[string]any {
	out := map[string]any{}
	for _, p := range paths {
		projectInto(out, m, strings.Split(p, "."))
	}
	return out
}

// projectInto copies the value at segs from src into dst, keeping the
// nesting, and reports whether the path exists. A path through an array is
// applied to every element; a path through null or an empty array exists.
func projectInto(dst, src map[string]any, segs []string) bool {
	v, ok := src[segs[0]]
	if !ok {
		return false
	}
	if len(segs) == 1 {
		dst[segs[0]] = v
		return true
	}
	switch c := v.(type) {
	case nil:
		if _, set := dst[segs[0]]; !set {
			dst[segs[0]] = nil
		}
		return true
	case map[string]any:
		sub, _ := dst[segs[0]].(map[string]any)
		if sub == nil {
			sub = map[string]any{}
		}
		if !projectInto(sub, c, segs[1:]) {
			return false
		}
		dst[segs[0]] = sub
		return true
	case []any:
		arr, _ := dst[segs[0]].([]any)
		if arr == nil {
			arr = make([]any, len(c))
		}
		found := len(c) == 0
		for i, e := range c {
			em, ok := e.(map[string]any)
			if !ok {
				continue
			}
			sub, _ := arr[i].(map[string]any)
			if sub == nil {
				sub = map[string]any{}
			}
			if projectInto(sub, em, segs[1:]) {
				arr[i] = sub
				found = true
			}
		}
		if found {
			dst[segs[0]] = arr
		}
		return found
	}
	return false
}

// strip drops what repeats or decorates other fields: links other than the
// web page (html), avatars, server-rendered HTML (rendered, and html or
// markup next to the raw text) and the summary of an object that has a
// description.
func strip(v any) any {
	switch t := v.(type) {
	case map[string]any:
		_, hasDesc := t["description"]
		_, hasRaw := t["raw"]
		out := make(map[string]any, len(t))
		for k, e := range t {
			switch {
			case k == "rendered" || k == "avatar":
			case k == "summary" && hasDesc:
			case (k == "html" || k == "markup") && hasRaw:
			case k == "links":
				if links, ok := e.(map[string]any); ok && links["html"] != nil {
					out[k] = map[string]any{"html": links["html"]}
				}
			default:
				out[k] = strip(e)
			}
		}
		return out
	case []any:
		out := make([]any, len(t))
		for i, e := range t {
			out[i] = strip(e)
		}
		return out
	}
	return v
}

// shaper normalises text, shortens timestamps, truncates text longer than
// limit (0: no limit) except at the paths in full and, unless keepEmpty,
// drops null and empty values.
type shaper struct {
	limit     int
	full      []string
	keepEmpty bool
	elided    []string
}

func (s *shaper) clean(v any, path string) any {
	switch t := v.(type) {
	case map[string]any:
		out := make(map[string]any, len(t))
		for _, k := range sortedKeys(t) {
			e := t[k]
			c := s.clean(e, joinPath(path, k))
			if s.keepEmpty || !isEmpty(c) {
				out[k] = c
			}
		}
		return out
	case []any:
		out := make([]any, 0, len(t))
		for _, e := range t {
			out = append(out, s.clean(e, path))
		}
		return out
	case string:
		return s.text(t, path)
	}
	return v
}

func (s *shaper) text(str, path string) string {
	if isVerbatim(path, str) {
		return str
	}
	if ts := shortTimestamp(str); ts != "" {
		return ts
	}
	str = normalizeText(str)
	if s.limit <= 0 || utf8.RuneCountInString(str) <= s.limit || slices.Contains(s.full, path) {
		return str
	}
	if !slices.Contains(s.elided, path) {
		s.elided = append(s.elided, path)
	}
	runes := []rune(str)
	return strings.TrimRight(string(runes[:s.limit]), " \n") + "…"
}

// isVerbatim reports whether str, the value at path, must stay usable as
// is: identifiers, names (e.g. branches and refs), file paths and URLs are never
// normalised, reformatted or truncated.
func isVerbatim(path, str string) bool {
	switch path[strings.LastIndex(path, ".")+1:] {
	case "id", "hash", "uuid", "name", "slug", "full_name", "path", "ref_name", "href":
		return true
	}
	return strings.HasPrefix(str, "https://") || strings.HasPrefix(str, "http://")
}

func isEmpty(v any) bool {
	switch t := v.(type) {
	case nil:
		return true
	case string:
		return t == ""
	case map[string]any:
		return len(t) == 0
	case []any:
		return len(t) == 0
	}
	return false
}

// shortTimestamp returns an RFC 3339 timestamp in UTC to the minute
// ("2026-12-03T07:13Z"), or "" when s is not a timestamp.
func shortTimestamp(s string) string {
	if len(s) < len("2006-01-02T15:04:05Z") || s[4] != '-' || s[10] != 'T' {
		return ""
	}
	t, err := time.Parse(time.RFC3339Nano, s)
	if err != nil {
		return ""
	}
	return t.UTC().Format("2006-01-02T15:04Z")
}

// normalizeText unifies line endings, drops trailing spaces, collapses runs
// of blank lines and leading or trailing blank lines; leading indentation
// (e.g. of a markdown code block) is kept.
func normalizeText(s string) string {
	s = strings.ReplaceAll(s, "\r\n", "\n")
	s = strings.ReplaceAll(s, "\r", "\n")
	lines := strings.Split(s, "\n")
	out := lines[:0]
	blank := false
	for _, l := range lines {
		l = strings.TrimRight(l, " \t")
		if l == "" {
			if blank {
				continue
			}
			blank = true
		} else {
			blank = false
		}
		out = append(out, l)
	}
	return strings.Trim(strings.Join(out, "\n"), "\n")
}

// ─── Field validation ────────────────────────────────────────────────────────

func checkFields(raw any, paths []string) error {
	var objects []map[string]any
	if items, ok := raw.([]any); ok {
		for _, item := range items {
			if m, ok := item.(map[string]any); ok {
				objects = append(objects, m)
			}
		}
	} else if m, ok := raw.(map[string]any); ok {
		objects = append(objects, m)
	}
	for _, p := range paths {
		segs := strings.Split(p, ".")
		if slices.Contains(segs, "") {
			return fmt.Errorf("invalid field %q: expected a dot path such as author.display_name", p)
		}
		if len(objects) == 0 || anyHas(objects, segs) {
			continue
		}
		return unknownField(objects[0], p, segs)
	}
	return nil
}

func anyHas(objects []map[string]any, segs []string) bool {
	for _, m := range objects {
		if projectInto(map[string]any{}, m, segs) {
			return true
		}
	}
	return false
}

func unknownField(m map[string]any, field string, segs []string) error {
	cur := m
	for i, seg := range segs {
		v, ok := cur[seg]
		if !ok {
			return &UnknownFieldError{Field: field, Parent: strings.Join(segs[:i], "."), Valid: sortedKeys(cur)}
		}
		next := firstObject(v)
		if next == nil {
			return &UnknownFieldError{Field: field, Parent: strings.Join(segs[:i+1], ".")}
		}
		cur = next
	}
	return &UnknownFieldError{Field: field}
}

func firstObject(v any) map[string]any {
	switch t := v.(type) {
	case map[string]any:
		return t
	case []any:
		for _, e := range t {
			if m, ok := e.(map[string]any); ok {
				return m
			}
		}
	}
	return nil
}

// ─── Record encoding ─────────────────────────────────────────────────────────

// column is a dot path and the keys it looks up, which may themselves
// contain dots.
type column struct {
	name string
	segs []string
}

func pathColumns(paths []string) []column {
	columns := make([]column, len(paths))
	for i, p := range paths {
		columns[i] = column{name: p, segs: strings.Split(p, ".")}
	}
	return columns
}

// writeRecord writes one "field: value" line per column, joining array
// values with sep; multi-line text follows "field: |" indented by two spaces.
func writeRecord(w io.Writer, v any, columns []column, sep string) error {
	m, ok := v.(map[string]any)
	if !ok {
		_, err := fmt.Fprintln(w, joinText(v, sep))
		return err
	}
	var sb strings.Builder
	for _, c := range columns {
		val, ok := lookup(m, c.segs)
		if !ok {
			continue
		}
		s := joinText(val, sep)
		if !strings.Contains(s, "\n") {
			fmt.Fprintf(&sb, "%s: %s\n", c.name, s)
			continue
		}
		fmt.Fprintf(&sb, "%s: |\n", c.name)
		for _, line := range strings.Split(s, "\n") {
			if line == "" {
				sb.WriteString("\n")
			} else {
				fmt.Fprintf(&sb, "  %s\n", line)
			}
		}
	}
	_, err := io.WriteString(w, sb.String())
	return err
}

func writeRecordBlocks(w io.Writer, items []any, columns []column) error {
	if len(items) == 0 {
		_, err := fmt.Fprintln(w, "(no results)")
		return err
	}
	for i, item := range items {
		if i > 0 {
			if _, err := fmt.Fprintln(w); err != nil {
				return err
			}
		}
		if err := writeRecord(w, item, columns, ", "); err != nil {
			return err
		}
	}
	return nil
}

// writeRecordTable writes items as a markdown table without padding. Columns
// that are empty in every item are left out.
func writeRecordTable(w io.Writer, items []any, columns []column) error {
	if len(items) == 0 {
		_, err := fmt.Fprintln(w, "(no results)")
		return err
	}
	rows, used := tableCells(items, columns, func(v any) string { return cell(text(v)) })
	var sb strings.Builder
	writeRow := func(cells []string) {
		sb.WriteString("|")
		for j, c := range cells {
			if used[j] {
				sb.WriteString(" " + c + " |")
			}
		}
		sb.WriteString("\n")
	}
	header := make([]string, len(columns))
	sep := make([]string, len(columns))
	for j, c := range columns {
		header[j], sep[j] = c.name, "---"
	}
	writeRow(header)
	writeRow(sep)
	for _, row := range rows {
		writeRow(row)
	}
	_, err := io.WriteString(w, sb.String())
	return err
}

// tableCells formats the value of every column of every item, and reports
// which columns have a value in any item.
func tableCells(items []any, columns []column, format func(any) string) (rows [][]string, used []bool) {
	rows = make([][]string, len(items))
	used = make([]bool, len(columns))
	for i, item := range items {
		m, _ := item.(map[string]any)
		rows[i] = make([]string, len(columns))
		for j, c := range columns {
			if m == nil {
				continue
			}
			if val, ok := lookup(m, c.segs); ok {
				rows[i][j] = format(val)
				used[j] = used[j] || rows[i][j] != ""
			}
		}
	}
	return rows, used
}

// csvArraySep joins the values of an array in one CSV cell.
const csvArraySep = ";"

// writeCSV writes items as RFC 4180 CSV: a header row of dot paths, then
// one row per item. Columns that are empty in every item are left out. An
// empty list is a "#" comment line, so the output always parses.
func writeCSV(w io.Writer, items []any, columns []column) error {
	if len(items) == 0 {
		_, err := io.WriteString(w, "# no results\n")
		return err
	}
	rows, used := tableCells(items, columns, func(v any) string { return joinText(v, csvArraySep) })
	var sb strings.Builder
	writeRow := func(cells []string) {
		first, empty := true, true
		for j, c := range cells {
			if !used[j] {
				continue
			}
			if !first {
				sb.WriteByte(',')
			}
			sb.WriteString(csvField(c, first))
			first, empty = false, empty && c == ""
		}
		if empty {
			// A blank line is skipped by CSV readers.
			sb.WriteString(`""`)
		}
		sb.WriteByte('\n')
	}
	header := make([]string, len(columns))
	for j, c := range columns {
		header[j] = c.name
	}
	writeRow(header)
	for _, row := range rows {
		writeRow(row)
	}
	_, err := io.WriteString(w, sb.String())
	return err
}

// csvField quotes s when it holds a separator, quote or line break, or, in
// the first column, starts with "#" (which readers take for a comment).
func csvField(s string, first bool) string {
	if strings.ContainsAny(s, ",\"\r\n") || first && strings.HasPrefix(s, "#") {
		return `"` + strings.ReplaceAll(s, `"`, `""`) + `"`
	}
	return s
}

// leafColumns returns the columns of the scalar values in v (an object or a
// list of objects): keys in order within an object, columns in the order
// they first appear across items. A column through an array of objects
// applies to every element.
func leafColumns(v any) []column {
	var out []column
	seen := map[string]bool{}
	var walk func(v any, segs []string)
	walk = func(v any, segs []string) {
		switch t := v.(type) {
		case map[string]any:
			for _, k := range sortedKeys(t) {
				walk(t[k], append(slices.Clip(segs), k))
			}
			return
		case []any:
			if len(t) > 0 && allObjects(t) {
				for _, e := range t {
					walk(e, segs)
				}
				return
			}
		}
		if key := strings.Join(segs, "\x00"); len(segs) > 0 && !seen[key] {
			seen[key] = true
			out = append(out, column{name: strings.Join(segs, "."), segs: segs})
		}
	}
	if items, ok := v.([]any); ok {
		for _, item := range items {
			walk(item, nil)
		}
	} else {
		walk(v, nil)
	}
	return out
}

// scalarItems puts every item that is not an object under a "value" key,
// so that lists of strings or numbers get a column.
func scalarItems(items []any) []any {
	out := make([]any, len(items))
	for i, item := range items {
		if _, ok := item.(map[string]any); ok {
			out[i] = item
		} else {
			out[i] = map[string]any{"value": item}
		}
	}
	return out
}

func allObjects(items []any) bool {
	for _, e := range items {
		if _, ok := e.(map[string]any); !ok {
			return false
		}
	}
	return true
}

// writeIDs prints one identifier per object: the first of keys (dot paths)
// with a scalar value. Identifiers are collected before anything is written
// so a failure never leaves partial output.
func writeIDs(w io.Writer, raw any, keys []string) error {
	var objects []any
	switch t := raw.(type) {
	case nil:
		return nil
	case []any:
		objects = t
	case map[string]any:
		objects = []any{t}
	default:
		return output.ErrTextResponse
	}
	ids := make([]string, 0, len(objects))
	for i, o := range objects {
		id := ""
		if m, ok := o.(map[string]any); ok {
			for _, k := range keys {
				if v, ok := lookup(m, strings.Split(k, ".")); ok && isScalar(v) {
					if id = text(v); id != "" {
						break
					}
				}
			}
		}
		if id == "" {
			return fmt.Errorf("item %d has none of %s: %w", i+1, strings.Join(keys, ", "), output.ErrNoIdentifier)
		}
		ids = append(ids, id)
	}
	for _, id := range ids {
		if _, err := fmt.Fprintln(w, id); err != nil {
			return err
		}
	}
	return nil
}

func isScalar(v any) bool {
	switch v.(type) {
	case string, float64, json.Number:
		return true
	}
	return false
}

// lookup returns the value at segs; through an array it returns the values
// of all elements.
func lookup(v any, segs []string) (any, bool) {
	if len(segs) == 0 {
		return v, true
	}
	switch t := v.(type) {
	case map[string]any:
		e, ok := t[segs[0]]
		if !ok {
			return nil, false
		}
		return lookup(e, segs[1:])
	case []any:
		var out []any
		for _, e := range t {
			if val, ok := lookup(e, segs); ok && !isEmpty(val) {
				out = append(out, val)
			}
		}
		return out, true
	}
	return nil, v == nil
}

func text(v any) string { return joinText(v, ", ") }

// joinText formats v as text, joining array values with sep.
func joinText(v any, sep string) string {
	switch t := v.(type) {
	case nil:
		return ""
	case string:
		return t
	case float64:
		return strconv.FormatFloat(t, 'f', -1, 64)
	case json.Number:
		return t.String()
	case bool:
		return strconv.FormatBool(t)
	case []any:
		parts := make([]string, 0, len(t))
		for _, e := range t {
			if s := joinText(e, sep); s != "" {
				parts = append(parts, s)
			}
		}
		return strings.Join(parts, sep)
	}
	b, err := json.Marshal(v)
	if err != nil {
		return fmt.Sprint(v)
	}
	return string(b)
}

// cell puts s on one line and escapes the markdown column separator.
func cell(s string) string {
	return strings.ReplaceAll(strings.Join(strings.Fields(s), " "), "|", `\|`)
}

func joinPath(prefix, key string) string {
	if prefix == "" {
		return key
	}
	return prefix + "." + key
}

func sortedKeys(m map[string]any) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}
