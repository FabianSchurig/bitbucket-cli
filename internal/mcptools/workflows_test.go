package mcptools_test

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"maps"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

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
	fixtures, err := tokenbudget.LoadFixtures(fixtureDir)
	if err != nil {
		t.Fatal(err)
	}
	c, err := client.NewClientWithConfig("fixture-user", "fixture-token", "https://api.bitbucket.org/2.0", "", "")
	if err != nil {
		t.Fatal(err)
	}
	c.SetTransport(tokenbudget.NewReplayTransport(fixtures))
	return serveWorkflows(t, defs, c, gitCheckout(t, "feature/login-fix"), policy, mode)
}

// gitCheckout returns a git checkout of acme/sample-repo on branch.
func gitCheckout(t *testing.T, branch string) string {
	t.Helper()
	t.Setenv("BITBUCKET_WORKSPACE", "")
	t.Setenv("BITBUCKET_REPO_SLUG", "")
	dir := t.TempDir()
	for _, args := range [][]string{
		{"init", "-q"},
		{"remote", "add", "origin", "git@bitbucket.org:acme/sample-repo.git"},
		{"symbolic-ref", "HEAD", "refs/heads/" + branch},
	} {
		cmd := exec.Command("git", args...)
		cmd.Dir = dir
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, out)
		}
	}
	return dir
}

// serveWorkflows registers the default surface plus defs for policy and
// connects a client session to it.
func serveWorkflows(t *testing.T, defs workflow.Defs, c *client.BBClient, dir string, policy *config.Config, mode mcptools.Mode) (*mcp.ClientSession, []string) {
	t.Helper()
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

func TestWorkflowTool_ApplyPRFeedback(t *testing.T) {
	session, names := workflowServerWith(t, workflow.Embedded(), reviewFixtures, config.DefaultConfig(), mcptools.ModeGrouped)
	if !slices.Contains(names, "apply_pr_feedback") {
		t.Fatalf("registered %v, want apply_pr_feedback", names)
	}
	res, err := session.CallTool(t.Context(), &mcp.CallToolParams{
		Name:      "apply_pr_feedback",
		Arguments: map[string]any{"workspace": "acme", "repo_slug": "sample-repo", "pull_request_id": 2},
	})
	if err != nil {
		t.Fatal(err)
	}
	text := res.Content[0].(*mcp.TextContent).Text
	if res.IsError {
		t.Fatalf("apply_pr_feedback error: %s", text)
	}
	for _, want := range []string{
		"# apply_pr_feedback: acme/sample-repo pull request #2",
		"## docs/occaecat_sint.md\n",
		"## (general)\n",
		"# note: handle: acme/sample-repo#2@3ff1574135c6",
	} {
		if !strings.Contains(text, want) {
			t.Errorf("apply_pr_feedback output missing %q:\n%s", want, text)
		}
	}
	if tokens := tokenbudget.EstimateTokens([]byte(text)); tokens > 3000 {
		t.Errorf("apply_pr_feedback costs %d tokens, budget 3000", tokens)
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
		"apply_pr_feedback":  "branch,cursor,pull_request_id,repo_slug,workspace",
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
	all := []string{"apply_pr_feedback", "get_pr_diff_chunk", "pr_review_context", "triage_pr_comments"}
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
		{"triage excluded by name", "server: {exclude_tools: [triage_pr_comments]}", mcptools.ModeGrouped, []string{"apply_pr_feedback", "get_pr_diff_chunk", "pr_review_context"}},
		{"apply feedback excluded by name", "server: {exclude_tools: [apply_pr_feedback]}", mcptools.ModeGrouped, []string{"get_pr_diff_chunk", "pr_review_context", "triage_pr_comments"}},
		{"diff chunk excluded by name", "server: {exclude_tools: [get_pr_diff_chunk]}", mcptools.ModeGrouped, []string{"apply_pr_feedback", "pr_review_context", "triage_pr_comments"}},
		{"ignored by name", "server: {ignored_tools: [triage_pr_comments]}", mcptools.ModeGrouped, []string{"apply_pr_feedback", "get_pr_diff_chunk", "pr_review_context"}},
		{"commits excluded", "server: {exclude_tools: [bitbucket_commits]}", mcptools.ModeGrouped, []string{"apply_pr_feedback", "triage_pr_comments"}},
		{"pr toolset only", "server: {toolsets: [pr]}", mcptools.ModeGrouped, []string{"apply_pr_feedback", "triage_pr_comments"}},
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

const (
	diagnoseFixtures = "../workflow/testdata/diagnose-pipeline-failure"
	pipeline43       = "{00000000-0000-4000-8000-000000000043}"
)

// pipelinesAPI serves the diagnose-pipeline-failure fixtures for
// acme/sample-repo, with the "Build and test" step log redirected to a
// storage server that honours Range, and records the API paths requested.
func pipelinesAPI(t *testing.T) (*client.BBClient, func() []string) {
	t.Helper()
	log, err := os.ReadFile(filepath.Join(diagnoseFixtures, "npm.log"))
	if err != nil {
		t.Fatal(err)
	}
	storage := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.ServeContent(w, r, "", time.Time{}, bytes.NewReader(log))
	}))
	t.Cleanup(storage.Close)

	steps := "/" + pipeline43 + "/steps"
	reports := steps + "/{00000000-0000-4000-8000-000000000103}/test_reports"
	files := map[string]string{
		"":                      "pipelines.json",
		"/" + pipeline43:        "pipeline-43.json",
		steps:                   "steps.json",
		reports:                 "test-reports.json",
		reports + "/test_cases": "test-cases.json",
		reports + "/test_cases/{00000000-0000-4000-8000-000000000201}/test_case_reasons": "test-case-reasons-201.json",
		reports + "/test_cases/{00000000-0000-4000-8000-000000000203}/test_case_reasons": "test-case-reasons-203.json",
	}
	var mu sync.Mutex
	var paths []string
	api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		paths = append(paths, r.URL.Path)
		mu.Unlock()
		path, _ := strings.CutPrefix(r.URL.Path, "/2.0/repositories/acme/sample-repo/pipelines")
		if strings.HasPrefix(path, steps+"/") && strings.HasSuffix(path, "/log") {
			http.Redirect(w, r, storage.URL+"/logs/step.txt", http.StatusTemporaryRedirect)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		file, ok := files[path]
		if !ok || path == r.URL.Path {
			w.WriteHeader(http.StatusNotFound)
			_, _ = w.Write([]byte(`{"type":"error","error":{"message":"Not found"}}`))
			return
		}
		data, err := os.ReadFile(filepath.Join(diagnoseFixtures, file))
		if err != nil {
			t.Error(err)
		}
		_, _ = w.Write(data)
	}))
	t.Cleanup(api.Close)

	c, err := client.NewClientWithConfig("fixture-user", "fixture-token", api.URL+"/2.0", "", "")
	if err != nil {
		t.Fatal(err)
	}
	return c, func() []string {
		mu.Lock()
		defer mu.Unlock()
		return slices.Clone(paths)
	}
}

