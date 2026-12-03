package view_test

import (
	"encoding/csv"
	"errors"
	"flag"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/FabianSchurig/bitbucket-cli/internal/catalog"
	"github.com/FabianSchurig/bitbucket-cli/internal/output"
	"github.com/FabianSchurig/bitbucket-cli/internal/view"
)

var update = flag.Bool("update", false, "rewrite the golden files")

// largePR holds the synthetic large pull request of the token-budget harness.
const largePR = "../../cmd/bb-mcp/testdata/token-budget/pr-large/"

// presetCases are list responses with the operation whose catalog presets
// shape them.
var presetCases = []struct {
	name, fixture, operation string
}{
	{"pr-comments", largePR + "01-pullrequests-2-comments.json", "listCommentsOnAPullRequest"},
	{"pr-diffstat", largePR + "03-diffstat-acme-sample-repo.json", "getTheDiffStatForAPullRequest"},
	{"pr-commits", largePR + "04-pullrequests-2-commits.json", "listCommitsOnAPullRequest"},
	{"pipelines", "testdata/pipelines.json", "getPipelinesForRepository"},
	{"pipeline-steps", "testdata/pipeline-steps.json", "getPipelineStepsForRepository"},
	{"repositories", "testdata/repositories.json", "listRepositoriesInAWorkspace"},
	{"workspaces", "testdata/workspaces.json", "listWorkspacesForUser"},
	// No x-bb-view: the generic strip rules apply.
	{"webhooks", "testdata/webhooks.json", "listWebhooksForARepository"},
}

func catalogSpec(t *testing.T, operation string) view.Spec {
	t.Helper()
	for _, g := range catalog.Default().Groups {
		for _, op := range g.Operations {
			if op.ID == operation {
				if op.View == nil {
					return view.Spec{}
				}
				return view.Spec(*op.View)
			}
		}
	}
	t.Fatalf("operation %s is not in the catalog", operation)
	return view.Spec{}
}

func loadPage(t *testing.T, path string) []any {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	items, ok := decode(t, string(b)).(map[string]any)["values"].([]any)
	if !ok {
		t.Fatalf("%s is not a page of values", path)
	}
	return items
}

func assertGolden(t *testing.T, name, got string) {
	t.Helper()
	path := filepath.Join("testdata", "golden", name)
	if *update {
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(got), 0o644); err != nil {
			t.Fatal(err)
		}
		return
	}
	want, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("%v (run `go test ./internal/view -update` to create it)", err)
	}
	if got != string(want) {
		t.Errorf("%s differs from the golden file:\n--- got\n%s\n--- want\n%s", path, got, want)
	}
}

// TestPresetGolden pins the csv encoding of every preset and the id
// encoding of every resource.
func TestPresetGolden(t *testing.T) {
	for _, c := range presetCases {
		t.Run(c.name, func(t *testing.T) {
			items := loadPage(t, c.fixture)
			spec := catalogSpec(t, c.operation)
			for _, p := range []view.Preset{view.Concise, view.Detailed} {
				assertGolden(t, c.name+"."+string(p)+".csv", encode(t, shape(t, items, spec, view.Options{Preset: p}), "csv"))
			}
			assertGolden(t, c.name+".id", encode(t, shape(t, items, spec, view.Options{}), "id"))
		})
	}
}

// TestPresetFieldsExist guards x-bb-view against typos: every preset field
// must exist in the fixture of its resource.
func TestPresetFieldsExist(t *testing.T) {
	for _, c := range presetCases {
		spec := catalogSpec(t, c.operation)
		items := loadPage(t, c.fixture)
		for _, fields := range [][]string{spec.Concise, spec.Detailed, spec.ID, spec.FullText} {
			if len(fields) == 0 {
				continue
			}
			if _, err := view.Shape(items, spec, view.Options{Fields: fields}); err != nil {
				t.Errorf("%s: %v", c.name, err)
			}
		}
	}
}

