package workflow_test

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/FabianSchurig/bitbucket-cli/internal/catalog"
	"github.com/FabianSchurig/bitbucket-cli/internal/config"
	"github.com/FabianSchurig/bitbucket-cli/internal/workflow"
)

// validWorkflow is a user workflow; tests replace parts of it.
const validWorkflow = `
workflows:
  open_comments:
    description: Unresolved comments.
    target: pr
    expose: [cli]
    vars: { bots: ["*[bot]"] }
    steps:
      - id: comments
        op: listCommentsOnAPullRequest
        where: { resolution: { exists: false } }
      - id: human
        kind: comment_filter
        from: comments
        exclude_authors: "${vars.bots}"
    output: { from: [human], fields: [id, content.raw], quote: [content.raw] }
`

func build(yaml string, policy *config.Config) (*workflow.Engine, error) {
	defs, err := workflow.Parse([]byte(yaml), "user.yaml")
	if err != nil {
		return nil, err
	}
	return workflow.New(defs, workflow.Deps{Catalog: catalog.Default(), Policy: policy})
}

func TestNew_ValidUserWorkflow(t *testing.T) {
	e, err := build(validWorkflow, config.DefaultConfig())
	if err != nil {
		t.Fatal(err)
	}
	specs := e.List()
	if len(specs) != 1 || specs[0].Name != "open_comments" || specs[0].Tier != catalog.TierRead || specs[0].Tokens != workflow.DefaultTokens {
		t.Errorf("List() = %+v", specs)
	}
	if len(specs[0].Ops) != 2 || specs[0].Ops[0].ID != "listCommentsOnAPullRequest" || specs[0].Ops[1].ID != "listPullRequests" {
		t.Errorf("Ops = %v, want the step's operation and target inference", specs[0].Ops)
	}
	if got := specs[0].Steps[0].Where; len(got) != 1 || got[0] != "resolution exists false" {
		t.Errorf("where = %v", got)
	}
	if got := specs[0].Steps[1].Explain; !strings.Contains(got, "exclude authors *[bot]") {
		t.Errorf("explain = %q", got)
	}
}

