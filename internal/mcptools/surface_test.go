package mcptools_test

import (
	"bytes"
	"context"
	"encoding/json"
	"flag"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"testing"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/FabianSchurig/bitbucket-cli/internal/catalog"
	"github.com/FabianSchurig/bitbucket-cli/internal/client"
	"github.com/FabianSchurig/bitbucket-cli/internal/config"
	"github.com/FabianSchurig/bitbucket-cli/internal/mcptools"
)

var update = flag.Bool("update", false, "rewrite golden files")

const toolsListGolden = "testdata/tools_list.golden.json"

func parsePolicy(t *testing.T, yaml string) *config.Config {
	t.Helper()
	cfg, err := config.Parse([]byte(yaml))
	if err != nil {
		t.Fatal(err)
	}
	return cfg
}

func allowAll(t *testing.T) *config.Config {
	return parsePolicy(t, `
server:
  allowed_methods: ["GET", "POST", "PUT", "PATCH", "DELETE"]
  ignored_tools: []
`)
}

// registerAndList registers the grouped surface for policy and returns the
// names Register reported and the tools/list response.
func registerAndList(t *testing.T, cat *catalog.Catalog, policy *config.Config) ([]string, *mcp.ListToolsResult) {
	t.Helper()
	_, names, res := serveSurface(t, cat, policy, mcptools.ModeGrouped, nil)
	return names, res
}

// serveSurface registers the surface on a server, connects a client and
// returns the client session, the registered names and tools/list.
func serveSurface(t *testing.T, cat *catalog.Catalog, policy *config.Config, mode mcptools.Mode, c *client.BBClient) (*mcp.ClientSession, []string, *mcp.ListToolsResult) {
	t.Helper()
	server := mcp.NewServer(&mcp.Implementation{Name: "test", Version: testVersion}, nil)
	names, err := mcptools.Register(server, cat, policy, mode, c, mcptools.ResultOptions{}, nil)
	if err != nil {
		t.Fatalf("Register: %v", err)
	}
	ctx, clientSession, serverSession := connectServer(t, server)
	t.Cleanup(func() { _ = clientSession.Close(); _ = serverSession.Close() })
	res, err := clientSession.ListTools(ctx, nil)
	if err != nil {
		t.Fatalf(listingToolsErrFmt, err)
	}
	return clientSession, names, res
}

func connectServer(t *testing.T, server *mcp.Server) (context.Context, *mcp.ClientSession, *mcp.ServerSession) {
	t.Helper()
	ctx := context.Background()
	ct, st := mcp.NewInMemoryTransports()
	serverSession, err := server.Connect(ctx, st, nil)
	if err != nil {
		t.Fatalf(serverConnectErrFmt, err)
	}
	client := mcp.NewClient(&mcp.Implementation{Name: testClientName, Version: testVersion}, nil)
	clientSession, err := client.Connect(ctx, ct, nil)
	if err != nil {
		t.Fatalf(clientConnectErrFmt, err)
	}
	return ctx, clientSession, serverSession
}

func toolsByName(res *mcp.ListToolsResult) map[string]*mcp.Tool {
	tools := map[string]*mcp.Tool{}
	for _, tool := range res.Tools {
		tools[tool.Name] = tool
	}
	return tools
}

