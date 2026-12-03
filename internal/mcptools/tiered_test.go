package mcptools_test

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"slices"
	"strings"
	"testing"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/FabianSchurig/bitbucket-cli/internal/catalog"
	"github.com/FabianSchurig/bitbucket-cli/internal/config"
	"github.com/FabianSchurig/bitbucket-cli/internal/mcptools"
	"github.com/FabianSchurig/bitbucket-cli/internal/tokenbudget"
)

const tieredGolden = "testdata/tools_list_tiered.golden.json"

func tieredTools(t *testing.T, policy *config.Config) map[string]mcptools.Tool {
	t.Helper()
	tools, err := mcptools.Tools(catalog.Default(), policy, mcptools.ModeTiered)
	if err != nil {
		t.Fatal(err)
	}
	byName := map[string]mcptools.Tool{}
	for _, tool := range tools {
		byName[tool.Def.Name] = tool
	}
	return byName
}

func operationIDs(tool mcptools.Tool) []string {
	var ids []string
	for _, op := range tool.Operations {
		ids = append(ids, op.OperationID)
	}
	return ids
}

// TestRegister_GoldenTieredDefaultConfig pins tools/list in tiered mode for
// the embedded default configuration. Regenerate with:
// go test ./internal/mcptools -run Golden -update
func TestRegister_GoldenTieredDefaultConfig(t *testing.T) {
	_, _, res := serveSurface(t, catalog.Default(), parsePolicy(t, "server: {mode: tiered}"), mcptools.ModeTiered, nil)
	got, err := json.MarshalIndent(res, "", "  ")
	if err != nil {
		t.Fatal(err)
	}
	got = append(got, '\n')
	if *update {
		if err := os.WriteFile(tieredGolden, got, 0o644); err != nil {
			t.Fatal(err)
		}
	}
	want, err := os.ReadFile(tieredGolden)
	if err != nil {
		t.Fatalf("reading golden file (run with -update to create it): %v", err)
	}
	if !bytes.Equal(got, want) {
		t.Errorf("tools/list differs from %s; rerun with -update and review the diff", tieredGolden)
	}
}

func TestTiered_MergeAndDeclineAreDestructive(t *testing.T) {
	tools := tieredTools(t, config.DefaultConfig())
	destructive := operationIDs(tools["bitbucket_pr_destructive"])
	for _, id := range []string{"mergeAPullRequest", "declineAPullRequest"} {
		if !slices.Contains(destructive, id) {
			t.Errorf("%s should be in bitbucket_pr_destructive, which has %v", id, destructive)
		}
		if slices.Contains(operationIDs(tools["bitbucket_pr_write"]), id) {
			t.Errorf("%s must not be in bitbucket_pr_write", id)
		}
	}
	if !slices.Contains(operationIDs(tools["bitbucket_pr_write"]), "createAPullRequest") {
		t.Error("createAPullRequest should be in bitbucket_pr_write")
	}
}

// TestTiered_AnnotationsMatchTier checks every tool of every group with every
// method allowed.
func TestTiered_AnnotationsMatchTier(t *testing.T) {
	tools := tieredTools(t, parsePolicy(t, `
server:
  allowed_methods: ["GET", "HEAD", "POST", "PUT", "PATCH", "DELETE"]
  ignored_tools: []
`))
	if len(tools) == 0 {
		t.Fatal("no tools")
	}
	for name, tool := range tools {
		if name != mcptools.TierToolName(strings.TrimPrefix(strings.TrimSuffix(name, "_"+string(tool.Tier)), "bitbucket_"), tool.Tier) {
			t.Errorf("%s: name does not end in its tier %q", name, tool.Tier)
		}
		a := tool.Def.Annotations
		if a == nil {
			t.Errorf("%s: no annotations", name)
			continue
		}
		idempotent := true
		for _, op := range tool.Operations {
			if op.Tier != tool.Tier {
				t.Errorf("%s: operation %s has tier %q", name, op.OperationID, op.Tier)
			}
			if op.Tier != catalog.TierRead && op.Method != http.MethodPut && op.Method != http.MethodDelete {
				idempotent = false
			}
		}
		if a.IdempotentHint != idempotent {
			t.Errorf("%s: idempotentHint %v, want %v", name, a.IdempotentHint, idempotent)
		}
		switch tool.Tier {
		case catalog.TierRead:
			if !a.ReadOnlyHint {
				t.Errorf("%s: read tool without readOnlyHint", name)
			}
		case catalog.TierWrite:
			if a.ReadOnlyHint || a.DestructiveHint == nil || *a.DestructiveHint {
				t.Errorf("%s: write tool needs readOnlyHint false and destructiveHint false, got %+v", name, a)
			}
		case catalog.TierDestructive:
			if a.ReadOnlyHint || a.DestructiveHint == nil || !*a.DestructiveHint {
				t.Errorf("%s: destructive tool needs destructiveHint true, got %+v", name, a)
			}
		default:
			t.Errorf("%s: unexpected tier %q", name, tool.Tier)
		}
	}
}

