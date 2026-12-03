package mcptools_test

import (
	"encoding/json"
	"os"
	"os/exec"
	"slices"
	"strings"
	"testing"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/FabianSchurig/bitbucket-cli/internal/catalog"
	"github.com/FabianSchurig/bitbucket-cli/internal/client"
	"github.com/FabianSchurig/bitbucket-cli/internal/config"
	"github.com/FabianSchurig/bitbucket-cli/internal/mcptools"
	"github.com/FabianSchurig/bitbucket-cli/internal/tokenbudget"
	"github.com/FabianSchurig/bitbucket-cli/internal/workflow"
)

const (
	workflowFixtures = "../workflow/testdata/triage-pr-comments"
	workflowGolden   = "../workflow/testdata/triage_pr_comments.golden"
)

// workflowServer serves the default surface plus the embedded workflows for
// policy, with Bitbucket answered from the workflow fixtures and the target
// inferred from a git checkout of acme/sample-repo on feature/login-fix.
func workflowServer(t *testing.T, policy *config.Config, mode mcptools.Mode) (*mcp.ClientSession, []string) {
	t.Helper()
	t.Setenv("BITBUCKET_WORKSPACE", "")
	t.Setenv("BITBUCKET_REPO_SLUG", "")
	dir := t.TempDir()
	for _, args := range [][]string{
		{"init", "-q"},
		{"remote", "add", "origin", "git@bitbucket.org:acme/sample-repo.git"},
		{"symbolic-ref", "HEAD", "refs/heads/feature/login-fix"},
	} {
		cmd := exec.Command("git", args...)
		cmd.Dir = dir
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, out)
		}
	}
	fixtures, err := tokenbudget.LoadFixtures(workflowFixtures)
	if err != nil {
		t.Fatal(err)
	}
	c, err := client.NewClientWithConfig("fixture-user", "fixture-token", "https://api.bitbucket.org/2.0", "", "")
	if err != nil {
		t.Fatal(err)
	}
	c.SetTransport(tokenbudget.NewReplayTransport(fixtures))
	engine, err := workflow.New(workflow.Embedded(), workflow.Deps{Catalog: catalog.Default(), Policy: policy, Client: c, Dir: dir})
	if err != nil {
		t.Fatal(err)
	}

	server := mcp.NewServer(&mcp.Implementation{Name: "test", Version: testVersion}, nil)
	names, err := mcptools.Register(server, catalog.Default(), policy, mode, c, mcptools.ResultOptions{}, engine)
	if err != nil {
		t.Fatalf("Register: %v", err)
	}
	_, clientSession, serverSession := connectServer(t, server)
	t.Cleanup(func() { _ = clientSession.Close(); _ = serverSession.Close() })
	return clientSession, names
}

func TestWorkflowTool_CallWithoutArgumentsInfersTarget(t *testing.T) {
	session, names := workflowServer(t, config.DefaultConfig(), mcptools.ModeGrouped)
	if !slices.Contains(names, "triage_pr_comments") {
		t.Fatalf("registered %v, want triage_pr_comments", names)
	}

	res, err := session.CallTool(t.Context(), &mcp.CallToolParams{Name: "triage_pr_comments", Arguments: map[string]any{}})
	if err != nil {
		t.Fatal(err)
	}
	text := res.Content[0].(*mcp.TextContent).Text
	if res.IsError {
		t.Fatalf("tool error: %s", text)
	}
	want, err := os.ReadFile(workflowGolden)
	if err != nil {
		t.Fatal(err)
	}
	if text != string(want) {
		t.Errorf("result differs from %s:\n%s", workflowGolden, text)
	}
	if tokens := tokenbudget.EstimateTokens([]byte(text)); tokens > 3000 {
		t.Errorf("result costs %d tokens, budget 3000", tokens)
	}
}