func TestNew_LoadErrors(t *testing.T) {
	getOnly := mustPolicy(t, `server: { allowed_methods: ["POST"] }`)
	tests := []struct {
		name    string
		old     string
		new     string
		policy  *config.Config
		wantErr string
	}{
		{
			name:    "unknown operation id",
			old:     "op: listCommentsOnAPullRequest",
			new:     "op: listPullRequestComments",
			wantErr: `workflow open_comments (user.yaml): step comments: unknown operation id "listPullRequestComments" (not in the operation catalog, see schema/operation-ids.json)`,
		},
		{
			name:    "dangling step reference",
			old:     "from: comments",
			new:     "from: coments",
			wantErr: `workflow open_comments (user.yaml): step human: from: "coments" is not an earlier step`,
		},
		{
			name:    "dangling output reference",
			old:     "from: [human]",
			new:     "from: [humans]",
			wantErr: `workflow open_comments (user.yaml): output.from: "humans" is not a step`,
		},
		{
			name:    "dangling variable reference",
			old:     `"${vars.bots}"`,
			new:     `"${vars.robots}"`,
			wantErr: `workflow open_comments (user.yaml): step human: ${vars.robots}: no such variable in vars`,
		},
		{
			name:    "target field the target does not provide",
			old:     "target: pr",
			new:     "target: repo",
			wantErr: `step comments: operation listCommentsOnAPullRequest needs parameter pull_request_id, which neither params nor the "repo" target provide`,
		},
		{
			name:    "unknown workflow key",
			old:     "description:",
			new:     "descripton:",
			wantErr: "user.yaml: yaml: unmarshal errors:\n  line 4: field descripton not found in type workflow.Def",
		},
		{
			name:    "unknown step key",
			old:     "exclude_authors:",
			new:     "exclude_author:",
			wantErr: `step human: unknown key "exclude_author" (valid: id, kind, from, where, exclude_authors)`,
		},
		{
			name:    "unknown operation parameter",
			old:     "op: listCommentsOnAPullRequest",
			new:     "op: listCommentsOnAPullRequest\n        params: { sort: -created_on }",
			wantErr: `step comments: operation listCommentsOnAPullRequest has no parameter "sort" (valid: page, pagelen, pull_request_id, repo_slug, workspace)`,
		},
		{
			name:    "parameter value of the wrong type",
			old:     "op: listCommentsOnAPullRequest",
			new:     "op: listCommentsOnAPullRequest\n        params: { pagelen: banana }",
			wantErr: `step comments: params.pagelen: expected an integer, got "banana"`,
		},
		{
			name:    "empty path parameter",
			old:     "op: listCommentsOnAPullRequest",
			new:     "op: listCommentsOnAPullRequest\n        params: { repo_slug: \"\" }",
			wantErr: "step comments: params.repo_slug: a path parameter must not be empty",
		},
		{
			name:    "unknown predicate operator",
			old:     "exists: false",
			new:     "like: none",
			wantErr: `step comments: where resolution: unknown operator "like" (valid: eq, ne, in, exists, glob, not_glob)`,
		},
		{
			name:    "unknown kind",
			old:     "kind: comment_filter",
			new:     "kind: shell",
			wantErr: `step human: unknown kind "shell" (valid: comment_filter, diff_filter, diff_split, git, log_extract, map_anchors, op, pipeline_select, pipeline_steps, rank, test_reports)`,
		},
		{
			name:    "step disallowed by allowed_methods",
			policy:  getOnly,
			wantErr: `workflow open_comments (user.yaml): step comments: operation listCommentsOnAPullRequest uses GET, which is not allowed by server.allowed_methods`,
		},
		{
			name:    "from write step",
			old:     "op: listCommentsOnAPullRequest",
			new:     "op: createACommentOnAPullRequest",
			wantErr: `step human: from: "comments" is a write step; steps may only read from earlier read steps`,
		},
		{
			name:    "read step after write step",
			old:     "      - id: comments\n        op: listCommentsOnAPullRequest\n        where: { resolution: { exists: false } }\n      - id: human\n        kind: comment_filter\n        from: comments\n        exclude_authors: \"${vars.bots}\"",
			new:     "      - id: write_step\n        op: createACommentOnAPullRequest\n      - id: human\n        op: listCommentsOnAPullRequest",
			wantErr: "step human: read step cannot follow write step write_step (all read steps must run before any write step)",
		},
		{
			name:    "unknown exposure",
			old:     "expose: [cli]",
			new:     "expose: [cli, slack]",
			wantErr: `expose: unknown value "slack" (valid: tool, prompt, cli)`,
		},
		{
			name:    "prompt exposure without prompt",
			old:     "expose: [cli]",
			new:     "expose: [prompt]",
			wantErr: "expose prompt needs a prompt",
		},
		{
			name:    "prompt that is not a template",
			old:     "expose: [cli]",
			new:     "expose: [cli]\n    prompt: '{{tool'",
			wantErr: "workflow open_comments (user.yaml): prompt: template: open_comments:1: unclosed action",
		},
		{
			name:    "quote outside fields",
			old:     "quote: [content.raw]",
			new:     "quote: [content.html]",
			wantErr: `output.quote: "content.html" is not one of the fields`,
		},
		{
			name:    "undeclared input",
			old:     `"${vars.bots}"`,
			new:     `"${input.author}"`,
			wantErr: "step human: ${input.author}: no such input in inputs",
		},
		{
			name:    "input of an unknown type",
			old:     "vars:",
			new:     "inputs: { author: { type: user, description: An author. } }\n    vars:",
			wantErr: `inputs.author: type must be string, integer or boolean, got "user"`,
		},
		{
			name:    "input named like a target field",
			old:     "vars:",
			new:     "inputs: { branch: { type: string, description: A branch. } }\n    vars:",
			wantErr: "inputs: branch is reserved (workspace, repo_slug, pull_request_id, branch, cursor, confirm, trace, yes, help)",
		},
		{
			name:    "input named like a bb-cli flag",
			old:     "vars:",
			new:     "inputs: { trace: { type: string, description: A trace. } }\n    vars:",
			wantErr: "inputs: trace is reserved",
		},
		{
			name:    "reference to a later step",
			old:     `"${vars.bots}"`,
			new:     `"${steps.human.user.display_name}"`,
			wantErr: "step human: ${steps.human.user.display_name}: expected ${steps.<earlier step id>.<dot path>}",
		},
		{
			name:    "sections next to from",
			old:     "output: { from: [human],",
			new:     "output: { sections: [{ title: Comments, from: [human], fields: [id] }], from: [human],",
			wantErr: "output: set either sections or from, fields, quote and verbatim",
		},
		{
			name:    "quoted table",
			old:     "output: { from: [human], fields: [id, content.raw], quote: [content.raw] }",
			new:     "output: { sections: [{ title: Comments, from: [human], fields: [id, content.raw], quote: [content.raw], table: true }] }",
			wantErr: "output.sections[0].quote: a table cannot quote fields",
		},
		{
			name:    "section without title",
			old:     "output: { from: [human], fields: [id, content.raw], quote: [content.raw] }",
			new:     "output: { sections: [{ from: [human], fields: [id] }] }",
			wantErr: "output.sections[0].title is required",
		},
		{
			name:    "nested verbatim field",
			old:     "quote: [content.raw] }",
			new:     "verbatim: [content.raw] }",
			wantErr: `output.verbatim: "content.raw" must be a top-level field`,
		},
		{
			name:    "max_text out of range",
			old:     "quote: [content.raw]",
			new:     "quote: [content.raw], max_text: 9000",
			wantErr: "output.max_text must be from 1 to 4000, got 9000",
		},
		{
			name:    "invalid toolchain pattern",
			old:     "kind: comment_filter\n        from: comments\n        exclude_authors: \"${vars.bots}\"",
			new:     "kind: log_extract\n        from: comments\n        toolchains: [{ name: cc, match: [\"(\"] }]",
			wantErr: "step human: toolchain cc: match[0]: error parsing regexp: missing closing ): `(`",
		},
		{
			name:    "unknown toolchain key",
			old:     "kind: comment_filter\n        from: comments\n        exclude_authors: \"${vars.bots}\"",
			new:     "kind: log_extract\n        from: comments\n        toolchains: [{ name: cc, patterns: [error] }]",
			wantErr: `step human: toolchains: json: unknown field "patterns" (each is {name, match, fallback})`,
		},
		{
			name:    "log_extract widen smaller than tail",
			old:     "kind: comment_filter\n        from: comments\n        exclude_authors: \"${vars.bots}\"",
			new:     "kind: log_extract\n        from: comments\n        tail_bytes: 2048\n        widen_bytes: 1024",
			wantErr: "step human: widen_bytes must be from tail_bytes (2048) to 16777216, got 1024",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			policy := tt.policy
			if policy == nil {
				policy = config.DefaultConfig()
			}
			yaml := validWorkflow
			if tt.old != "" {
				if !strings.Contains(yaml, tt.old) {
					t.Fatalf("validWorkflow has no %q", tt.old)
				}
				yaml = strings.Replace(yaml, tt.old, tt.new, 1)
			}
			_, err := build(yaml, policy)
			if err == nil || !strings.Contains(err.Error(), tt.wantErr) {
				t.Errorf("err = %v\nwant it to contain %q", err, tt.wantErr)
			}
		})
	}
}

