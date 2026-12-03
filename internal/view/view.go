// Package view decides what of an API response is shown and encodes it.
//
// Shape applies a preset (concise, detailed, full) or an explicit list of
// dot-path fields to a decoded JSON response; Encode writes the result as
// markdown, table, json or ids. The full preset leaves the response untouched,
// so its encodings are exactly those of the output package. Raw text
// responses (diffs, patches) always pass through unchanged.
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

// Budget caps the length, in characters, of each text value in the concise
// preset.
type Budget struct {
	// Text applies to a single object.
	Text int
	// ListText applies to each item of a list shaped by preset fields; a
	// list without preset fields keeps the full text it needs (e.g.
	// comments) up to Text.
	ListText int
}

// DefaultBudget is used when Options.Budget is zero.
var DefaultBudget = Budget{Text: 2000, ListText: 80}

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
	r := &Response{raw: raw, value: raw}
	items, isList := raw.([]any)
	if _, isObject := raw.(map[string]any); !isObject && !isList {
		if len(opts.Fields) > 0 && raw != nil {
			return nil, ErrTextFields
		}
		return r, nil
	}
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
		budget := opts.Budget
		if budget == (Budget{}) {
			budget = DefaultBudget
		}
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
	if len(paths) > 0 {
		r.columns = paths
	}
	r.elided = s.elided
	return r, nil
}

// Value returns the shaped response.
func (r *Response) Value() any { return r.value }

// Elided returns the dot paths of text values that were truncated, in the
// order they were first truncated.
func (r *Response) Elided() []string { return r.elided }

// Encode writes the response to w in encoding (markdown, table, json or id).
// Shaped responses are encoded compactly: json without indentation, and a
// projection as "field: value" lines, or as an unpadded markdown table for a
// list. Identifiers (id) always come from the response as returned.
func (r *Response) Encode(w io.Writer, encoding string) error {
	if err := output.CheckFormat(encoding); err != nil {
		return err
	}
	if !r.shaped {
		return output.RenderToFormat(w, r.raw, encoding)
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
			return writeRecordTable(w, items, r.columns)
		}
		return writeRecordBlocks(w, items, r.columns)
	}
	return writeRecord(w, r.value, r.columns)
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
// limit (0: no limit) and, unless keepEmpty, drops null and empty values.
type shaper struct {
	limit     int
	keepEmpty bool
	elided    []string
}

func (s *shaper) clean(v any, path string) any {
	switch t := v.(type) {
	case map[string]any:
		out := make(map[string]any, len(t))
		for k, e := range t {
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
	if s.limit <= 0 || utf8.RuneCountInString(str) <= s.limit {
		return str
	}
	if !slices.Contains(s.elided, path) {
		s.elided = append(s.elided, path)
	}
	runes := []rune(str)
	return strings.TrimRight(string(runes[:s.limit]), " \n") + "…"
}

// isVerbatim reports whether str, the value at path, must stay usable as
// is: identifiers, names (e.g. branches) and URLs are never normalised,
// reformatted or truncated.
func isVerbatim(path, str string) bool {
	switch path[strings.LastIndex(path, ".")+1:] {
	case "id", "hash", "uuid", "name", "href":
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

// writeRecord writes one "field: value" line per column; multi-line text
// follows "field: |" indented by two spaces.
func writeRecord(w io.Writer, v any, columns []string) error {
	m, ok := v.(map[string]any)
	if !ok {
		_, err := fmt.Fprintln(w, text(v))
		return err
	}
	var sb strings.Builder
	for _, c := range columns {
		val, ok := lookup(m, strings.Split(c, "."))
		if !ok {
			continue
		}
		s := text(val)
		if !strings.Contains(s, "\n") {
			fmt.Fprintf(&sb, "%s: %s\n", c, s)
			continue
		}
		fmt.Fprintf(&sb, "%s: |\n", c)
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

func writeRecordBlocks(w io.Writer, items []any, columns []string) error {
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
		if err := writeRecord(w, item, columns); err != nil {
			return err
		}
	}
	return nil
}

// writeRecordTable writes items as a markdown table without padding. Columns
// that are empty in every item are left out.
func writeRecordTable(w io.Writer, items []any, columns []string) error {
	if len(items) == 0 {
		_, err := fmt.Fprintln(w, "(no results)")
		return err
	}
	rows := make([][]string, len(items))
	used := make([]bool, len(columns))
	for i, item := range items {
		m, _ := item.(map[string]any)
		rows[i] = make([]string, len(columns))
		for j, c := range columns {
			if m == nil {
				continue
			}
			if val, ok := lookup(m, strings.Split(c, ".")); ok {
				rows[i][j] = cell(text(val))
				used[j] = used[j] || rows[i][j] != ""
			}
		}
	}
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
		header[j], sep[j] = c, "---"
	}
	writeRow(header)
	writeRow(sep)
	for _, row := range rows {
		writeRow(row)
	}
	_, err := io.WriteString(w, sb.String())
	return err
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

func text(v any) string {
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
			if s := text(e); s != "" {
				parts = append(parts, s)
			}
		}
		return strings.Join(parts, ", ")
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
