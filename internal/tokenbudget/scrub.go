package tokenbudget

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"html"
	"net/url"
	"regexp"
	"sort"
	"strings"
	"unicode"
	"unicode/utf8"
)

// Scrub returns a copy of f that is safe to publish while keeping the shape
// and size of every response, so token estimates stay representative:
//
//   - literals (e.g. the real workspace and repository slug) are replaced
//     everywhere, also in Title and UPPER case and URL-escaped;
//   - user names become "User A", "User B", …, nicknames "user-a", …;
//   - UUIDs, account ids and commit hashes become deterministic fakes;
//   - avatar URLs become one placeholder URL, e-mail addresses "noreply";
//   - free text (titles, descriptions, messages, rendered markup), branch
//     names, file paths and patch content are rewritten word by word into
//     filler words of the same length, keeping punctuation, markup, digits
//     and line structure.
func Scrub(f *Fixtures, literals map[string]string) (*Fixtures, error) {
	s := newScrubber(literals)
	bodies := make([]any, len(f.Interactions))
	for i, in := range f.Interactions {
		s.collectHashes(in.URL + "\n" + in.Location + "\n" + string(in.Body))
		if in.IsJSON() && len(in.Body) > 0 {
			v, err := decodeJSON(in.Body)
			if err != nil {
				return nil, fmt.Errorf("%s %s: %w", in.Method, in.URL, err)
			}
			bodies[i] = v
			s.collect(v, "")
		} else {
			s.collectPatchPaths(string(in.Body))
		}
	}
	s.sortLiterals()

	out := &Fixtures{Params: map[string]string{}, Interactions: make([]Interaction, len(f.Interactions))}
	for k, v := range f.Params {
		out.Params[k] = s.common(v)
	}
	for i, in := range f.Interactions {
		in.URL = s.common(in.URL)
		in.Location = s.common(in.Location)
		in.BodyFile = ""
		switch {
		case bodies[i] != nil:
			body, err := json.Marshal(s.rewrite(bodies[i], "", ""))
			if err != nil {
				return nil, err
			}
			in.Body = body
		case len(in.Body) > 0:
			in.Body = []byte(s.common(s.text(string(in.Body))))
		}
		out.Interactions[i] = in
	}
	return out, nil
}

// AvatarURL replaces every avatar link in scrubbed fixtures.
const AvatarURL = "https://avatar.example.invalid/avatar.png"

const hashSalt = "bb-mcp-fixture-v1:"

var (
	uuidRe   = regexp.MustCompile(`(?i)[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}`)
	hashRe   = regexp.MustCompile(`(%0[dD]|\b)([0-9a-f]{7,40})\b`)
	fullHash = regexp.MustCompile(`\b[0-9a-f]{40}\b`)
	emailRe  = regexp.MustCompile(`[A-Za-z0-9._%+-]+@[A-Za-z0-9-]+(\.[A-Za-z0-9-]+)+`)
	wordRe   = regexp.MustCompile(`\p{L}[\p{L}\p{M}]*`)
	// numericEntity matches numeric character references, which Bitbucket
	// uses to obfuscate mailto links.
	numericEntity = regexp.MustCompile(`&#(?:[0-9]+|[xX][0-9a-fA-F]+);`)
	keepRe        = regexp.MustCompile(`</?[A-Za-z][^<>]*>|&#?[A-Za-z0-9]+;`)
	attrValue     = regexp.MustCompile(`="[^"]*"`)
	diffPath      = regexp.MustCompile(`^diff --git a/(\S+) b/(\S+)`)
	statLine      = regexp.MustCompile(`^ \S.* \| +\d+`)
	patchSummary  = regexp.MustCompile(`^ (\d+ files? changed|create mode|delete mode|mode change|rename )`)
	subject       = regexp.MustCompile(`^(Subject: (?:\[[^\]]*\] )?)(.*)$`)
)

var userTypes = map[string]bool{"user": true, "team": true, "app_user": true, "account": true}

var namedTypes = map[string]bool{"repository": true, "workspace": true, "project": true}

// textKeys hold free text that is replaced word by word.
var textKeys = map[string]bool{"title": true, "description": true, "message": true, "raw": true, "html": true, "reason": true}

var keptBranches = map[string]bool{"main": true, "master": true, "develop": true, "development": true}

type scrubber struct {
	literals map[string]string
	ordered  []string
	users    map[string]string
	nicks    map[string]string
	uuids    map[string]string
	accounts map[string]string
	hashes   map[string]string
	fulls    []string
	segments map[string]string
	words    int
}

