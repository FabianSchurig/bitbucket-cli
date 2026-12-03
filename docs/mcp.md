# bb-mcp usage guide

`bb-mcp` is the best entry point for AI agents and MCP-compatible clients that need Bitbucket Cloud tools.

## Install

Choose whichever install path fits your setup:

- **Direct binary (`bb-mcp`)**: Homebrew, install script, or `go install`
- **Containerized**: Docker image from GHCR

### Homebrew (macOS and Linux)

To install via our custom tap, tap the repository and trust the formula to reduce supply chain risks:

```bash
brew tap FabianSchurig/tap
brew trust --formula FabianSchurig/tap/bitbucket-mcp
brew install FabianSchurig/tap/bitbucket-mcp
```

> [!NOTE]
> **macOS "Unidentified Developer" Warning**
> Because our pre-built binaries are not signed/notarized with a paid Apple Developer ID, macOS Gatekeeper will block execution with a warning when installed via Homebrew.
> 
> You can bypass this warning by running:
> ```bash
> xattr -d com.apple.quarantine $(which bb-mcp)
> ```
> *Alternatively, you can choose **Allow Anyway** under System Settings > Privacy & Security.*
> *In the future, we may obtain a paid Apple Developer Membership to sign and notarize the pre-compiled binaries natively.*

### Install script

```bash
curl -fsSL https://raw.githubusercontent.com/FabianSchurig/bitbucket-cli/main/install.sh | sh -s -- --binary bb-mcp
```

### Go install

If you are on macOS and want to bypass the Gatekeeper warning completely without running `xattr`, you can compile the binary locally using `go install`:

```bash
go install github.com/FabianSchurig/bitbucket-cli/cmd/bb-mcp@latest
```

### Docker

Multi-arch container images are published to GHCR on every release.

Use a pinned tag for reproducible behavior:

```bash
docker pull ghcr.io/fabianschurig/bitbucket-mcp:0.18.5
docker run --rm -i --env-file "${HOME}/.config/bitbucket-mcp.env" -p 8080:8080 ghcr.io/fabianschurig/bitbucket-mcp:0.18.5 --transport sse --addr :8080
```

> [!TIP]
> If credentials are already exported in your shell, `-e BITBUCKET_USERNAME -e BITBUCKET_TOKEN` forwards host environment values to the container.

#### SBOM and CVE reports

Each released image has an SPDX 2.3 SBOM and a Grype vulnerability report generated from the pushed image digest.