func TestWorkflowTool_DiagnosePipelineFailure(t *testing.T) {
	c, requested := pipelinesAPI(t)
	session, names := serveWorkflows(t, workflow.Embedded(), c, gitCheckout(t, "main"), config.DefaultConfig(), mcptools.ModeGrouped)
	if !slices.Contains(names, "diagnose_pipeline_failure") {
		t.Fatalf("registered %v, want diagnose_pipeline_failure", names)
	}

	list, err := session.ListTools(t.Context(), nil)
	if err != nil {
		t.Fatal(err)
	}
	tool := toolsByName(list)["diagnose_pipeline_failure"]
	if a := tool.Annotations; a == nil || !a.ReadOnlyHint || !a.IdempotentHint {
		t.Errorf("annotations = %+v, want read-only and idempotent", a)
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
	props := slices.Sorted(maps.Keys(s.Properties))
	if got := strings.Join(props, ","); got != "branch,cursor,pipeline,repo_slug,workspace" || len(s.Required) != 0 {
		t.Errorf("properties = %s, required = %v", got, s.Required)
	}
	if p := s.Properties["pipeline"]; p["type"] != "string" || !strings.Contains(fmt.Sprint(p["description"]), "Pipeline UUID") {
		t.Errorf("pipeline schema = %+v, want a described string", p)
	}

	call := func(args map[string]any) string {
		t.Helper()
		res, err := session.CallTool(t.Context(), &mcp.CallToolParams{Name: "diagnose_pipeline_failure", Arguments: args})
		if err != nil {
			t.Fatal(err)
		}
		text := res.Content[0].(*mcp.TextContent).Text
		if res.IsError {
			t.Fatalf("%v: tool error: %s", args, text)
		}
		if tokens := tokenbudget.EstimateTokens([]byte(text)); tokens > 3000 {
			t.Errorf("%v: result costs %d tokens, budget 3000", args, tokens)
		}
		return text
	}

	// Without arguments: the latest failed pipeline of the checked-out branch.
	text := call(map[string]any{})
	for _, want := range []string{
		"# diagnose_pipeline_failure: acme/sample-repo (branch main; inferred workspace, repo_slug, branch)",
		"kind: step · pipeline: #43 " + pipeline43 + " · state: FAILED · failed_step: Build and test",
		"   > npm ERR! command failed",
		"kind: test · failed_step: Unit tests · test: tests.test_cart.test_total_with_tax",
	} {
		if !strings.Contains(text, want) {
			t.Errorf("{}: result lacks %q:\n%s", want, text)
		}
	}
	if !slices.Contains(requested(), "/2.0/repositories/acme/sample-repo/pipelines") {
		t.Errorf("{}: did not list the branch's pipelines: %v", requested())
	}

	// With pipeline: that pipeline, without listing the branch's.
	before := len(requested())
	text = call(map[string]any{"pipeline": strings.Trim(pipeline43, "{}")})
	if !strings.Contains(text, "kind: step · pipeline: #43 "+pipeline43) || !strings.Contains(text, "npm ERR! command failed") {
		t.Errorf("pipeline: result lacks pipeline #43's failure:\n%s", text)
	}
	if got := requested()[before:]; slices.Contains(got, "/2.0/repositories/acme/sample-repo/pipelines") ||
		!slices.Contains(got, "/2.0/repositories/acme/sample-repo/pipelines/"+pipeline43) {
		t.Errorf("pipeline: requested %v, want pipeline #43 by UUID and no list", got)
	}

	for args, want := range map[string]string{
		`{"pipeline": 43}`:       "invalid pipeline",
		`{"pipelines": "x"}`:     `unknown argument "pipelines"`,
		`{"pull_request_id": 2}`: `unknown argument "pull_request_id"`,
	} {
		var m map[string]any
		if err := json.Unmarshal([]byte(args), &m); err != nil {
			t.Fatal(err)
		}
		res, err := session.CallTool(t.Context(), &mcp.CallToolParams{Name: "diagnose_pipeline_failure", Arguments: m})
		if err != nil {
			t.Fatal(err)
		}
		if text := res.Content[0].(*mcp.TextContent).Text; !res.IsError || !strings.Contains(text, want) {
			t.Errorf("%s: IsError = %v, text %q; want an error containing %q", args, res.IsError, text, want)
		}
	}
}

func TestWorkflowTool_DiagnosePipelineFailurePolicy(t *testing.T) {
	tests := []struct {
		name string
		yaml string
		mode mcptools.Mode
		want bool
	}{
		{"default", "", mcptools.ModeGrouped, true},
		{"tiered", "server: {mode: tiered}", mcptools.ModeTiered, true},
		{"tiered, read-only", "server: {mode: tiered, read_only: true}", mcptools.ModeTiered, true},
		{"catalog", "server: {mode: catalog}", mcptools.ModeCatalog, true},
		{"catalog, read-only", "server: {mode: catalog, read_only: true}", mcptools.ModeCatalog, true},
		{"catalog, reads excluded", "server: {mode: catalog, exclude_tools: [bitbucket_execute_read]}", mcptools.ModeCatalog, false},
		{"excluded by name", "server: {exclude_tools: [diagnose_pipeline_failure]}", mcptools.ModeGrouped, false},
		{"ignored by name", "server: {ignored_tools: [diagnose_pipeline_failure]}", mcptools.ModeGrouped, false},
		{"tiered, excluded by name", "server: {mode: tiered, exclude_tools: [diagnose_pipeline_failure]}", mcptools.ModeTiered, false},
		{"catalog, excluded by name", "server: {mode: catalog, exclude_tools: [diagnose_pipeline_failure]}", mcptools.ModeCatalog, false},
		{"pipelines group excluded", "server: {exclude_tools: [bitbucket_pipelines]}", mcptools.ModeGrouped, false},
		{"pipelines read tier excluded", "server: {mode: tiered, exclude_tools: [bitbucket_pipelines_read]}", mcptools.ModeTiered, false},
		{"pipelines toolset", "server: {toolsets: [pipelines]}", mcptools.ModeGrouped, true},
		{"tiered, pipelines toolset", "server: {mode: tiered, toolsets: [pipelines]}", mcptools.ModeTiered, true},
		{"catalog, pipelines toolset", "server: {mode: catalog, toolsets: [pipelines]}", mcptools.ModeCatalog, true},
		{"other toolsets", "server: {toolsets: [pr, commits]}", mcptools.ModeGrouped, false},
		{"tiered, other toolsets", "server: {mode: tiered, toolsets: [pr]}", mcptools.ModeTiered, false},
		{"catalog, other toolsets", "server: {mode: catalog, toolsets: [pr]}", mcptools.ModeCatalog, false},
		{"GET not allowed", `server: {allowed_methods: ["POST"]}`, mcptools.ModeGrouped, false},
		{"tiered, GET not allowed", `server: {mode: tiered, allowed_methods: ["POST"]}`, mcptools.ModeTiered, false},
		{"catalog, GET not allowed", `server: {mode: catalog, allowed_methods: ["POST"]}`, mcptools.ModeCatalog, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, names := workflowServer(t, parsePolicy(t, tt.yaml), tt.mode)
			if got := slices.Contains(names, "diagnose_pipeline_failure"); got != tt.want {
				t.Errorf("diagnose_pipeline_failure listed = %v, want %v (all tools %v)", got, tt.want, names)
			}
		})
	}
}

