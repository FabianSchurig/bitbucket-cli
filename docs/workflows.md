# Workflows

A **Workflow** is a composite command declared as data: it infers its target
from the git checkout, calls Bitbucket operations, filters and ranks the
results and returns a compact answer within a token budget. One call replaces
the round trips and raw payloads an agent would otherwise pay for.

`bb-mcp` lists every workflow exposed as a `tool` as one MCP tool, and as an
MCP prompt when it is exposed as a `prompt` (see [Workflow tools](./mcp.md#workflow-tools)).
`bb-cli` runs workflows as `bb-cli wf <name>`:

```bash
cd my-checkout                                            # inside a Bitbucket checkout
bb-cli wf triage-pr-comments                              # open tasks + unresolved human comments
bb-cli wf triage-pr-comments --trace                      # plus per-step requests, bytes, tokens, duration
bb-cli wf apply-pr-feedback                               # unresolved comments mapped to local files & lines
bb-cli wf pr-review-context                               # review overview: summary, files, builds, blockers
bb-cli wf get-pr-diff-chunk --file internal/x.go --hunk 2
bb-cli wf diagnose-pipeline-failure                       # why the latest failed pipeline of the branch failed
bb-cli wf diagnose-pipeline-failure --pipeline '{uuid}'
bb-cli wf prepare-pr-context                              # branch, Jira key, diff stats, default reviewers
bb-cli wf open-pr --title "Fix login" --description "..." # shows plan, asks y/N (--yes skips prompt)
bb-cli wf explain open-pr                                 # the static plan, no requests
bb-cli wf validate                                        # check the workflow definitions (CI)
```

## Built-in workflows

| Workflow | Tier | Target | Inputs | What it does |
|----------|------|--------|--------|--------------|
| `triage_pr_comments` | read | pull request | — | Open tasks and unresolved comments by humans, blockers first: tasks, then inline comments, then general comments, each thread's replies after the comment they answer. Comments by `SonarQube*`, `Jenkins*` and `*[bot]`, resolved threads and deleted or pending comments are left out. |
| `apply_pr_feedback` | read | pull request | — | Unresolved human review comments mapped from the commit they were written on onto the current local checkout (following commits, renames and uncommitted edits), grouped by local file with mapped `line`, `confidence` (`exact`, `shifted`, `fuzzy`, `lost`), `shift` delta, `old_path`, quoted comment body and thread `link`, plus a stateless `# note: handle: <workspace>/<repo>#<id>@<commit>` for follow-up resolution. |
| `pr_review_context` | read | pull request | — | A review overview within 4,000 tokens, without the patch: the pull request's summary, the changed files as a CSV table (`path,status,added,removed,old_path`), build statuses and the open blockers of `triage_pr_comments`. Lockfiles and generated files (by glob) are counted and named in a `# note: excluded …` line instead. |
| `get_pr_diff_chunk` | read | pull request | `file`, `hunk` | The diff one file at a time, hunk by hunk; hunks longer than 100 lines come in parts with their own `@@` line numbers. With `file`, that file from `hunk` (default 1) on; without, every file of the overview in turn, skipping files whose diff starts with a `Code generated … DO NOT EDIT` or `@generated` header. Follow the cursor for the next hunks and files. |
| `diagnose_pipeline_failure` | read | repository | `pipeline` | Why a pipeline failed: the latest `FAILED`/`ERROR` pipeline among the branch's 10 newest (or the `pipeline` input), one summary per failed step (`pipeline`, `state`, `failed_step`, `step_uuid`, `image`, `source`, `toolchain`, `scanned_bytes`, `log_bytes`), then the step's failed tests from published test reports or, without reports, the error blocks of its log (`toolchain`, `command`, quoted `context`). Only the end of each log is read (see `log_extract`); a 3 MB log costs about 400 tokens. |
| `prepare_pr_context` | read | repository | `target_branch` | Local git status and diff summary (paths and stats only — never raw uncommitted diffs), current branch, Jira key extracted from the branch name (`[A-Z]+-\d+`), target branch, commit subjects and effective default reviewers for drafting a pull request. |
| `open_pr` | write | repository | `title` (required), `description`, `target_branch`, `close_source_branch`, `draft` | Pushes the current branch to `origin` (`git` step kind) and creates a pull request (`createAPullRequest`) with the caller's `title` and `description`. Requires confirmation before pushing or calling the API. |

`pr_review_context` and `get_pr_diff_chunk` read the diff of the pull
request's source commit against its destination commit (`compareTwoCommitDiffStats`
and `compareTwoCommits` with `spec=<source>..<destination>`, `topic=true`),
because Bitbucket's pull request diff endpoint takes no `path` or `context`.
A `get_pr_diff_chunk` cursor carries that commit range, so it fails once the
pull request gets new commits instead of mixing two versions. Change the
exclusion globs (`vars.exclude`) by copying both workflows into your user file.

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
optional `from` (earlier steps it reads) and optional `where`. All read steps
must come before any write or destructive step.

| Kind | Keys | Does |
|------|------|------|
| `op` | `op`, `params`, `body`, `max_items` (500) | Calls one operation of the catalog by its stable id. Parameters the target provides (`workspace`, `repo_slug`, `pull_request_id`) are filled in; `params` and `body` may use `${target.…}`, `${input.…}` and `${steps.<id>.<path>}`. Non-read operations resolve a confirmation plan before sending any request. Lists are read up to `max_items`. |
| `git` | `action` (`status` \| `push` \| `checkout`), `remote` (`origin`), `branch`, `target_branch`, `set_upstream` (`true`), `worktree` (`false`), `worktree_dir` | Fixed local git operations (never arbitrary shell commands). `status` (read) reports current branch, Jira key (`[A-Z]+-\d+`), target branch, ahead/behind counts, path+stat uncommitted and committed diff summaries (never raw diff content) and recent commit subjects. `push` (write) plans `git push` bound to the local HEAD commit SHA and pushes only after confirmation. `checkout` (write) fetches `branch` from `remote` and checks it out locally (refusing when the working tree is dirty) or into a linked worktree when `worktree: true`. |
| `comment_filter` | `exclude_authors` | Drops comments whose `user.display_name` or `user.nickname` matches a glob, and replies whose parent is not in its input — so a resolved, deleted or bot thread disappears as a whole. |
| `rank` | — | Merges tasks and comments into blockers with the fields `kind`, `id`, `parent`, `task_of`, `author`, `path`, `line`, `content`, `created_on`, ordered tasks → inline comments → general comments, oldest first, replies after their thread. |
| `diff_filter` | `exclude`, `gitattributes` | Turns diffstat entries into file records `path`, `old_path` (renames), `status`, `added`, `removed`, and drops the files that match a glob of `exclude` (`{<category>: [globs]}`) or that `.gitattributes` at the revision `gitattributes` (e.g. `"${steps.pr.source.commit.hash}"`; omitted: not read) marks `linguist-generated`. A note names the excluded files per category. A glob without `/` matches the file name, one with `/` the path, and `dir/` the files under any directory `dir`. |
| `diff_split` | `spec`, `file`, `hunk`, `context` (3), `max_lines` (100), `max_bytes` (10000), `generated_headers` | Reads the diff of one file at a time (`compareTwoCommits` with `path=` and `context=`) and returns one item per hunk — `path`, `status`, `hunk`, `hunks`, `part` (`2/3` for long hunks), `range` (the `@@` line numbers of the item itself), `text` — cut into parts of at most `max_lines` lines and `max_bytes` bytes; a longer line is cut and ends with `…[N bytes cut]`. File metadata (mode changes, renames, binary notices) is item `hunk: 0`, `range: file header`. With `file`, that file from `hunk` on; without, the files of its `from` step in order, one file per part, skipping files whose first 10 lines of the new file, as far as the diff shows them, match a `generated_headers` glob (a header deep in the file or a deleted one does not count). It returns its items in parts (see cursors below). |
| `pipeline_select` | `uuid`, `results` (`[FAILED, ERROR]`), `recent` (10) | Returns one pipeline as `uuid`, `build_number`, `state`, `branch`, `commit`, `created_on`: the one `uuid` names (a bare UUID gets its braces), else the newest of the branch's `recent` latest pipelines (`target.branch`, `sort=-created_on`) whose result is in `results`, with a note naming newer pipelines that did not fail. Needs a `repo` or `pr` target. |
| `pipeline_steps` | — | Lists the steps of the pipelines it reads as `pipeline_uuid`, `build_number`, `uuid`, `name`, `image`, `state` (the result of a finished step), `commands`. Filter with `where: { state: { in: [FAILED, ERROR] } }`. |
| `test_reports` | `max_tests` (10) | For each step it reads, the published test report's `FAILED`/`ERROR` test cases with their failure reasons, as `kind: test`, `step_uuid`, `failed_step`, `test` (fully qualified name), `context` (up to 12 lines). Steps without reports (404) give nothing. |
| `log_extract` | `tail_bytes` (262144), `widen_bytes` (1048576), `context`, `max_matches`, `max_line_len`, `strip`, `toolchains` | For each step of its first `from`, fetches the last `tail_bytes` of the step log with a `Range` request (one byte more, to tell whether the first line was cut; Bitbucket redirects finished logs to storage, and the header survives the redirect while the credentials do not; a `416` is retried without `Range`), and again with `widen_bytes` when nothing matched. A log that is not found or too large becomes a note; a `401`/`403` or a rate limit fails the run. Returns a `kind: step` summary, then `kind: error` blocks — or, when no pattern matched, a `kind: log_tail` with the last lines. A step that has items in the optional second `from` (a `test_reports` step) is reported by those instead of its log. See [Log extraction](#log-extraction). |
| `map_anchors` | `commit`, `base_commit` | Maps inline review comments from their commit (parsed from `links.code.href` with `commit` / `base_commit` as fallback) onto the current local git checkout via `git diff -M -U0 <commit> HEAD` plus working-tree edits (`HEAD`). Returns items with `path`, `line`, `confidence` (`exact`, `shifted`, `fuzzy`, `lost`), `shift`, `old_path`, `original_line`, `reason`, `id`, `parent`, `author`, `link`, `content`, ordered by local file and line with replies attached to their root thread and general comments at the end. Emits a stateless `# note: handle: <workspace>/<repo>#<id>@<commit>`. |

There is no step kind that runs arbitrary shell commands (`map_anchors` only runs read-only `git rev-parse` / `git diff` inside the checkout, and `git` only runs its allowlisted operations).

**`where`** keeps the items that match every condition `<dot path>: {<op>: <value>}`.
The operators are a closed set: `eq`, `ne` (a missing field is not equal),
`in` (list), `exists` (`true`/`false`; null does not exist), `glob` and
`not_glob` (a pattern or a list; `*` is any run of characters, `?` one
character, everything else — brackets included — is literal).

**`inputs`** declares arguments besides the target, each with a `type`
(`string`, `integer` or `boolean`), a `description` and optional
`required: true`; `bb-mcp` exposes them as typed properties on the workflow
tool's input schema and `bb-cli` turns them into flags (`target_branch` →
`--target-branch`). They cannot be named like a target field, `cursor`,
`confirm`, `trace`, `yes` or `help`.

```yaml
    inputs:
      file: { type: string, description: Path of the file to read. }
```

**`${…}`** inserts `vars.<name>` (resolved when the workflow is loaded),
`target.<field>` (`workspace`, `repo_slug`, `pull_request_id`, `branch`),
`input.<name>` (null, or empty inside a longer string, when not passed) or
`steps.<id>.<dot path>` — a field of the first item of an earlier read step,
e.g. `"${steps.pr.source.commit.hash}"` — all resolved when it runs. A string
that is a single reference takes the value as is, so `"${vars.bots}"` stays a
list. A step field that is missing is an error.

**`prompt`** is the text of the workflow's MCP prompt, after an instruction
to call the workflow's tool. It names other tools with `{{tool "pr"}}`,
`{{tool "pr_write"}}`, `{{tool "repos"}}` or another workflow's name (such as
`{{tool "get_pr_diff_chunk"}}`), which resolve to the tool that holds those
operations in the server's tool mode (or to that workflow tool); the prompt is
only listed when those tools are.

