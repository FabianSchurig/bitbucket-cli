package logextract_test

import (
	"strings"
	"testing"

	"github.com/FabianSchurig/bitbucket-cli/internal/logextract"
)

func extractor(t *testing.T, cfg logextract.Config) *logextract.Extractor {
	t.Helper()
	e, err := logextract.New(cfg)
	if err != nil {
		t.Fatal(err)
	}
	return e
}

func TestExtract_FailingSectionDedupedAndBounded(t *testing.T) {
	cfg := logextract.Default()
	cfg.Context, cfg.MaxMatches = 1, 2
	log := strings.Join([]string{
		"+ npm ci",
		"npm ERR! optional dependency failed", // earlier command: not the failure
		"+ make",
		"a.c:1:1: error: first",
		"between 1",
		"between 2",
		"between 3",
		"a.c:1:1: error: first", // same error again: dropped
		"x",
		"x",
		"x",
		"b.c:2:2: error: second",
		"x",
		"x",
		"x",
		"c.c:3:3: error: third", // beyond max_matches
		"Downloading 10%\rDownloading 100%",
		"make: *** [all] Error 1",
	}, "\n")

	res := extractor(t, cfg).Extract(log)
	var got []string
	for _, m := range res.Matches {
		got = append(got, m.Command+" | "+m.Text())
	}
	want := []string{
		"make | a.c:1:1: error: first\nbetween 1",
		"make | x\nb.c:2:2: error: second\nx",
	}
	if strings.Join(got, "\n--\n") != strings.Join(want, "\n--\n") {
		t.Errorf("matches:\n%s\nwant:\n%s", strings.Join(got, "\n--\n"), strings.Join(want, "\n--\n"))
	}
	if res.Omitted != 1 || res.Toolchain != "gcc" || res.Matches[0].Line != 4 {
		t.Errorf("Omitted = %d, Toolchain = %q, Line = %d; want 1, gcc, 4", res.Omitted, res.Toolchain, res.Matches[0].Line)
	}
}

func TestExtract_FallbackOnlyWhenNothingElseMatches(t *testing.T) {
	e := extractor(t, logextract.Default())
	if res := e.Extract("+ ./deploy.sh\nuploading\nScript exited with exit code 3"); res.Toolchain != "generic" || len(res.Matches) != 1 {
		t.Errorf("generic: %+v", res)
	}
	if res := e.Extract("--- FAIL: TestX\nexit status 1"); res.Toolchain != "go" || strings.Contains(res.Matches[0].Toolchain, "generic") {
		t.Errorf("go with exit status: %+v", res)
	}
	res := e.Extract("+ npm ci\nnpm ERR! optional dependency skipped\n+ ./deploy.sh\nuploading\nScript exited with exit code 3")
	if res.Toolchain != "generic" || len(res.Matches) != 1 || res.Matches[0].Command != "./deploy.sh" {
		t.Errorf("an error an earlier command tolerated hides the failing command: %+v", res)
	}
	res = e.Extract("one\ntwo\n\nthree\n")
	if len(res.Matches) != 0 || strings.Join(res.Tail, ",") != "one,two,three" {
		t.Errorf("no match: %+v, want the last lines as Tail", res)
	}
}

func TestParse_RejectsInvalidConfig(t *testing.T) {
	for yaml, want := range map[string]string{
		"context: 1\nmax_matches: 1\nmax_line_len: 10\ntoolchains: [{name: a, match: ['(']}]":                      "toolchain a: match[0]: error parsing regexp",
		"context: 1\nmax_matches: 1\nmax_line_len: 10\ntoolchains: [{name: a}]":                                    "toolchain a: match: name at least one pattern",
		"context: 1\nmax_matches: 1\nmax_line_len: 10\ntoolchains: [{name: a, match: [x]}, {name: a, match: [y]}]": "toolchains: a is defined twice",
		"context: 99\nmax_matches: 1\nmax_line_len: 10\ntoolchains: [{name: a, match: [x]}]":                       "context must be from 0 to 20",
		"context: 1\nmax_matches: 0\nmax_line_len: 10\ntoolchains: [{name: a, match: [x]}]":                        "max_matches must be from 1 to 100",
		"context: 1\nmax_matches: 1\nmax_line_len: 10\ntoolchains: []":                                             "toolchains: name at least one",
		"context: 1\nmax_matches: 1\nmax_line_len: 10\npatterns: []":                                               "field patterns not found",
	} {
		if _, err := logextract.Parse([]byte(yaml)); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("Parse(%q): err = %v, want %q", yaml, err, want)
		}
	}
}