func TestTiered_BodyIsOneTypedObject(t *testing.T) {
	write := tieredTools(t, config.DefaultConfig())["bitbucket_pr_write"]
	props := schemaProperties(t, write.Def)
	for key := range props {
		if strings.HasPrefix(key, "body_") {
			t.Errorf("tiered tools must not advertise flattened body fields, found %s", key)
		}
	}
	body, _ := props["body"].(map[string]any)
	if body["type"] != "object" {
		t.Fatalf("body should be an object, got %v", props["body"])
	}
	fields, _ := body["properties"].(map[string]any)
	if typ := fields["title"].(map[string]any)["type"]; typ != "string" {
		t.Errorf("body.title type %v, want string", typ)
	}
	if typ := fields["draft"].(map[string]any)["type"]; typ != "boolean" {
		t.Errorf("body.draft type %v, want boolean", typ)
	}
	content := fields["content"].(map[string]any)["properties"].(map[string]any)
	if desc, _ := content["markup"].(map[string]any)["description"].(string); desc != "One of: markdown, creole, plaintext" {
		t.Errorf("body.content.markup should hint its enum values, got %v", content["markup"])
	}

	desc := props["operation"].(map[string]any)["description"].(string)
	if strings.Contains(desc, "[POST") || strings.Contains(desc, "/repositories/") {
		t.Errorf("tiered labels must not repeat method or path:\n%s", desc)
	}
	if strings.Contains(desc, "- createAPullRequest:") {
		t.Errorf("a summary that only restates the id should not be labelled:\n%s", desc)
	}
	readProps := schemaProperties(t, tieredTools(t, config.DefaultConfig())["bitbucket_pr_read"].Def)
	if readProps["body"] != nil {
		t.Error("a tool without body operations should not advertise body")
	}
	if readProps["limit"] == nil || readProps["cursor"] == nil {
		t.Error("a read tool with list operations should advertise limit and cursor")
	}
}

// TestTiered_BodySchemaAdmitsEveryOperation checks that merging the body
// schemas of a tool never rejects a request another operation accepts.
func TestTiered_BodySchemaAdmitsEveryOperation(t *testing.T) {
	tools := tieredTools(t, config.DefaultConfig())
	var visit func(path string, v any)
	visit = func(path string, v any) {
		s, ok := v.(map[string]any)
		if !ok {
			return
		}
		if _, ok := s["enum"]; ok {
			t.Errorf("%s: merged body schemas must not constrain values with enum", path)
		}
		for name, p := range asMap(s["properties"]) {
			visit(path+"."+name, p)
		}
		visit(path+"[]", s["items"])
	}
	for name, tool := range tools {
		visit(name+".body", schemaProperties(t, tool.Def)["body"])
	}

	reports := schemaProperties(t, tools["bitbucket_reports_write"].Def)["body"].(map[string]any)
	if _, typed := reports["type"]; typed {
		t.Errorf("bulkCreateOrUpdateAnnotations takes a JSON array, so the reports body must not be typed as object: %v", reports["type"])
	}
}

func asMap(v any) map[string]any {
	m, _ := v.(map[string]any)
	return m
}

func TestTiered_ObjectBodyIsSent(t *testing.T) {
	setupEnv(t)
	var gotBody map[string]any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		_ = json.Unmarshal(raw, &gotBody)
		w.Header().Set(headerContentType, contentTypeJSON)
		_, _ = w.Write([]byte(`{"id": 7}`))
	}))
	defer srv.Close()

	session, _, _ := serveSurface(t, catalog.Default(), parsePolicy(t, "server: {mode: tiered}"), mcptools.ModeTiered, newTestClient(t, srv.URL+"/2.0"))
	res, err := session.CallTool(t.Context(), &mcp.CallToolParams{
		Name: "bitbucket_pr_write",
		Arguments: map[string]any{
			"operation": "createAPullRequest", "workspace": "ws", "repo_slug": "repo",
			"body": map[string]any{"title": "T", "draft": true, "source": map[string]any{"branch": map[string]any{"name": "feature"}}},
		},
	})
	if err != nil || res.IsError {
		t.Fatalf("CallTool: %v %+v", err, res)
	}
	if gotBody["title"] != "T" || gotBody["draft"] != true || gotBody["source"].(map[string]any)["branch"].(map[string]any)["name"] != "feature" {
		t.Errorf("unexpected request body %v", gotBody)
	}
}