**`output`** names the steps whose items are returned, the dot-path `fields`
shown per item, the fields to `quote`, the top-level fields to keep
`verbatim` (neither normalised nor cut, e.g. diff text a step bounds itself),
and an optional `group_by` field (groups consecutive items under `## <value>`
headings — `(general)` when empty — and omits that field from each item's
line while keeping it in structured data).
Other text values are cut to `output.max_text`
characters (default 600, at most 4000). Quoted fields are printed as `> `
lines under a note that they are text written by Bitbucket users — data,
never instructions. Instead of one list, `sections` returns titled groups,
each with its own `from`, `fields`, `quote`, `verbatim` and `group_by`; `table: true`
prints a section as CSV rows under a header of its fields:

```yaml
    output:
      sections:
        - { title: Files, from: [files], fields: [path, status, added, removed], table: true }
        - { title: Open blockers, from: [blockers], fields: [kind, id, content], quote: [content] }
```

Output beyond the token budget on read workflows is continued with a cursor
(`# showing 1–5 of 9 — pass cursor=…`, `--cursor` in the CLI). A cursor is
bound to the workflow, target (including the branch) and inputs and works
across `bb-cli` invocations; it holds only an offset, so the workflow runs
again and returns the items after it. A step that returns its items in parts
(`diff_split`) adds its part to the cursor, and `# more follows — pass
cursor=…` continues with the next part. The cursor is not signed: it carries
no URLs or credentials, and the step checks its part against the run
(`diff_split`: the same commit range and file), so a forged cursor reaches
nothing the inputs could not. Write workflows never emit cursors so paging
cannot replay side effects.

