package main

import (
	"context"
	"encoding/json"
	"fmt"
	"html"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"testing"
	"unicode"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/FabianSchurig/bitbucket-cli/internal/catalog"
	"github.com/FabianSchurig/bitbucket-cli/internal/client"
	"github.com/FabianSchurig/bitbucket-cli/internal/config"
	"github.com/FabianSchurig/bitbucket-cli/internal/mcptools"
	"github.com/FabianSchurig/bitbucket-cli/internal/tokenbudget"
)

// The token-budget harness is documented in docs/token-budget.md.
const (
	prReviewFixtures = "testdata/token-budget/pr-review"
	// largePRFixtures are synthetic responses of a larger pull request
	// (comments, 51 changed files, 9 commits), which the recorded one lacks.
	largePRFixtures = "testdata/token-budget/pr-large"
	budgetsFile     = "testdata/token-budget/budgets.yaml"

	// recordEnv names a directory outside the repository for the raw
	// recording. When it is set the session runs against it (recording
	// from live Bitbucket first if it is empty) and the scrubbed fixtures
	// are rewritten; budgets are not checked.
	recordEnv = "BB_TOKEN_BUDGET_RECORD"
	// dumpEnv names a directory that receives every step's payload, for
	// scripts/token_benchmark.py.
	dumpEnv = "BB_TOKEN_BUDGET_DUMP"
	// rebaselineEnv, when set, writes the measured tools/list into the
	// budgets file before checking (used by the schema sync workflow).
	rebaselineEnv = "BB_TOKEN_BUDGET_REBASELINE"
)

// Workspace and repository of the fixtures after scrubbing.
const (
	fixtureWorkspace = "acme"
	fixtureRepo      = "sample-repo"
)

type sessionStep struct {
	name string
	args map[string]any
}

// prReviewSteps is the scripted PR review that follows tools/list.
func prReviewSteps(params map[string]string) ([]sessionStep, error) {
	prID, err := strconv.Atoi(params["pull_request_id"])
	if err != nil {
		return nil, fmt.Errorf("pull_request_id: %w", err)
	}
	pr := func(op string) map[string]any {
		return map[string]any{
			"operation":       op,
			"workspace":       params["workspace"],
			"repo_slug":       params["repo_slug"],
			"pull_request_id": prID,
		}
	}
	return []sessionStep{
		{"list_open_pull_requests", map[string]any{
			"operation": "listPullRequests",
			"workspace": params["workspace"],
			"repo_slug": params["repo_slug"],
			"state":     "OPEN",
		}},
		{"get_pull_request", pr("getAPullRequest")},
		{"list_comments", pr("listCommentsOnAPullRequest")},
		{"diffstat", pr("getTheDiffStatForAPullRequest")},
		{"commits", pr("listCommitsOnAPullRequest")},
		{"patch", pr("getThePatchForAPullRequest")},
	}, nil
}

// largePRSteps read the review data of the large pull request.
func largePRSteps(params map[string]string) ([]sessionStep, error) {
	prID, err := strconv.Atoi(params["pull_request_id"])
	if err != nil {
		return nil, fmt.Errorf("pull_request_id: %w", err)
	}
	pr := func(op string) map[string]any {
		return map[string]any{
			"operation":       op,
			"workspace":       params["workspace"],
			"repo_slug":       params["repo_slug"],
			"pull_request_id": prID,
		}
	}
	return []sessionStep{
		{"large_pr/comments", pr("listCommentsOnAPullRequest")},
		{"large_pr/diffstat", pr("getTheDiffStatForAPullRequest")},
		{"large_pr/commits", pr("listCommitsOnAPullRequest")},
	}, nil
}

// budgetModes are the MCP modes the PR review session is measured in.
var budgetModes = []mcptools.Mode{mcptools.ModeGrouped, mcptools.ModeTiered, mcptools.ModeCatalog}

// catalogDiscoverQuery is the bitbucket_discover call that catalog mode adds
// before the PR review steps: an agent looks up an operation it has no
// primary tool for.
const catalogDiscoverQuery = "diffstat of pull request"