func TestWorkflowTool_Definition(t *testing.T) {
	session, _ := workflowServer(t, config.DefaultConfig(), mcptools.ModeGrouped)
	res, err := session.ListTools(t.Context(), nil)
	if err != nil {
		t.Fatal(err)
	}
	var tool *mcp.Tool
	for _, tl := range res.Tools {
		if tl.Name == "triage_pr_comments" {
			tool = tl
		}
	}
	if tool == nil {
		t.Fatal("triage_pr_comments is not listed")
	}
	if a := tool.Annotations; a == nil || !a.ReadOnlyHint || !a.IdempotentHint {
		t.Errorf("annotations = %+v, want read-only and idempotent", a)
	}
	schema, err := json.Marshal(tool.InputSchema)
	if err != nil {
		t.Fatal(err)
	}
	var s struct {
		Properties map[string]any `json:"properties"`
		Required   []string       `json:"required"`
	}
	if err := json.Unmarshal(schema, &s); err != nil {
		t.Fatal(err)
	}
	var props []string
	for p := range s.Properties {
		props = append(props, p)
	}
	slices.Sort(props)
	if got := strings.Join(props, ","); got != "branch,cursor,pull_request_id,repo_slug,workspace" || len(s.Required) != 0 {
		t.Errorf("properties = %s, required = %v", got, s.Required)
	}
	if !strings.Contains(tool.Description, "Several open pull requests for the branch are an error") {
		t.Errorf("description = %q", tool.Description)
	}
}

func TestWorkflowTool_Policy(t *testing.T) {
	tests := []struct {
		name   string
		yaml   string
		mode   mcptools.Mode
		listed bool
	}{
		{"default", "", mcptools.ModeGrouped, true},
		{"tiered, read-only", "server: {mode: tiered, read_only: true}", mcptools.ModeTiered, true},
		{"catalog", "server: {mode: catalog}", mcptools.ModeCatalog, true},
		{"catalog, reads excluded", "server: {mode: catalog, exclude_tools: [bitbucket_execute_read]}", mcptools.ModeCatalog, false},
		{"excluded by name", "server: {exclude_tools: [triage_pr_comments]}", mcptools.ModeGrouped, false},
		{"ignored by name", "server: {ignored_tools: [triage_pr_comments]}", mcptools.ModeGrouped, false},
		{"its group excluded", "server: {exclude_tools: [bitbucket_pr]}", mcptools.ModeGrouped, false},
		{"its tier excluded", "server: {mode: tiered, exclude_tools: [bitbucket_pr_read]}", mcptools.ModeTiered, false},
		{"other toolsets", "server: {toolsets: [repos]}", mcptools.ModeGrouped, false},
		{"GET not allowed", `server: {allowed_methods: ["POST"]}`, mcptools.ModeGrouped, false},
		{"GET not allowed and excluded", `server: {allowed_methods: ["POST"], exclude_tools: [triage_pr_comments]}`, mcptools.ModeGrouped, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, names := workflowServer(t, parsePolicy(t, tt.yaml), tt.mode)
			if got := slices.Contains(names, "triage_pr_comments"); got != tt.listed {
				t.Errorf("listed = %v, want %v (tools %v)", got, tt.listed, names)
			}
		})
	}
}

func TestWorkflowTool_ErrorsAreToolErrors(t *testing.T) {
	session, _ := workflowServer(t, config.DefaultConfig(), mcptools.ModeGrouped)
	for args, want := range map[string]string{
		`{"pull_request_id": "x"}`: "invalid pull_request_id",
		`{"cursor": "bogus"}`:      "invalid cursor",
	} {
		var m map[string]any
		if err := json.Unmarshal([]byte(args), &m); err != nil {
			t.Fatal(err)
		}
		res, err := session.CallTool(t.Context(), &mcp.CallToolParams{Name: "triage_pr_comments", Arguments: m})
		if err != nil {
			t.Fatal(err)
		}
		if text := res.Content[0].(*mcp.TextContent).Text; !res.IsError || !strings.Contains(text, want) {
			t.Errorf("%s: IsError = %v, text %q; want an error containing %q", args, res.IsError, text, want)
		}
	}
}