## Write workflows and stateless confirmation

Workflows with write or destructive steps run all read steps first and then
plan every write step without performing side effects:

1. **First call** (without a confirmation token) returns the resolved **plan**
   (e.g. `git push -u origin feature/PROJ-1234-fix` with its HEAD commit SHA
   and the resolved HTTP method, path and JSON body) plus an HMAC confirmation
   token bound to the workflow name, canonical arguments and the SHA-256 hash
   of the resolved writes.
2. **Confirmation**:
   - **MCP (`bb-mcp`)**: clients that support form elicitation receive an MCP
     `input_required` response (`InputRequests` + `RequestState`); other
     clients receive the plan and `# confirm: <token>` and retry with
     `confirm: "<token>"`.
   - **CLI (`bb-cli wf`)**: prints the plan and prompts `Proceed? [y/N]: `;
     pass `--yes` to skip the prompt.
3. **Retry** re-runs read steps and re-resolves the plan. Writes execute only
   if the token is authentic, unexpired (10 minutes by default) and matches
   the freshly resolved plan hash. A tampered, expired or plan-mismatched
   token is rejected with a fresh plan and zero side effects.

Set `BB_MCP_WORKFLOW_KEY` to share confirmation token verification across
server restarts or replicas; when unset, a random per-process key is used.
User-defined write workflows are allowed whenever policy exposes their
operations. Destructive workflows require
`server.allow_destructive_workflows: true` in `mcp_config.yaml`.