func TestReadOnly_WriteOperationsUnreachable(t *testing.T) {
	// Every other setting names or allows the write operations.
	policy := parsePolicy(t, `
server:
  read_only: true
  toolsets: [pr]
  allowed_methods: ["GET", "POST", "PUT", "PATCH", "DELETE"]
  ignored_tools: []
`)
	t.Run("tiered", func(t *testing.T) {
		session, names, _ := serveSurface(t, catalog.Default(), policy, mcptools.ModeTiered, nil)
		if !slices.Equal(names, []string{"bitbucket_pr_read"}) {
			t.Fatalf("read-only tiered surface should list only bitbucket_pr_read, got %v", names)
		}
		for _, name := range []string{"bitbucket_pr_write", "bitbucket_pr_destructive"} {
			res, err := session.CallTool(t.Context(), &mcp.CallToolParams{
				Name:      name,
				Arguments: map[string]any{"operation": "mergeAPullRequest", "workspace": "ws", "repo_slug": "r", "pull_request_id": 1},
			})
			if err == nil && !res.IsError {
				t.Errorf("calling %s should fail in read-only mode", name)
			}
		}
	})
	t.Run("grouped", func(t *testing.T) {
		session, names, _ := serveSurface(t, catalog.Default(), policy, mcptools.ModeGrouped, nil)
		if !slices.Equal(names, []string{"bitbucket_pr"}) {
			t.Fatalf("got %v", names)
		}
		for _, op := range []string{"mergeAPullRequest", "createAPullRequest", "deleteACommentOnAPullRequest"} {
			res, err := session.CallTool(t.Context(), &mcp.CallToolParams{
				Name:      "bitbucket_pr",
				Arguments: map[string]any{"operation": op, "workspace": "ws", "repo_slug": "r", "pull_request_id": 1},
			})
			if err != nil {
				t.Fatal(err)
			}
			if !res.IsError || !strings.Contains(res.Content[0].(*mcp.TextContent).Text, "unknown operation") {
				t.Errorf("%s should be an unknown operation in read-only mode, got %+v", op, res.Content)
			}
		}
	})
}

func TestTools_PolicyFilters(t *testing.T) {
	tests := []struct {
		name   string
		policy string
		mode   mcptools.Mode
		want   func(t *testing.T, tools map[string]mcptools.Tool)
	}{
		{
			name:   "toolsets keep only the named groups",
			policy: "server: {mode: tiered, toolsets: [pr, repos]}",
			mode:   mcptools.ModeTiered,
			want: func(t *testing.T, tools map[string]mcptools.Tool) {
				for name := range tools {
					if !strings.HasPrefix(name, "bitbucket_pr_") && !strings.HasPrefix(name, "bitbucket_repos_") {
						t.Errorf("%s is outside the toolsets", name)
					}
				}
				if tools["bitbucket_repos_read"].Def == nil {
					t.Error("bitbucket_repos_read should be listed")
				}
			},
		},
		{
			name:   "exclude_tools hides one tier",
			policy: "server: {exclude_tools: [bitbucket_pr_destructive]}",
			mode:   mcptools.ModeTiered,
			want: func(t *testing.T, tools map[string]mcptools.Tool) {
				if tools["bitbucket_pr_destructive"].Def != nil || tools["bitbucket_pr_write"].Def == nil {
					t.Error("only bitbucket_pr_destructive should be hidden")
				}
			},
		},
		{
			name:   "ignored_tools hides one tier",
			policy: "server: {ignored_tools: [bitbucket_pr_destructive]}",
			mode:   mcptools.ModeTiered,
			want: func(t *testing.T, tools map[string]mcptools.Tool) {
				if tools["bitbucket_pr_destructive"].Def != nil || tools["bitbucket_pr_write"].Def == nil {
					t.Error("only bitbucket_pr_destructive should be hidden")
				}
			},
		},
		{
			name:   "ignored_tools tier name narrows a grouped tool",
			policy: "server: {ignored_tools: [bitbucket_pr_destructive]}",
			mode:   mcptools.ModeGrouped,
			want: func(t *testing.T, tools map[string]mcptools.Tool) {
				if ops := operationIDs(tools["bitbucket_pr"]); slices.Contains(ops, "mergeAPullRequest") {
					t.Errorf("merge should be hidden, got %v", ops)
				}
			},
		},
		{
			name:   "exclude_tools group name hides every tier",
			policy: "server: {exclude_tools: [bitbucket_pr]}",
			mode:   mcptools.ModeTiered,
			want: func(t *testing.T, tools map[string]mcptools.Tool) {
				for name := range tools {
					if strings.HasPrefix(name, "bitbucket_pr_") {
						t.Errorf("%s should be hidden", name)
					}
				}
			},
		},
		{
			name:   "ignored_tools group name hides every tier",
			policy: "server: {ignored_tools: [bitbucket_pipelines]}",
			mode:   mcptools.ModeTiered,
			want: func(t *testing.T, tools map[string]mcptools.Tool) {
				for name := range tools {
					if strings.HasPrefix(name, "bitbucket_pipelines_") {
						t.Errorf("%s should be hidden", name)
					}
				}
			},
		},
		{
			name:   "exclude_tools tier name narrows a grouped tool",
			policy: "server: {exclude_tools: [bitbucket_pr_destructive]}",
			mode:   mcptools.ModeGrouped,
			want: func(t *testing.T, tools map[string]mcptools.Tool) {
				ops := operationIDs(tools["bitbucket_pr"])
				if slices.Contains(ops, "mergeAPullRequest") || !slices.Contains(ops, "createAPullRequest") {
					t.Errorf("bitbucket_pr should keep writes but not merge, got %v", ops)
				}
			},
		},
		{
			name:   "allowed_methods still applies to the remaining tiers",
			policy: "server: {allowed_methods: [GET, DELETE]}",
			mode:   mcptools.ModeTiered,
			want: func(t *testing.T, tools map[string]mcptools.Tool) {
				if tools["bitbucket_pr_destructive"].Def == nil {
					t.Fatal("DELETE operations should be listed")
				}
				if ops := operationIDs(tools["bitbucket_pr_destructive"]); slices.Contains(ops, "mergeAPullRequest") {
					t.Errorf("merge is a POST and must stay hidden, got %v", ops)
				}
			},
		},
		{
			name:   "group description override applies to every tier",
			policy: "server: {mode: tiered}\ntool_overrides: {bitbucket_refs: {description: Custom refs}}",
			mode:   mcptools.ModeTiered,
			want: func(t *testing.T, tools map[string]mcptools.Tool) {
				for _, name := range []string{"bitbucket_refs_read", "bitbucket_refs_write"} {
					if !strings.HasPrefix(tools[name].Def.Description, "Custom refs\n\n") {
						t.Errorf("%s description %q should start with the override", name, tools[name].Def.Description)
					}
				}
			},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			list, err := mcptools.Tools(catalog.Default(), parsePolicy(t, tt.policy), tt.mode)
			if err != nil {
				t.Fatal(err)
			}
			tools := map[string]mcptools.Tool{}
			for _, tool := range list {
				tools[tool.Def.Name] = tool
			}
			tt.want(t, tools)
		})
	}
}

