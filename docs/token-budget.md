# Token budget harness (bb-mcp)

Every bb-mcp response ends up in an LLM context window. `TestTokenBudget_PRReviewSession`
(`cmd/bb-mcp/token_budget_test.go`) keeps that cost from silently growing: it runs a scripted
pull request review against the bb-mcp server with the default configuration and fails when a
step costs more tokens than its budget.

```mermaid
flowchart LR
  REC[record mode<br/>real Bitbucket] --> RAW[(raw recording<br/>outside the repo)]
  RAW --> SCRUB[tokenbudget.Scrub]
  SCRUB --> FX[(cmd/bb-mcp/testdata/token-budget/pr-review)]
  FX --> RP[tokenbudget.ReplayTransport]
  RP --> CL[shared client]
  CL --> SRV[bb-mcp server<br/>in-memory MCP transport]
  SES[scripted PR review] --> SRV
  SRV --> EST[bytes / 3.5]
  EST --> CHK{budgets.yaml}
```

## The session

| Step | MCP request |
| --- | --- |
| `tools/list` | `tools/list` (JSON of all listed tools) |
| `list_open_pull_requests` | `bitbucket_pr` `listPullRequests`, `state=OPEN` |
| `get_pull_request` | `bitbucket_pr` `getAPullRequest` |
| `list_comments` | `bitbucket_pr` `listCommentsOnAPullRequest` |
| `diffstat` | `bitbucket_pr` `getTheDiffStatForAPullRequest` |
| `commits` | `bitbucket_pr` `listCommitsOnAPullRequest` |
| `patch` | `bitbucket_pr` `getThePatchForAPullRequest` |

A step costs the estimated tokens of the tool result text (the default `markdown` format);
`session` is the sum. The estimate is `bytes / 3.5`, rounded up (`tokenbudget.EstimateTokens`):
cheap, deterministic and free of tokenizer dependencies. It only has to move in the same
direction as real token counts.

The test runs offline: Bitbucket responses are replayed from the fixtures through the client's
HTTP transport, and a request without a recording fails the step. The test also fails when a
recording is never requested, so fixtures and session cannot drift apart.

```bash
go test -run TestTokenBudget -v ./cmd/bb-mcp/
```

prints the per-step table (`step`, `bytes`, `budget`, `actual`, `diff`, `status`). On a failure
the message names every step over budget, its budget and the actual value.

## Budgets

`cmd/bb-mcp/testdata/token-budget/budgets.yaml` holds one budget per MCP mode (`grouped`, the
default, and `tiered`; the session runs the default configuration in each mode and calls the
mode's pull request read tool): a limit per step, including
`tools/list`, and one for the session. Every measured step needs a budget, and every budgeted
step must be measured.

- **Tighten** a budget when a change makes responses smaller: set the step (and `session`) to
  the new `actual` value in the same pull request. Later slices (bounded lists, compact
  formats, tool surface modes) are expected to do this.
- **Raise** a budget only for a deliberate trade-off, and explain it in the pull request.
- A new MCP mode gets its own top-level entry once the session can run in it.
- The daily schema sync can grow `tools/list` when Bitbucket adds operations; the failing
  `go test` then shows by how much, and the budget is raised in a follow-up after review.

## Fixtures

`cmd/bb-mcp/testdata/token-budget/pr-review/` contains `fixtures.json` (session parameters and
the recorded exchanges: method, URL, status, content type, redirect target, body file) and one
body file per response. They were recorded from a small real pull request (6 files, 1 commit,
no comments) and scrubbed with `tokenbudget.Scrub` into a synthetic but structurally identical
set, because this repository is public:

- workspace and repository become `acme/sample-repo`;
- users become `User A`, … (`user-a` nicknames, `<noreply>` addresses); UUIDs, account ids and
  commit hashes become deterministic fakes (short hashes stay prefixes of full ones, redirects
  still lead to the recorded URL);
- avatar links become one placeholder, e-mail addresses `noreply`;
- titles, descriptions, commit messages, rendered markup, branch names, file paths and patch
  content are rewritten word by word into filler words of the same length, keeping markdown,
  HTML tags, punctuation, digits, diff headers and line structure — so sizes, and therefore
  token counts, stay representative.

`TestTokenBudget_FixturesAreScrubbed` fails if a fixture contains an e-mail address, an
Atlassian token, an `Authorization` value, an avatar service or `*.atlassian.net` URL, the
string `werfen`, the configured `BITBUCKET_USERNAME`/`BITBUCKET_TOKEN`, or a UUID or account id
that is not a scrubbed placeholder. Review the diff of re-recorded fixtures anyway: free text
in fields the scrubber does not know is only covered by these patterns.

### Re-recording

Re-record when the session changes (new step, different arguments) or the fixtures no longer
represent Bitbucket's responses. Use a small repository you may record from, keep the raw
recording outside the repository and delete it afterwards. A session makes about ten API calls.

```bash
export BITBUCKET_USERNAME=... BITBUCKET_TOKEN=...
BB_TOKEN_BUDGET_RECORD=/tmp/bb-raw/pr-review \
BB_TOKEN_BUDGET_WORKSPACE=<workspace> BB_TOKEN_BUDGET_REPO=<repo> BB_TOKEN_BUDGET_PR=<id> \
  go test -run TestTokenBudget_PRReviewSession -count=1 -v ./cmd/bb-mcp/
```

This records the session into the raw directory, rewrites the scrubbed fixtures, replays them
and prints the measured table; budgets are not checked in this mode. If the raw directory
already holds a recording, it is scrubbed again without calling Bitbucket, which is how
scrubber changes are applied. Then update `budgets.yaml` from the table, run
`go test -run TestTokenBudget ./cmd/bb-mcp/` and review the fixture diff before committing.

## Exact token counts (optional)

`scripts/token_benchmark.py` reports exact tokenizer counts next to the estimate, for
comparison with LLM benchmarks. It is not part of CI and needs `pip install tiktoken`
(without it only the estimate is printed):

```bash
BB_TOKEN_BUDGET_DUMP=/tmp/bb-mcp-session go test -run TestTokenBudget_PRReviewSession -count=1 ./cmd/bb-mcp/
python3 scripts/token_benchmark.py /tmp/bb-mcp-session --encoding o200k_base
```

## Reusing the harness

Package `internal/tokenbudget` provides the pieces for other sessions:
`LoadFixtures`/`SaveFixtures` (fixture directory), `NewReplayTransport` (offline
`http.RoundTripper`, set with `client.SetTransport`), `Recorder` (recording `http.RoundTripper`),
`Scrub`, `EstimateTokens`/`Measure`, and `LoadBudgets`/`Check` with `Report.Table` and
`Report.Failures`.