// runPRReviewSession serves the default configuration in mode over the
// in-memory MCP transport with all Bitbucket traffic going through transport,
// and measures tools/list followed by every step.
func runPRReviewSession(t *testing.T, mode mcptools.Mode, transport http.RoundTripper, c *client.BBClient, steps []sessionStep) []tokenbudget.Measurement {
	t.Helper()
	c.SetTransport(transport)
	server := mcp.NewServer(&mcp.Implementation{Name: "bitbucket-mcp", Version: "test"}, nil)
	if _, err := mcptools.Register(server, catalog.Default(), config.DefaultConfig(), mode, c, mcptools.ResultOptions{}, nil); err != nil {
		t.Fatal(err)
	}
	session := connect(t, server)

	var tools []*mcp.Tool
	for tool, err := range session.Tools(context.Background(), nil) {
		if err != nil {
			t.Fatalf("tools/list: %v", err)
		}
		tools = append(tools, tool)
	}
	toolsJSON, err := json.Marshal(tools)
	if err != nil {
		t.Fatal(err)
	}
	measured := []tokenbudget.Measurement{tokenbudget.Measure("tools/list", toolsJSON)}
	dump(t, len(measured), "tools/list", toolsJSON)

	prTool := mcptools.ModeToolName(mode, "pr", catalog.TierRead)
	if mode == mcptools.ModeCatalog {
		steps = append([]sessionStep{{"discover", map[string]any{"query": catalogDiscoverQuery}}}, steps...)
	}
	for _, step := range steps {
		name, args := prTool, step.args
		if mode == mcptools.ModeCatalog {
			name, args = catalogCall(prTool, step.args)
		}
		res, err := session.CallTool(context.Background(), &mcp.CallToolParams{Name: name, Arguments: args})
		if err != nil {
			t.Fatalf("%s: %v", step.name, err)
		}
		var text strings.Builder
		for _, content := range res.Content {
			if tc, ok := content.(*mcp.TextContent); ok {
				text.WriteString(tc.Text)
			}
		}
		if res.IsError {
			t.Fatalf("%s returned an error: %s", step.name, text.String())
		}
		measured = append(measured, tokenbudget.Measure(step.name, []byte(text.String())))
		dump(t, len(measured), step.name, []byte(text.String()))
	}
	return measured
}

// catalogCall turns a session step into its catalog-mode call: discover as
// is, an operation through the execute tool with its parameters in inputs.
func catalogCall(executeTool string, args map[string]any) (string, map[string]any) {
	op, ok := args["operation"]
	if !ok {
		return mcptools.DiscoverToolName, args
	}
	inputs := map[string]any{}
	for k, v := range args {
		if k != "operation" {
			inputs[k] = v
		}
	}
	return executeTool, map[string]any{"operation": op, "inputs": inputs}
}

func dump(t *testing.T, n int, step string, payload []byte) {
	t.Helper()
	dir := os.Getenv(dumpEnv)
	if dir == "" {
		return
	}
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	name := fmt.Sprintf("%02d-%s.txt", n, strings.ReplaceAll(step, "/", "-"))
	if err := os.WriteFile(filepath.Join(dir, name), payload, 0o644); err != nil {
		t.Fatal(err)
	}
}

func TestTokenBudget_PRReviewSession(t *testing.T) {
	if dir := os.Getenv(recordEnv); dir != "" {
		recordPRReviewFixtures(t, dir)
		return
	}
	fixtures, steps := sessionFixtures(t)
	for _, mode := range budgetModes {
		t.Run(string(mode), func(t *testing.T) {
			replay := tokenbudget.NewReplayTransport(fixtures)
			c, err := client.NewClientWithConfig("fixture-user", "fixture-token", "https://api.bitbucket.org/2.0", "", "")
			if err != nil {
				t.Fatal(err)
			}
			measured := runPRReviewSession(t, mode, replay, c, steps)
			if os.Getenv(rebaselineEnv) != "" {
				rebaselineToolsList(t, mode, measured)
			}
			budgets, err := tokenbudget.LoadBudgets(budgetsFile)
			if err != nil {
				t.Fatal(err)
			}
			budget, ok := budgets[string(mode)]
			if !ok {
				t.Fatalf("%s has no budget for MCP mode %q", budgetsFile, mode)
			}
			report := tokenbudget.Check(budget, measured)

			t.Logf("token estimate (bytes/3.5), MCP mode %q:\n%s", mode, report.Table())
			if !report.OK() {
				t.Errorf("token budget exceeded (see docs/token-budget.md to adjust %s):\n%s",
					budgetsFile, strings.Join(report.Failures(), "\n"))
			}
			if unused := replay.Unused(); len(unused) > 0 {
				t.Errorf("recorded responses not requested by the session (re-record the fixtures):\n%s", strings.Join(unused, "\n"))
			}
		})
	}
}

