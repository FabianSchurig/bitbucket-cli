package view_test

import (
	"bytes"
	"encoding/json"
	"errors"
	"os"
	"reflect"
	"strings"
	"testing"

	"github.com/FabianSchurig/bitbucket-cli/internal/output"
	"github.com/FabianSchurig/bitbucket-cli/internal/view"
)

func decode(t *testing.T, s string) any {
	t.Helper()
	var v any
	if err := json.Unmarshal([]byte(s), &v); err != nil {
		t.Fatal(err)
	}
	return v
}

func fixture(t *testing.T, name string) any {
	t.Helper()
	b, err := os.ReadFile("testdata/" + name)
	if err != nil {
		t.Fatal(err)
	}
	v := decode(t, string(b))
	if page, ok := v.(map[string]any); ok && page["values"] != nil {
		return page["values"]
	}
	return v
}

func shape(t *testing.T, raw any, spec view.Spec, opts view.Options) *view.Response {
	t.Helper()
	r, err := view.Shape(raw, spec, opts)
	if err != nil {
		t.Fatalf("Shape: %v", err)
	}
	return r
}

func encode(t *testing.T, r *view.Response, encoding string) string {
	t.Helper()
	var buf bytes.Buffer
	if err := r.Encode(&buf, encoding); err != nil {
		t.Fatalf("Encode(%s): %v", encoding, err)
	}
	return buf.String()
}

func TestFullIsTheOutputPackageEncoding(t *testing.T) {
	for _, name := range []string{"pullrequest.json", "pullrequests.json"} {
		raw := fixture(t, name)
		r := shape(t, raw, view.Spec{Concise: []string{"id"}}, view.Options{Preset: view.Full})
		for _, enc := range []string{"json", "table", "markdown", "id"} {
			var want bytes.Buffer
			if err := output.RenderToFormat(&want, raw, enc); err != nil {
				t.Fatal(err)
			}
			if got := encode(t, r, enc); got != want.String() {
				t.Errorf("%s/%s differs from output.RenderToFormat", name, enc)
			}
		}
	}
}

func TestTextPassesThroughEveryPreset(t *testing.T) {
	patch := "diff --git a/x b/x\n+added   \n\n\n\n"
	for _, p := range view.Presets {
		r := shape(t, patch, view.Spec{}, view.Options{Preset: p})
		if got := encode(t, r, "markdown"); got != patch+"\n" {
			t.Errorf("%s: got %q", p, got)
		}
	}
	if _, err := view.Shape(patch, view.Spec{}, view.Options{Fields: []string{"id"}}); !errors.Is(err, view.ErrTextFields) {
		t.Errorf("fields on text: err = %v", err)
	}
}

func TestStripRulesWithoutPreset(t *testing.T) {
	raw := decode(t, `{
		"id": 7, "name": "2026-01-01T00:00:00Z", "closed_by": null, "tags": [], "type": "issue",
		"description": "line one  \r\n\r\n\r\n\r\nline two", "summary": {"raw": "line one"},
		"rendered": {"description": {"html": "<p>line one</p>"}},
		"content": {"raw": "text", "markup": "markdown", "html": "<p>text</p>"},
		"links": {"self": {"href": "api"}, "html": {"href": "web"}, "avatar": {"href": "img"}},
		"author": {"display_name": "A", "links": {"avatar": {"href": "img"}}},
		"updated_on": "2026-12-03T07:19:59.426963+00:00"
	}`)
	want := `{"author":{"display_name":"A"},"content":{"raw":"text"},"description":"line one\n\nline two","id":7,"links":{"html":{"href":"web"}},"name":"2026-01-01T00:00:00Z","type":"issue","updated_on":"2026-12-03T07:19Z"}` + "\n"
	for _, p := range []view.Preset{view.Concise, view.Detailed} {
		if got := encode(t, shape(t, raw, view.Spec{}, view.Options{Preset: p}), "json"); got != want {
			t.Errorf("%s:\n got %s\nwant %s", p, got, want)
		}
	}
}

func TestConciseTruncatesLongText(t *testing.T) {
	long := strings.Repeat("word ", 10)
	raw := decode(t, `{"id": 1, "title": "short", "description": "`+long+`"}`)
	spec := view.Spec{Concise: []string{"id", "description"}}
	r := shape(t, raw, spec, view.Options{Budget: view.Budget{Text: 12, ListText: 7}})
	if got, want := encode(t, r, "markdown"), "id: 1\ndescription: word word wo…\n"; got != want {
		t.Errorf("got %q, want %q", got, want)
	}
	if got := r.Elided(); !reflect.DeepEqual(got, []string{"description"}) {
		t.Errorf("Elided = %v", got)
	}

	list := shape(t, []any{raw, raw}, spec, view.Options{Budget: view.Budget{Text: 12, ListText: 7}})
	if got, want := encode(t, list, "markdown"), "| id | description |\n| --- | --- |\n| 1 | word wo… |\n| 1 | word wo… |\n"; got != want {
		t.Errorf("list: got %q, want %q", got, want)
	}
	if got := list.Elided(); !reflect.DeepEqual(got, []string{"description"}) {
		t.Errorf("list Elided = %v", got)
	}

	stripped := shape(t, []any{raw}, view.Spec{}, view.Options{Budget: view.Budget{Text: 12, ListText: 7}})
	if got := encode(t, stripped, "json"); !strings.Contains(got, `"description":"word word wo…"`) {
		t.Errorf("list without preset uses Text: %s", got)
	}

	for _, opts := range []view.Options{{Preset: view.Detailed}, {Fields: []string{"description"}}} {
		r := shape(t, raw, view.Spec{Detailed: []string{"description"}}, opts)
		if len(r.Elided()) != 0 || !strings.Contains(encode(t, r, "json"), strings.TrimSpace(long)) {
			t.Errorf("%+v truncated the description", opts)
		}
	}
}