func newScrubber(literals map[string]string) *scrubber {
	s := &scrubber{
		literals: map[string]string{},
		users:    map[string]string{},
		nicks:    map[string]string{},
		uuids:    map[string]string{},
		accounts: map[string]string{},
		hashes:   map[string]string{},
		segments: map[string]string{},
	}
	for from, to := range literals {
		if from == "" || to == "" {
			continue
		}
		s.addLiteral(from, to)
		s.addLiteral(strings.ToUpper(from[:1])+from[1:], strings.ToUpper(to[:1])+to[1:])
		s.addLiteral(strings.ToUpper(from), strings.ToUpper(to))
	}
	return s
}

func (s *scrubber) addLiteral(from, to string) {
	if len(from) < 3 || from == to {
		return
	}
	if _, ok := s.literals[from]; ok {
		return
	}
	s.literals[from] = to
	if esc := url.PathEscape(from); esc != from {
		s.literals[esc] = url.PathEscape(to)
	}
	if esc := url.QueryEscape(from); esc != from {
		s.literals[esc] = url.QueryEscape(to)
	}
}

func (s *scrubber) sortLiterals() {
	s.ordered = s.ordered[:0]
	for k := range s.literals {
		s.ordered = append(s.ordered, k)
	}
	sort.Slice(s.ordered, func(i, j int) bool {
		if len(s.ordered[i]) != len(s.ordered[j]) {
			return len(s.ordered[i]) > len(s.ordered[j])
		}
		return s.ordered[i] < s.ordered[j]
	})
}

func decodeJSON(body []byte) (any, error) {
	d := json.NewDecoder(bytes.NewReader(body))
	d.UseNumber()
	var v any
	err := d.Decode(&v)
	return v, err
}

func sortedKeys(m map[string]any) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}

// ─── Collection: names, branches and paths that must be mapped consistently ──

func (s *scrubber) collectHashes(text string) {
	for _, h := range fullHash.FindAllString(text, -1) {
		if _, ok := s.hashes[h]; !ok {
			s.hashes[h] = fakeHash(h, 40)
			s.fulls = append(s.fulls, h)
		}
	}
}

func (s *scrubber) collect(v any, key string) {
	switch v := v.(type) {
	case []any:
		for _, e := range v {
			s.collect(e, key)
		}
	case map[string]any:
		typ, _ := v["type"].(string)
		if userTypes[typ] {
			if name, ok := v["display_name"].(string); ok {
				s.user(name)
			}
			if nick, ok := v["nickname"].(string); ok {
				s.nick(nick, v["display_name"])
			}
		}
		if typ == "author" {
			if raw, ok := v["raw"].(string); ok {
				s.user(authorName(raw))
			}
		}
		if name, ok := v["name"].(string); ok {
			switch {
			case key == "branch" && !keptBranches[name]:
				s.addLiteral(name, s.fakePath(name, false))
			case namedTypes[typ]:
				s.addLiteral(name, s.fakePath(name, false))
			}
		}
		if p, ok := v["path"].(string); ok && (key == "new" || key == "old") {
			s.addLiteral(p, s.fakePath(p, true))
		}
		for _, k := range sortedKeys(v) {
			s.collect(v[k], k)
		}
	}
}

func (s *scrubber) collectPatchPaths(text string) {
	for _, line := range strings.Split(text, "\n") {
		if m := diffPath.FindStringSubmatch(line); m != nil {
			s.addLiteral(m[1], s.fakePath(m[1], true))
			s.addLiteral(m[2], s.fakePath(m[2], true))
		}
	}
}

func authorName(raw string) string {
	if i := strings.Index(raw, " <"); i >= 0 {
		return raw[:i]
	}
	return raw
}

func (s *scrubber) user(name string) string {
	if fake, ok := s.users[name]; ok {
		return fake
	}
	fake := "User " + letters(len(s.users))
	s.users[name] = fake
	s.addLiteral(name, fake)
	return fake
}

func (s *scrubber) nick(nick string, displayName any) string {
	if fake, ok := s.nicks[nick]; ok {
		return fake
	}
	name, _ := displayName.(string)
	fake := strings.ToLower(strings.ReplaceAll(s.user(name), " ", "-"))
	s.nicks[nick] = fake
	s.addLiteral(nick, fake)
	return fake
}

func letters(n int) string {
	if n < 26 {
		return string(rune('A' + n))
	}
	return letters(n/26-1) + letters(n%26)
}

