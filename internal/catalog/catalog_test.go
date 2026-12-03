package catalog_test

import (
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"gopkg.in/yaml.v3"

	"github.com/FabianSchurig/bitbucket-cli/internal/catalog"
)

func TestDefault(t *testing.T) {
	cat := catalog.Default()
	if len(cat.Groups) == 0 {
		t.Fatal("embedded catalog has no groups")
	}
	for i, g := range cat.Groups {
		if i > 0 && cat.Groups[i-1].ID >= g.ID {
			t.Errorf("groups not strictly sorted: %q before %q", cat.Groups[i-1].ID, g.ID)
		}
		for _, op := range g.Operations {
			if op.Group != g.ID {
				t.Errorf("%s: group %q, listed under %q", op.ID, op.Group, g.ID)
			}
		}
	}
}

// TestCatalogMatchesOperationIDLockfile checks that every operation in
// schema/operation-ids.json that a committed schema/*-schema.yaml still
// declares is in the catalog under its locked id. Lockfile entries without a
// schema are not exposed on purpose: reserved ids of retired operations and
// operations no group in partition_spec.py takes.
func TestCatalogMatchesOperationIDLockfile(t *testing.T) {
	raw, err := os.ReadFile("../../schema/operation-ids.json")
	if err != nil {
		t.Fatal(err)
	}
	var lock map[string]string
	if err := json.Unmarshal(raw, &lock); err != nil {
		t.Fatal(err)
	}

	declared := schemaOperations(t)
	inCatalog := map[string]string{}
	for _, g := range catalog.Default().Groups {
		for _, op := range g.Operations {
			key := strings.ToLower(op.Method) + " " + op.Path
			inCatalog[key] = op.ID
			if lock[key] != op.ID {
				t.Errorf("catalog has %s as %q, lockfile says %q", key, op.ID, lock[key])
			}
		}
	}
	for key, id := range lock {
		if !declared[key] {
			continue
		}
		if inCatalog[key] != id {
			t.Errorf("%s (%s) is in the schema but missing from the catalog; run make generate", id, key)
		}
	}
}

func schemaOperations(t *testing.T) map[string]bool {
	t.Helper()
	files, err := filepath.Glob("../../schema/*-schema.yaml")
	if err != nil || len(files) == 0 {
		t.Fatalf("no schema files: %v", err)
	}
	ops := map[string]bool{}
	for _, f := range files {
		raw, err := os.ReadFile(f)
		if err != nil {
			t.Fatal(err)
		}
		var s struct {
			Paths map[string]map[string]any `yaml:"paths"`
		}
		if err := yaml.Unmarshal(raw, &s); err != nil {
			t.Fatalf("%s: %v", f, err)
		}
		for path, item := range s.Paths {
			for method, op := range item {
				if m, ok := op.(map[string]any); ok && m["operationId"] != nil {
					ops[method+" "+path] = true
				}
			}
		}
	}
	return ops
}

func TestParse_RejectsUnknownFields(t *testing.T) {
	if _, err := catalog.Parse([]byte(`{"groups":[{"id":"pr","tools":[]}]}`)); err == nil {
		t.Fatal("expected an error for an unknown field")
	}
}

func TestParse_SortsGroups(t *testing.T) {
	cat, err := catalog.Parse([]byte(`{"groups":[{"id":"refs"},{"id":"pr"}]}`))
	if err != nil {
		t.Fatal(err)
	}
	if cat.Groups[0].ID != "pr" || cat.Groups[1].ID != "refs" {
		t.Fatalf("expected pr, refs; got %s, %s", cat.Groups[0].ID, cat.Groups[1].ID)
	}
}

func TestFlatBodyFields(t *testing.T) {
	op := catalog.Operation{Body: []catalog.BodyField{
		{Name: "draft", Type: "boolean", Description: "Draft"},
		{Name: "reviewers", Type: "array", Description: "Reviewers", Fields: []catalog.BodyField{{Name: "uuid", Type: "string"}}},
		{Name: "source", Type: "object", Fields: []catalog.BodyField{
			{Name: "branch", Type: "object", Fields: []catalog.BodyField{{Name: "name", Type: "string", Description: "Branch"}}},
		}},
		{Name: "subject", Type: "object", Fields: []catalog.BodyField{{Name: "type", Type: "string", Description: "first"}}},
		{Name: "subject_type", Type: "string", Description: "dropped: same flag as subject.type"},
		{Name: "task_count", Type: "integer"},
	}}

	want := []catalog.FlatBodyField{
		{Path: "draft", Type: "boolean", Description: "Draft"},
		{Path: "reviewers", Type: "string", Description: "Reviewers"},
		{Path: "source.branch.name", Type: "string", Description: "Branch"},
		{Path: "subject.type", Type: "string", Description: "first"},
		{Path: "task_count", Type: "integer"},
	}
	if got := op.FlatBodyFields(); !reflect.DeepEqual(got, want) {
		t.Errorf("FlatBodyFields:\n got %+v\nwant %+v", got, want)
	}
}

func TestParse_RejectsMissingOrUnknownTier(t *testing.T) {
	for _, tier := range []string{``, `,"tier":"admin"`} {
		data := `{"groups":[{"id":"pr","operations":[{"id":"getPR","group":"pr","method":"GET","path":"/pr"` + tier + `}]}]}`
		if _, err := catalog.Parse([]byte(data)); err == nil {
			t.Errorf("expected an error for tier %q", tier)
		}
	}
}

func TestOperationTier(t *testing.T) {
	tests := []struct {
		method, risk string
		want         catalog.Tier
	}{
		{"GET", "", catalog.TierRead},
		{"head", "", catalog.TierRead},
		{"POST", "", catalog.TierWrite},
		{"PUT", "", catalog.TierWrite},
		{"PATCH", "", catalog.TierWrite},
		{"DELETE", "", catalog.TierDestructive},
		{"POST", "destructive", catalog.TierDestructive},
		{"POST", "read", catalog.TierRead},
		{"DELETE", "write", catalog.TierWrite},
	}
	for _, tt := range tests {
		got, err := catalog.OperationTier(tt.method, tt.risk)
		if err != nil || got != tt.want {
			t.Errorf("OperationTier(%q, %q) = %q, %v; want %q", tt.method, tt.risk, got, err, tt.want)
		}
	}
	if _, err := catalog.OperationTier("POST", "dangerous"); err == nil {
		t.Error("expected an error for an unknown risk")
	}
}

func TestDefault_RiskOverlay(t *testing.T) {
	want := map[string]catalog.Tier{
		"mergeAPullRequest":      catalog.TierDestructive,
		"declineAPullRequest":    catalog.TierDestructive,
		"stopPipeline":           catalog.TierDestructive,
		"unapproveAPullRequest":  catalog.TierWrite,
		"searchCodeInAWorkspace": catalog.TierRead,
		"createAPullRequest":     catalog.TierWrite,
		"deleteARepository":      catalog.TierDestructive,
		"listPullRequests":       catalog.TierRead,
	}
	for _, g := range catalog.Default().Groups {
		for _, op := range g.Operations {
			if tier, ok := want[op.ID]; ok {
				if op.Tier != tier {
					t.Errorf("%s: tier %q, want %q", op.ID, op.Tier, tier)
				}
				delete(want, op.ID)
			}
		}
	}
	for id := range want {
		t.Errorf("%s is not in the catalog", id)
	}
}
