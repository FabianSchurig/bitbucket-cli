package mcptools_test

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"regexp"
	"slices"
	"strings"
	"testing"

	"github.com/modelcontextprotocol/go-sdk/mcp"
	"gopkg.in/yaml.v3"

	"github.com/FabianSchurig/bitbucket-cli/internal/catalog"
	"github.com/FabianSchurig/bitbucket-cli/internal/mcptools"
	"github.com/FabianSchurig/bitbucket-cli/internal/tokenbudget"
)

const (
	catalogGolden     = "testdata/tools_list_catalog.golden.json"
	discoverBenchmark = "testdata/discover_benchmark.yaml"
	catalogPolicy     = "server: {mode: catalog}"
)

func callText(t *testing.T, session *mcp.ClientSession, name string, args map[string]any) (string, bool) {
	t.Helper()
	res, err := session.CallTool(t.Context(), &mcp.CallToolParams{Name: name, Arguments: args})
	if err != nil {
		t.Fatalf("%s: %v", name, err)
	}
	var sb strings.Builder
	for _, c := range res.Content {
		if tc, ok := c.(*mcp.TextContent); ok {
			sb.WriteString(tc.Text)
		}
	}
	return sb.String(), res.IsError
}

// TestRegister_GoldenCatalogDefaultConfig pins tools/list in catalog mode.
// Regenerate with: go test ./internal/mcptools -run Golden -update
func TestRegister_GoldenCatalogDefaultConfig(t *testing.T) {
	_, names, res := serveSurface(t, catalog.Default(), parsePolicy(t, catalogPolicy), mcptools.ModeCatalog, nil)
	want := []string{
		"bitbucket_describe", "bitbucket_discover",
		"bitbucket_execute_destructive", "bitbucket_execute_read", "bitbucket_execute_write",
		"bitbucket_getAPullRequest", "bitbucket_getPipelinesForRepository",
		"bitbucket_listCommentsOnAPullRequest", "bitbucket_listPullRequests",
	}
	if !slices.Equal(names, want) {
		t.Errorf("catalog tools %v, want %v", names, want)
	}
	got, err := json.MarshalIndent(res, "", "  ")
	if err != nil {
		t.Fatal(err)
	}
	got = append(got, '\n')
	if *update {
		if err := os.WriteFile(catalogGolden, got, 0o644); err != nil {
			t.Fatal(err)
		}
	}
	golden, err := os.ReadFile(catalogGolden)
	if err != nil {
		t.Fatalf("reading golden file (run with -update to create it): %v", err)
	}
	if !bytes.Equal(got, golden) {
		t.Errorf("tools/list differs from %s; rerun with -update and review the diff", catalogGolden)
	}
}

var firstHit = regexp.MustCompile(`(?m)^1\. (\S+) → `)

func TestCatalog_DiscoverBenchmark(t *testing.T) {
	data, err := os.ReadFile(discoverBenchmark)
	if err != nil {
		t.Fatal(err)
	}
	var cases []struct {
		Query string `yaml:"query"`
		Group string `yaml:"group"`
		Want  string `yaml:"want"`
	}
	if err := yaml.Unmarshal(data, &cases); err != nil {
		t.Fatal(err)
	}
	if len(cases) < 20 {
		t.Fatalf("%s has %d queries, want at least 20", discoverBenchmark, len(cases))
	}
	session, _, _ := serveSurface(t, catalog.Default(), parsePolicy(t, catalogPolicy), mcptools.ModeCatalog, nil)
	hits := 0
	for _, c := range cases {
		args := map[string]any{"query": c.Query}
		if c.Group != "" {
			args["group"] = c.Group
		}
		text, isErr := callText(t, session, mcptools.DiscoverToolName, args)
		m := firstHit.FindStringSubmatch(text)
		switch {
		case isErr || m == nil:
			t.Logf("MISS %q: no result: %s", c.Query, text)
		case m[1] != c.Want:
			t.Logf("MISS %q: got %s, want %s\n%s", c.Query, m[1], c.Want, text)
		default:
			hits++
		}
	}
	accuracy := float64(hits) / float64(len(cases))
	t.Logf("discover top-1: %d/%d (%.0f%%)", hits, len(cases), 100*accuracy)
	if accuracy < 0.9 {
		t.Errorf("discover top-1 accuracy %.0f%% is below 90%%", 100*accuracy)
	}
}

