package workflow

import (
	"encoding/json"
	"fmt"
	"regexp"
	"sort"
	"strconv"
	"strings"
)

// predicateOps are the operators of a where clause. The set is closed:
// anything that needs more logic becomes a step kind.
var predicateOps = []string{"eq", "ne", "in", "exists", "glob", "not_glob"}

// predicate is one compiled "field: {op: value}" condition.
type predicate struct {
	field string
	op    string
	value any
	globs []string
}

// compileWhere checks a where clause and returns its predicates sorted by
// field and operator, so evaluation and explain output are deterministic.
func compileWhere(where map[string]map[string]any) ([]predicate, error) {
	fields := make([]string, 0, len(where))
	for f := range where {
		fields = append(fields, f)
	}
	sort.Strings(fields)
	var preds []predicate
	for _, field := range fields {
		if field == "" || strings.Contains(field, "..") || strings.HasPrefix(field, ".") || strings.HasSuffix(field, ".") {
			return nil, fmt.Errorf("where: invalid field %q: expected a dot path such as user.display_name", field)
		}
		ops := where[field]
		if len(ops) == 0 {
			return nil, fmt.Errorf("where %s: no operator (valid: %s)", field, strings.Join(predicateOps, ", "))
		}
		names := make([]string, 0, len(ops))
		for op := range ops {
			names = append(names, op)
		}
		sort.Strings(names)
		for _, op := range names {
			p, err := newPredicate(field, op, ops[op])
			if err != nil {
				return nil, fmt.Errorf("where %s: %w", field, err)
			}
			preds = append(preds, p)
		}
	}
	return preds, nil
}

func newPredicate(field, op string, value any) (predicate, error) {
	p := predicate{field: field, op: op, value: value}
	switch op {
	case "eq", "ne":
		if !isScalar(value) {
			return p, fmt.Errorf("%s needs a scalar value, got %s", op, describe(value))
		}
	case "in":
		list, ok := value.([]any)
		if !ok || len(list) == 0 {
			return p, fmt.Errorf("in needs a non-empty list, got %s", describe(value))
		}
		for _, v := range list {
			if !isScalar(v) {
				return p, fmt.Errorf("in needs a list of scalars, got %s", describe(v))
			}
		}
	case "exists":
		if _, ok := value.(bool); !ok {
			return p, fmt.Errorf("exists needs true or false, got %s", describe(value))
		}
	case "glob", "not_glob":
		globs, err := stringList(value)
		if err != nil {
			return p, fmt.Errorf("%s: %w", op, err)
		}
		p.globs = globs
	default:
		return p, fmt.Errorf("unknown operator %q (valid: %s)", op, strings.Join(predicateOps, ", "))
	}
	return p, nil
}

// match reports whether item satisfies p. A missing field is null.
func (p predicate) match(item any) bool {
	v, found := lookup(item, p.field)
	switch p.op {
	case "eq":
		return found && scalarEqual(v, p.value)
	case "ne":
		return !found || !scalarEqual(v, p.value)
	case "in":
		for _, want := range p.value.([]any) {
			if found && scalarEqual(v, want) {
				return true
			}
		}
		return false
	case "exists":
		return (found && v != nil) == p.value.(bool)
	case "glob":
		s, ok := v.(string)
		return ok && globAny(p.globs, s)
	case "not_glob":
		s, ok := v.(string)
		return !ok || !globAny(p.globs, s)
	}
	return false
}

func (p predicate) String() string {
	switch p.op {
	case "glob", "not_glob":
		return fmt.Sprintf("%s %s %s", p.field, p.op, strings.Join(p.globs, ", "))
	}
	b, _ := json.Marshal(p.value)
	return fmt.Sprintf("%s %s %s", p.field, p.op, b)
}

func matchAll(preds []predicate, item any) bool {
	for _, p := range preds {
		if !p.match(item) {
			return false
		}
	}
	return true
}

// lookup returns the value at the dot path in item.
func lookup(item any, path string) (any, bool) {
	cur := item
	for _, seg := range strings.Split(path, ".") {
		m, ok := cur.(map[string]any)
		if !ok {
			return nil, false
		}
		if cur, ok = m[seg]; !ok {
			return nil, false
		}
	}
	return cur, true
}

func isScalar(v any) bool {
	switch v.(type) {
	case nil, string, bool, int, int64, float64, json.Number:
		return true
	}
	return false
}

// scalarEqual compares JSON and YAML scalars by their canonical text, so
// the YAML integer 3 equals the JSON number 3.
func scalarEqual(a, b any) bool {
	ca, okA := canonical(a)
	cb, okB := canonical(b)
	return okA && okB && ca == cb
}

func canonical(v any) (string, bool) {
	switch t := v.(type) {
	case nil:
		return "null", true
	case string:
		return "s:" + t, true
	case bool:
		return "b:" + strconv.FormatBool(t), true
	case int:
		return "n:" + strconv.Itoa(t), true
	case int64:
		return "n:" + strconv.FormatInt(t, 10), true
	case float64:
		return "n:" + strconv.FormatFloat(t, 'f', -1, 64), true
	case json.Number:
		if f, err := t.Float64(); err == nil {
			return "n:" + strconv.FormatFloat(f, 'f', -1, 64), true
		}
		return "n:" + t.String(), true
	}
	return "", false
}