// sessionFixtures returns the recorded and the large pull request fixtures
// as one set, and the steps that read them.
func sessionFixtures(t *testing.T) (*tokenbudget.Fixtures, []sessionStep) {
	t.Helper()
	recorded, err := tokenbudget.LoadFixtures(prReviewFixtures)
	if err != nil {
		t.Fatal(err)
	}
	large, err := tokenbudget.LoadFixtures(largePRFixtures)
	if err != nil {
		t.Fatal(err)
	}
	steps, err := prReviewSteps(recorded.Params)
	if err != nil {
		t.Fatal(err)
	}
	largeSteps, err := largePRSteps(large.Params)
	if err != nil {
		t.Fatal(err)
	}
	all := &tokenbudget.Fixtures{Params: recorded.Params, Interactions: append(recorded.Interactions, large.Interactions...)}
	return all, append(steps, largeSteps...)
}

// rebaselineToolsList sets the tools/list budget of mode to the measured
// value. tools/list grows with Bitbucket's API, so the schema sync moves its
// budget; every response budget stays fixed. See docs/token-budget.md.
func rebaselineToolsList(t *testing.T, mode mcptools.Mode, measured []tokenbudget.Measurement) {
	t.Helper()
	for _, m := range measured {
		if m.Step != "tools/list" {
			continue
		}
		old, err := tokenbudget.Rebaseline(budgetsFile, string(mode), m.Step, m.Tokens)
		if err != nil {
			t.Fatal(err)
		}
		t.Logf("re-baselined %s %s budget: %d -> %d tokens", mode, m.Step, old, m.Tokens)
		return
	}
	t.Fatal("the session did not measure tools/list")
}