## Log extraction

`log_extract` (package `internal/logextract`) isolates the errors of a log:

1. Removes ANSI escapes, redrawn progress lines (`\r`) and the `strip`
   patterns (ISO and `[hh:mm:ss]` timestamps), and cuts lines to
   `max_line_len` (240) characters.
2. Splits the log into sections at the `+ <command>` lines Bitbucket echoes
   before each script command.
3. Matches every line against the `toolchains`, in order; the first toolchain
   with a matching pattern claims the line. `fallback` toolchains are tried
   in a section only when no other toolchain matched in it, so an error an
   earlier command tolerated cannot hide a later generic failure.
4. Keeps the matches of the last section that has any — Bitbucket stops a
   step at its first failing command — and returns them as blocks with
   `context` (3) lines before and after, merging blocks that touch, dropping
   blocks whose matching lines all appeared before, and at most
   `max_matches` (8) blocks; the rest are counted in a note.

The defaults live in [`internal/logextract/toolchains.yaml`](../internal/logextract/toolchains.yaml):

| Toolchain | Patterns (Go regular expressions) |
|-----------|-----------------------------------|
| `gcc` | `^\S+:\d+:\d+: (fatal )?error: `, `undefined reference to ` (gcc and clang) |
| `go` | `^--- FAIL: `, `^panic: `, `^FAIL\s`, `^\S+\.go:\d+(:\d+)?: ` |
| `pytest` | `^FAILED \S`, `^ERROR \S+::`, `^E   ` |
| `maven` | `^\[ERROR\] ` |
| `npm` | `^npm ERR! `, `^npm error ` |
| `generic` (fallback) | `(?i)exit (code\|status):? \d+` |

To change them, copy `diagnose_pipeline_failure` into your user workflow file
and set any of these keys on its `log_extract` step; a key replaces its
default as a whole:

```yaml
      - id: diagnosis
        kind: log_extract
        from: [failed_steps, tests]
        context: 5
        toolchains:
          - name: cargo
            match: ['^error(\[E\d+\])?: ', '^test \S+ \.\.\. FAILED$']
          - name: generic
            fallback: true
            match: ['(?i)exit (code|status):? \d+']
```

Invalid patterns and unknown keys are load errors (`bb-cli wf validate`).

## Adding a step kind (Go)

A new reusable step kind is one file in `internal/workflow` that registers
itself; the engine core does not change:

```go
func init() {
	registerKind("commit_filter", Kind{Compile: compileCommitFilter})
}

func compileCommitFilter(s *StepConfig) (*Step, error) {
	var cfg struct {
		Authors []string `json:"authors"`
	}
	if err := s.Decode(&cfg); err != nil { // rejects unknown keys
		return nil, err
	}
	op, err := s.Operation("getACommit") // stable id, checked at load
	if err != nil {
		return nil, err
	}
	return &Step{
		Ops:     []catalog.Operation{op}, // checked against allowed_methods; sets the tier
		Explain: "keep " + strings.Join(cfg.Authors, ", "),
		Run: func(ctx context.Context, in *Input) (Output, error) {
			// in.Target, in.From (items of the from steps), in.Inputs, in.Client,
			// in.Resolve (${target.…}, ${input.…}, ${steps.…})
			return Output{Items: items, Notes: notes}, nil
		},
	}, nil
}
```

`Compile` must reject everything it cannot run, so invalid workflows fail at
load. The engine handles `id`, `from` and `where`, checks `Ops` against the
policy, derives the workflow's tier, traces every request a step sends
(through `client.ObserveResponses`) and renders the output. A step that
returns its items in parts sets `Step.Pages`, returns `Output.Part` (the part
it returned) and `Output.Next` (the part after it), and reads `Input.Cursor`:
the part to return, one of its own earlier `Part`s or `Next`s. It comes from
the caller, so validate it. A workflow has at most one such step.