func TestCatalog_DiscoverListsInputsAndTool(t *testing.T) {
	session, _, _ := serveSurface(t, catalog.Default(), parsePolicy(t, catalogPolicy), mcptools.ModeCatalog, nil)
	text, isErr := callText(t, session, mcptools.DiscoverToolName, map[string]any{"query": "create pull request"})
	if isErr {
		t.Fatal(text)
	}
	if !strings.HasPrefix(text, "1. createAPullRequest → bitbucket_execute_write") {
		t.Errorf("createAPullRequest should rank first and name its tool:\n%s", text)
	}
	for _, want := range []string{"workspace*", "repo_slug*", "body{", " title"} {
		if !strings.Contains(text, want) {
			t.Errorf("discover should list input %q inline:\n%s", want, text)
		}
	}
	if n := strings.Count(text, " → "); n != 5 {
		t.Errorf("discover should return 5 hits, got %d:\n%s", n, text)
	}

	text, _ = callText(t, session, mcptools.DiscoverToolName, map[string]any{"query": "list", "group": "refs"})
	for _, line := range strings.Split(text, "\n") {
		if m := regexp.MustCompile(`^\d\. (\S+)`).FindStringSubmatch(line); m != nil && !strings.Contains("listBranchesAndTags listOpenBranches listTags getABranch getATag createABranch createATag", m[1]) {
			t.Errorf("group refs returned %s", m[1])
		}
	}
	if text, isErr := callText(t, session, mcptools.DiscoverToolName, map[string]any{"query": "x", "group": "nope"}); !isErr || !strings.Contains(text, "valid: ") {
		t.Errorf("an unknown group should be rejected with the valid groups, got %q", text)
	}
}

func TestCatalog_DescribeShowsNestedBodyAndGuidance(t *testing.T) {
	session, _, _ := serveSurface(t, catalog.Default(), parsePolicy(t, catalogPolicy), mcptools.ModeCatalog, nil)
	text, isErr := callText(t, session, mcptools.DescribeToolName, map[string]any{"operation": "createAPullRequest"})
	if isErr {
		t.Fatal(text)
	}
	for _, want := range []string{
		"createAPullRequest → bitbucket_execute_write",
		"POST /repositories/{workspace}/{repo_slug}/pullrequests",
		"Required body fields: title", // tool_overrides guidance
		"- workspace* (string, path)",
		"- body (object):",
		"  - source (object)",
		"    - commit (object)",
	} {
		if !strings.Contains(text, want) {
			t.Errorf("describe should contain %q:\n%s", want, text)
		}
	}
}

func TestCatalog_UnknownOperationSuggestsClosest(t *testing.T) {
	session, _, _ := serveSurface(t, catalog.Default(), parsePolicy(t, catalogPolicy), mcptools.ModeCatalog, nil)
	for _, tool := range []string{mcptools.DescribeToolName, mcptools.ExecuteToolName(catalog.TierRead)} {
		text, isErr := callText(t, session, tool, map[string]any{"operation": "getPullRequest"})
		if !isErr {
			t.Fatalf("%s: unknown operation should fail", tool)
		}
		m := regexp.MustCompile(`closest: ([^)]*)\)`).FindStringSubmatch(text)
		if m == nil {
			t.Fatalf("%s: no suggestions in %q", tool, text)
		}
		ids := strings.Split(m[1], ", ")
		if len(ids) != 3 || ids[0] != "getAPullRequest" {
			t.Errorf("%s: want 3 suggestions starting with getAPullRequest, got %v", tool, ids)
		}
	}
	text, _ := callText(t, session, mcptools.ExecuteToolName(catalog.TierRead), map[string]any{"operation": "listPRComments"})
	if !strings.Contains(text, "listCommentsOnAPullRequest") {
		t.Errorf("suggestions should match the words of the id, got %q", text)
	}
}

func TestCatalog_ExecuteRejectsWrongTier(t *testing.T) {
	session, _, _ := serveSurface(t, catalog.Default(), parsePolicy(t, catalogPolicy), mcptools.ModeCatalog, nil)
	tests := []struct {
		tool, op, want string
	}{
		{mcptools.ExecuteToolName(catalog.TierRead), "createAPullRequest", "call bitbucket_execute_write"},
		{mcptools.ExecuteToolName(catalog.TierRead), "mergeAPullRequest", "call bitbucket_execute_destructive"},
		{mcptools.ExecuteToolName(catalog.TierWrite), "mergeAPullRequest", "call bitbucket_execute_destructive"},
		{mcptools.ExecuteToolName(catalog.TierDestructive), "listPullRequests", "call bitbucket_execute_read"},
	}
	for _, tt := range tests {
		text, isErr := callText(t, session, tt.tool, map[string]any{"operation": tt.op, "inputs": map[string]any{"workspace": "ws"}})
		if !isErr || !strings.Contains(text, tt.want) {
			t.Errorf("%s %s: want an error naming %q, got %q", tt.tool, tt.op, tt.want, text)
		}
	}
}