// recordPRReviewFixtures runs the session against the raw recording in
// rawDir, recording it from live Bitbucket first if rawDir has none, and
// writes the scrubbed fixtures. Live recording reads the credentials of
// client.NewClient and BB_TOKEN_BUDGET_WORKSPACE, BB_TOKEN_BUDGET_REPO and
// BB_TOKEN_BUDGET_PR.
func recordPRReviewFixtures(t *testing.T, rawDir string) {
	raw, err := tokenbudget.LoadFixtures(rawDir)
	if err != nil {
		params := map[string]string{
			"workspace":       os.Getenv("BB_TOKEN_BUDGET_WORKSPACE"),
			"repo_slug":       os.Getenv("BB_TOKEN_BUDGET_REPO"),
			"pull_request_id": os.Getenv("BB_TOKEN_BUDGET_PR"),
		}
		for k, v := range params {
			if v == "" {
				t.Fatalf("live recording needs %s (no recording in %s: %v)", k, rawDir, err)
			}
		}
		c, err := client.NewClient()
		if err != nil {
			t.Fatal(err)
		}
		rec := &tokenbudget.Recorder{Next: http.DefaultTransport}
		steps, err := prReviewSteps(params)
		if err != nil {
			t.Fatal(err)
		}
		runPRReviewSession(t, mcptools.ModeGrouped, rec, c, steps)
		raw = rec.Fixtures(params)
		if err := tokenbudget.SaveFixtures(rawDir, raw); err != nil {
			t.Fatal(err)
		}
	}

	scrubbed, err := tokenbudget.Scrub(raw, map[string]string{
		raw.Params["workspace"]: fixtureWorkspace,
		raw.Params["repo_slug"]: fixtureRepo,
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := tokenbudget.SaveFixtures(prReviewFixtures, scrubbed); err != nil {
		t.Fatal(err)
	}

	c, err := client.NewClientWithConfig("fixture-user", "fixture-token", "https://api.bitbucket.org/2.0", "", "")
	if err != nil {
		t.Fatal(err)
	}
	steps, err := prReviewSteps(scrubbed.Params)
	if err != nil {
		t.Fatal(err)
	}
	for _, mode := range budgetModes {
		report := tokenbudget.Check(tokenbudget.Budget{}, runPRReviewSession(t, mode, tokenbudget.NewReplayTransport(scrubbed), c, steps))
		t.Logf("re-recorded %s; measured in MCP mode %q (put these into %s):\n%s", prReviewFixtures, mode, budgetsFile, report.Table())
	}
}

var (
	leakPatterns = map[string]*regexp.Regexp{
		"e-mail address":      regexp.MustCompile(`[A-Za-z0-9._%+-]+@[A-Za-z0-9-]+\.[A-Za-z0-9.-]+`),
		"werfen":              regexp.MustCompile(`(?i)werfen`),
		"Atlassian API token": regexp.MustCompile(`ATATT[A-Za-z0-9_=-]{8,}|ATCTT[A-Za-z0-9_=-]{8,}`),
		"Authorization value": regexp.MustCompile(`(?i)(basic|bearer) [A-Za-z0-9+/=._-]{16,}`),
		"avatar service URL":  regexp.MustCompile(`(?i)gravatar|atl-paas|avatar-management|bytebucket\.org/ravatar`),
		"Atlassian site":      regexp.MustCompile(`(?i)[a-z0-9-]+\.atlassian\.net`),
	}
	nonASCIILetter   = regexp.MustCompile(`[^\x00-\x7F]`)
	uuidPattern      = regexp.MustCompile(`(?i)[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}`)
	fakeUUID         = regexp.MustCompile(`^00000000-0000-4000-[89]000-\d{12}$`)
	accountIDPattern = regexp.MustCompile(`"account_id":\s*"([^"]*)"`)
	fakeAccountID    = regexp.MustCompile(`^000000:00000000-0000-4000-9000-\d{12}$`)
)

// scrubbedFixtureDirs are the committed Bitbucket fixtures that must not
// leak real data.
var scrubbedFixtureDirs = []string{prReviewFixtures, largePRFixtures,
	"../../internal/workflow/testdata/triage-pr-comments", "../../internal/workflow/testdata/pr-review-context",
	"../../internal/workflow/testdata/diagnose-pipeline-failure"}

func TestTokenBudget_FixturesAreScrubbed(t *testing.T) {
	for _, dir := range scrubbedFixtureDirs {
		checkScrubbed(t, dir)
	}
}

func checkScrubbed(t *testing.T, dir string) {
	t.Helper()
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range entries {
		data, err := os.ReadFile(filepath.Join(dir, e.Name()))
		if err != nil {
			t.Fatal(err)
		}
		text := string(data)
		if strings.HasSuffix(e.Name(), ".json") {
			text += "\n" + decodedStrings(t, e.Name(), data)
		}
		for what, re := range leakPatterns {
			if m := re.FindString(text); m != "" {
				t.Errorf("%s contains a %s: %q", e.Name(), what, m)
			}
		}
		for _, secret := range []string{os.Getenv("BITBUCKET_TOKEN"), os.Getenv("BITBUCKET_USERNAME")} {
			if len(secret) >= 4 && strings.Contains(text, secret) {
				t.Errorf("%s contains a configured Bitbucket credential", e.Name())
			}
		}
		for _, r := range nonASCIILetter.FindAllString(text, -1) {
			if unicode.IsLetter([]rune(r)[0]) {
				t.Errorf("%s contains non-ASCII text that was not rewritten: %q", e.Name(), r)
				break
			}
		}
		for _, u := range uuidPattern.FindAllString(text, -1) {
			if !fakeUUID.MatchString(u) {
				t.Errorf("%s contains a UUID that is not a scrubbed placeholder: %s", e.Name(), u)
			}
		}
		for _, m := range accountIDPattern.FindAllStringSubmatch(text, -1) {
			if !fakeAccountID.MatchString(m[1]) {
				t.Errorf("%s contains an account id that is not a scrubbed placeholder: %s", e.Name(), m[1])
			}
		}
	}
}

// decodedStrings returns every string in a JSON file, HTML-unescaped, so
// leak patterns also see text hidden in character references.
func decodedStrings(t *testing.T, name string, data []byte) string {
	t.Helper()
	var v any
	if err := json.Unmarshal(data, &v); err != nil {
		t.Fatalf("%s: %v", name, err)
	}
	var sb strings.Builder
	var walk func(any)
	walk = func(v any) {
		switch v := v.(type) {
		case string:
			sb.WriteString(html.UnescapeString(v) + "\n")
		case []any:
			for _, e := range v {
				walk(e)
			}
		case map[string]any:
			for _, e := range v {
				walk(e)
			}
		}
	}
	walk(v)
	return sb.String()
}