func TestResourceWithoutPresetIsStripped(t *testing.T) {
	items := loadPage(t, "testdata/webhooks.json")
	if spec := catalogSpec(t, "listWebhooksForARepository"); len(spec.Concise) > 0 {
		t.Fatal("webhooks gained a preset; pick a resource without x-bb-view")
	}
	got := encode(t, shape(t, items, view.Spec{}, view.Options{}), "csv")
	header, _, _ := strings.Cut(got, "\n")
	for _, noise := range []string{"links.self", "avatar"} {
		if strings.Contains(header, noise) {
			t.Errorf("header keeps %q: %s", noise, header)
		}
	}
	for _, want := range []string{"secret_set", "subject.links.html.href"} {
		if !strings.Contains(header, want) {
			t.Errorf("header lacks %q: %s", want, header)
		}
	}
	if !strings.Contains(got, "pullrequest:created;repo:push") {
		t.Errorf("events are not joined with ';':\n%s", got)
	}
}

func TestCommentTextIsNeverCut(t *testing.T) {
	long := strings.Repeat("word ", 600)
	items := []any{map[string]any{"id": 1.0, "content": map[string]any{"raw": long}}}
	spec := catalogSpec(t, "listCommentsOnAPullRequest")
	r := shape(t, items, spec, view.Options{})
	if len(r.Elided()) != 0 || !strings.Contains(encode(t, r, "csv"), strings.TrimSpace(long)) {
		t.Errorf("comment text was cut: elided %v", r.Elided())
	}
}

// TestCSVRoundTrips parses the csv encoding back: the header row holds the
// dot paths of the non-empty columns and every cell the value at that path.
func TestCSVRoundTrips(t *testing.T) {
	items := []any{
		map[string]any{"id": 1.0, "title": "a, \"quoted\" title", "body": "line 1\n# not a comment\nline 3", "tags": []any{"x", "y"}, "user": map[string]any{"name": "A"}},
		map[string]any{"id": 2.0, "title": "#hash first", "body": "", "tags": []any{}, "user": map[string]any{"name": "B"}},
		map[string]any{"id": 3.0},
	}
	spec := view.Spec{Detailed: []string{"title", "id", "body", "tags", "user.name", "missing"}}
	got := encode(t, shape(t, items, spec, view.Options{Preset: view.Detailed}), "csv")

	r := csv.NewReader(strings.NewReader(got + "# next: abc\n"))
	r.Comment = '#'
	records, err := r.ReadAll()
	if err != nil {
		t.Fatalf("csv does not parse: %v\n%s", err, got)
	}
	want := [][]string{
		{"title", "id", "body", "tags", "user.name"},
		{"a, \"quoted\" title", "1", "line 1\n# not a comment\nline 3", "x;y", "A"},
		{"#hash first", "2", "", "", "B"},
		{"", "3", "", "", ""},
	}
	if len(records) != len(want) {
		t.Fatalf("got %d records, want %d:\n%s", len(records), len(want), got)
	}
	for i := range want {
		if strings.Join(records[i], "|") != strings.Join(want[i], "|") {
			t.Errorf("record %d = %q, want %q", i, records[i], want[i])
		}
	}

	if empty := encode(t, shape(t, []any{}, spec, view.Options{}), "csv"); empty != "# no results\n" {
		t.Errorf("empty list = %q", empty)
	}
}

func TestCSVObjectIsKeyValueLines(t *testing.T) {
	obj := map[string]any{"name": "repo", "links": map[string]any{"html": map[string]any{"href": "https://x"}}, "tags": []any{"a", "b"}}
	got := encode(t, shape(t, obj, view.Spec{}, view.Options{}), "csv")
	if got != "links.html.href: https://x\nname: repo\ntags: a;b\n" {
		t.Errorf("got %q", got)
	}
}