func TestCatalog_ExecuteSendsInputs(t *testing.T) {
	var gotPath, gotQuery string
	var gotBody map[string]any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotPath, gotQuery = r.URL.Path, r.URL.RawQuery
		raw, _ := io.ReadAll(r.Body)
		_ = json.Unmarshal(raw, &gotBody)
		w.Header().Set(headerContentType, contentTypeJSON)
		_, _ = w.Write([]byte(`{"values": [{"id": 1, "title": "T"}], "pagelen": 10}`))
	}))
	defer srv.Close()
	session, _, _ := serveSurface(t, catalog.Default(), parsePolicy(t, catalogPolicy), mcptools.ModeCatalog, newTestClient(t, srv.URL+"/2.0"))

	text, isErr := callText(t, session, mcptools.ExecuteToolName(catalog.TierRead), map[string]any{
		"operation": "listPullRequests",
		"inputs":    map[string]any{"workspace": "ws", "repo_slug": "repo", "state": "OPEN"},
		"limit":     5,
	})
	if isErr {
		t.Fatal(text)
	}
	if gotPath != "/2.0/repositories/ws/repo/pullrequests" || !strings.Contains(gotQuery, "state=OPEN") || !strings.Contains(gotQuery, "pagelen=5") {
		t.Errorf("unexpected request %s?%s", gotPath, gotQuery)
	}

	text, isErr = callText(t, session, mcptools.ExecuteToolName(catalog.TierWrite), map[string]any{
		"operation": "createAPullRequest",
		"inputs": `{"workspace": "ws", "repo_slug": "repo",
			"body": {"title": "T", "source": {"branch": {"name": "feature"}}}}`,
	})
	if isErr {
		t.Fatal(text)
	}
	if gotBody["title"] != "T" || gotBody["source"].(map[string]any)["branch"].(map[string]any)["name"] != "feature" {
		t.Errorf("unexpected request body %v", gotBody)
	}

	for _, tt := range []struct {
		args map[string]any
		want string
	}{
		{map[string]any{"operation": "listPullRequests", "workspace": "ws"}, `unexpected argument "workspace": pass operation parameters inside inputs`},
		{map[string]any{"operation": "listPullRequests", "inputs": map[string]any{"stat": "OPEN"}}, `has no input "stat" (valid: repo_slug, workspace, state`},
		{map[string]any{"operation": "listPullRequests", "inputs": map[string]any{"limit": 5}}, "pass limit next to inputs"},
	} {
		if text, isErr := callText(t, session, mcptools.ExecuteToolName(catalog.TierRead), tt.args); !isErr || !strings.Contains(text, tt.want) {
			t.Errorf("%v: want error %q, got %q", tt.args, tt.want, text)
		}
	}
}