// glob matches s against pattern, where "*" is any run of characters and
// "?" any one character; every other character, brackets included, is
// literal, so "*[bot]" matches "renovate[bot]".
func glob(pattern, s string) bool {
	p, r := []rune(pattern), []rune(s)
	pi, ri := 0, 0
	star, mark := -1, 0
	for ri < len(r) {
		switch {
		case pi < len(p) && p[pi] != '*' && (p[pi] == '?' || p[pi] == r[ri]):
			pi++
			ri++
		case pi < len(p) && p[pi] == '*':
			star, mark = pi, ri
			pi++
		case star >= 0:
			pi = star + 1
			mark++
			ri = mark
		default:
			return false
		}
	}
	for pi < len(p) && p[pi] == '*' {
		pi++
	}
	return pi == len(p)
}

func globAny(patterns []string, s string) bool {
	for _, p := range patterns {
		if glob(p, s) {
			return true
		}
	}
	return false
}

// stringList accepts a string or a list of strings.
func stringList(v any) ([]string, error) {
	switch t := v.(type) {
	case string:
		return []string{t}, nil
	case []any:
		out := make([]string, 0, len(t))
		for _, e := range t {
			s, ok := e.(string)
			if !ok {
				return nil, fmt.Errorf("expected strings, got %s", describe(e))
			}
			out = append(out, s)
		}
		return out, nil
	case []string:
		return t, nil
	}
	return nil, fmt.Errorf("expected a string or a list of strings, got %s", describe(v))
}

func describe(v any) string {
	switch v.(type) {
	case nil:
		return "null"
	case map[string]any:
		return "a mapping"
	case []any:
		return "a list"
	}
	b, err := json.Marshal(v)
	if err != nil {
		return fmt.Sprintf("%v", v)
	}
	return string(b)
}

// ─── ${…} interpolation ──────────────────────────────────────────────────────

var refPattern = regexp.MustCompile(`\$\{([^}]*)\}`)

// interpolate replaces ${scope.name} references in the strings of v, which
// is a decoded YAML value. A string that is a single reference takes the
// referenced value as is (a list stays a list); a reference inside a longer
// string is replaced by its text. References to scopes resolve does not
// know (ok false) are left in place.
func interpolate(v any, resolve func(ref string) (any, bool)) (any, error) {
	return interpolateErr(v, func(ref string) (any, bool, error) {
		val, ok := resolve(ref)
		return val, ok, nil
	})
}

// interpolateErr is interpolate where resolve may return an error for a
// missing reference in the original template, without re-scanning text
// introduced by substituted values.
func interpolateErr(v any, resolve func(ref string) (any, bool, error)) (any, error) {
	switch t := v.(type) {
	case string:
		return interpolateString(t, resolve)
	case []any:
		out := make([]any, len(t))
		for i, e := range t {
			r, err := interpolateErr(e, resolve)
			if err != nil {
				return nil, err
			}
			out[i] = r
		}
		return out, nil
	case map[string]any:
		out := make(map[string]any, len(t))
		for k, e := range t {
			r, err := interpolateErr(e, resolve)
			if err != nil {
				return nil, err
			}
			out[k] = r
		}
		return out, nil
	}
	return v, nil
}

func interpolateString(s string, resolve func(string) (any, bool, error)) (any, error) {
	if m := refPattern.FindStringSubmatchIndex(s); m != nil && m[0] == 0 && m[1] == len(s) {
		v, ok, err := resolve(s[m[2]:m[3]])
		if err != nil {
			return nil, err
		}
		if ok {
			return v, nil
		}
		return s, nil
	}
	var err error
	out := refPattern.ReplaceAllStringFunc(s, func(match string) string {
		if err != nil {
			return match
		}
		v, ok, rerr := resolve(match[2 : len(match)-1])
		if rerr != nil {
			err = rerr
			return match
		}
		if !ok {
			return match
		}
		switch v.(type) {
		case nil:
			return ""
		case []any, map[string]any:
			err = fmt.Errorf("%s is %s and cannot be part of the text %q", match, describe(v), s)
			return match
		}
		return fmt.Sprint(v)
	})
	if err != nil {
		return nil, err
	}
	return out, nil
}

// refs returns every ${…} reference in the strings of v.
func refs(v any) []string {
	var out []string
	var walk func(any)
	walk = func(v any) {
		switch t := v.(type) {
		case string:
			for _, m := range refPattern.FindAllStringSubmatch(t, -1) {
				out = append(out, m[1])
			}
		case []any:
			for _, e := range t {
				walk(e)
			}
		case map[string]any:
			for _, e := range t {
				walk(e)
			}
		}
	}
	walk(v)
	sort.Strings(out)
	return out
}
