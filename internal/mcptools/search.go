package mcptools

import (
	"math"
	"slices"
	"sort"
	"strings"
	"unicode"
)

// catalogEntry is one operation of the catalog-mode surface with every group
// that holds it (a few operations, e.g. the webhook ones, are in two).
type catalogEntry struct {
	op     OperationDef
	groups []string
}

// searchIndex ranks catalog entries for a free-text query with BM25F over
// weighted fields: the operation id, summary, path, group, curated guidance
// and the start of the API description. Each field is length-normalised on
// its own, so long guidance does not push an operation down. Queries and
// fields go through the same normalisation (searchTerms), so synonyms meet
// on one term.
type searchIndex struct {
	entries []*catalogEntry
	fields  [][]map[string]float64 // per entry, per searchField: term counts
	lengths [][]float64            // per entry, per searchField: term count
	avgLen  []float64              // per searchField
	df      map[string]int
}

type searchField struct {
	weight float64
	b      float64 // length normalisation, 0 (none) to 1 (full)
	text   func(e *catalogEntry) string
}

// BM25F saturation and fields, tuned on testdata/discover_benchmark.yaml.
const bm25K1 = 1.2

// descriptionPrefix bounds how much of an API description is indexed; the
// rest is mostly examples and caveats that blur the ranking.
const descriptionPrefix = 300

var searchFields = []searchField{
	{3, 0.9, func(e *catalogEntry) string { return e.op.OperationID }},
	{2, 0.75, func(e *catalogEntry) string { return e.op.Summary }},
	{1.5, 0.75, func(e *catalogEntry) string { return pathWords(e.op.Path) }},
	{0.5, 0, func(e *catalogEntry) string { return strings.Join(e.groups, " ") }},
	{0.7, 0.75, func(e *catalogEntry) string { return e.op.Guidance }},
	{0.3, 0.75, func(e *catalogEntry) string { return truncateRunes(e.op.Description, descriptionPrefix) }},
}

func newSearchIndex(entries []*catalogEntry) *searchIndex {
	ix := &searchIndex{entries: entries, df: map[string]int{}, avgLen: make([]float64, len(searchFields))}
	for _, e := range entries {
		seen := map[string]bool{}
		var tfs []map[string]float64
		var lens []float64
		for i, f := range searchFields {
			tf := map[string]float64{}
			terms := searchTerms(f.text(e))
			for _, t := range terms {
				tf[t]++
				if !seen[t] {
					seen[t] = true
					ix.df[t]++
				}
			}
			tfs = append(tfs, tf)
			lens = append(lens, float64(len(terms)))
			ix.avgLen[i] += float64(len(terms))
		}
		ix.fields = append(ix.fields, tfs)
		ix.lengths = append(ix.lengths, lens)
	}
	for i := range ix.avgLen {
		if len(entries) > 0 {
			ix.avgLen[i] /= float64(len(entries))
		}
	}
	return ix
}

// search returns up to n entries that match query, best first, restricted
// to group when it is not empty. Ties go to the shorter operation id, which
// is usually the more general operation.
func (ix *searchIndex) search(query, group string, n int) []*catalogEntry {
	terms := uniqueTerms(searchTerms(query))
	type hit struct {
		entry *catalogEntry
		score float64
	}
	var hits []hit
	for i, e := range ix.entries {
		if group != "" && !slices.Contains(e.groups, group) {
			continue
		}
		if score := ix.score(i, terms); score > 0 {
			hits = append(hits, hit{e, score})
		}
	}
	sort.Slice(hits, func(i, j int) bool {
		a, b := hits[i], hits[j]
		if a.score != b.score {
			return a.score > b.score
		}
		if len(a.entry.op.OperationID) != len(b.entry.op.OperationID) {
			return len(a.entry.op.OperationID) < len(b.entry.op.OperationID)
		}
		return a.entry.op.OperationID < b.entry.op.OperationID
	})
	out := make([]*catalogEntry, 0, min(n, len(hits)))
	for _, h := range hits[:min(n, len(hits))] {
		out = append(out, h.entry)
	}
	return out
}

func (ix *searchIndex) score(doc int, terms []string) float64 {
	n := float64(len(ix.entries))
	score := 0.0
	for _, t := range terms {
		tf := 0.0
		for i, f := range searchFields {
			c := ix.fields[doc][i][t]
			if c == 0 {
				continue
			}
			norm := 1.0
			if ix.avgLen[i] > 0 {
				norm = 1 - f.b + f.b*ix.lengths[doc][i]/ix.avgLen[i]
			}
			tf += f.weight * c / norm
		}
		if tf == 0 {
			continue
		}
		df := float64(ix.df[t])
		idf := math.Log(1 + (n-df+0.5)/(df+0.5))
		score += idf * tf / (bm25K1 + tf)
	}
	return score
}

// suggest returns up to n operation ids close to id: near spellings first,
// then the best search matches for the words of id.
func (ix *searchIndex) suggest(id string, n int) []string {
	ids := make([]string, 0, len(ix.entries))
	for _, e := range ix.entries {
		ids = append(ids, e.op.OperationID)
	}
	var out []string
	for _, c := range closestIDs(id, ids, n) {
		if editDistance(strings.ToLower(id), strings.ToLower(c)) <= max(2, len(id)/4) {
			out = append(out, c)
		}
	}
	for _, e := range ix.search(id, "", n) {
		if len(out) < n && !slices.Contains(out, e.op.OperationID) {
			out = append(out, e.op.OperationID)
		}
	}
	return out
}