func newWriteWorkflowRepo(t *testing.T, branch string) (bare, work string) {
	t.Helper()
	t.Setenv("BITBUCKET_WORKSPACE", "")
	t.Setenv("BITBUCKET_REPO_SLUG", "")
	bare = t.TempDir()
	work = t.TempDir()
	run := func(dir string, args ...string) {
		t.Helper()
		cmd := exec.Command("git", args...)
		cmd.Dir = dir
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, out)
		}
	}
	run(bare, "init", "--bare", "-b", "main", "-q")
	run(work, "init", "-b", "main", "-q")
	run(work, "config", "user.name", "Test")
	run(work, "config", "user.email", "test@example.com")
	run(work, "config", "url."+bare+".insteadOf", "https://bitbucket.org/acme/sample-repo.git")
	run(work, "remote", "add", "origin", "https://bitbucket.org/acme/sample-repo.git")
	if err := os.WriteFile(work+"/README.md", []byte("init\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	run(work, "add", "README.md")
	run(work, "commit", "-q", "-m", "init")
	run(work, "push", "-q", "-u", "origin", "main")
	run(work, "symbolic-ref", "refs/remotes/origin/HEAD", "refs/remotes/origin/main")
	run(work, "checkout", "-q", "-b", branch)
	if err := os.WriteFile(work+"/fix.go", []byte("package fix\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	run(work, "add", "fix.go")
	run(work, "commit", "-q", "-m", "feat: fix")
	return bare, work
}

func remoteHasBranch(bare, branch string) bool {
	cmd := exec.Command("git", "show-ref", "--verify", "--quiet", "refs/heads/"+branch)
	cmd.Dir = bare
	return cmd.Run() == nil
}

func TestWorkflowTool_TierInDescriptionAndAnnotations(t *testing.T) {
	session, _ := workflowServer(t, config.DefaultConfig(), mcptools.ModeGrouped)
	res, err := session.ListTools(t.Context(), nil)
	if err != nil {
		t.Fatal(err)
	}
	byName := map[string]*mcp.Tool{}
	for _, tl := range res.Tools {
		byName[tl.Name] = tl
	}

	readTool := byName["prepare_pr_context"]
	if readTool == nil {
		t.Fatal("prepare_pr_context not listed")
	}
	if !strings.Contains(readTool.Description, "Tier: read") {
		t.Errorf("read workflow description lacks tier: %q", readTool.Description)
	}
	if a := readTool.Annotations; a == nil || !a.ReadOnlyHint || !a.IdempotentHint {
		t.Errorf("prepare_pr_context annotations = %+v, want readOnly=true idempotent=true", a)
	}

	writeTool := byName["open_pr"]
	if writeTool == nil {
		t.Fatal("open_pr not listed")
	}
	if !strings.Contains(writeTool.Description, "Tier: write") {
		t.Errorf("write workflow description lacks tier: %q", writeTool.Description)
	}
	if a := writeTool.Annotations; a == nil || a.ReadOnlyHint || a.IdempotentHint || a.DestructiveHint == nil || *a.DestructiveHint {
		t.Errorf("open_pr annotations = %+v, want readOnly=false idempotent=false destructive=false", a)
	}

	// Destructive workflow requires allow_destructive_workflows: true and gets destructive annotations + description.
	destrDefs, err := workflow.Parse([]byte(`
workflows:
  merge_it:
    description: Merge the pull request.
    target: pr
    steps:
      - id: merge
        op: mergeAPullRequest
    output: { from: [merge], fields: [id] }
`), "user.yaml")
	if err != nil {
		t.Fatal(err)
	}
	noDestrPolicy := config.DefaultConfig()
	noDestrEng, err := workflow.New(destrDefs, workflow.Deps{Catalog: catalog.Default()})
	if err != nil {
		t.Fatal(err)
	}
	if specs, err := mcptools.WorkflowTools(noDestrEng, catalog.Default(), noDestrPolicy, mcptools.ModeGrouped); err != nil {
		t.Fatal(err)
	} else if len(specs) != 0 {
		t.Errorf("destructive workflow exposed without allow_destructive_workflows: %+v", specs)
	}

	allowPolicy := parsePolicy(t, "server: {allow_destructive_workflows: true}")
	server := mcp.NewServer(&mcp.Implementation{Name: "test", Version: testVersion}, nil)
	if _, err := mcptools.Register(server, catalog.Default(), allowPolicy, mcptools.ModeGrouped, nil, mcptools.ResultOptions{}, noDestrEng); err != nil {
		t.Fatal(err)
	}
	_, cs, ss := connectServer(t, server)
	t.Cleanup(func() { _ = cs.Close(); _ = ss.Close() })
	listRes, err := cs.ListTools(t.Context(), nil)
	if err != nil {
		t.Fatal(err)
	}
	var destrTool *mcp.Tool
	for _, tl := range listRes.Tools {
		if tl.Name == "merge_it" {
			destrTool = tl
		}
	}
	if destrTool == nil {
		t.Fatal("merge_it not listed when allow_destructive_workflows=true")
	}
	if !strings.Contains(destrTool.Description, "Tier: destructive") {
		t.Errorf("destructive workflow description lacks tier: %q", destrTool.Description)
	}
	if a := destrTool.Annotations; a == nil || a.ReadOnlyHint || a.DestructiveHint == nil || !*a.DestructiveHint {
		t.Errorf("merge_it annotations = %+v, want destructiveHint=true", a)
	}
}

func TestWorkflowTool_WriteConfirmation_ElicitationAndFallback(t *testing.T) {
	t.Run("elicitation accept executes push and PR", func(t *testing.T) {
		bare, work := newWriteWorkflowRepo(t, "feature/PROJ-1234-mcp")
		posts := 0
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			posts++
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusCreated)
			_, _ = w.Write([]byte(`{"id":99,"title":"MCP PR","state":"OPEN","links":{"html":{"href":"https://bitbucket.org/acme/sample-repo/pull-requests/99"}}}`))
		}))
		t.Cleanup(srv.Close)

		c, err := client.NewClientWithConfig("u", "t", srv.URL, "", "")
		if err != nil {
			t.Fatal(err)
		}
		engine, err := workflow.New(workflow.Embedded(), workflow.Deps{
			Catalog: catalog.Default(), Policy: config.DefaultConfig(), Client: c, Dir: work,
		})
		if err != nil {
			t.Fatal(err)
		}
		server := mcp.NewServer(&mcp.Implementation{Name: "test", Version: testVersion}, nil)
		if _, err := mcptools.Register(server, catalog.Default(), config.DefaultConfig(), mcptools.ModeGrouped, c, mcptools.ResultOptions{}, engine); err != nil {
			t.Fatal(err)
		}

		var elicitedMsg string
		mcpClient := mcp.NewClient(&mcp.Implementation{Name: "client", Version: testVersion}, &mcp.ClientOptions{
			ElicitationHandler: func(_ context.Context, req *mcp.ElicitRequest) (*mcp.ElicitResult, error) {
				elicitedMsg = req.Params.Message
				// No side effects may have occurred before user responds.
				if posts != 0 || remoteHasBranch(bare, "feature/PROJ-1234-mcp") {
					t.Error("write occurred before elicitation response")
				}
				return &mcp.ElicitResult{Action: "accept", Content: map[string]any{"confirm": true}}, nil
			},
		})
		ct, st := mcp.NewInMemoryTransports()
		ss, err := server.Connect(t.Context(), st, nil)
		if err != nil {
			t.Fatal(err)
		}
		cs, err := mcpClient.Connect(t.Context(), ct, nil)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = cs.Close(); _ = ss.Close() })

		res, err := cs.CallTool(t.Context(), &mcp.CallToolParams{
			Name:      "open_pr",
			Arguments: map[string]any{"title": "MCP PR", "description": "Body"},
		})
		if err != nil {
			t.Fatal(err)
		}
		text := res.Content[0].(*mcp.TextContent).Text
		if res.IsError || !strings.Contains(text, "pull-requests/99") {
			t.Fatalf("IsError=%v text=%q", res.IsError, text)
		}
		if !strings.Contains(elicitedMsg, "git push -u origin feature/PROJ-1234-mcp") || !strings.Contains(elicitedMsg, "POST /repositories/acme/sample-repo/pullrequests") {
			t.Errorf("elicitation message did not contain plan:\n%s", elicitedMsg)
		}
		if posts != 1 || !remoteHasBranch(bare, "feature/PROJ-1234-mcp") {
			t.Errorf("posts=%d pushed=%v, want 1 and true", posts, remoteHasBranch(bare, "feature/PROJ-1234-mcp"))
		}
	})

	t.Run("elicitation decline performs no side effects", func(t *testing.T) {
		bare, work := newWriteWorkflowRepo(t, "feature/PROJ-1234-decline")
		posts := 0
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			posts++
			w.WriteHeader(http.StatusCreated)
		}))
		t.Cleanup(srv.Close)

		c, err := client.NewClientWithConfig("u", "t", srv.URL, "", "")
		if err != nil {
			t.Fatal(err)
		}
		engine, err := workflow.New(workflow.Embedded(), workflow.Deps{
			Catalog: catalog.Default(), Policy: config.DefaultConfig(), Client: c, Dir: work,
		})
		if err != nil {
			t.Fatal(err)
		}
		server := mcp.NewServer(&mcp.Implementation{Name: "test", Version: testVersion}, nil)
		if _, err := mcptools.Register(server, catalog.Default(), config.DefaultConfig(), mcptools.ModeGrouped, c, mcptools.ResultOptions{}, engine); err != nil {
			t.Fatal(err)
		}
		mcpClient := mcp.NewClient(&mcp.Implementation{Name: "client", Version: testVersion}, &mcp.ClientOptions{
			ElicitationHandler: func(_ context.Context, _ *mcp.ElicitRequest) (*mcp.ElicitResult, error) {
				return &mcp.ElicitResult{Action: "decline"}, nil
			},
		})
		ct, st := mcp.NewInMemoryTransports()
		ss, err := server.Connect(t.Context(), st, nil)
		if err != nil {
			t.Fatal(err)
		}
		cs, err := mcpClient.Connect(t.Context(), ct, nil)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = cs.Close(); _ = ss.Close() })

		res, err := cs.CallTool(t.Context(), &mcp.CallToolParams{
			Name:      "open_pr",
			Arguments: map[string]any{"title": "Declined PR"},
		})
		if err != nil {
			t.Fatal(err)
		}
		text := res.Content[0].(*mcp.TextContent).Text
		if !strings.Contains(text, "Cancelled") {
			t.Errorf("text = %q, want Cancelled", text)
		}
		if posts != 0 || remoteHasBranch(bare, "feature/PROJ-1234-decline") {
			t.Errorf("side effects occurred on decline: posts=%d pushed=%v", posts, remoteHasBranch(bare, "feature/PROJ-1234-decline"))
		}
	})

	t.Run("non-elicitation client uses confirm token argument", func(t *testing.T) {
		bare, work := newWriteWorkflowRepo(t, "feature/PROJ-1234-tok")
		posts := 0
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			posts++
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusCreated)
			_, _ = w.Write([]byte(`{"id":55,"title":"Token PR","state":"OPEN","links":{"html":{"href":"https://bitbucket.org/acme/sample-repo/pull-requests/55"}}}`))
		}))
		t.Cleanup(srv.Close)

		c, err := client.NewClientWithConfig("u", "t", srv.URL, "", "")
		if err != nil {
			t.Fatal(err)
		}
		engine, err := workflow.New(workflow.Embedded(), workflow.Deps{
			Catalog: catalog.Default(), Policy: config.DefaultConfig(), Client: c, Dir: work,
		})
		if err != nil {
			t.Fatal(err)
		}
		server := mcp.NewServer(&mcp.Implementation{Name: "test", Version: testVersion}, nil)
		if _, err := mcptools.Register(server, catalog.Default(), config.DefaultConfig(), mcptools.ModeGrouped, c, mcptools.ResultOptions{}, engine); err != nil {
			t.Fatal(err)
		}
		_, cs, ss := connectServer(t, server)
		t.Cleanup(func() { _ = cs.Close(); _ = ss.Close() })

		first, err := cs.CallTool(t.Context(), &mcp.CallToolParams{
			Name:      "open_pr",
			Arguments: map[string]any{"title": "Token PR"},
		})
		if err != nil {
			t.Fatal(err)
		}
		firstText := first.Content[0].(*mcp.TextContent).Text
		if posts != 0 || remoteHasBranch(bare, "feature/PROJ-1234-tok") {
			t.Fatal("first call performed side effects")
		}
		var token string
		for _, line := range strings.Split(firstText, "\n") {
			if tok, ok := strings.CutPrefix(line, "# confirm: "); ok {
				token = strings.TrimSpace(tok)
			}
		}
		if token == "" {
			t.Fatalf("no # confirm: token in plan:\n%s", firstText)
		}

		second, err := cs.CallTool(t.Context(), &mcp.CallToolParams{
			Name:      "open_pr",
			Arguments: map[string]any{"title": "Token PR", "confirm": token},
		})
		if err != nil {
			t.Fatal(err)
		}
		secondText := second.Content[0].(*mcp.TextContent).Text
		if second.IsError || !strings.Contains(secondText, "pull-requests/55") {
			t.Fatalf("confirmed call: IsError=%v text=%q", second.IsError, secondText)
		}
		if posts != 1 || !remoteHasBranch(bare, "feature/PROJ-1234-tok") {
			t.Errorf("posts=%d pushed=%v, want 1 and true", posts, remoteHasBranch(bare, "feature/PROJ-1234-tok"))
		}

		// Undeclared typo argument is rejected instead of ignored.
		typo, err := cs.CallTool(t.Context(), &mcp.CallToolParams{
			Name:      "open_pr",
			Arguments: map[string]any{"title": "Token PR", "drafft": true},
		})
		if err != nil {
			t.Fatal(err)
		}
		if text := typo.Content[0].(*mcp.TextContent).Text; !typo.IsError || !strings.Contains(text, `unknown argument "drafft"`) {
			t.Errorf("typo arg: IsError=%v text=%q", typo.IsError, text)
		}
	})

	t.Run("raw input_required wire flow verifies NeedsInput and RequestState", func(t *testing.T) {
		bare, work := newWriteWorkflowRepo(t, "feature/PROJ-1234-raw")
		posts := 0
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			posts++
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusCreated)
			_, _ = w.Write([]byte(`{"id":77,"title":"Raw PR","state":"OPEN","links":{"html":{"href":"https://bitbucket.org/acme/sample-repo/pull-requests/77"}}}`))
		}))
		t.Cleanup(srv.Close)

		c, err := client.NewClientWithConfig("u", "t", srv.URL, "", "")
		if err != nil {
			t.Fatal(err)
		}
		engine, err := workflow.New(workflow.Embedded(), workflow.Deps{
			Catalog: catalog.Default(), Policy: config.DefaultConfig(), Client: c, Dir: work,
		})
		if err != nil {
			t.Fatal(err)
		}
		server := mcp.NewServer(&mcp.Implementation{Name: "test", Version: testVersion}, nil)
		if _, err := mcptools.Register(server, catalog.Default(), config.DefaultConfig(), mcptools.ModeGrouped, c, mcptools.ResultOptions{}, engine); err != nil {
			t.Fatal(err)
		}
		mcpClient := mcp.NewClient(&mcp.Implementation{Name: "client", Version: testVersion}, &mcp.ClientOptions{
			Capabilities: &mcp.ClientCapabilities{
				Elicitation: &mcp.ElicitationCapabilities{Form: &mcp.FormElicitationCapabilities{}},
			},
			MultiRoundTrip: &mcp.MultiRoundTripOptions{Disabled: true},
		})
		ct, st := mcp.NewInMemoryTransports()
		ss, err := server.Connect(t.Context(), st, nil)
		if err != nil {
			t.Fatal(err)
		}
		cs, err := mcpClient.Connect(t.Context(), ct, nil)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = cs.Close(); _ = ss.Close() })

		first, err := cs.CallTool(t.Context(), &mcp.CallToolParams{
			Name:      "open_pr",
			Arguments: map[string]any{"title": "Raw PR"},
		})
		if err != nil {
			t.Fatal(err)
		}
		if !first.NeedsInput() || first.RequestState == "" {
			t.Fatalf("expected NeedsInput=true and RequestState, got NeedsInput=%v state=%q", first.NeedsInput(), first.RequestState)
		}
		elicit, ok := first.InputRequests["confirm"].(*mcp.ElicitParams)
		if !ok || !strings.Contains(elicit.Message, "git push -u origin feature/PROJ-1234-raw") {
			t.Fatalf("InputRequests[confirm] = %#v", first.InputRequests["confirm"])
		}
		if posts != 0 || remoteHasBranch(bare, "feature/PROJ-1234-raw") {
			t.Fatal("side effects before confirmation")
		}

		// Tampered RequestState is rejected with a fresh input_required plan.
		bad, err := cs.CallTool(t.Context(), &mcp.CallToolParams{
			Name:      "open_pr",
			Arguments: map[string]any{"title": "Raw PR"},
			InputResponses: mcp.InputResponseMap{
				"confirm": &mcp.ElicitResult{Action: "accept", Content: map[string]any{"confirm": true}},
			},
			RequestState: "tampered.token",
		})
		if err != nil {
			t.Fatal(err)
		}
		if !bad.NeedsInput() || bad.RequestState == "" || bad.RequestState == "tampered.token" {
			t.Fatalf("expected fresh input_required after tampered RequestState, got NeedsInput=%v state=%q", bad.NeedsInput(), bad.RequestState)
		}
		if posts != 0 || remoteHasBranch(bare, "feature/PROJ-1234-raw") {
			t.Fatal("side effects on tampered RequestState")
		}

		// Valid RequestState executes writes.
		done, err := cs.CallTool(t.Context(), &mcp.CallToolParams{
			Name:      "open_pr",
			Arguments: map[string]any{"title": "Raw PR"},
			InputResponses: mcp.InputResponseMap{
				"confirm": &mcp.ElicitResult{Action: "accept", Content: map[string]any{"confirm": true}},
			},
			RequestState: bad.RequestState,
		})
		if err != nil {
			t.Fatal(err)
		}
		if done.NeedsInput() || done.IsError || !strings.Contains(done.Content[0].(*mcp.TextContent).Text, "pull-requests/77") {
			t.Fatalf("done = NeedsInput:%v IsError:%v text:%q", done.NeedsInput(), done.IsError, done.Content[0].(*mcp.TextContent).Text)
		}
		if posts != 1 || !remoteHasBranch(bare, "feature/PROJ-1234-raw") {
			t.Errorf("posts=%d pushed=%v, want 1 and true", posts, remoteHasBranch(bare, "feature/PROJ-1234-raw"))
		}
	})
}
