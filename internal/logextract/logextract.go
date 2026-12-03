// Package logextract isolates the errors of a build log: it strips ANSI
// escapes and timestamps, splits the log into sections at the "+ <command>"
// lines Bitbucket Pipelines echoes before each script command, matches the
// lines against toolchain pattern sets (configured in YAML, see
// toolchains.yaml) and returns the matches of the failing section with
// context, deduplicated and bounded.
package logextract

import (
	"bytes"
	_ "embed"
	"errors"
	"fmt"
	"regexp"
	"slices"
	"strings"
	"unicode/utf8"

	"gopkg.in/yaml.v3"
)

//go:embed toolchains.yaml
var defaultYAML []byte

// Limits of a Config.
const (
	MaxContext    = 20
	MaxMatchLimit = 100
)

// Config is what Extract looks for and how much it returns.
type Config struct {
	// Context is the number of lines kept before and after each match.
	Context int `yaml:"context"`
	// MaxMatches bounds the error blocks returned.
	MaxMatches int `yaml:"max_matches"`
	// MaxLineLen cuts longer lines, in characters.
	MaxLineLen int `yaml:"max_line_len"`
	// Strip are regular expressions removed from every line (timestamps).
	Strip []string `yaml:"strip"`
	// Toolchains are tried in order; the first whose pattern matches a line
	// claims it.
	Toolchains []Toolchain `yaml:"toolchains"`
}

// Toolchain is a named set of patterns that mark error lines.
type Toolchain struct {
	Name  string   `yaml:"name" json:"name"`
	Match []string `yaml:"match" json:"match"`
	// Fallback toolchains are used in a command section only when no other
	// toolchain matched in it.
	Fallback bool `yaml:"fallback" json:"fallback"`
}

// Default returns the embedded configuration (toolchains.yaml).
func Default() Config {
	cfg, err := Parse(defaultYAML)
	if err != nil {
		panic(fmt.Sprintf("logextract: embedded toolchains.yaml: %v", err))
	}
	return cfg
}

// Parse decodes a configuration; unknown keys are errors.
func Parse(data []byte) (Config, error) {
	var cfg Config
	dec := yaml.NewDecoder(bytes.NewReader(data))
	dec.KnownFields(true)
	if err := dec.Decode(&cfg); err != nil {
		return Config{}, err
	}
	if _, err := New(cfg); err != nil {
		return Config{}, err
	}
	return cfg, nil
}

// Extractor applies a validated Config.
type Extractor struct {
	cfg        Config
	strip      []*regexp.Regexp
	toolchains []toolchain
}

type toolchain struct {
	name     string
	fallback bool
	match    []*regexp.Regexp
}

// New validates cfg.
func New(cfg Config) (*Extractor, error) {
	if cfg.Context < 0 || cfg.Context > MaxContext {
		return nil, fmt.Errorf("context must be from 0 to %d, got %d", MaxContext, cfg.Context)
	}
	if cfg.MaxMatches < 1 || cfg.MaxMatches > MaxMatchLimit {
		return nil, fmt.Errorf("max_matches must be from 1 to %d, got %d", MaxMatchLimit, cfg.MaxMatches)
	}
	if cfg.MaxLineLen < 1 {
		return nil, fmt.Errorf("max_line_len must be positive, got %d", cfg.MaxLineLen)
	}
	if len(cfg.Toolchains) == 0 {
		return nil, errors.New("toolchains: name at least one")
	}
	e := &Extractor{cfg: cfg}
	for i, p := range cfg.Strip {
		re, err := regexp.Compile(p)
		if err != nil {
			return nil, fmt.Errorf("strip[%d]: %w", i, err)
		}
		e.strip = append(e.strip, re)
	}
	var names []string
	for i, tc := range cfg.Toolchains {
		if tc.Name == "" {
			return nil, fmt.Errorf("toolchains[%d]: name is empty", i)
		}
		if slices.Contains(names, tc.Name) {
			return nil, fmt.Errorf("toolchains: %s is defined twice", tc.Name)
		}
		names = append(names, tc.Name)
		if len(tc.Match) == 0 {
			return nil, fmt.Errorf("toolchain %s: match: name at least one pattern", tc.Name)
		}
		c := toolchain{name: tc.Name, fallback: tc.Fallback}
		for j, p := range tc.Match {
			re, err := regexp.Compile(p)
			if err != nil {
				return nil, fmt.Errorf("toolchain %s: match[%d]: %w", tc.Name, j, err)
			}
			c.match = append(c.match, re)
		}
		e.toolchains = append(e.toolchains, c)
	}
	return e, nil
}

// Result is what Extract found.
type Result struct {
	// Toolchain matched the most lines of the returned blocks; "" when
	// nothing matched.
	Toolchain string
	Matches   []Match
	// Omitted counts the blocks beyond Config.MaxMatches.
	Omitted int
	// Tail holds the last non-empty lines when nothing matched.
	Tail []string
}

// minTail is the fewest lines Result.Tail holds (when the log has them).
const minTail = 5

func tail(lines []line, n int) []string {
	var out []string
	for i := len(lines) - 1; i >= 0 && len(out) < n; i-- {
		if lines[i].text != "" {
			out = append(out, lines[i].text)
		}
	}
	slices.Reverse(out)
	return out
}