// fakePath rewrites every path segment consistently; file extensions are kept
// when isFile is set.
func (s *scrubber) fakePath(p string, isFile bool) string {
	segs := strings.Split(p, "/")
	for i, seg := range segs {
		ext := ""
		if isFile && i == len(segs)-1 {
			if dot := strings.LastIndex(seg, "."); dot > 0 {
				seg, ext = seg[:dot], seg[dot:]
			}
		}
		fake, ok := s.segments[seg]
		if !ok {
			fake = s.fill(seg)
			s.segments[seg] = fake
		}
		segs[i] = fake + ext
	}
	return strings.Join(segs, "/")
}

// ─── Rewriting ───────────────────────────────────────────────────────────────

func (s *scrubber) rewrite(v any, key, typ string) any {
	switch v := v.(type) {
	case []any:
		out := make([]any, len(v))
		for i, e := range v {
			out[i] = s.rewrite(e, key, typ)
		}
		return out
	case map[string]any:
		t, _ := v["type"].(string)
		out := make(map[string]any, len(v))
		for _, k := range sortedKeys(v) {
			if str, ok := v[k].(string); ok {
				out[k] = s.rewriteString(str, k, key, t)
				continue
			}
			out[k] = s.rewrite(v[k], k, t)
		}
		return out
	case string:
		return s.common(v)
	default:
		return v
	}
}

func (s *scrubber) rewriteString(v, key, parent, typ string) string {
	switch {
	case parent == "avatar" && key == "href":
		return AvatarURL
	case key == "account_id":
		return s.account(v)
	case userTypes[typ] && key == "display_name":
		return s.user(v)
	case userTypes[typ] && key == "nickname":
		return s.nick(v, nil)
	case typ == "author" && key == "raw":
		return s.user(authorName(v)) + " <noreply>"
	case typ == "project" && key == "key":
		return strings.ToUpper(s.fill(v))
	case textKeys[key]:
		return s.common(s.prose(v))
	}
	return s.common(v)
}

// common replaces literals, UUIDs, commit hashes and e-mail addresses.
func (s *scrubber) common(v string) string {
	for _, from := range s.ordered {
		v = replaceBounded(v, from, s.literals[from])
	}
	v = uuidRe.ReplaceAllStringFunc(v, func(u string) string {
		u = strings.ToLower(u)
		fake, ok := s.uuids[u]
		if !ok {
			fake = fmt.Sprintf("00000000-0000-4000-8000-%012d", len(s.uuids)+1)
			s.uuids[u] = fake
		}
		return fake
	})
	v = s.mapHashes(v)
	return emailRe.ReplaceAllString(v, "noreply")
}

func (s *scrubber) mapHashes(v string) string {
	return hashRe.ReplaceAllStringFunc(v, func(m string) string {
		sub := hashRe.FindStringSubmatch(m)
		return sub[1] + s.hash(sub[2])
	})
}

// replaceBounded replaces from with to where from is not part of a longer
// alphanumeric run.
func replaceBounded(v, from, to string) string {
	if !strings.Contains(v, from) {
		return v
	}
	var sb strings.Builder
	for {
		i := strings.Index(v, from)
		if i < 0 {
			sb.WriteString(v)
			return sb.String()
		}
		end := i + len(from)
		bounded := (i == 0 || !isAlnum(v[i-1])) && (end == len(v) || !isAlnum(v[end]))
		sb.WriteString(v[:i])
		if bounded {
			sb.WriteString(to)
		} else {
			sb.WriteString(from)
		}
		v = v[end:]
	}
}

func isAlnum(b byte) bool {
	return b < 0x80 && (unicode.IsLetter(rune(b)) || unicode.IsDigit(rune(b)))
}

func (s *scrubber) account(v string) string {
	fake, ok := s.accounts[v]
	if !ok {
		fake = fmt.Sprintf("000000:00000000-0000-4000-9000-%012d", len(s.accounts)+1)
		s.accounts[v] = fake
	}
	return fake
}

func (s *scrubber) hash(h string) string {
	if !strings.ContainsAny(h, "0123456789") || !strings.ContainsAny(h, "abcdef") {
		return h
	}
	if fake, ok := s.hashes[h]; ok {
		return fake
	}
	fake := fakeHash(h, len(h))
	for _, full := range s.fulls {
		if strings.HasPrefix(full, h) {
			fake = s.hashes[full][:len(h)]
			break
		}
	}
	s.hashes[h] = fake
	return fake
}

func fakeHash(h string, n int) string {
	sum := sha256.Sum256([]byte(hashSalt + h))
	return hex.EncodeToString(sum[:])[:n]
}

