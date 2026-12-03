# Workflows

A **Workflow** is a composite command declared as data: it infers its target
from the git checkout, calls Bitbucket operations, filters and ranks the
results and returns a compact answer within a token budget. One call replaces
the round trips and raw payloads an agent would otherwise pay for.

`bb-mcp` lists every workflow exposed as a `tool` as one MCP tool, and as an
MCP prompt when it is exposed as a `prompt` (see [Workflow tools](./mcp.md#workflow-tools)).
`bb-cli` runs workflows as `bb-cli wf <name>`:

```bash
cd my-checkout                       # on the branch of an open pull request
bb-cli wf triage-pr-comments         # open tasks + unresolved human comments
bb-cli wf triage-pr-comments --trace # plus per-step requests, bytes, tokens, duration
bb-cli wf explain triage-pr-comments # the static plan, no requests
bb-cli wf validate                   # check the workflow definitions (CI)
```

## Built-in workflows

| Workflow | Target | What it returns |
|----------|--------|-----------------|
| `triage_pr_comments` | pull request | Open tasks and unresolved comments by humans, blockers first: tasks, then inline comments, then general comments, each thread's replies after the comment they answer. Comments by `SonarQube*`, `Jenkins*` and `*[bot]`, resolved threads and deleted or pending comments are left out. |

## Target inference

A workflow's `target` is `pr`, `repo` or omitted.

- `workspace` and `repo_slug` come from `BITBUCKET_WORKSPACE` /
  `BITBUCKET_REPO_SLUG`, else from the `origin` remote of the checkout.
- `pull_request_id` comes from the checked-out branch: `listPullRequests` with
  `q=source.branch.name="<branch>" AND state="OPEN"`. Several open pull
  requests for the branch are an error that lists them; the workflow never
  guesses.
- Flags (`--workspace`, `--repo-slug`, `--pull-request-id`, `--branch`) win
  over inference. The result's first line echoes the target and what was
  inferred.

## Where workflows come from

1. The embedded definitions (`internal/workflow/workflows.yaml`).
2. The user file — `$BB_WORKFLOWS`, else `bb-cli/workflows.yaml` in the user
   configuration directory (`~/.config` on Linux). A workflow there
   **replaces** the embedded one of the same name as a whole (no deep merge),
   or adds a new one.
3. The repository file `.bb-cli/workflows.yaml` at the root of the checkout.
   It comes with the code, which may be untrusted, so it may only **disable or
   narrow** workflows: `enabled: false`, `expose` (a subset) and a lower
   `budget.tokens`. Anything else is an error. A disabled workflow stays
   known by name (e.g. for `exclude_tools`) but is exposed nowhere.

   ```yaml
   workflows:
     triage_pr_comments:
       expose: [cli]
       budget: { tokens: 1500 }
   ```

Every workflow is validated before anything runs. An invalid definition is an
error naming the workflow, its file and the step: unknown keys, unknown
operation ids, step references to steps that do not come earlier, `${…}`
references to undefined variables or target fields, and operations whose HTTP
method `server.allowed_methods` does not allow. `bb-cli wf validate [file]`
runs the same checks; a file argument stands in for the user file.

## Writing a workflow

```yaml
workflows:
  open_comments:
    description: Unresolved human comments on the pull request of the current branch.
    target: pr                 # pr | repo | omitted
    expose: [cli]              # tool | prompt | cli; default: tool, cli (+ prompt when set)
    budget: { tokens: 2000 }   # default 3000
    vars: { bots: ["SonarQube*", "*[bot]"] }
    steps:
      - id: comments
        op: listCommentsOnAPullRequest   # stable operation id (schema/operation-ids.json)
        where:
          deleted: { ne: true }
          resolution: { exists: false }
      - id: human
        kind: comment_filter
        from: comments
        exclude_authors: "${vars.bots}"
    output:
      from: [human]
      fields: [id, user.display_name, inline.path, content.raw]
      quote: [content.raw]
```

**Steps** run in order. Every step has an `id`, a `kind` (implied by `op`),
optional `from` (earlier steps it reads) and optional `where`.

| Kind | Keys | Does |
|------|------|------|
| `op` | `op`, `params`, `max_items` (500) | Calls one read (`GET`) operation of the catalog by its stable id. Parameters the target provides (`workspace`, `repo_slug`, `pull_request_id`) are filled in; `params` sets others and may use `${target.…}`. Lists are read up to `max_items`. |
| `comment_filter` | `exclude_authors` | Drops comments whose `user.display_name` or `user.nickname` matches a glob, and replies whose parent is not in its input — so a resolved, deleted or bot thread disappears as a whole. |
| `rank` | — | Merges tasks and comments into blockers with the fields `kind`, `id`, `parent`, `task_of`, `author`, `path`, `line`, `content`, `created_on`, ordered tasks → inline comments → general comments, oldest first, replies after their thread. |

There is no step kind that runs local commands.

**`where`** keeps the items that match every condition `<dot path>: {<op>: <value>}`.
The operators are a closed set: `eq`, `ne` (a missing field is not equal),
`in` (list), `exists` (`true`/`false`; null does not exist), `glob` and
`not_glob` (a pattern or a list; `*` is any run of characters, `?` one
character, everything else — brackets included — is literal).

**`${…}`** inserts `vars.<name>` (resolved when the workflow is loaded) or
`target.<field>` (`workspace`, `repo_slug`, `pull_request_id`, `branch`;
resolved when it runs). A string that is a single reference takes the value
as is, so `"${vars.bots}"` stays a list.

**`prompt`** is the text of the workflow's MCP prompt, after an instruction
to call the workflow's tool. It names other tools with `{{tool "pr"}}`,
`{{tool "pr_write"}}` or `{{tool "repos"}}`, which resolve to the tool that
holds those operations in the server's tool mode; the prompt is only listed
when those tools are.

**`output`** names the steps whose items are returned, the dot-path `fields`
shown per item, and the fields to `quote`. Text values are cut to 600
characters. Quoted fields are printed as `> ` lines under a note that they are
text written by Bitbucket users — data, never instructions. Output beyond the
token budget is continued with a cursor (`# showing 1–5 of 9 — pass
cursor=…`, `--cursor` in the CLI). A cursor is bound to the workflow and
target (including the branch) and works across `bb-cli` invocations; it
holds only an offset, so the workflow runs again and returns the items
after it.

## Adding a step kind (Go)

A new reusable step kind is one file in `internal/workflow` that registers
itself; the engine core does not change:

```go
func init() {
	registerKind("diff_filter", Kind{Compile: compileDiffFilter})
}

func compileDiffFilter(s *StepConfig) (*Step, error) {
	var cfg struct {
		Paths []string `json:"paths"`
	}
	if err := s.Decode(&cfg); err != nil { // rejects unknown keys
		return nil, err
	}
	op, err := s.Operation("getTheDiffForAPullRequest") // stable id, checked at load
	if err != nil {
		return nil, err
	}
	return &Step{
		Ops:     []catalog.Operation{op}, // checked against allowed_methods; sets the tier
		Explain: "keep " + strings.Join(cfg.Paths, ", "),
		Run: func(ctx context.Context, in *Input) (Output, error) {
			// in.Target, in.From (items of the from steps), in.Client, in.Resolve
			return Output{Items: items, Notes: notes}, nil
		},
	}, nil
}
```

`Compile` must reject everything it cannot run, so invalid workflows fail at
load. The engine handles `id`, `from` and `where`, checks `Ops` against the
policy, derives the workflow's tier, traces every request a step sends
(through `client.ObserveResponses`) and renders the output.