// Match is one error block: matching lines with their context.
type Match struct {
	Toolchain string
	// Command is the script command the block belongs to (the text of the
	// last "+ <command>" line before it); "" when there is none.
	Command string
	// Line is the 1-based line number of the block's first line in the
	// text passed to Extract.
	Line int
	// Lines are the block's cleaned lines, context included.
	Lines []string
}

// Text returns the block's lines joined by newlines.
func (m Match) Text() string {
	return strings.Join(m.Lines, "\n")
}

var (
	ansiEscape  = regexp.MustCompile(`\x1b(\[[0-9;?]*[ -/]*[@-~]|\][^\x07\x1b]*(\x07|\x1b\\)|[@-Z\\-_])`)
	commandLine = regexp.MustCompile(`^\+ (.+)$`)
)

type line struct {
	text    string
	section int
	match   int // index into toolchains, or -1
}

// Extract returns the error blocks of log. Matches come from the last
// section (script command) that has any, since Bitbucket stops a step at
// its first failing command; within it, blocks are returned in log order.
// Matches whose windows of Context lines touch form one block, and a block
// whose matching lines all appeared in earlier blocks is dropped.
func (e *Extractor) Extract(log string) Result {
	lines, commands := e.clean(log)
	e.classify(lines)
	last := -1
	for _, l := range lines {
		if l.match >= 0 {
			last = l.section
		}
	}
	if last < 0 {
		return Result{Tail: tail(lines, max(2*e.cfg.Context+1, minTail))}
	}

	var res Result
	seen := map[string]bool{}
	counts := make([]int, len(e.toolchains))
	k := e.cfg.Context
	for i := 0; i < len(lines); i++ {
		if lines[i].section != last || lines[i].match < 0 {
			continue
		}
		start := i
		end := i
		var matched []string
		for j := i; j < len(lines) && lines[j].section == last && j <= end+2*k+1; j++ {
			if lines[j].match >= 0 {
				end = j
				matched = append(matched, lines[j].text)
			}
		}
		first := lines[i].match
		for start > 0 && i-start < k && lines[start-1].section == last && !isCommand(lines[start-1].text) {
			start--
		}
		stop := end
		for stop+1 < len(lines) && stop-end < k && lines[stop+1].section == last {
			stop++
		}
		i = stop
		if allSeen(seen, matched) {
			continue
		}
		for _, m := range matched {
			seen[m] = true
		}
		if len(res.Matches) == e.cfg.MaxMatches {
			res.Omitted++
			continue
		}
		block := Match{Toolchain: e.toolchains[first].name, Command: commands[last], Line: start + 1}
		for _, l := range lines[start : stop+1] {
			block.Lines = append(block.Lines, l.text)
			if l.match >= 0 {
				counts[l.match]++
			}
		}
		res.Matches = append(res.Matches, block)
	}
	best := -1
	for i, n := range counts {
		if n > 0 && (best < 0 || n > counts[best]) {
			best = i
		}
	}
	if best >= 0 {
		res.Toolchain = e.toolchains[best].name
	}
	return res
}

func allSeen(seen map[string]bool, lines []string) bool {
	for _, l := range lines {
		if !seen[l] {
			return false
		}
	}
	return true
}

func isCommand(s string) bool {
	return commandLine.MatchString(s)
}

// clean splits log into cleaned lines and returns, per section, its
// command ("" for the lines before the first command).
func (e *Extractor) clean(log string) ([]line, []string) {
	raw := strings.Split(strings.TrimRight(log, "\n"), "\n")
	lines := make([]line, 0, len(raw))
	commands := []string{""}
	for _, r := range raw {
		// A carriage return redraws the line (progress bars): keep what
		// was drawn last.
		if i := strings.LastIndex(strings.TrimRight(r, "\r"), "\r"); i >= 0 {
			r = r[i+1:]
		}
		t := ansiEscape.ReplaceAllString(r, "")
		for _, re := range e.strip {
			t = re.ReplaceAllString(t, "")
		}
		t = strings.TrimRight(t, " \t\r")
		if m := commandLine.FindStringSubmatch(t); m != nil {
			commands = append(commands, cut(m[1], e.cfg.MaxLineLen))
		}
		lines = append(lines, line{text: cut(t, e.cfg.MaxLineLen), section: len(commands) - 1, match: -1})
	}
	return lines, commands
}

// classify marks the lines a toolchain claims. Fallback toolchains are
// tried in a section only when no other toolchain matched in it, so an
// error an earlier command tolerated cannot hide a later generic failure.
func (e *Extractor) classify(lines []line) {
	matched := map[int]bool{}
	e.mark(lines, false, func(int) bool { return true }, matched)
	e.mark(lines, true, func(section int) bool { return !matched[section] }, nil)
}

func (e *Extractor) mark(lines []line, fallback bool, inSection func(int) bool, matched map[int]bool) {
	for i := range lines {
		if isCommand(lines[i].text) || !inSection(lines[i].section) {
			continue
		}
		for j, tc := range e.toolchains {
			if tc.fallback == fallback && anyMatch(tc.match, lines[i].text) {
				lines[i].match = j
				if matched != nil {
					matched[lines[i].section] = true
				}
				break
			}
		}
	}
}

func anyMatch(res []*regexp.Regexp, s string) bool {
	for _, re := range res {
		if re.MatchString(s) {
			return true
		}
	}
	return false
}

func cut(s string, n int) string {
	if utf8.RuneCountInString(s) <= n {
		return s
	}
	return string([]rune(s)[:n]) + "…"
}