// TestRegister_GoldenDefaultConfig pins tools/list for the embedded default
// configuration. Regenerate with: go test ./internal/mcptools -run Golden -update
func TestRegister_GoldenDefaultConfig(t *testing.T) {
	_, res := registerAndList(t, catalog.Default(), config.DefaultConfig())
	got, err := json.MarshalIndent(res, "", "  ")
	if err != nil {
		t.Fatal(err)
	}
	got = append(got, '\n')

	if *update {
		if err := os.MkdirAll(filepath.Dir(toolsListGolden), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(toolsListGolden, got, 0o644); err != nil {
			t.Fatal(err)
		}
	}
	want, err := os.ReadFile(toolsListGolden)
	if err != nil {
		t.Fatalf("reading golden file (run with -update to create it): %v", err)
	}
	if !bytes.Equal(got, want) {
		t.Errorf("tools/list differs from %s; rerun with -update and review the diff", toolsListGolden)
	}
}

func TestRegister_AllowAllListsEveryGroup(t *testing.T) {
	names, res := registerAndList(t, catalog.Default(), allowAll(t))

	if len(res.Tools) != len(catalog.Default().Groups) {
		t.Fatalf("expected %d tools, got %d", len(catalog.Default().Groups), len(res.Tools))
	}
	listed := toolsByName(res)
	for _, name := range names {
		if listed[name] == nil {
			t.Errorf("Register reported %q, but it is not listed", name)
		}
	}
	if len(names) != len(res.Tools) {
		t.Errorf("Register reported %d tools, %d listed", len(names), len(res.Tools))
	}
	if !sort.StringsAreSorted(names) {
		t.Errorf("tools are not registered in name order: %v", names)
	}
}

func TestRegister_Policy(t *testing.T) {
	tests := []struct {
		name   string
		policy string
		check  func(t *testing.T, tools map[string]*mcp.Tool)
	}{
		{
			name:   "disallowed method removes operations",
			policy: `server: {allowed_methods: ["GET", "POST", "PUT", "PATCH"]}`,
			check: func(t *testing.T, tools map[string]*mcp.Tool) {
				for name, tool := range tools {
					if strings.Contains(tool.Description, "[DELETE]") {
						t.Errorf("tool %q still lists DELETE operations", name)
					}
				}
			},
		},
		{
			name:   "ignored tool is not listed",
			policy: `server: {ignored_tools: [bitbucket_pr]}`,
			check: func(t *testing.T, tools map[string]*mcp.Tool) {
				if tools["bitbucket_pr"] != nil {
					t.Error("bitbucket_pr should be ignored")
				}
				if tools["bitbucket_repos"] == nil {
					t.Error("bitbucket_repos should still be listed")
				}
			},
		},
		{
			name:   "tool without allowed operations is dropped",
			policy: `server: {allowed_methods: ["DELETE"], ignored_tools: []}`,
			check: func(t *testing.T, tools map[string]*mcp.Tool) {
				if tools["bitbucket_search"] != nil {
					t.Error("bitbucket_search has no DELETE operation and should be dropped")
				}
			},
		},
		{
			name: "operation override replaces the summary in the operation enum",
			policy: `
tool_overrides:
  bitbucket_search:
    operations:
      searchWorkspace:
        description: "  Curated search guidance.\n"
`,
			check: func(t *testing.T, tools map[string]*mcp.Tool) {
				props := schemaProperties(t, tools["bitbucket_search"])
				desc, _ := props["operation"].(map[string]any)["description"].(string)
				if !strings.Contains(desc, "- searchWorkspace: Curated search guidance. [GET /workspaces/{workspace}/search/code]") {
					t.Errorf("operation enum description lacks the override:\n%s", desc)
				}
				if !strings.Contains(desc, "- searchTeam: ") || strings.Count(desc, "Curated") != 1 {
					t.Errorf("only searchWorkspace should be overridden:\n%s", desc)
				}
			},
		},
		{
			name:   "description override replaces the tool description",
			policy: "tool_overrides:\n  bitbucket_pr:\n    description: Custom PR description\n",
			check: func(t *testing.T, tools map[string]*mcp.Tool) {
				if got := tools["bitbucket_pr"].Description; got != "Custom PR description" {
					t.Errorf("expected overridden description, got %q", got)
				}
			},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, res := registerAndList(t, catalog.Default(), parsePolicy(t, tt.policy))
			tt.check(t, toolsByName(res))
		})
	}
}