func mustPolicy(t *testing.T, yaml string) *config.Config {
	t.Helper()
	cfg, err := config.Parse([]byte(yaml))
	if err != nil {
		t.Fatal(err)
	}
	return cfg
}

func TestNew_EmbeddedWorkflowDisallowedByPolicyIsDisabled(t *testing.T) {
	e, err := workflow.New(workflow.Embedded(), workflow.Deps{
		Catalog: catalog.Default(),
		Policy:  mustPolicy(t, `server: { allowed_methods: ["POST"] }`),
	})
	if err != nil {
		t.Fatal(err)
	}
	byName := map[string]workflow.Spec{}
	for _, s := range e.List() {
		byName[s.Name] = s
	}
	if len(byName) != 7 {
		t.Fatalf("List() = %+v, want all 7 embedded workflows", byName)
	}
	for _, readWF := range []string{"apply_pr_feedback", "diagnose_pipeline_failure", "get_pr_diff_chunk", "pr_review_context", "prepare_pr_context", "triage_pr_comments"} {
		if s, ok := byName[readWF]; !ok || len(s.Expose) != 0 {
			t.Fatalf("%s = %+v, want it exposed nowhere", readWF, s)
		}
		if _, err := e.Run(t.Context(), readWF, workflow.Args{}); err == nil || !strings.Contains(err.Error(), "is disabled") {
			t.Errorf("Run of disabled %s: err = %v", readWF, err)
		}
	}
	if s, ok := byName["open_pr"]; !ok || len(s.Expose) == 0 {
		t.Fatalf("open_pr = %+v, want it still enabled under POST-only policy", s)
	}
}

func writeFile(t *testing.T, dir, name, content string) string {
	t.Helper()
	path := filepath.Join(dir, name)
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
	return path
}