- On the matching [GitHub Release](https://github.com/FabianSchurig/bitbucket-cli/releases): `sbom-bitbucket-mcp.spdx.json`, `cves-bitbucket-mcp.json`, and `cves-bitbucket-mcp.txt` (the `.txt` is the human-readable Grype table).
- On the image itself, as a signed attestation bound to the digest:

```bash
gh attestation verify oci://ghcr.io/fabianschurig/bitbucket-mcp:latest --owner FabianSchurig
gh attestation download oci://ghcr.io/fabianschurig/bitbucket-mcp:latest --owner FabianSchurig
```

The runtime image is built `FROM scratch` and contains only the static binary and CA certificates, so there is no OS package layer to scan or patch.

### MCP Registry

`bb-mcp` is published to the [MCP Registry](https://registry.modelcontextprotocol.io) automatically on every release. MCP-compatible clients can discover and install it from the registry.

## Authenticate

`bb-mcp` supports Atlassian scoped API tokens (recommended), and Bitbucket workspace/repository access tokens.

> Atlassian scoped API tokens use `:bitbucket`-suffixed scopes and are distinct from legacy Bitbucket App Passwords.

### Create a scoped API token

1. Go to <https://id.atlassian.com/manage-profile/security/api-tokens>.
2. Click **Create API token with scopes**.
3. Select **Bitbucket**, then choose scopes you need, for example:
   - `read:repository:bitbucket`, `read:pullrequest:bitbucket`
   - `read:account`, `read:me`
   - add `write:*` scopes only when you need write access
4. Copy the token (usually starts with `ATATT...`). You cannot view it again later.

### Provide credentials (shared env file location)

Use a single env file location for both direct `bb-mcp` and Docker flows:

`$HOME/.config/bitbucket-mcp.env`

Using an API token (username is your **Atlassian account email**):

```bash
export BITBUCKET_USERNAME="your-email@example.com"
export BITBUCKET_TOKEN="your-api-token"
```

Using a workspace or repository access token (no username required):

```bash
export BITBUCKET_TOKEN="your-access-token"
```

Recommended env file content (**unquoted** values):

```env
BITBUCKET_USERNAME=your-email@example.com
BITBUCKET_TOKEN=ATATT...
```

> [!WARNING]
> **Quotes in `.env` files.** The `export` examples above use quotes because your shell strips them. Docker `--env-file` passes values verbatim, so quoted values include the quote characters and can cause `401 Unauthorized`.

## Run the server

If installed directly:

Default stdio transport:

```bash
bb-mcp
```

HTTP SSE transport:

```bash
bb-mcp --transport sse --addr :8080
```

If running with Docker:

```bash
docker run --rm -i --env-file "${HOME}/.config/bitbucket-mcp.env" -p 8080:8080 ghcr.io/fabianschurig/bitbucket-mcp:0.18.5 --transport sse --addr :8080
```

## How the tools are structured

- Tools are grouped by Bitbucket area such as pull requests, repositories, or pipelines. The [tool mode](#tool-modes) decides whether an area is one tool or one tool per tier, or whether a few catalog tools find and run every operation by id.
- Each tool accepts an `operation` parameter instead of creating one MCP tool per endpoint (catalog mode's primary tools are the exception: one tool per configured operation).
- Parameters map closely to the Bitbucket API, so required path/query/body inputs stay easy to trace.
- In grouped mode, request body fields are flattened into `body_<path>` parameters (for example `body_draft` for `draft`) and advertised with their JSON Schema type (`string`, `integer` or `boolean`). Boolean and integer values are sent with that JSON type in the request body, even when a client passes them as strings such as `"true"`. A parameter shared by operations that declare different types is advertised as `string`; its value is still checked and sent as the selected operation's type.
- Every argument you pass is sent, including `false` and `0` in query parameters and body fields. Arguments that are omitted, `null` or `""` are not sent.
- The raw `body` argument (a JSON string; a JSON object is accepted too) replaces the `body_<path>` fields, and is only accepted by operations that take a request body; other operations return an error instead of dropping it.
- `bitbucket_repos` with `createACommitByUploadingAFile` commits files given inline in `upload_files`, an object mapping each repository path to the file's text content, for example `{"docs/README.md": "# Title\n"}`. `message`, `branch`, `author`, `parents` and `files` (paths to delete) are sent as form fields. The server never reads local files for uploads.
- The grouped design keeps the MCP surface smaller while still exposing broad API coverage.
- `--output csv|markdown|table|json|id` sets the result format (default `csv`); see [Encodings](#encodings). What a result contains is chosen per call with `view` and `fields`; see [Concise results](#concise-results).
- Every call returns a tool result. If a handler fails unexpectedly, the call returns `isError: true` naming the operation, and the server keeps running.

## List results are bounded

List operations return at most `limit` items (default **30**, max **100**), not the whole list. Tools that have list operations accept two arguments for this:

| Argument | Meaning |
|---|---|
| `limit` | Maximum number of items, 1–100 (default 30). The server asks Bitbucket for pages that add up to `limit` (`pagelen`, at most 50 per page), so one call with `limit: 10` sends one request. A larger page, e.g. from an explicit `pagelen`, is cut at `limit` and the cursor resumes inside it. |
| `cursor` | Continues a truncated list. Repeat the operation and its parameters and add the cursor. |

When more items exist, the result ends with a separate footer. With the default `csv` format it is metadata lines:

```text
# total: 76
# next: aHR0cHM6Ly9hcGkuYml0YnVja2V0Lm9yZy8yLjAv…
```

With the other formats it is one line:

```text
# showing 30 of 76 — pass cursor=aHR0cHM6Ly9hcGkuYml0YnVja2V0Lm9yZy8yLjAv… for more, or narrow with q=…
```

The total (`of 76`) appears only when Bitbucket reports one (`size`); the server never sends extra requests to count. `or narrow with q=…` appears for operations that support Bitbucket's `q` filter, which is usually cheaper than paging.

- A cursor only resumes the operation and path parameters that returned it, and only while the same server process runs (it is signed with a per-process key). Any other cursor is rejected before a request is sent, because credentials are sent with the request. Bitbucket `next` links that point to another host than the configured API are not followed either.
- If Bitbucket rate-limits a later page, the call still succeeds with the items collected so far and a footer `# showing 50 of 120 — stopped early: … 429 … — pass cursor=… to continue` (with `csv`: a `# stopped: …` line before `# next:`). If the first page is rate-limited, the call fails as described in [`rate limited, retry in N s`](#rate-limited-retry-in-n-s).
- `searchCodeInAWorkspace` pages with a cursor in its request body and is not bounded by `limit`.

## Concise results

Every tool accepts two arguments that choose what a result contains:

| Argument | Meaning |
|---|---|
| `view` | `concise` (default), `detailed` or `full`. |
| `fields` | Dot paths to return instead of the view, e.g. `["id","title","author.display_name"]`. A path through a list applies to every element (`reviewers.display_name`). A comma-separated string is accepted too. |

- **`concise`** shows the resource's key fields when it has a [view preset](#view-presets). Other responses keep every field except noise: links other than the web page (`links.html`), avatars, server-rendered HTML (`rendered`, and `html`/`markup` next to `raw`), `summary` when a `description` exists, and null or empty values. Text is normalised (line endings, trailing spaces, repeated blank lines; indentation is kept) and timestamps are shortened to the minute in UTC (`2026-12-03T07:19Z`). Long text is cut — at 2,000 characters, or at 80 characters per item in a list shown with a preset — and a footer names what was cut. Identifiers, names (such as branch names), file paths and URLs are never changed or cut, and neither is the text of pull request comments:

  ```text
  # truncated: description — pass fields=["description"] or view=full for the full text
  ```

- **`detailed`** shows the preset's detailed fields, or every field minus the noise above, without cutting text.
- **`full`** is the response exactly as Bitbucket returned it, as before this option existed.
- With `fields`, exactly those fields are returned and nothing is cut. A path the response does not have returns an error result listing the valid keys, e.g. `unknown field "author.nick" (valid under author: account_id, display_name, links, nickname, type, uuid)`.

### View presets

| Resource (operations) | `concise` | `detailed` adds | `id` |
|---|---|---|---|
| Pull request (`getAPullRequest`, `listPullRequests`, …) | id, title, state, author, branches, comment and task counts, last update, web link, description | draft, commits, reviewers, participants, close and merge details, created | `id` |
| Pull request comment (`listCommentsOnAPullRequest`, `getACommentOnAPullRequest`, …) | id, parent, author, inline path and lines, resolved by, deleted, created, full text | multi-line start, resolve time, pending, updated, web link | `id` |
| Commit (`listCommitsOnAPullRequest`, `listCommits`, `getACommit`, …) | hash, author, date, message | author as committed, parents, web link | `hash` |
| Diffstat (`getTheDiffStatForAPullRequest`, `compareTwoCommitDiffStats`) | status, old and new path, lines added and removed | file attributes | new path, else old path |
| Pipeline (`getPipelinesForRepository`, `getPipelineForRepository`) | uuid, build number, state, result, stage, branch, commit, trigger, creator, created, completed, build seconds | target type, selector, pull request source and destination, variable names | `uuid` |
| Pipeline step (`getPipelineStepsForRepository`, `getPipelineStepForRepository`) | uuid, name, state, result, started, completed, duration | run number, image, setup and script command names | `uuid` |
| Repository (`listRepositoriesInAWorkspace`, `getARepository`, …) | full name, private, main branch, project, language, updated, description | uuid, name, SCM, project name, owner, fork parent, size, fork policy, issues and wiki, created, web link | `full_name`, else `uuid` |
| Workspace (`listWorkspacesForUser`, `getAWorkspace`) | slug, name, private | uuid, personal, forking mode, created, updated, web link | `slug`, else `uuid` |

Presets are declared next to the response schema (`x-bb-view`, added by `scripts/enrich_spec.py`), or on the operation when Bitbucket publishes no response schema for it (pull request commits and diffstat), and carried into the operation catalog. Every other resource gets the strip rules above.

### Encodings

`--output` sets how results are encoded (default `csv`):

| `--output` | Lists | Single objects | Text (diff, patch, log) |
|---|---|---|---|
| `csv` (default) | CSV: a header row of dot paths, one row per item | `field: value` lines | as returned |
| `markdown` | markdown table without padding | `field: value` lines | as returned |
| `json` | compact JSON with the response's nesting | compact JSON | a JSON string |
| `table` | `field: value` blocks | `field: value` lines | as returned |
| `id` | one identifier per line | one identifier | error |

- CSV follows RFC 4180, so any CSV reader parses it: cells with a comma, quote or line break are quoted (multi-line text keeps its line breaks), arrays are joined with `;`, and columns that are empty in every row are left out. Lines starting with `#` are metadata, never data: an empty list is `# no results`, and a truncated list ends with
  ```text
  # total: 76
  # next: aHR0cHM6Ly9hcGkuYml0YnVja2V0Lm9yZy8yLjAv…
  ```
  `total` appears only when Bitbucket reports a size; pass `next` as `cursor` to continue. With the other formats the footer is `# showing 30 of 76 — pass cursor=… for more`.
- `id` uses the preset's identifier keys (first present wins), and otherwise the first of `id`, `hash`, `uuid` or `name`. Objects without one, and text responses, return an error result that tells you to use another format.
- `view: "full"` returns the response unchanged; with `csv` it is shown as markdown, with the other formats as before.

### Text responses

Patches, diffs and logs pass through byte for byte; `fields` returns an error for them. In the `concise` view a text longer than 32,000 bytes (about 9,000 tokens) is cut at the end of the last line that fits, and a second text block says how much was kept. For pull request diffs and patches (`listChangesInAPullRequest`, `getThePatchForAPullRequest`) it points at `get_pr_diff_chunk` when that workflow tool is available, so an agent reads file by file instead of pulling the whole patch:

```text
# truncated: showing lines 1-824 of 1025 (31959 of 41209 bytes) — use get_pr_diff_chunk per file
```

Other text responses (such as commit diffs or pipeline logs), and pull request diffs when `get_pr_diff_chunk` is hidden, say `pass view=full for the whole text`. `detailed` and `full` return the whole text.

### Token cost

Estimated tokens (bytes / 3.5) of the test fixtures (`cmd/bb-mcp/testdata/token-budget/`):

| Step | `full`, markdown | `concise`, markdown | `concise`, json | `concise`, csv (default) |
|---|---:|---:|---:|---:|
| `getAPullRequest` | 6,154 | 720 | 731 | 720 |
| `listPullRequests` (1 open) | 2,281 | 184 | 172 | 152 |
| `listCommentsOnAPullRequest` (8 comments) | 1,891 | 717 | 859 | 657 |
| `getTheDiffStatForAPullRequest` (51 files) | 7,904 | 1,245 | 2,120 | 1,058 |
| `listCommitsOnAPullRequest` (9 commits) | 3,692 | 428 | 560 | 394 |
| `getThePatchForAPullRequest` (41 KB) | 11,775 | 9,161 | 9,825 | 9,160 |

The budgets in [token-budget.md](./token-budget.md) keep these numbers from growing.

## Tool modes

Set the mode with `server.mode` in `mcp_config.yaml` or `--mode`. The default is `grouped`.

| Mode | Tools | `tools/list` with the default configuration |
|---|---|---|
| `grouped` | One `bitbucket_<group>` tool per area, for example `bitbucket_pr`. Body fields are flattened into `body_<path>` parameters. No annotations. | 18 tools, about 37,200 tokens |
| `tiered` | Up to three tools per area: `bitbucket_<group>_read`, `bitbucket_<group>_write` and `bitbucket_<group>_destructive`. Each tool is annotated for its tier and takes the request body as one typed `body` object. | 37 tools, about 15,000 tokens; 34 tools and about 13,600 tokens without the destructive tools; 18 tools and about 6,000 tokens with `--read-only` |
| `catalog` | `bitbucket_discover`, `bitbucket_describe`, `bitbucket_execute_read`, `bitbucket_execute_write` and `bitbucket_execute_destructive`, plus one tool per [primary operation](#catalog-mode). Every operation is reachable by id; `tools/list` does not grow with the API. | 9 tools, about 1,550 tokens; 7 tools and about 1,230 tokens with `--read-only` |

Token counts are estimates (bytes of the listed tools ÷ 3.5).

The scripted pull request review of the [token-budget harness](./token-budget.md) (list, get, comments, diffstat, commits and patch, plus comments, diffstat and commits of a large pull request) costs, including `tools/list`:

| Mode | `tools/list` | Whole session |
|---|---|---|
| `grouped` | 37,203 | 49,498 |
| `tiered` | 15,001 | 27,296 |
| `catalog` | 1,550 | 14,091 (includes one `bitbucket_discover` call, 246 tokens) |

The responses are the same in every mode; only `tools/list` and the discover call differ. `tools/list` is paid on every conversation, so catalog mode saves the most where an agent calls only a few operations. Tiered and grouped modes show the whole operation list up front, so an agent can pick an operation without a lookup call.

Every operation has a tier. The tier follows the HTTP method (`GET`/`HEAD` read, `POST`/`PUT`/`PATCH` write, `DELETE` destructive), except where the method misrepresents the effect:

- **destructive**: `mergeAPullRequest`, `declineAPullRequest`, `stopPipeline`, `updateRepositoryPipelineKeyPair` (replaces the private key) and the project branch-restriction `replace…` operations.
- **write**: reversible `DELETE`s such as `unapproveAPullRequest`, `removeChangeRequestForAPullRequest`, `reopenACommentThread`, `unapproveACommit` and `stopWatchingASnippet`.
- **read**: `POST`s that only query, such as `searchCodeInAWorkspace` and `listCommitsWithIncludeexclude`.

[tools-reference.md](./tools-reference.md) lists the tier of every operation.

Tiered tools carry these annotations:

| Tool | `readOnlyHint` | `destructiveHint` | `idempotentHint` |
|---|---|---|---|
| `_read` | `true` | (not set) | `true` |
| `_write` | `false` | `false` | `true` only if every operation is a `PUT` or `DELETE` |
| `_destructive` | `false` | `true` | `true` only if every operation is a `PUT` or `DELETE` |

In tiered mode:

- The `body` argument is typed with the merged body schemas of the tool's operations. Allowed values appear as a `One of: …` hint rather than an `enum` constraint, because the merged schema also covers operations that do not declare the field. A property that two operations declare with different types is left untyped, and so is the whole body when one operation takes something other than an object (`bulkCreateOrUpdateAnnotations` takes a JSON array). Fields the schema does not list are still sent.
- Operation labels are short: `id: summary`, without method and path, and only where the summary says more than the id. Operation description overrides are not shown in tiered labels; they appear in grouped mode and in [tools-reference.md](./tools-reference.md).
- `limit`, `cursor`, `view` and `fields` work as in grouped mode, but are advertised as bare schemas: `view` still defaults to `concise` and `limit` to 30, and a truncated result names the `cursor`, `fields` or `view` to pass. List operations page with `limit` and `cursor`; `page` and `pagelen` are still accepted but not advertised.
- A `tool_overrides.bitbucket_<group>.description` override is used for every tier of the group. Destructive tools add a sentence asking the agent to confirm with the user first.

### Catalog mode

Catalog mode lists a fixed set of small tools and lets the agent look operations up:

```mermaid
sequenceDiagram
  participant A as Agent
  participant S as bb-mcp (catalog mode)
  A->>S: tools/list (about 1,550 tokens)
  A->>S: bitbucket_discover("diffstat of pull request")
  S-->>A: 5 operation ids with inputs (about 250 tokens)
  A->>S: bitbucket_execute_read(getTheDiffStatForAPullRequest, inputs)
  S-->>A: bounded, concise result
```

| Tool | Arguments | Result |
|---|---|---|
| `bitbucket_discover` | `query`, optional `group` (an area such as `pr`) | The 5 best operations: id, the execute tool that runs it, a short summary when the id does not say it all, and its inputs inline (`*` required, `:integer`/`:boolean` for non-string types, the top-level `body{…}` fields). Often enough to call the operation without `describe`. |
| `bitbucket_describe` | `operation` | Method and path, summary, the curated guidance from `tool_overrides`, the API description (cut at 2,000 characters), every parameter and the nested body schema with types, allowed values and descriptions. |
| `bitbucket_execute_read`, `_write`, `_destructive` | `operation`, `inputs`, optional `view`, `fields`, `limit`, `cursor` | The operation's result, exactly as in the other modes. |
| `bitbucket_<operation id>` (primary tools) | The operation's parameters, `body`, `view`, `fields`, `limit`, `cursor` | The same as the execute tool, without a lookup. |

- `inputs` holds the path and query parameters by name and the request body as `body` (an object), for example `{"workspace": "acme", "repo_slug": "app", "body": {"title": "T"}}`. `limit`, `cursor`, `view` and `fields` sit next to `inputs`. An input the operation does not have, or a parameter outside `inputs`, returns an error that lists the valid inputs, so a typo is never silently dropped. Primary tools check their arguments the same way. A JSON string with an object is accepted for `inputs` too.
- Every execute call checks again that the policy exposes the operation and that its tier matches the tool. An unknown id (or one the policy hides) returns the 3 closest ids, for example `unknown operation: getPullRequest (closest: getAPullRequest, …)`. A read call with a write or destructive operation returns `operation createAPullRequest is a write operation; call bitbucket_execute_write instead of bitbucket_execute_read`.
- Tools carry the tier annotations of tiered mode; `discover` and `describe` are read-only. An execute tool is listed only when the policy leaves operations of its tier, so `--read-only` removes `bitbucket_execute_write` and `bitbucket_execute_destructive` entirely.
- Discover ranks locally and deterministically (BM25F over the id, summary, path, group, `tool_overrides` guidance and the start of the API description). It splits camelCase ids, ignores plurals and maps synonyms such as PR / pull request, repo / repository, build / CI / pipeline, add / new / create and remove / delete. It only searches operations the policy exposes. `internal/mcptools/testdata/discover_benchmark.yaml` holds the benchmark queries with the expected first result; the tests fail below 90 % top-1 (currently 31 of 32).

#### Primary tools

`server.primary_tools` lists operation ids that also get a dedicated `bitbucket_<operation id>` tool, so the most frequent calls skip `discover`. A primary tool is the operation's tiered tool without the `operation` argument; its description is the operation's `tool_overrides` guidance, or else its summary. The default is:

```yaml
server:
  mode: catalog
  primary_tools:
    - listPullRequests
    - getAPullRequest
    - listCommentsOnAPullRequest
    - getPipelinesForRepository
```

Adding one only needs its id (see [tools-reference.md](./tools-reference.md)); `primary_tools: []` lists none. Policy still applies: an operation the policy removes gets no tool. In catalog mode, an id that is not in the catalog is a startup error that names the closest ids. The other modes ignore `primary_tools`.

## Choosing which tools are exposed

These settings only ever remove operations. They apply in every mode, in this order of precedence:

1. `read_only` / `--read-only`: only read operations are left. Write and destructive operations cannot be called, even if another setting names them. In grouped mode they are removed from each tool's `operation` enum.
2. `ignored_tools` and `exclude_tools` / `--exclude-tools`: `bitbucket_<group>` hides every tier of the group; `bitbucket_<group>_<tier>` hides one tier; `bitbucket_execute_<tier>` hides the tier in every group. In grouped mode, `bitbucket_pr_destructive` removes merge, decline and the `DELETE` operations from `bitbucket_pr`.
3. `toolsets` / `--toolsets`: the groups to expose, for example `pr,repos,pipelines`. Omit it to expose every group.
4. `allowed_methods`: the HTTP methods to expose. The default denies `DELETE`, but merge and decline are `POST`s; use `read_only` or `exclude_tools` to block them.

A `toolsets` or `exclude_tools` entry that names no group or tool is a startup error, so a typo cannot silently expose a tool.

```bash
# Tiered tools for pull requests and repositories, without merge or decline
bb-mcp --mode tiered --toolsets pr,repos --exclude-tools bitbucket_pr_destructive

# Read-only tiered tools for every group
bb-mcp --mode tiered --read-only

# Catalog tools without destructive operations
bb-mcp --mode catalog --exclude-tools bitbucket_execute_destructive
```

The flags replace the matching `server.*` values from `mcp_config.yaml` when they are given and leave them unchanged otherwise. `--toolsets` and `--exclude-tools` take comma-separated lists; `--exclude-tools ""` clears the configured list.

## Workflow tools

Next to the Bitbucket API tools, `bb-mcp` lists one tool per [Workflow](./workflows.md): a composite tool that runs several calls on the server and returns a compact answer.

| Tool | Tier | Purpose |
|---|---|---|
| `apply_pr_feedback` | `read` | Unresolved human review comments mapped onto current local file paths and line numbers (commits, renames, uncommitted edits), grouped by local file with confidence (`exact`, `shifted`, `fuzzy`, `lost`), thread link and a stateless PR/commit handle, within about 3,000 tokens. Its prompt extends the Comments Griller flow with local anchor mapping. |
| `diagnose_pipeline_failure` | `read` | Why a pipeline failed: the latest `FAILED` or `ERROR` pipeline of the checked-out branch (or `pipeline`, a pipeline UUID), its failed steps, their failed tests from published test reports, else the error lines of each step log with context. Reads only the end of each log with a `Range` request (256 KB, widened to 1 MB when nothing matched); a 3 MB log costs about 400 tokens. Needs the `pipelines` read operations. |
| `pr_review_context` | `read` | Review overview of a pull request (summary, changed files excluding lockfiles and generated files, build statuses and open blockers) within about 4,000 tokens, without the patch. Its prompt replaces the former `bitbucket_pr_reviewer` Playbook. |
| `get_pr_diff_chunk` | `read` | Diff of a pull request one file and hunk at a time (`file`, `hunk`, `cursor`), splitting long hunks into parts and skipping generated-file headers when walking all files. |
| `triage_pr_comments` | `read` | Open tasks and unresolved human review comments of a pull request, blockers first, in at most about 3,000 tokens. Its prompt replaces the former `bitbucket_comments_griller` Playbook. |
| `prepare_pr_context` | `read` | Local git status and path+stat diff summary (never raw uncommitted diff text), current branch, Jira key (`[A-Z]+-\d+`), target branch and effective default reviewers. |
| `open_pr` | `write` | Pushes the current branch (`git push`) and opens a pull request (`createAPullRequest`) with the caller's `title` and `description`. Requires confirmation before pushing or calling the API. |

```json
{"name": "apply_pr_feedback", "arguments": {}}
{"name": "diagnose_pipeline_failure", "arguments": {}}
{"name": "diagnose_pipeline_failure", "arguments": {"pipeline": "{uuid}"}}
{"name": "pr_review_context", "arguments": {}}
{"name": "get_pr_diff_chunk", "arguments": {"file": "internal/x.go", "hunk": 2}}
{"name": "triage_pr_comments", "arguments": {}}
{"name": "prepare_pr_context", "arguments": {}}
{"name": "open_pr", "arguments": {"title": "Fix login", "description": "Resolves PROJ-1234."}}
```

With no target arguments, each workflow infers the workspace and repository from the git checkout `bb-mcp` runs in (and for PR workflows, the open pull request of the checked-out branch; repository workflows such as `diagnose_pipeline_failure`, `prepare_pr_context` and `open_pr` need only the repository and branch). The first line of the result echoes what was inferred. Several open pull requests for the branch are an error that lists them. Pass `workspace`, `repo_slug`, `pull_request_id` or `branch` to override, any declared workflow inputs (such as `file` and `hunk` on `get_pr_diff_chunk`, `pipeline` on `diagnose_pipeline_failure`, or `title` and `description` on `open_pr`), and `cursor` to continue a long read-workflow result. Text written by users is returned quoted, as data.

Write and destructive workflows require stateless confirmation: all read steps run first and the server returns a resolved plan (resolved `git push` with commit SHA and push URL, and HTTP method/path/body) plus an HMAC confirmation token (signed with `BB_MCP_WORKFLOW_KEY`, or a random per-process key when unset; 10-minute expiry). Clients supporting MCP form elicitation receive an `input_required` result (`InputRequests` + `RequestState`); other clients receive the plan and `# confirm: <token>` and retry with `confirm`. Writes run only when the freshly resolved plan hashes to the same value; a tampered, expired or plan-mismatched token is rejected with a fresh plan and no side effects. Write workflows do not support pagination cursors.

A workflow tool is listed only when the configuration exposes every operation it calls and allows its tier: `read_only`, `toolsets`, hidden groups or tiers and `allowed_methods` all apply, and destructive workflows additionally require `server.allow_destructive_workflows: true`. Each workflow's tier is shown in its tool description and MCP annotations (`readOnlyHint`, `destructiveHint`, `idempotentHint`). Hide any workflow by name with `ignored_tools` or `exclude_tools`.

Workflows come from the embedded definitions, your user file (`$BB_WORKFLOWS` or `bb-cli/workflows.yaml` in the user configuration directory) and `.bb-cli/workflows.yaml` in the repository, which can only disable or narrow them. The server refuses to start when a user workflow is invalid; check one with `bb-cli wf validate <file>`.

## Workspace and repository inference

When a tool requires `workspace` or `repo_slug` parameters, `bb-mcp` can infer them automatically from the server's working directory.

**Precedence** (highest to lowest):

1. Explicit tool parameters (`workspace`, `repo_slug`)
2. Environment variables (`BITBUCKET_WORKSPACE`, `BITBUCKET_REPO_SLUG`)
3. Git remote URL of the current directory's `origin` remote

Supported remote URL formats: SSH (`git@bitbucket.org:ws/repo.git`) and HTTPS (`https://bitbucket.org/ws/repo.git`).

This allows agents to call tools without specifying `workspace` and `repo_slug` when the MCP server runs inside a cloned Bitbucket repository.

## Available tools

A complete auto-generated reference — every tool group, every operation, and all active description overrides — lives in [tools-reference.md](./tools-reference.md).

The reference is rendered from the same tool-building code the server uses and is regenerated automatically whenever the schema changes (via `make generate-docs`).

### Quick summary by area

| Tool | Purpose |
|------|---------|
| `bitbucket_pr` | Pull request CRUD, review, comments, tasks, merge |
| `bitbucket_pipelines` | Run, inspect, and debug CI/CD pipelines |
| `bitbucket_repos` | Browse repos, read source files, manage settings |
| `bitbucket_commits` | Commit history, diffs, branch comparisons |
| `bitbucket_refs` | Branches and tags |
| `bitbucket_search` | Full-text code search across all repos |
| `bitbucket_commit-statuses` | CI status checks per commit/PR |
| `bitbucket_deployments` | Deployment environment tracking |
| `bitbucket_branch-restrictions` | Branch protection rules |
| `bitbucket_branching-model` | Gitflow-style branching model settings |
| `bitbucket_workspaces` | Workspace membership and settings |
| `bitbucket_projects` | Project organisation within a workspace |
| `bitbucket_hooks` | Repository and workspace webhooks |
| `bitbucket_reports` | Code-quality reports attached to commits |
| `bitbucket_snippets` | Shared code snippets |
| `bitbucket_users` | User profiles and SSH keys |
| `bitbucket_downloads` | Repository file downloads |

## Default configuration

The server always starts from a built-in default configuration that:

- **Allows** `GET`, `POST`, `PUT`, `PATCH` — no `DELETE` operations exposed.
- **Hides** `bitbucket_addon` and `bitbucket_properties` (platform/admin tools).
- **Applies** LLM-optimised descriptions for the eight most important daily tools.
- **Uses** `grouped` mode with every group and no read-only restriction.

To customise it, create an `mcp_config.yaml` in your working directory (or pass `--config <path>`). See [`internal/config/default_mcp_config.yaml`](../internal/config/default_mcp_config.yaml) for every supported key.

### Configuration merge semantics

Your `mcp_config.yaml` is merged over the built-in default; it does not replace it. You only write the keys you want to change:

| Key | If you set it | If you omit it (or set it to `null`) |
|---|---|---|
| `server.mode` | Replaces the default | `grouped` |
| `server.read_only` | Replaces the default | `false` |
| `server.allow_destructive_workflows` | Replaces the default | `false` |
| `server.toolsets` | Replaces the default (`[]` is an error) | Every group |
| `server.exclude_tools` | Replaces the default list (`[]` hides nothing) | Empty list |
| `server.primary_tools` | Replaces the default list (`[]` lists none) | `listPullRequests`, `getAPullRequest`, `listCommentsOnAPullRequest`, `getPipelinesForRepository` |
| `server.allowed_methods` | Replaces the default list | Default list (`GET`, `POST`, `PUT`, `PATCH`) |
| `server.ignored_tools` | Replaces the default list (`[]` hides nothing) | Default list (`bitbucket_addon`, `bitbucket_properties`) |
| `tool_overrides.<tool>` | Merged per tool | Default overrides for that tool |
| `tool_overrides.<tool>.description` | Replaces the default (`""` uses the generated description) | Default description |
| `tool_overrides.<tool>.operations.<id>` | Merged per operation, same rules as `description` | Default operation overrides |

An operation override replaces that operation's summary in the description of the tool's `operation` parameter, so clients see the curated guidance in `tools/list`.

For example, this file only changes the search description. `DELETE` stays blocked, and `bitbucket_addon` and `bitbucket_properties` stay hidden:

```yaml
tool_overrides:
  bitbucket_search:
    description: "Search code in our monorepo first."
```

The server validates the merged configuration at startup and exits with an error if:

- `allowed_methods` is an empty list (`[]`). An empty list is rejected rather than treated as "allow all" or "deny all", so list the methods explicitly.
- `allowed_methods` contains something other than `GET`, `HEAD`, `POST`, `PUT`, `PATCH`, `DELETE` or `OPTIONS` (case-insensitive).
- the file contains an unknown key (for example `allowed_method`) or is not valid YAML.
- `mode` is not `grouped`, `tiered` or `catalog`, or `toolsets` is an empty list.
- `toolsets` or `exclude_tools` names a group or tool that does not exist, or, in catalog mode, `primary_tools` names an operation that does not exist.

Command-line flags (`--mode`, `--read-only`, `--toolsets`, `--exclude-tools`) are merged over the result with the same rule: a flag you give replaces the value, a flag you omit keeps it.

The `pr_review_context` prompt needs the `pr_review_context` and `get_pr_diff_chunk` workflow tools (which require pull request and commit read operations) and the pull request write operations (through `bitbucket_pr`, `bitbucket_pr_write` or `bitbucket_execute_write`) to post review comments. The `triage_pr_comments` and `apply_pr_feedback` prompts each need their workflow tool and the pull request write operations to resolve threads and tasks. If your configuration hides any of them (for example `--read-only` or excluding `bitbucket_commits`), the server does not list the affected prompts.

## Example VS Code configuration (direct `bb-mcp`)

This uses your local `bb-mcp` binary and the shared env file location:

```json
{
	"servers": {
		"bitbucket-mcp-server": {
			"type": "stdio",
			"command": "bb-mcp",
			"args": ["--config", "${workspaceFolder}/mcp_config.yaml"],
			"envFile": "${userHome}/.config/bitbucket-mcp.env"
		}
	},
	"inputs": []
}
```

## Example Docker configuration (`mcp.json`)

Runs the server in a container, reading credentials from the same shared env file location:

```json
{
  "mcpServers": {
    "bitbucket-mcp-server": {
      "command": "docker",
      "args": [
        "run",
        "--rm",
        "-i",
        "--env-file",
        "${userHome}/.config/bitbucket-mcp.env",
        "ghcr.io/fabianschurig/bitbucket-mcp:0.18.5"
      ]
    }
  }
}
```

## Good use cases for MCP

Use `bb-mcp` when you want an agent to:

- inspect pull requests, comments, pipelines, repositories, or workspace data
- automate review flows and repository operations from an MCP client
- share one Bitbucket integration across multiple agent prompts or tools

## Choosing the right transport

- **stdio**: best for local MCP clients such as Claude Desktop
- **SSE**: best when your MCP client expects an HTTP endpoint

## Troubleshooting

### `401 Unauthorized`

Credentials were rejected. Common causes:

- **Quotes in `--env-file`.** Remove surrounding quotes in `~/.config/bitbucket-mcp.env` values.
- **Wrong username.** `BITBUCKET_USERNAME` must be your Atlassian **email** (not Bitbucket handle).
- **Stale process.** Restart your MCP server/client after editing the env file.
- **Bad token value.** Token expired/revoked, or includes trailing whitespace/newline.

### `401` vs `403`

- `401` = authentication failed (credentials rejected)
- `403` = authenticated, but missing required scope

### `rate limited, retry in N s`

Bitbucket answered `429 Too Many Requests`. The server reads credentials once at startup and sends every tool call through one shared client, so the rate-limit state is shared:

- When the `429` carries `Retry-After`, every in-flight and new tool call waits for that cooldown instead of hitting the API again, then retries.
- If the wait would exceed 30 s, or the tool call's deadline, the call fails right away with `bitbucket API error 429: rate limited, retry in N s`. Wait `N` seconds before calling again.

## Related links

- [Canonical repository](https://github.com/FabianSchurig/bitbucket-cli)
- [CLI guide](./cli.md)
- [Terraform provider docs](./index.md)
