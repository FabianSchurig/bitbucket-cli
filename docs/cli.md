# bb-cli usage guide

`bb-cli` is the best entry point for software engineers and computer scientists who want direct Bitbucket Cloud access from the terminal.

## Install

### Homebrew (macOS and Linux)

To install via our custom tap, tap the repository and trust the formula to reduce supply chain risks. Install it by its full name: Homebrew's core repository has an unrelated `bitbucket-cli` formula, which a plain `brew install bitbucket-cli` would pick instead:

```bash
brew tap FabianSchurig/tap
brew trust --formula FabianSchurig/tap/bitbucket-cli
brew install FabianSchurig/tap/bitbucket-cli
```

> [!NOTE]
> **macOS "Unidentified Developer" Warning**
> Because our pre-built binaries are not signed/notarized with a paid Apple Developer ID, macOS Gatekeeper will block execution with a warning when installed via Homebrew.
> 
> You can bypass this warning by running:
> ```bash
> xattr -d com.apple.quarantine $(which bb-cli)
> ```
> *Alternatively, you can choose **Allow Anyway** under System Settings > Privacy & Security.*
> *In the future, we may obtain a paid Apple Developer Membership to sign and notarize the pre-compiled binaries natively.*

### Install script

Download and install the latest release automatically:

```bash
curl -fsSL https://raw.githubusercontent.com/FabianSchurig/bitbucket-cli/main/install.sh | sh
```

Install a specific version or binary:

```bash
# Install a specific version
curl -fsSL https://raw.githubusercontent.com/FabianSchurig/bitbucket-cli/main/install.sh | sh -s -- --version v1.2.3

# Install bb-mcp instead of bb-cli
curl -fsSL https://raw.githubusercontent.com/FabianSchurig/bitbucket-cli/main/install.sh | sh -s -- --binary bb-mcp

# Install both bb-cli and bb-mcp
curl -fsSL https://raw.githubusercontent.com/FabianSchurig/bitbucket-cli/main/install.sh | sh -s -- --binary all

# Install to a custom directory
curl -fsSL https://raw.githubusercontent.com/FabianSchurig/bitbucket-cli/main/install.sh | sh -s -- --install-dir ~/.local/bin
```

### Go install

If you are on macOS and want to bypass the Gatekeeper warning completely without running `xattr`, you can compile the binary locally using `go install`:

```bash
go install github.com/FabianSchurig/bitbucket-cli/cmd/bb-cli@latest
```

### Docker

Multi-arch container images are published to GHCR on every release:

```bash
docker pull ghcr.io/fabianschurig/bitbucket-cli:latest
docker run -e BITBUCKET_USERNAME -e BITBUCKET_TOKEN ghcr.io/fabianschurig/bitbucket-cli:latest --help
```

#### SBOM and CVE reports

Each released image has an SPDX 2.3 SBOM and a Grype vulnerability report generated from the pushed image digest.

