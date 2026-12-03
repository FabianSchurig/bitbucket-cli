package spec

import "testing"

func TestResolveRefPropertyAddsIDFallback(t *testing.T) {
	schemas := map[string]any{
		"root": map[string]any{
			"type": "object",
			"properties": map[string]any{
				"parent": map[string]any{
					"$ref": "#/components/schemas/comment_ref",
				},
			},
		},
		"comment_ref": map[string]any{
			"type": "object",
			"properties": map[string]any{
				"id": map[string]any{
					"type":        "integer",
					"description": "Referenced comment ID",
				},
				"content": map[string]any{
					"type":        "string",
					"description": "Referenced comment content",
				},
			},
		},
	}

	fields := ResolveBodyFields(schemas, "#/components/schemas/root", "", map[string]bool{})
	if len(fields) != 1 {
		t.Fatalf("field count = %d, want 1", len(fields))
	}
	parent := fields[0]
	if !parent.IsObject {
		t.Fatalf("parent.IsObject = false, want true")
	}
	if len(parent.ItemFields) != 2 {
		t.Fatalf("nested field count = %d, want 2", len(parent.ItemFields))
	}

	hasContent := false
	hasID := false
	for _, field := range parent.ItemFields {
		switch field.Path {
		case "content":
			hasContent = true
		case "id":
			hasID = true
			if field.GoType != "int" {
				t.Fatalf("id field type = %s, want int", field.GoType)
			}
		}
	}

	if !hasContent {
		t.Fatal("expected content field to be present")
	}
	if !hasID {
		t.Fatal("expected id fallback field to be present")
	}
}

func TestUnresolvedArrayIsMarkedAsJSONArray(t *testing.T) {
	schemas := map[string]any{
		"root": map[string]any{
			"type": "object",
			"properties": map[string]any{
				"subkeys": map[string]any{
					"type":  "array",
					"items": map[string]any{"$ref": "#/components/schemas/missing"},
				},
			},
		},
	}

	fields := ResolveBodyFields(schemas, "#/components/schemas/root", "", map[string]bool{})
	if len(fields) != 1 {
		t.Fatalf("field count = %d, want 1", len(fields))
	}
	if f := fields[0]; !f.JSONArray || f.IsArray || f.GoType != "string" {
		t.Fatalf("got JSONArray=%v IsArray=%v GoType=%q, want a string field marked as JSON array", f.JSONArray, f.IsArray, f.GoType)
	}
}

func TestScalarFieldCarriesEnum(t *testing.T) {
	schemas := map[string]any{
		"root": map[string]any{
			"type": "object",
			"properties": map[string]any{
				"markup": map[string]any{"type": "string", "description": "Markup", "enum": []any{"markdown", "plaintext"}},
				"raw":    map[string]any{"type": "string"},
			},
		},
	}
	fields := ResolveBodyFields(schemas, "#/components/schemas/root", "", map[string]bool{})
	byPath := map[string]BodyField{}
	for _, f := range fields {
		byPath[f.Path] = f
	}
	if got := byPath["markup"].Enum; len(got) != 2 || got[0] != "markdown" || got[1] != "plaintext" {
		t.Errorf("markup enum = %v, want [markdown plaintext]", got)
	}
	if got := byPath["markup"].Desc; got != "Markup [markdown, plaintext]" {
		t.Errorf("markup desc = %q, want the enum appended", got)
	}
	if byPath["raw"].Enum != nil {
		t.Errorf("raw has no enum, got %v", byPath["raw"].Enum)
	}
}

func TestResolveRefPropertyResolvesPullRequestBranchName(t *testing.T) {
	schemas := map[string]any{
		"pullrequest": map[string]any{
			"type": "object",
			"properties": map[string]any{
				"source": map[string]any{
					"$ref": "#/components/schemas/pullrequest_endpoint",
				},
			},
		},
		"pullrequest_endpoint": map[string]any{
			"type": "object",
			"properties": map[string]any{
				"branch": map[string]any{
					"$ref": "#/components/schemas/pullrequest_endpoint_branch",
				},
			},
		},
		"pullrequest_endpoint_branch": map[string]any{
			"type": "object",
			"properties": map[string]any{
				"name":                   map[string]any{"type": "string"},
				"default_merge_strategy": map[string]any{"type": "string"},
			},
		},
	}

	flat := FlattenBodyFields(ResolveBodyFields(schemas, "#/components/schemas/pullrequest", "", map[string]bool{}))
	if len(flat) != 1 || flat[0].Path != "source.branch.name" || flat[0].GoType != "string" {
		t.Fatalf("flattened fields = %+v, want single source.branch.name string", flat)
	}
}