func TestTools_RejectsUnknownPolicyNames(t *testing.T) {
	for _, policy := range []string{
		"server: {toolsets: [pullrequests]}",
		"server: {exclude_tools: [bitbucket_pr_admin]}",
	} {
		if _, err := mcptools.Tools(catalog.Default(), parsePolicy(t, policy), mcptools.ModeTiered); err == nil {
			t.Errorf("%s: expected an error", policy)
		}
	}
}

func TestDefaultConfig_OverridesNameExistingOperations(t *testing.T) {
	groups := map[string]map[string]bool{}
	for _, g := range catalog.Default().Groups {
		ops := map[string]bool{}
		for _, op := range g.Operations {
			ops[op.ID] = true
		}
		groups[mcptools.ToolName(g.ID)] = ops
	}
	for tool, override := range config.DefaultConfig().ToolOverrides {
		ops, ok := groups[tool]
		if !ok {
			t.Errorf("tool_overrides.%s: no such tool", tool)
			continue
		}
		for id := range override.Operations {
			if !ops[id] {
				t.Errorf("tool_overrides.%s.operations.%s: no such operation", tool, id)
			}
		}
	}
}

// TestTiered_ToolsListTokenBudget checks the tiered surfaces that the PR
// review session in cmd/bb-mcp does not measure.
func TestTiered_ToolsListTokenBudget(t *testing.T) {
	tests := []struct {
		name   string
		policy string
		budget int
	}{
		{"read-only", "server: {mode: tiered, read_only: true}", 6000},
		{"read and write", "server: {mode: tiered, exclude_tools: [bitbucket_pr_destructive, bitbucket_pipelines_destructive, bitbucket_project-branch-restrictions_destructive]}", 13500},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, _, res := serveSurface(t, catalog.Default(), parsePolicy(t, tt.policy), mcptools.ModeTiered, nil)
			for _, tool := range res.Tools {
				if strings.HasSuffix(tool.Name, "_destructive") {
					t.Fatalf("%s should not be listed", tool.Name)
				}
			}
			payload, err := json.Marshal(res.Tools)
			if err != nil {
				t.Fatal(err)
			}
			if got := tokenbudget.EstimateTokens(payload); got > tt.budget {
				t.Errorf("tools/list is %d tokens (%d bytes), budget %d", got, len(payload), tt.budget)
			} else {
				t.Logf("tools/list is %d tokens (%d bytes), budget %d", got, len(payload), tt.budget)
			}
		})
	}
}