func TestIDUsesPresetKeys(t *testing.T) {
	items := loadPage(t, largePR+"03-diffstat-acme-sample-repo.json")
	spec := catalogSpec(t, "getTheDiffStatForAPullRequest")
	ids := strings.Split(strings.TrimSpace(encode(t, shape(t, items, spec, view.Options{Preset: view.Full}), "id")), "\n")
	if len(ids) != len(items) {
		t.Fatalf("%d ids for %d files", len(ids), len(items))
	}
	for i, item := range items {
		m := item.(map[string]any)
		want := m["old"]
		if m["new"] != nil {
			want = m["new"]
		}
		if ids[i] != want.(map[string]any)["path"] {
			t.Errorf("id %d = %q, want the file path %v", i, ids[i], want)
		}
	}

	var buf strings.Builder
	err := shape(t, []any{map[string]any{"status": "x"}}, spec, view.Options{}).Encode(&buf, "id")
	if !errors.Is(err, output.ErrNoIdentifier) || buf.Len() != 0 {
		t.Errorf("err = %v, output %q", err, buf.String())
	}
	if err := shape(t, "diff", spec, view.Options{}).Encode(&buf, "id"); !errors.Is(err, output.ErrTextResponse) {
		t.Errorf("text: err = %v", err)
	}
}

func TestRawTextIsCutAtLineEnd(t *testing.T) {
	patch := "diff --git a/x b/x\n+one\n+two\n+three\n"
	budget := view.Budget{Text: 1, ListText: 1, Raw: 30}
	r := shape(t, patch, view.Spec{}, view.Options{Budget: budget})
	if got := encode(t, r, "csv"); got != "diff --git a/x b/x\n+one\n+two\n" {
		t.Errorf("concise = %q", got)
	}
	if cut := r.Cut(); cut == nil || *cut != (view.TextCut{Bytes: 29, TotalBytes: len(patch), Lines: 3, TotalLines: 4}) {
		t.Errorf("Cut() = %+v", cut)
	}
	for _, p := range []view.Preset{view.Detailed, view.Full} {
		r := shape(t, patch, view.Spec{}, view.Options{Preset: p, Budget: budget})
		if got := encode(t, r, "csv"); got != patch || r.Cut() != nil {
			t.Errorf("%s = %q, cut %+v", p, got, r.Cut())
		}
	}
	if r := shape(t, "é"+strings.Repeat("x", 40), view.Spec{}, view.Options{Budget: view.Budget{Raw: 1}}); r.Value() != "" {
		t.Errorf("a cut inside a character kept %q", r.Value())
	}
}

func TestCheckEncoding(t *testing.T) {
	for _, e := range view.Encodings {
		if err := view.CheckEncoding(e); err != nil {
			t.Errorf("%s: %v", e, err)
		}
	}
	if err := view.CheckEncoding("xml"); err == nil || !strings.Contains(err.Error(), "valid: csv, markdown, table, json, id") {
		t.Errorf("xml: %v", err)
	}
}

func TestCSVKeepsDottedKeysAndScalarLists(t *testing.T) {
	items := []any{map[string]any{"a.b": "v", "c": map[string]any{"d.e": 1.0}}}
	if got := encode(t, shape(t, items, view.Spec{}, view.Options{}), "csv"); got != "a.b,c.d.e\nv,1\n" {
		t.Errorf("dotted keys: got %q", got)
	}
	if got := encode(t, shape(t, map[string]any{"x.y": "v"}, view.Spec{}, view.Options{}), "csv"); got != "x.y: v\n" {
		t.Errorf("dotted key in an object: got %q", got)
	}
	if got := encode(t, shape(t, []any{"a", 2.0, map[string]any{"k": "o"}}, view.Spec{}, view.Options{}), "csv"); got != "value,k\na,\n2,\n,o\n" {
		t.Errorf("scalar list: got %q", got)
	}
}

func TestPipelineRefNameIsNeverCut(t *testing.T) {
	ref := "feature/" + strings.Repeat("long-branch-name-", 8)
	items := []any{map[string]any{"uuid": "{u}", "target": map[string]any{"ref_name": ref}}}
	r := shape(t, items, catalogSpec(t, "getPipelinesForRepository"), view.Options{})
	if !strings.Contains(encode(t, r, "csv"), ref) || len(r.Elided()) != 0 {
		t.Errorf("ref_name was cut: elided %v", r.Elided())
	}
}