func TestRegister_SingleOverrideFileKeepsDefaultSafety(t *testing.T) {
	cfgPath := filepath.Join(t.TempDir(), "mcp_config.yaml")
	if err := os.WriteFile(cfgPath, []byte(`
tool_overrides:
  bitbucket_search:
    description: "Custom search description"
`), 0o644); err != nil {
		t.Fatal(err)
	}
	cfg, err := config.Load(cfgPath, config.Overrides{})
	if err != nil {
		t.Fatal(err)
	}

	_, res := registerAndList(t, catalog.Default(), cfg)
	tools := toolsByName(res)
	for _, hidden := range []string{"bitbucket_addon", "bitbucket_properties"} {
		if tools[hidden] != nil {
			t.Errorf("%s should stay hidden by the default config", hidden)
		}
	}
	for name, tool := range tools {
		if strings.Contains(tool.Description, "[DELETE]") {
			t.Errorf("tool %q exposes DELETE operations", name)
		}
	}
	if search := tools["bitbucket_search"]; search == nil || search.Description != "Custom search description" {
		t.Error("bitbucket_search should be listed with the user description")
	}
}

func TestTools_SortedByNameRegardlessOfCatalogOrder(t *testing.T) {
	cat := &catalog.Catalog{Groups: []catalog.Group{
		{ID: "zeta", Summary: "Z", Operations: []catalog.Operation{{ID: "getZ", Method: "GET", Path: "/z", Tier: catalog.TierRead}}},
		{ID: "alpha", Summary: "A", Operations: []catalog.Operation{{ID: "getA", Method: "GET", Path: "/a", Tier: catalog.TierRead}}},
	}}
	tools, err := mcptools.Tools(cat, allowAll(t), mcptools.ModeGrouped)
	if err != nil {
		t.Fatal(err)
	}
	if len(tools) != 2 || tools[0].Def.Name != "bitbucket_alpha" || tools[1].Def.Name != "bitbucket_zeta" {
		t.Fatalf("expected bitbucket_alpha, bitbucket_zeta; got %+v", tools)
	}
	if tools[0].Def.Description != "A\n\nAvailable operations:\n- getA: getA [GET]\n" {
		t.Errorf("unexpected description %q", tools[0].Def.Description)
	}
}

func TestTools_RejectsUnknownMode(t *testing.T) {
	if _, err := mcptools.Tools(catalog.Default(), config.DefaultConfig(), "flat"); err == nil {
		t.Fatal("expected an error for an unknown mode")
	}
}

func TestTools_AdvertiseDeclaredTypes(t *testing.T) {
	jsonSchemaTypes := map[string]bool{"string": true, "integer": true, "boolean": true}
	tools, err := mcptools.Tools(catalog.Default(), allowAll(t), mcptools.ModeGrouped)
	if err != nil {
		t.Fatal(err)
	}
	for _, tool := range tools {
		t.Run(tool.Def.Name, func(t *testing.T) {
			props := schemaProperties(t, tool.Def)
			declared := map[string]map[string]bool{}
			declare := func(opID, key, typ string) {
				if !jsonSchemaTypes[typ] {
					t.Errorf("%s: %s declares type %q, want one of string/integer/boolean", opID, key, typ)
				}
				if declared[key] == nil {
					declared[key] = map[string]bool{}
				}
				declared[key][typ] = true
			}
			for _, op := range tool.Operations {
				for _, p := range op.Params {
					declare(op.OperationID, p.Name, p.Type)
				}
				for _, bf := range op.BodyFields {
					declare(op.OperationID, "body_"+strings.ReplaceAll(bf.Path, ".", "_"), bf.Type)
				}
			}
			for key, types := range declared {
				want := "string"
				if len(types) == 1 {
					for typ := range types {
						want = typ
					}
				}
				if got := advertisedType(props, key); got != want {
					t.Errorf("%s: declared %v, want advertised type %q, got %q", key, types, want, got)
				}
			}
		})
	}
}