func names(t *testing.T, defs workflow.Defs) []string {
	t.Helper()
	e, err := workflow.New(defs, workflow.Deps{Catalog: catalog.Default()})
	if err != nil {
		t.Fatal(err)
	}
	var out []string
	for _, s := range e.List() {
		out = append(out, s.Name+":"+strings.Join(s.Expose, "+"))
	}
	return out
}

func TestLoad_UserReplacesByNameAndAdds(t *testing.T) {
	dir := t.TempDir()
	user := writeFile(t, dir, "user.yaml", validWorkflow+strings.ReplaceAll(strings.TrimPrefix(validWorkflow, "\nworkflows:\n"), "open_comments", "triage_pr_comments"))
	defs, err := workflow.Load(workflow.Sources{User: user, Repo: filepath.Join(dir, "missing.yaml")})
	if err != nil {
		t.Fatal(err)
	}
	if got := names(t, defs); !slices.Equal(got, []string{"apply_pr_feedback:tool+prompt+cli", "diagnose_pipeline_failure:tool+cli", "get_pr_diff_chunk:tool+cli", "open_comments:cli", "open_pr:tool+cli", "pr_review_context:tool+prompt+cli", "prepare_pr_context:tool+cli", "triage_pr_comments:cli"}) {
		t.Errorf("workflows = %v", got)
	}
	if defs["triage_pr_comments"].Source != user || len(defs["triage_pr_comments"].Steps) != 2 {
		t.Errorf("triage_pr_comments was not replaced as a whole: %+v", defs["triage_pr_comments"])
	}
}

func TestLoad_RepoFileOnlyNarrows(t *testing.T) {
	dir := t.TempDir()
	load := func(repo string) (workflow.Defs, error) {
		return workflow.Load(workflow.Sources{Repo: writeFile(t, dir, "repo.yaml", repo)})
	}

	defs, err := load("workflows:\n  triage_pr_comments: { expose: [cli], budget: { tokens: 1000 } }\n")
	if err != nil {
		t.Fatal(err)
	}
	if got := names(t, defs); !slices.Contains(got, "triage_pr_comments:cli") || defs["triage_pr_comments"].Budget.Tokens != 1000 {
		t.Errorf("narrowed workflows = %v, budget %d", got, defs["triage_pr_comments"].Budget.Tokens)
	}

	defs, err = load("workflows:\n  triage_pr_comments: { enabled: false }\n")
	if err != nil {
		t.Fatal(err)
	}
	if got := names(t, defs); !slices.Contains(got, "triage_pr_comments:") {
		t.Errorf("disabled workflow = %v, want triage_pr_comments defined and exposed nowhere", got)
	}

	for repo, wantErr := range map[string]string{
		"workflows:\n  mine: { enabled: true }\n":                          `unknown workflow "mine" (a repository file cannot add workflows)`,
		"workflows:\n  triage_pr_comments: { expose: [cli, slack] }\n":     `expose "slack" widens the workflow`,
		"workflows:\n  triage_pr_comments: { budget: { tokens: 9000 } }\n": "budget.tokens must be from 1 to 3000",
		"workflows:\n  triage_pr_comments: { steps: [] }\n":                "a repository file may only set enabled, expose and budget",
		"workflows:\n  triage_pr_comments: { vars: { bots: [] } }\n":       "a repository file may only set enabled, expose and budget",
	} {
		if _, err := load(repo); err == nil || !strings.Contains(err.Error(), wantErr) {
			t.Errorf("repo file %q: err = %v, want %q", repo, err, wantErr)
		}
	}
}

func TestList_SortedByName(t *testing.T) {
	yaml := validWorkflow + strings.ReplaceAll(strings.TrimPrefix(validWorkflow, "\nworkflows:\n"), "open_comments", "a_comments")
	defs, err := workflow.Parse([]byte(yaml), "user.yaml")
	if err != nil {
		t.Fatal(err)
	}
	defs["triage_pr_comments"] = workflow.Embedded()["triage_pr_comments"]
	if got := names(t, defs); !slices.Equal(got, []string{"a_comments:cli", "open_comments:cli", "triage_pr_comments:tool+prompt+cli"}) {
		t.Errorf("List() = %v", got)
	}
}

func TestNew_DefaultExposure(t *testing.T) {
	e, err := build(strings.Replace(validWorkflow, "    expose: [cli]\n", "", 1), config.DefaultConfig())
	if err != nil {
		t.Fatal(err)
	}
	if got := e.List()[0].Expose; !slices.Equal(got, []string{workflow.ExposeTool, workflow.ExposeCLI}) {
		t.Errorf("Expose = %v, want tool and cli", got)
	}
}