func TestCatalog_PolicyApplies(t *testing.T) {
	t.Run("read-only removes execute_write and execute_destructive", func(t *testing.T) {
		session, names, _ := serveSurface(t, catalog.Default(), parsePolicy(t, "server: {mode: catalog, read_only: true}"), mcptools.ModeCatalog, nil)
		for _, tier := range []catalog.Tier{catalog.TierWrite, catalog.TierDestructive} {
			if slices.Contains(names, mcptools.ExecuteToolName(tier)) {
				t.Errorf("%s must not be listed in read-only mode", mcptools.ExecuteToolName(tier))
			}
		}
		if text, isErr := callText(t, session, mcptools.ExecuteToolName(catalog.TierRead), map[string]any{"operation": "mergeAPullRequest"}); !isErr || !strings.Contains(text, "unknown operation") {
			t.Errorf("a write operation must be unknown in read-only mode, got %q", text)
		}
		text, _ := callText(t, session, mcptools.DiscoverToolName, map[string]any{"query": "merge pull request"})
		if strings.Contains(text, "mergeAPullRequest") {
			t.Errorf("discover must not offer write operations in read-only mode:\n%s", text)
		}
	})
	t.Run("allowed_methods hides DELETE operations", func(t *testing.T) {
		session, _, _ := serveSurface(t, catalog.Default(), parsePolicy(t, catalogPolicy), mcptools.ModeCatalog, nil)
		if text, isErr := callText(t, session, mcptools.ExecuteToolName(catalog.TierDestructive), map[string]any{"operation": "deleteABranch"}); !isErr || !strings.Contains(text, "unknown operation") {
			t.Errorf("deleteABranch is a DELETE and must be unknown, got %q", text)
		}
	})
	t.Run("exclude_tools hides an execute tier", func(t *testing.T) {
		_, names, _ := serveSurface(t, catalog.Default(), parsePolicy(t, "server: {mode: catalog, exclude_tools: [bitbucket_execute_destructive]}"), mcptools.ModeCatalog, nil)
		if slices.Contains(names, "bitbucket_execute_destructive") || !slices.Contains(names, "bitbucket_execute_write") {
			t.Errorf("only bitbucket_execute_destructive should be hidden, got %v", names)
		}
	})
	t.Run("toolsets limit discover and primary tools", func(t *testing.T) {
		session, names, _ := serveSurface(t, catalog.Default(), parsePolicy(t, "server: {mode: catalog, toolsets: [refs]}"), mcptools.ModeCatalog, nil)
		if slices.Contains(names, "bitbucket_listPullRequests") {
			t.Errorf("a primary tool outside the toolsets must not be listed: %v", names)
		}
		if text, _ := callText(t, session, mcptools.DiscoverToolName, map[string]any{"query": "list pull requests"}); strings.Contains(text, "PullRequest") {
			t.Errorf("discover must only search the toolsets:\n%s", text)
		}
	})
}

func TestCatalog_PrimaryToolsFromConfig(t *testing.T) {
	var gotPath string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotPath = r.URL.Path
		w.Header().Set(headerContentType, contentTypeJSON)
		_, _ = w.Write([]byte(`{"values": [{"name": "v1"}]}`))
	}))
	defer srv.Close()
	policy := parsePolicy(t, "server: {mode: catalog, primary_tools: [listTags]}")
	session, names, res := serveSurface(t, catalog.Default(), policy, mcptools.ModeCatalog, newTestClient(t, srv.URL+"/2.0"))
	if !slices.Contains(names, "bitbucket_listTags") || slices.Contains(names, "bitbucket_listPullRequests") {
		t.Fatalf("primary_tools should replace the default primary tools, got %v", names)
	}
	for _, tool := range res.Tools {
		if tool.Name == "bitbucket_listTags" && (tool.Annotations == nil || !tool.Annotations.ReadOnlyHint) {
			t.Errorf("a read primary tool should be annotated read-only: %+v", tool.Annotations)
		}
	}
	if text, isErr := callText(t, session, "bitbucket_listTags", map[string]any{"workspace": "ws", "repo_slug": "repo"}); isErr || gotPath != "/2.0/repositories/ws/repo/refs/tags" {
		t.Errorf("primary tool call: %s, path %s", text, gotPath)
	}
	gotPath = ""
	if text, isErr := callText(t, session, "bitbucket_listTags", map[string]any{"workspace": "ws", "repo_slug": "repo", "qq": "name=v1"}); !isErr || !strings.Contains(text, `has no input "qq"`) || gotPath != "" {
		t.Errorf("a primary tool must reject an unknown input before sending, got %q (path %q)", text, gotPath)
	}

	if _, err := mcptools.Tools(catalog.Default(), parsePolicy(t, "server: {primary_tools: [listTag]}"), mcptools.ModeCatalog); err == nil || !strings.Contains(err.Error(), "listTags") {
		t.Errorf("an unknown primary tool should be an error suggesting listTags, got %v", err)
	}
}

// TestCatalog_ToolsListTokenBudget holds catalog mode to its ceiling. The
// PR review session in cmd/bb-mcp pins the exact default value.
func TestCatalog_ToolsListTokenBudget(t *testing.T) {
	const budget = 2500
	for name, policy := range map[string]string{
		"default":   catalogPolicy,
		"read-only": "server: {mode: catalog, read_only: true}",
	} {
		t.Run(name, func(t *testing.T) {
			_, _, res := serveSurface(t, catalog.Default(), parsePolicy(t, policy), mcptools.ModeCatalog, nil)
			payload, err := json.Marshal(res.Tools)
			if err != nil {
				t.Fatal(err)
			}
			got := tokenbudget.EstimateTokens(payload)
			t.Logf("tools/list is %d tokens (%d bytes, %d tools), budget %d", got, len(payload), len(res.Tools), budget)
			if got > budget {
				t.Errorf("tools/list is %d tokens, budget %d", got, budget)
			}
		})
	}
}