// prose rewrites the words of free text, keeping HTML entities, tag names and
// attribute names; attribute values (links, data keys) are rewritten too.
// Numeric entities of non-markup characters are decoded first so the words
// and e-mail addresses they spell are rewritten as well, and commit hashes are
// mapped first so filling leaves no digits of real hashes.
func (s *scrubber) prose(v string) string {
	v = numericEntity.ReplaceAllStringFunc(v, func(e string) string {
		if d := html.UnescapeString(e); !strings.ContainsAny(d, "<>&\"'") {
			return d
		}
		return e
	})
	v = s.mapHashes(v)
	var sb strings.Builder
	last := 0
	for _, loc := range keepRe.FindAllStringIndex(v, -1) {
		sb.WriteString(s.fill(v[last:loc[0]]))
		kept := v[loc[0]:loc[1]]
		if kept[0] == '<' {
			kept = attrValue.ReplaceAllStringFunc(kept, func(a string) string {
				return `="` + s.fill(a[2:len(a)-1]) + `"`
			})
		}
		sb.WriteString(kept)
		last = loc[1]
	}
	sb.WriteString(s.fill(v[last:]))
	return sb.String()
}

// fill replaces every word, in any script, with an ASCII filler word of the
// same number of characters and the same capitalisation.
func (s *scrubber) fill(v string) string {
	return wordRe.ReplaceAllStringFunc(v, func(w string) string {
		s.words++
		return matchCase(filler(utf8.RuneCountInString(w), s.words), w)
	})
}

// text rewrites a patch (git format-patch) or other text body line by line,
// keeping diff headers, hunk ranges and diffstat lines.
func (s *scrubber) text(body string) string {
	lines := strings.Split(body, "\n")
	inDiff := false
	for i, line := range lines {
		if strings.HasPrefix(line, "diff --git ") {
			inDiff = true
			continue
		}
		if inDiff {
			lines[i] = s.diffLine(line)
		} else {
			lines[i] = s.headerLine(line)
		}
	}
	return strings.Join(lines, "\n")
}

var keptDiffPrefixes = []string{
	"index ", "--- a/", "+++ b/", "--- /dev/null", "+++ /dev/null", "new file mode", "deleted file mode",
	"old mode", "new mode", "similarity index", "rename from", "rename to", "copy from", "copy to",
	"Binary files", `\ No newline`,
}

func (s *scrubber) diffLine(line string) string {
	for _, p := range keptDiffPrefixes {
		if strings.HasPrefix(line, p) {
			return line
		}
	}
	if strings.HasPrefix(line, "@@") {
		if end := strings.Index(line[2:], "@@"); end >= 0 {
			cut := end + 4
			return line[:cut] + s.fill(line[cut:])
		}
	}
	if line != "" && strings.ContainsRune("+- ", rune(line[0])) {
		return line[:1] + s.fill(line[1:])
	}
	return s.fill(line)
}

func (s *scrubber) headerLine(line string) string {
	switch {
	case line == "", line == "---", statLine.MatchString(line), patchSummary.MatchString(line):
		return line
	case strings.HasPrefix(line, "From ") && fullHash.MatchString(line):
		return line
	case strings.HasPrefix(line, "Date: "):
		return line
	case strings.HasPrefix(line, "From: "):
		return "From: " + s.user(authorName(strings.TrimPrefix(line, "From: "))) + " <noreply>"
	}
	if m := subject.FindStringSubmatch(line); m != nil {
		return m[1] + s.fill(m[2])
	}
	return s.fill(line)
}

var fillerWords = strings.Fields(`a e i o
ad at et id in ut
sed non est qui per vel
amet duis enim esse nisi sint sunt
dolor ipsum lorem magna minim nulla culpa irure
dolore fugiat labore mollit tempor veniam aliqua
aliquip commodo laboris nostrud officia pariatur
eiusmod proident occaecat deserunt
consequat cupidatat excepteur voluptate
adipiscing incididunt reprehenderit exercitation consectetur ullamco`)

var fillerByLen = func() map[int][]string {
	m := map[int][]string{}
	for _, w := range fillerWords {
		m[len(w)] = append(m[len(w)], w)
	}
	return m
}()

// filler returns the n-th filler word of the given length.
func filler(length, n int) string {
	if ws := fillerByLen[length]; len(ws) > 0 {
		return ws[n%len(ws)]
	}
	var sb strings.Builder
	for i := n; sb.Len() < length; i++ {
		sb.WriteString(fillerWords[i%len(fillerWords)])
	}
	return sb.String()[:length]
}

func matchCase(fake, orig string) string {
	first, _ := utf8.DecodeRuneInString(orig)
	switch {
	case utf8.RuneCountInString(orig) > 1 && unicode.IsUpper(first) && strings.ToUpper(orig) == orig:
		return strings.ToUpper(fake)
	case unicode.IsUpper(first):
		return strings.ToUpper(fake[:1]) + fake[1:]
	}
	return fake
}