// closestIDs returns the n ids with the smallest case-insensitive edit
// distance to id.
func closestIDs(id string, ids []string, n int) []string {
	target := strings.ToLower(id)
	type candidate struct {
		id   string
		dist int
	}
	cands := make([]candidate, 0, len(ids))
	for _, c := range ids {
		cands = append(cands, candidate{c, editDistance(target, strings.ToLower(c))})
	}
	sort.Slice(cands, func(i, j int) bool {
		if cands[i].dist != cands[j].dist {
			return cands[i].dist < cands[j].dist
		}
		return cands[i].id < cands[j].id
	})
	out := make([]string, 0, n)
	for _, c := range cands[:min(n, len(cands))] {
		out = append(out, c.id)
	}
	return out
}

func editDistance(a, b string) int {
	prev := make([]int, len(b)+1)
	cur := make([]int, len(b)+1)
	for j := range prev {
		prev[j] = j
	}
	for i := 1; i <= len(a); i++ {
		cur[0] = i
		for j := 1; j <= len(b); j++ {
			cost := 1
			if a[i-1] == b[j-1] {
				cost = 0
			}
			cur[j] = min(prev[j]+1, cur[j-1]+1, prev[j-1]+cost)
		}
		prev, cur = cur, prev
	}
	return prev[len(b)]
}

// searchTerms splits text into words (also at camelCase boundaries),
// lower-cases them, drops stop words, reduces plurals and maps synonyms to
// one canonical term ("PR" and "pullrequests" both become pull, request).
func searchTerms(text string) []string {
	var out []string
	for _, w := range splitWords(text) {
		w = strings.ToLower(w)
		if stopWords[w] {
			continue
		}
		w = singular(w)
		if syn, ok := synonyms[w]; ok {
			out = append(out, syn...)
			continue
		}
		out = append(out, w)
	}
	return out
}

// splitWords splits at every rune that is not a letter or digit and inside
// camelCase words: "listPRComments" → list, PR, Comments.
func splitWords(text string) []string {
	var words []string
	runes := []rune(text)
	start := -1
	flush := func(end int) {
		if start >= 0 && end > start {
			words = append(words, string(runes[start:end]))
		}
		start = -1
	}
	for i, r := range runes {
		if !unicode.IsLetter(r) && !unicode.IsDigit(r) {
			flush(i)
			continue
		}
		if start >= 0 && unicode.IsUpper(r) {
			prev := runes[i-1]
			nextLower := i+1 < len(runes) && unicode.IsLower(runes[i+1])
			if unicode.IsLower(prev) || unicode.IsDigit(prev) || (unicode.IsUpper(prev) && nextLower) {
				flush(i)
			}
		}
		if start < 0 {
			start = i
		}
	}
	flush(len(runes))
	return words
}

// pathWords keeps the literal segments of an API path: parameters such as
// {workspace} say nothing about what the operation does.
func pathWords(path string) string {
	var words []string
	for _, seg := range strings.Split(path, "/") {
		if seg != "" && !strings.Contains(seg, "{") {
			words = append(words, seg)
		}
	}
	return strings.Join(words, " ")
}

var irregularPlurals = map[string]string{
	"branches":   "branch",
	"caches":     "cache",
	"matches":    "match",
	"patches":    "patch",
	"searches":   "search",
	"statuses":   "status",
	"aliases":    "alias",
	"addresses":  "address",
	"prefixes":   "prefix",
	"changes":    "change",
	"variables":  "variable",
	"properties": "property",
}

func singular(w string) string {
	if s, ok := irregularPlurals[w]; ok {
		return s
	}
	switch {
	case len(w) > 4 && strings.HasSuffix(w, "ies"):
		return w[:len(w)-3] + "y"
	case len(w) > 3 && strings.HasSuffix(w, "s") &&
		!strings.HasSuffix(w, "ss") && !strings.HasSuffix(w, "us") && !strings.HasSuffix(w, "is"):
		return w[:len(w)-1]
	}
	return w
}

var stopWords = map[string]bool{
	"a": true, "an": true, "the": true, "of": true, "on": true, "in": true,
	"to": true, "for": true, "from": true, "by": true, "with": true, "and": true,
	"or": true, "all": true, "my": true, "me": true, "i": true, "is": true,
	"are": true, "this": true, "that": true, "it": true, "its": true, "at": true,
	"as": true, "be": true, "can": true, "do": true, "how": true, "what": true,
	"which": true, "given": true, "specific": true, "into": true, "about": true,
}

// synonyms are keyed by singular forms.
var synonyms = map[string][]string{
	"pr":          {"pull", "request"},
	"pullrequest": {"pull", "request"},
	"mr":          {"pull", "request"},
	"repo":        {"repository"},
	"build":       {"pipeline"},
	"ci":          {"pipeline"},
	"job":         {"step"},
	"show":        {"get"},
	"fetch":       {"get"},
	"read":        {"get"},
	"view":        {"get"},
	"retrieve":    {"get"},
	"remove":      {"delete"},
	"add":         {"create"},
	"new":         {"create"},
	"post":        {"create"},
	"edit":        {"update"},
	"modify":      {"update"},
	"trigger":     {"run"},
	"start":       {"run"},
	"rerun":       {"run"},
	"diffstat":    {"diff", "stat"},
	"webhook":     {"hook"},
	"src":         {"source"},
	"env":         {"environment"},
	"var":         {"variable"},
}

func uniqueTerms(terms []string) []string {
	seen := map[string]bool{}
	var out []string
	for _, t := range terms {
		if !seen[t] {
			seen[t] = true
			out = append(out, t)
		}
	}
	return out
}

func truncateRunes(s string, n int) string {
	r := []rune(s)
	if len(r) <= n {
		return s
	}
	return string(r[:n])
}
