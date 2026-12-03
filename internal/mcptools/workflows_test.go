package mcptools_test

import (
	"encoding/json"
	"os"
	"os/exec"
	"regexp"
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
	reviewFixtures   = "../workflow/testdata/pr-review-context"
	reviewGolden     = "../workflow/testdata/pr_review_context.golden"
	reviewDiffFile   = "internal/occaecat/culpa_minim.go"
)

// workflowServer serves the default surface plus the embedded workflows for
// policy, with Bitbucket answered from the workflow fixtures and the target
// inferred from a git checkout of acme/sample-repo on feature/login-fix.
func workflowServer(t *testing.T, policy *config.Config, mode mcptools.Mode) (*mcp.ClientSession, []string) {
	t.Helper()
	return workflowServerWith(t, workflow.Embedded(), workflowFixtures, policy, mode)
}

func workflowServerWith(t *testing.T, defs workflow.Defs, fixtureDir string, policy *config.Config, mode mcptools.Mode) (*mcp.ClientSession, []string) {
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
	fixtures, err := tokenbudget.LoadFixtures(fixtureDir)
	if err != nil {
		t.Fatal(err)
	}
	c, err := client.NewClientWithConfig("fixture-user", "fixture-token", "https://api.bitbucket.org/2.0", "", "")
	if err != nil {
		t.Fatal(err)
	}
	c.SetTransport(tokenbudget.NewReplayTransport(fixtures))
	engine, err := workflow.New(defs, workflow.Deps{Catalog: catalog.Default(), Policy: policy, Client: c, Dir: dir})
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

var cursorParamPattern = regexp.MustCompile(`pass cursor=(\S+)`)

func TestWorkflowTool_PRReviewContextAndDiffChunk(t *testing.T) {
	defs := workflow.Embedded()
	chunkDef := defs["get_pr_diff_chunk"]
	chunkDef.Budget.Tokens = 900
	defs["get_pr_diff_chunk"] = chunkDef

	session, names := workflowServerWith(t, defs, reviewFixtures, config.DefaultConfig(), mcptools.ModeGrouped)
	for _, want := range []string{"pr_review_context", "get_pr_diff_chunk"} {
		if !slices.Contains(names, want) {
			t.Fatalf("registered %v, want %s", names, want)
		}
	}

	// 1. pr_review_context matches the golden output and stays within budget.
	res, err := session.CallTool(t.Context(), &mcp.CallToolParams{
		Name:      "pr_review_context",
		Arguments: map[string]any{"workspace": "acme", "repo_slug": "sample-repo", "pull_request_id": 2},
	})
	if err != nil {
		t.Fatal(err)
	}
	text := res.Content[0].(*mcp.TextContent).Text
	if res.IsError {
		t.Fatalf("pr_review_context error: %s", text)
	}
	wantGolden, err := os.ReadFile(reviewGolden)
	if err != nil {
		t.Fatal(err)
	}
	if text != string(wantGolden) {
		t.Errorf("pr_review_context differs from %s:\n%s", reviewGolden, text)
	}
	if tokens := tokenbudget.EstimateTokens([]byte(text)); tokens > 4000 {
		t.Errorf("pr_review_context costs %d tokens, budget 4000", tokens)
	}

	// 2. get_pr_diff_chunk accepts file, hunk and cursor over MCP.
	page1, err := session.CallTool(t.Context(), &mcp.CallToolParams{
		Name: "get_pr_diff_chunk",
		Arguments: map[string]any{
			"pull_request_id": 2,
			"file":            reviewDiffFile,
			"hunk":            2,
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	p1Text := page1.Content[0].(*mcp.TextContent).Text
	if page1.IsError {
		t.Fatalf("get_pr_diff_chunk page 1 error: %s", p1Text)
	}
	if !strings.Contains(p1Text, "path: "+reviewDiffFile) || !strings.Contains(p1Text, "hunk: 2") {
		t.Errorf("page 1 missing file/hunk 2:\n%s", p1Text)
	}
	if strings.Contains(p1Text, "hunk: 1") {
		t.Errorf("page 1 should start at hunk 2:\n%s", p1Text)
	}
	m := cursorParamPattern.FindStringSubmatch(p1Text)
	if m == nil {
		t.Fatalf("expected a cursor on page 1:\n%s", p1Text)
	}

	page2, err := session.CallTool(t.Context(), &mcp.CallToolParams{
		Name: "get_pr_diff_chunk",
		Arguments: map[string]any{
			"pull_request_id": 2,
			"file":            reviewDiffFile,
			"hunk":            2,
			"cursor":          m[1],
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	p2Text := page2.Content[0].(*mcp.TextContent).Text
	if page2.IsError {
		t.Fatalf("get_pr_diff_chunk page 2 error: %s", p2Text)
	}
	if !strings.Contains(p2Text, "part: 2/2") && !strings.Contains(p2Text, "hunk: 3") {
		t.Errorf("page 2 should continue hunk 2/3:\n%s", p2Text)
	}
}

func TestWorkflowTool_Definition(t *testing.T) {
	session, _ := workflowServer(t, config.DefaultConfig(), mcptools.ModeGrouped)
	res, err := session.ListTools(t.Context(), nil)
	if err != nil {
		t.Fatal(err)
	}
	listed := toolsByName(res)

	wantProps := map[string]string{
		"triage_pr_comments": "branch,cursor,pull_request_id,repo_slug,workspace",
		"pr_review_context":  "branch,cursor,pull_request_id,repo_slug,workspace",
		"get_pr_diff_chunk":  "branch,cursor,file,hunk,pull_request_id,repo_slug,workspace",
	}
	for name, expectedProps := range wantProps {
		tool := listed[name]
		if tool == nil {
			t.Fatalf("%s is not listed", name)
		}
		if a := tool.Annotations; a == nil || !a.ReadOnlyHint || !a.IdempotentHint {
			t.Errorf("%s: annotations = %+v, want read-only and idempotent", name, a)
		}
		schema, err := json.Marshal(tool.InputSchema)
		if err != nil {
			t.Fatal(err)
		}
		var s struct {
			Properties map[string]map[string]any `json:"properties"`
			Required   []string                  `json:"required"`
		}
		if err := json.Unmarshal(schema, &s); err != nil {
			t.Fatal(err)
		}
		var props []string
		for p := range s.Properties {
			props = append(props, p)
		}
		slices.Sort(props)
		if got := strings.Join(props, ","); got != expectedProps || len(s.Required) != 0 {
			t.Errorf("%s: properties = %s, required = %v", name, got, s.Required)
		}
		if !strings.Contains(tool.Description, "Several open pull requests for the branch are an error") {
			t.Errorf("%s: description = %q", name, tool.Description)
		}
		if name == "get_pr_diff_chunk" {
			if s.Properties["file"]["type"] != "string" || s.Properties["file"]["description"] == "" {
				t.Errorf("file schema = %+v, want typed string with description", s.Properties["file"])
			}
			if s.Properties["hunk"]["type"] != "integer" || s.Properties["hunk"]["description"] == "" {
				t.Errorf("hunk schema = %+v, want typed integer with description", s.Properties["hunk"])
			}
		}
	}
}

func TestWorkflowTool_Policy(t *testing.T) {
	all := []string{"get_pr_diff_chunk", "pr_review_context", "triage_pr_comments"}
	tests := []struct {
		name string
		yaml string
		mode mcptools.Mode
		want []string
	}{
		{"default", "", mcptools.ModeGrouped, all},
		{"tiered, read-only", "server: {mode: tiered, read_only: true}", mcptools.ModeTiered, all},
		{"catalog", "server: {mode: catalog}", mcptools.ModeCatalog, all},
		{"catalog, reads excluded", "server: {mode: catalog, exclude_tools: [bitbucket_execute_read]}", mcptools.ModeCatalog, nil},
		{"triage excluded by name", "server: {exclude_tools: [triage_pr_comments]}", mcptools.ModeGrouped, []string{"get_pr_diff_chunk", "pr_review_context"}},
		{"diff chunk excluded by name", "server: {exclude_tools: [get_pr_diff_chunk]}", mcptools.ModeGrouped, []string{"pr_review_context", "triage_pr_comments"}},
		{"ignored by name", "server: {ignored_tools: [triage_pr_comments]}", mcptools.ModeGrouped, []string{"get_pr_diff_chunk", "pr_review_context"}},
		{"commits excluded", "server: {exclude_tools: [bitbucket_commits]}", mcptools.ModeGrouped, []string{"triage_pr_comments"}},
		{"pr toolset only", "server: {toolsets: [pr]}", mcptools.ModeGrouped, []string{"triage_pr_comments"}},
		{"pr and commits toolsets", "server: {toolsets: [pr, commits]}", mcptools.ModeGrouped, all},
		{"pr group excluded", "server: {exclude_tools: [bitbucket_pr]}", mcptools.ModeGrouped, nil},
		{"pr read tier excluded", "server: {mode: tiered, exclude_tools: [bitbucket_pr_read]}", mcptools.ModeTiered, nil},
		{"other toolsets", "server: {toolsets: [repos]}", mcptools.ModeGrouped, nil},
		{"GET not allowed", `server: {allowed_methods: ["POST"]}`, mcptools.ModeGrouped, nil},
		{"GET not allowed and excluded", `server: {allowed_methods: ["POST"], exclude_tools: [triage_pr_comments]}`, mcptools.ModeGrouped, nil},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, names := workflowServer(t, parsePolicy(t, tt.yaml), tt.mode)
			var got []string
			for _, wf := range all {
				if slices.Contains(names, wf) {
					got = append(got, wf)
				}
			}
			if !slices.Equal(got, tt.want) {
				t.Errorf("workflow tools = %v, want %v (all tools %v)", got, tt.want, names)
			}
		})
	}
}

func TestWorkflowTool_ErrorsAreToolErrors(t *testing.T) {
	session, _ := workflowServerWith(t, workflow.Embedded(), reviewFixtures, config.DefaultConfig(), mcptools.ModeGrouped)
	tests := []struct {
		tool string
		args string
		want string
	}{
		{"triage_pr_comments", `{"pull_request_id": "x"}`, "invalid pull_request_id"},
		{"triage_pr_comments", `{"pull_request_id": 2, "cursor": "bogus"}`, "invalid cursor"},
		{"triage_pr_comments", `{"file": "a.go"}`, `unknown argument "file"`},
		{"get_pr_diff_chunk", `{"hunk": "abc"}`, "invalid hunk"},
		{"get_pr_diff_chunk", `{"hunk": true}`, "invalid hunk"},
		{"get_pr_diff_chunk", `{"file": 123}`, "invalid file"},
		{"get_pr_diff_chunk", `{"files": "a.go"}`, `unknown argument "files"`},
		{"get_pr_diff_chunk", `{"pull_request_id": 2, "hunk": 2}`, "hunk needs file"},
	}
	for _, tt := range tests {
		var m map[string]any
		if err := json.Unmarshal([]byte(tt.args), &m); err != nil {
			t.Fatal(err)
		}
		res, err := session.CallTool(t.Context(), &mcp.CallToolParams{Name: tt.tool, Arguments: m})
		if err != nil {
			t.Fatal(err)
		}
		if text := res.Content[0].(*mcp.TextContent).Text; !res.IsError || !strings.Contains(text, tt.want) {
			t.Errorf("%s %s: IsError = %v, text %q; want an error containing %q", tt.tool, tt.args, res.IsError, text, tt.want)
		}
	}
}
