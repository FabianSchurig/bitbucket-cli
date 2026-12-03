# Domain Context: Bitbucket MCP Playbooks

This document defines the domain model and glossary for the Model Context Protocol (MCP) playbooks offered by the Bitbucket MCP server (`bb-mcp`).

## Glossary

### Playbook (Workflow prompt)
An MCP prompt registered by `bb-mcp` from a Workflow's `prompt` template that calls the workflow tool and guides an LLM through follow-up steps using MCP tools.
* A prompt names other tools through `{{tool "<key>"}}` (`pr`, `pr_write`, `repos`, or another workflow's name), which resolves to the registered tool name in the active tool mode, so a rendered prompt never mentions a tool that is missing from `tools/list`.
* A prompt is only listed if the effective configuration exposes its workflow tool and every tool it references.

### PR Reviewer prompt (`pr_review_context`)
The MCP prompt of the `pr_review_context` Workflow (formerly the `bitbucket_pr_reviewer` Playbook): it calls `pr_review_context` (summary, File Index, build statuses, open blockers), then helps the LLM reconcile, draft and post review findings on Bitbucket.
* If no local review findings (e.g. from Matt Pocock's `/review` skill) are present in the chat context, it runs a fallback code review along two axes — **Standards** and **Spec** — reading the diff file by file and hunk by hunk with `get_pr_diff_chunk` instead of fetching the whole patch.

### PR Comments Griller prompt (`triage_pr_comments`) & Feedback Mapper (`apply_pr_feedback`)
The MCP prompt of the `triage_pr_comments` Workflow (formerly the `bitbucket_comments_griller` Playbook): it calls the workflow tool, which returns the open blockers of the pull request, then guides the user through an interactive, step-by-step grilling session to address and resolve each one. `apply_pr_feedback` extends this flow for local checkouts by mapping unresolved human review comments from their PR commit onto current local file paths and line numbers (`exact`, `shifted`, `fuzzy`, `lost`), grouped by local file with a stateless PR/commit handle.

### Operation Catalog
The generated, data-only list of every Bitbucket API operation `bb-mcp` can expose (`internal/catalog/catalog.gen.json`): id, group, method, path, tier, summary, description, parameters, nested body schema (with enum values), envelope, pagination, multipart and scopes. It contains no tool names or tool descriptions.

### Tool Surface
The runtime module (`internal/mcptools`, `Register(server, catalog, policy, mode, client)`) that turns the Operation Catalog into MCP tools and applies the configuration policy (ignored tools, allowed methods, description overrides) in one place. Tools are always listed sorted by name.

### Tier
What an operation does to Bitbucket state: `read`, `write` or `destructive`. It follows the HTTP method unless the `x-bb-risk` overlay in `scripts/enrich_spec.py` says otherwise (merge and decline are destructive `POST`s). The Operation Catalog carries it.

### Tool Mode
How the Tool Surface shapes operations into tools. `grouped` (the default) exposes one `bitbucket_<group>` tool per catalog group with an `operation` enum. `tiered` exposes `bitbucket_<group>_<tier>` tools, annotated for their Tier, with a typed `body` object.
`catalog` exposes `bitbucket_discover` (local ranking of operations for a free-text query), `bitbucket_describe` and `bitbucket_execute_<tier>`, which run any operation the Tool Policy exposes by id, plus the **Primary Tools**.

### Primary Tool
A catalog-mode tool for one operation (`bitbucket_<operation id>`), chosen by id in `server.primary_tools`, so frequent calls skip discovery. It takes the operation's parameters directly and is subject to the Tool Policy like every other tool.

### Tool Policy
The configuration rules that remove operations from the Tool Surface, in order of precedence: `read_only`, `ignored_tools`/`exclude_tools`, `toolsets`, `allowed_methods`. They apply in every Tool Mode.

### Cursor
An opaque token in a truncated list result's footer (`# next: …` with the default `csv` encoding, `# showing 30 of 76 — pass cursor=…` otherwise). MCP list operations return at most `limit` items (default 30, max 100); passing the cursor with the same operation and parameters returns the next items. Playbooks that need every item (e.g. all PR comments) follow cursors until no footer remains.

### Response View
The module (`internal/view`, `Shape(raw, spec, options)` then `Encode(encoding)`) that decides what of an API response a caller sees: a **View Preset** (`concise`, `detailed`, `full`) or explicit `fields` (dot paths), strip rules for noise (non-web links, avatars, rendered HTML, a summary that repeats the description), text normalisation and truncation with an elision note, then a **Result Encoding**. `full` is the response unchanged; the CLI always uses it, MCP tools default to `concise`. Text responses (diffs, patches, logs) pass through byte for byte; `concise` keeps only the lines that fit its budget and says how much was cut.

### View Preset
The dot-path fields a resource shows in the `concise` and `detailed` views, its identifier keys (`id`, used by the `id` encoding) and the text fields `concise` never cuts (`full_text`, e.g. comment bodies). Declared next to its response schema, or on the operation when Bitbucket publishes no response schema (`x-bb-view`, injected by `scripts/enrich_spec.py`), and carried into the Operation Catalog. Pull requests, PR comments, commits, diffstat, pipelines, pipeline steps, repositories and workspaces have one; other resources fall back to the strip rules.

### Result Encoding
How a shaped result is written (`view.Encodings`, bb-mcp `--output`): `csv` (default; lists as CSV with dot-path headers, objects as `field: value` lines, `#` lines for metadata such as `# next:`), `markdown`, `table`, `json` (compact) and `id`.

### Workflow
A composite agent tool declared as data (`internal/workflow`, `New(defs, deps)` then `List()` / `Run(ctx, name, args)`): a **target** inferred from the git checkout (workspace and repository from the origin remote, the pull request from the open pull request of the current branch; several candidates are an error, never a guess), optional typed **inputs** (`${input.<name>}`), **steps** that call catalog operations by stable operation id (`op`), run safe local git operations (`git`: read-only `status` with path+stat diff summaries and Jira key extraction, write `push` and `checkout`), or transform earlier steps' items (**step kinds** such as `comment_filter` and `rank`, filtered by a closed `where` predicate set), and an **output** of dot-path fields (or titled sections) within a token budget, continued by a Cursor. Text written by users is returned quoted, as data.
* Definitions: embedded `workflows.yaml`; a user file replaces workflows by name; a repository file may only disable or narrow them. Every workflow is validated when the engine is built (fail closed), including read-before-write step ordering and `server.allow_destructive_workflows` for destructive tiers.
* Write confirmation: write and destructive workflows run all read steps first and return a resolved plan plus an HMAC confirmation token (`BB_MCP_WORKFLOW_KEY`, 10-minute expiry). Retries execute writes only if the freshly resolved plan hashes to the same value; MCP maps this to `input_required` (with `confirm` argument fallback) and `bb-cli wf` prints the plan and prompts `y/N` (`--yes` skips).
* New behaviour needs Go only for a new reusable step kind (one file calling `registerKind`); new workflows are YAML.
* Exposure: one MCP tool per workflow (listed only when the configuration exposes every operation it calls and allows its tier; tier shown in description and annotations), an MCP prompt, and `bb-cli wf <name>` (`wf explain` shows the plan, `--trace` the per-step cost).
* Built-in workflows: `diagnose_pipeline_failure` (read), `triage_pr_comments` (read), `pr_review_context` (read), `get_pr_diff_chunk` (read), `prepare_pr_context` (read) and `open_pr` (write).
* `pr_review_context` (summary, **File Index**, build statuses, open blockers; no patch) and `get_pr_diff_chunk` (the diff one file and hunk at a time) let a review agent read a large pull request in bounded pieces. Steps refer to earlier read steps' fields (`${steps.pr.source.commit.hash}`) and to workflow **inputs** (`${input.file}`); a step that returns its items in parts (`diff_split`) puts its part into the Cursor.
* `diagnose_pipeline_failure` finds the failed steps of the branch's latest failed pipeline, or of the `pipeline` input (`pipeline_select`, `pipeline_steps`), prefers published test reports (`test_reports`) and otherwise reads only the end of each step log (`log_extract`).
* `apply_pr_feedback` maps unresolved human review comments from their commit onto the developer's current local checkout via `map_anchors` (hunk walking, rename following, working-tree edits; `exact | shifted | fuzzy | lost`), grouped by local file (`output.group_by`) with a stateless PR/commit handle (`FeedbackHandle`) for follow-up thread resolution.

### File Index
The changed files of a pull request as `diff_filter` returns them: `path`, `old_path`, `status`, `added`, `removed`, from the diffstat of the source commit against the destination commit. Files matching the exclusion globs (lockfiles, generated code) or marked `linguist-generated` are left out and named in a note, so an agent sees what it does not need to review without paying for it.

### Diff Chunk
One hunk of one file's diff, or a part of a long hunk, as `diff_split` returns it: `path`, `hunk` of `hunks`, `part`, `range` (the `@@ -a,b +c,d @@` line numbers of the chunk itself) and the diff `text`. Its Cursor holds the commit range and the next file, so it is stateless and fails once the pull request gets new commits.

### Log Extraction
Isolating the errors of a build log (`internal/logextract`, the `log_extract` step kind): ANSI escapes and timestamps removed, sections split at the `+ <command>` lines Bitbucket echoes, lines matched against **toolchain** pattern sets declared in YAML (`toolchains.yaml`; gcc/clang, Go, pytest, Maven, npm, generic `exit code N` as fallback), and only the matches of the last section that has any returned as deduplicated blocks with context. The log itself is fetched as its tail (`handlers.Tail`, a `Range` request for the last N bytes, widened once when nothing matched), never whole.

### Prompt Argument
Programmatic variables (such as `pull_request_id`, `workspace`, and `repo_slug`) defined in the MCP schema that the host client resolves and passes to the server at runtime.

## Core Workflows

### 1. PR Reviewer Flow
1. **Analyze Local Context:** Check if local review findings (under `## Standards` and `## Spec`) are present in the chat context.
2. **Fetch the Overview:** Run `pr_review_context`: summary, File Index, build statuses and the open blockers (unresolved comments and tasks).
3. **Read the Diff (Fallback only):** If no local findings exist, read the diff in Diff Chunks via `get_pr_diff_chunk` (by `file`, or every file in turn with the cursor) and run a two-axis review (Standards vs. Spec). The whole patch is never fetched.
4. **Reconcile:** Match findings with remote comments to avoid duplication.
5. **Post Comments:** Present draft comments to the user for approval, then post them using `createACommentOnAPullRequest`.

### 2. PR Comments Griller Flow
1. **Fetch Open Blockers:** Call the `triage_pr_comments` workflow tool. It infers the pull request, drops bot comments and resolved, deleted or pending threads, and ranks tasks and comments.
2. **Consolidate:** Present the numbered list of blockers it returns.
3. **Grill and Resolve:** Step through each comment one-by-one:
   - Propose 2-3 code fixes or actions.
   - Prompt the user to choose (Apply fix, Ignore/Skip, or Discuss).
   - Edit the codebase as decided.
   - Resolve the comment thread on Bitbucket via `resolveACommentThread`.
