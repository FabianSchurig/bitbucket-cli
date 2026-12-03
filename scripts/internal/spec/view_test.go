package spec

import (
	"reflect"
	"strings"
	"testing"

	"gopkg.in/yaml.v3"
)

func schemasFrom(t *testing.T, src string) map[string]any {
	t.Helper()
	var s Schema
	if err := yaml.Unmarshal([]byte(src), &s); err != nil {
		t.Fatal(err)
	}
	return s.Components.Schemas
}

func TestSchemaView(t *testing.T) {
	schemas := schemasFrom(t, `
components:
  schemas:
    pullrequest:
      type: object
      x-bb-view:
        concise: [id, author.display_name]
        detailed: [id, reviewers.display_name]
    account:
      type: object
`)
	got, err := SchemaView(schemas, "pullrequest")
	if err != nil {
		t.Fatal(err)
	}
	want := &View{Concise: []string{"id", "author.display_name"}, Detailed: []string{"id", "reviewers.display_name"}}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("SchemaView = %+v, want %+v", got, want)
	}
	for _, name := range []string{"account", "missing"} {
		if v, err := SchemaView(schemas, name); v != nil || err != nil {
			t.Errorf("SchemaView(%s) = %+v, %v; want nil, nil", name, v, err)
		}
	}
}

func TestSchemaView_Invalid(t *testing.T) {
	for name, view := range map[string]string{
		"unknown preset": `{brief: [id]}`,
		"empty segment":  `{concise: [author..name]}`,
		"not a list":     `{concise: id}`,
	} {
		t.Run(name, func(t *testing.T) {
			schemas := schemasFrom(t, "components:\n  schemas:\n    pullrequest:\n      x-bb-view: "+view+"\n")
			_, err := SchemaView(schemas, "pullrequest")
			if err == nil || !strings.Contains(err.Error(), "x-bb-view") {
				t.Errorf("err = %v, want an x-bb-view error", err)
			}
		})
	}
}

func TestOperationView(t *testing.T) {
	var s Schema
	if err := yaml.Unmarshal([]byte(`
paths:
  /commits:
    get:
      operationId: listCommits
      x-bb-view:
        concise: [hash, message]
        id: [hash]
        full_text: [message]
  /pullrequest:
    get:
      operationId: getPullRequest
      responses:
        "200":
          content:
            application/json:
              schema:
                $ref: '#/components/schemas/pullrequest'
components:
  schemas:
    pullrequest:
      type: object
      x-bb-view:
        concise: [id]
`), &s); err != nil {
		t.Fatal(err)
	}
	got := map[string]*View{}
	for _, op := range BuildOperations(&s) {
		v, err := OperationView(s.Components.Schemas, op)
		if err != nil {
			t.Fatal(err)
		}
		got[op.OperationID] = v
	}
	want := map[string]*View{
		"listCommits":    {Concise: []string{"hash", "message"}, ID: []string{"hash"}, FullText: []string{"message"}},
		"getPullRequest": {Concise: []string{"id"}},
	}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("OperationView = %+v, want %+v", got, want)
	}

	bad := OperationDef{OperationID: "x", View: map[string]any{"id": []any{"a..b"}}}
	if _, err := OperationView(nil, bad); err == nil || !strings.Contains(err.Error(), "x-bb-view") {
		t.Errorf("err = %v, want an x-bb-view error", err)
	}
}