func TestIdentifiersAndURLsAreNeverShortened(t *testing.T) {
	branch := "feature/" + strings.Repeat("x", 90)
	url := "https://bitbucket.org/acme/" + strings.Repeat("y", 90)
	raw := []any{decode(t, `{"id": 1, "source": {"branch": {"name": "`+branch+`"}}, "links": {"html": {"href": "`+url+`"}}, "website": "`+url+`  "}`)}
	spec := view.Spec{Concise: []string{"id", "source.branch.name", "links.html.href", "website"}}
	r := shape(t, raw, spec, view.Options{})
	got := encode(t, r, "json")
	want := `[{"id":1,"links":{"html":{"href":"` + url + `"}},"source":{"branch":{"name":"` + branch + `"}},"website":"` + url + `  "}]` + "\n"
	if got != want || len(r.Elided()) != 0 {
		t.Errorf("got %s (elided %v), want %s", got, r.Elided(), want)
	}
}

func TestTextKeepsLeadingIndentation(t *testing.T) {
	raw := decode(t, `{"content": {"raw": "\n\n    return err  \n\tnext\n\n"}}`)
	if got, want := encode(t, shape(t, raw, view.Spec{}, view.Options{}), "json"), `{"content":{"raw":"    return err\n\tnext"}}`+"\n"; got != want {
		t.Errorf("got %s, want %s", got, want)
	}
}

func TestStrippedListShowsKeysMissingFromTheFirstItem(t *testing.T) {
	raw := []any{decode(t, `{"id": 1, "description": ""}`), decode(t, `{"id": 2, "description": "text"}`)}
	for _, p := range []view.Preset{view.Concise, view.Detailed} {
		got := encode(t, shape(t, raw, view.Spec{}, view.Options{Preset: p}), "markdown")
		if want := "| ID | DESCRIPTION |\n| --- | --- |\n| 1 |  |\n| 2 | text |\n"; got != want {
			t.Errorf("%s: got %q, want %q", p, got, want)
		}
	}
}

func TestFieldsProjectThroughObjectsArraysAndNull(t *testing.T) {
	raw := decode(t, `{
		"id": 1, "closed_by": null, "participants": [],
		"author": {"display_name": "A", "uuid": "{a}"},
		"reviewers": [{"display_name": "B", "uuid": "{b}"}, {"display_name": "C"}]
	}`)
	r := shape(t, raw, view.Spec{}, view.Options{Fields: []string{"reviewers.display_name", "closed_by.display_name", "participants.user", "author"}})
	want := `{"author":{"display_name":"A","uuid":"{a}"},"closed_by":null,"participants":[],"reviewers":[{"display_name":"B"},{"display_name":"C"}]}` + "\n"
	if got := encode(t, r, "json"); got != want {
		t.Errorf("json:\n got %s\nwant %s", got, want)
	}
	wantMD := "reviewers.display_name: B, C\nclosed_by.display_name: \nparticipants.user: \nauthor: {\"display_name\":\"A\",\"uuid\":\"{a}\"}\n"
	if got := encode(t, r, "markdown"); got != wantMD {
		t.Errorf("markdown:\n got %q\nwant %q", got, wantMD)
	}
}

func TestFieldsErrors(t *testing.T) {
	raw := []any{decode(t, `{"id": 1, "author": {"name": "A"}}`), decode(t, `{"id": 2, "title": "only here"}`)}
	if _, err := view.Shape(raw, view.Spec{}, view.Options{Fields: []string{"title"}}); err != nil {
		t.Errorf("a field present in one item is valid: %v", err)
	}
	var unknown *view.UnknownFieldError
	_, err := view.Shape(raw, view.Spec{}, view.Options{Fields: []string{"author.login"}})
	if !errors.As(err, &unknown) || unknown.Parent != "author" || !reflect.DeepEqual(unknown.Valid, []string{"name"}) {
		t.Errorf("err = %v", err)
	}
	if _, err := view.Shape(raw, view.Spec{}, view.Options{Fields: []string{"author..name"}}); err == nil || !strings.Contains(err.Error(), "invalid field") {
		t.Errorf("err = %v", err)
	}
}

func TestPresetSkipsMissingFieldsAndEmptyColumns(t *testing.T) {
	raw := []any{
		decode(t, `{"id": 1, "title": "a | b\nc", "closed_by": null}`),
		decode(t, `{"id": 2, "title": "d"}`),
	}
	spec := view.Spec{Concise: []string{"id", "title", "closed_by.display_name", "missing"}}
	r := shape(t, raw, spec, view.Options{})
	if got, want := encode(t, r, "markdown"), "| id | title |\n| --- | --- |\n| 1 | a \\| b c |\n| 2 | d |\n"; got != want {
		t.Errorf("markdown: got %q, want %q", got, want)
	}
	if got, want := encode(t, r, "table"), "id: 1\ntitle: |\n  a | b\n  c\n\nid: 2\ntitle: d\n"; got != want {
		t.Errorf("table: got %q, want %q", got, want)
	}
	if got := encode(t, r, "id"); got != "1\n2\n" {
		t.Errorf("id: got %q", got)
	}
}

func TestParsePreset(t *testing.T) {
	for _, p := range view.Presets {
		if got, err := view.ParsePreset(string(p)); got != p || err != nil {
			t.Errorf("ParsePreset(%s) = %s, %v", p, got, err)
		}
	}
	if _, err := view.Shape(map[string]any{}, view.Spec{}, view.Options{Preset: "brief"}); err == nil {
		t.Error("unknown preset accepted")
	}
}