- On the matching [GitHub Release](https://github.com/FabianSchurig/bitbucket-cli/releases): `sbom-bitbucket-cli.spdx.json`, `cves-bitbucket-cli.json`, and `cves-bitbucket-cli.txt` (the `.txt` is the human-readable Grype table).
- On the image itself, as a signed attestation bound to the digest:

```bash
gh attestation verify oci://ghcr.io/fabianschurig/bitbucket-cli:latest --owner FabianSchurig
gh attestation download oci://ghcr.io/fabianschurig/bitbucket-cli:latest --owner FabianSchurig
```

The runtime image is built `FROM scratch` and contains only the static binary and CA certificates, so there is no OS package layer to scan or patch.

### Download binaries

You can also download binaries from the [GitHub Releases](https://github.com/FabianSchurig/bitbucket-cli/releases) page.

## Authenticate

API token:

```bash
export BITBUCKET_USERNAME="your-email@example.com"
export BITBUCKET_TOKEN="your-api-token"
```

Workspace or repository access token:

```bash
export BITBUCKET_TOKEN="your-access-token"
```

## Mental model

- Commands are grouped by Bitbucket API area such as `pr`, `repos`, or `pipelines`.
- Generated command names stay close to the Bitbucket API operation names.
- `--output table|markdown|json|id` controls rendering. The CLI always shows the full response, with no fields dropped or text shortened (`--output json` is unchanged); markdown tables are not padded to a common column width and multi-line values are put on one line. `id` prints one identifier per object, using the first of `id`, `hash`, `uuid` or `name` it finds (commits print their hash). It fails with an error, and prints nothing, for text responses such as patches and for objects without any of those fields.
- Pagination follows Bitbucket `next` links automatically unless you pass `--all=false` (first page only). `--limit N` returns at most `N` items and requests pages that add up to `N` (at most 50 per page). When items remain, a `# showing N of M; more items available` note is printed on stderr, so stdout stays parseable.
- Transient failures (`429`, `502`, `503`, `504`) are retried for idempotent methods. A `429` with `Retry-After` up to 30 s is waited out; longer waits fail with `bitbucket API error 429: rate limited, retry in N s`.
- Nested request body fields become flattened flags such as `source.branch.name` → `--source-branch-name`. A body field whose flag name is taken by a parameter gets a `body-` prefix (e.g. `--body-key`).
- Only the flags you pass are sent, including explicit zero values: `--value 0`, `--is-private=false` and `--topic=false` reach the request; omitted flags are left out. `--body` replaces all body field flags.
- The process exit code tells scripts what went wrong; see [Exit codes](#exit-codes).

## Workspace and repository inference

When you run a command that requires `--workspace` or `--repo-slug`, `bb-cli` can infer them automatically so you don't have to type them every time.

**Precedence** (highest to lowest):

1. Explicit CLI flags (`--workspace`, `--repo-slug`)
2. Environment variables (`BITBUCKET_WORKSPACE`, `BITBUCKET_REPO_SLUG`)
3. Git remote URL of the current directory's `origin` remote

Supported remote URL formats:

- SSH: `git@bitbucket.org:workspace/repo.git`
- HTTPS: `https://bitbucket.org/workspace/repo.git`
- HTTPS with user: `https://user@bitbucket.org/workspace/repo.git`

This means that inside a cloned Bitbucket repository you can simply run:

```bash
bb-cli pr list-pull-requests
```

instead of:

```bash
bb-cli pr list-pull-requests --workspace myteam --repo-slug myrepo
```

If inference fails (not inside a git repo, or the remote is not on Bitbucket), the command reports the usual `--workspace is required` / `--repo-slug is required` error.

## Everyday commands

`bb-cli` provides short, `gh`-style commands built on the same workflow engine and `operation.Build` request pipeline used by `bb-mcp`:

### Check out a pull request (`bb-cli pr checkout`)

Fetch the source branch of a pull request and check it out locally:

```bash
bb-cli pr checkout 42                      # fetch and switch to PR #42's source branch
bb-cli pr checkout 42 --worktree           # check out into a sibling git worktree
bb-cli pr checkout 42 --worktree-dir ../wt # check out into an explicit worktree directory
```

Workspace and repository are inferred from the `origin` remote (or `BITBUCKET_WORKSPACE` / `BITBUCKET_REPO_SLUG`). An in-place checkout refuses when the working tree has uncommitted changes; pass `--worktree` to leave your current working tree untouched.

### Create a pull request (`bb-cli pr create`)

Push the current branch and open a pull request via `prepare_pr_context` and `open_pr`:

```bash
bb-cli pr create --fill                    # pre-fill title, description and destination from commits + Jira key
bb-cli pr create --fill --draft            # open as draft
bb-cli pr create --title "Fix bug" --yes   # explicit title and skip y/N prompt
```

`pr create` prints the resolved write plan (the `git push` commit and the `POST /pullrequests` payload) and prompts `Proceed? [y/N]: ` before making any remote changes. Pass `--title`, `--description` or `--destination` to override pre-filled values, or `--yes` to skip the prompt.

### Inspect failed pipeline logs (`bb-cli pipeline logs --failed`)

Thin human-friendly alias over `diagnose_pipeline_failure`:

```bash
bb-cli pipeline logs --failed                  # latest FAILED/ERROR pipeline of the current branch
bb-cli pipeline logs --failed --pipeline '{u}' # specific pipeline UUID
bb-cli pipeline logs --failed --raw            # only the extracted log sections (no headers or quoting)
bb-cli pipeline logs --failed --output json    # structured diagnosis items matching the MCP tool
```

### Short aliases

Common long generated command names and plural groups have short aliases that appear in `--help` and shell completion:

- Groups: `pipeline` (`pipelines`), `repo` (`repos`), `workspace` (`workspaces`), `project` (`projects`), `commit` (`commits`), `ref` (`refs`), `deployment` (`deployments`), `hook` (`hooks`), `report` (`reports`), `snippet` (`snippets`), `user` (`users`), `download` (`downloads`), `workflow` (`wf`).
- Pull requests: `bb-cli pr list` / `ls`, `pr view` / `get`, `pr edit`, `pr merge`, `pr decline` / `close`, `pr approve`, `pr diff`, `pr diffstat`, `pr patch`, `pr comments`, `pr comment`, `pr commits`, `pr checks`, `pr tasks`, `pr co` (`checkout`).
- Pipelines & repos: `bb-cli pipeline list` / `ls`, `pipeline view`, `pipeline run`, `pipeline stop`, `pipeline steps`, `bb-cli repo list`, `repo view`, `repo create`, `repo edit`, `repo delete`, `repo fork`.

## Common workflows

List pull requests:

```bash
bb-cli pr list --workspace myteam --repo-slug myrepo
```

Show machine-readable output:

```bash
bb-cli repos list-repositories-for-auser --workspace myteam --output json
```

Merge a pull request:

```bash
bb-cli pr merge-apull-request --workspace myteam --repo-slug myrepo --pull-request-id 42
```

Commit files without a git checkout. Each `--file` takes `<repository path>=<local file>` and can be repeated. Binary files are sent unchanged, and `--files` names a path to delete in the same commit. A new `--branch` starts from `--parents`, or from the main branch when `--parents` is omitted:

```bash
bb-cli repos create-a-commit-by-uploading-a-file --workspace myteam --repo-slug myrepo \
  --branch docs/update --parents "$(bb-cli refs get-a-branch --name main --output json | jq -r .target.hash)" \
  --message "Update the user guide" \
  --file docs/guide.pdf=build/guide.pdf \
  --file "docs/release notes.md=notes.md"
```

## Workflows (`bb-cli wf`)

A workflow runs several Bitbucket calls for you and prints a compact answer. Inside a checkout, it infers the workspace, repository and the open pull request of the current branch:

```bash
bb-cli wf triage-pr-comments          # open tasks + unresolved human review comments, blockers first
bb-cli wf apply-pr-feedback           # unresolved comments mapped onto current local files & lines
bb-cli wf prepare-pr-context          # branch, Jira key, diff stats, target branch, default reviewers
bb-cli wf open-pr --title "Fix bug"   # prints plan and prompts y/N (--yes skips the prompt)
bb-cli wf triage-pr-comments --trace  # per-step operation, requests, bytes, tokens and duration on stderr
bb-cli wf diagnose-pipeline-failure   # failed steps, failed tests and log errors of the branch's latest failed pipeline
bb-cli wf diagnose-pipeline-failure --pipeline '{uuid}'
bb-cli wf explain apply-pr-feedback   # the static plan
bb-cli wf validate [file]             # check the workflow definitions, e.g. in CI
```

`--workspace`, `--repo-slug`, `--pull-request-id` and `--branch` override what is inferred; inputs a workflow declares are flags too (`--file`, `--hunk`, `--pipeline`, `--title`). Write workflows show the resolved plan (git push and HTTP requests) and ask `Proceed? [y/N]: ` before changing remote state; pass `--yes` to skip the prompt. Several open pull requests for the branch, a target that cannot be inferred, missing required workflow inputs and an invalid `--cursor` exit with 2. See [Workflows](./workflows.md) for writing your own.

## Exit codes

`bb-cli` exits with a code that scripts (Jenkins, Bitbucket Pipelines, shell) can branch on. Errors are written to stderr; command output, including `--output json`, stays on stdout.

| Code | Meaning |
|---:|---|
| 0 | success |
| 1 | generic error, such as a 5xx response or a network failure |
| 2 | usage error: unknown command or flag, invalid flag value (including `--output` and `--file`), missing required flag |
| 3 | authentication or authorisation failure: no credentials, missing cookies for an internal-API command, 401 or 403 |
| 4 | not found: 404 |
| 5 | rate limited: 429 after the automatic retries, or a `Retry-After` longer than 30 s |
| 8 | `--exit-status`: the queried pipeline, pipeline step or commit status is not `SUCCESSFUL` |

`--exit-status` is available on the commands that get a single pipeline, pipeline step or commit status, for example `pipelines get-pipeline-for-repository`, `pipelines get-pipeline-step-for-repository` and `commit-statuses get-a-build-status-for-a-commit`. The result is printed as usual. The command then exits with 8 when the result is `FAILED`, `ERROR`, `STOPPED` or still running:

```bash
bb-cli pipelines get-pipeline-for-repository --pipeline-uuid "$UUID" --output json --exit-status
case $? in
  0) echo "pipeline passed" ;;
  8) echo "pipeline did not pass" ;;
  *) echo "bb-cli failed" ;;
esac
```

Command and flag names can be completed in the shell; see [Shell autocompletion](#shell-autocompletion).

## Discover commands quickly

```bash
bb-cli --help
bb-cli pr --help
bb-cli pr list-pull-requests --help
```

If you know the Bitbucket API area but not the exact command name, start with the group help first.

## Shell autocompletion

`bb-cli` can generate completion scripts for Bash, Fish, PowerShell, and Zsh:

```bash
# Bash
source <(bb-cli completion bash)

# Fish
bb-cli completion fish | source

# Zsh
source <(bb-cli completion zsh)
```

For PowerShell, run:

```powershell
bb-cli completion powershell | Out-String | Invoke-Expression
```

These commands enable completion for the current shell session. See
`bb-cli completion <shell> --help` for instructions on installing completion
persistently.

## When to use the CLI

Use `bb-cli` when you want:

- fast terminal access to Bitbucket Cloud
- scripts and shell automation
- easy inspection with `json` output
- direct control without adding Terraform state or an MCP host

## Related links

- [Canonical repository](https://github.com/FabianSchurig/bitbucket-cli)
- [MCP guide](./mcp.md)
- [Terraform provider docs](./index.md)
