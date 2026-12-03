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
| `discover` | catalog mode only: `bitbucket_discover`, `query="diffstat of pull request"` |
| `list_open_pull_requests` | `bitbucket_pr` `listPullRequests`, `state=OPEN` |
| `get_pull_request` | `bitbucket_pr` `getAPullRequest` |
| `list_comments` | `bitbucket_pr` `listCommentsOnAPullRequest` |
| `diffstat` | `bitbucket_pr` `getTheDiffStatForAPullRequest` |
| `commits` | `bitbucket_pr` `listCommitsOnAPullRequest` |
| `patch` | `bitbucket_pr` `getThePatchForAPullRequest` |
| `large_pr/comments` | `bitbucket_pr` `listCommentsOnAPullRequest` (8 comments) |
| `large_pr/diffstat` | `bitbucket_pr` `getTheDiffStatForAPullRequest` (51 files) |
| `large_pr/commits` | `bitbucket_pr` `listCommitsOnAPullRequest` (9 commits) |

The `large_pr/` steps read a second, synthetic pull request (see [Fixtures](#fixtures)), because
the recorded one has no comments, one commit and six files.

A step costs the estimated tokens of the tool result text (the default `csv` format and
`concise` view);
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
default, `tiered` and `catalog`; the session runs the default configuration in each mode and calls the
mode's pull request read tool, in catalog mode `bitbucket_execute_read` with the parameters in
`inputs`): a limit per step, including
`tools/list`, and one for the session. Every measured step needs a budget, and every budgeted
step must be measured.

- **Tighten** a budget when a change makes responses smaller: set the step (and `session`) to
  the new `actual` value in the same pull request. Later slices (bounded lists, compact
  formats, tool surface modes) are expected to do this.
- **Raise** a budget only for a deliberate trade-off, and explain it in the pull request.
- A new MCP mode gets its own top-level entry once the session can run in it.

### Headroom policy

Budgets have no headroom: each is the value measured when it was last set, so any growth fails
`go test` in the pull request that causes it.

- **Response budgets** (every step except `tools/list`) depend only on this repository's code,
  presets and fixtures. They stay exact and are only changed by a reviewed pull request.
- **`tools/list`** also grows and shrinks with Bitbucket's published API. The daily
  [schema sync](../.github/workflows/schema-sync.yml) therefore re-baselines it whenever the
  schema changed, before it runs the tests:

  ```bash
  BB_TOKEN_BUDGET_REBASELINE=1 go test -run '^TestTokenBudget_PRReviewSession$' -count=1 -v ./cmd/bb-mcp/
  ```

  This sets the `tools/list` budget of every mode to the measured value, moves its `session` by the
  same amount (`tokenbudget.Rebaseline` keeps the file's comments) and then checks every budget
  as usual, so a response that grew still fails the sync. The new budget is committed with the
  regenerated `tools/list` golden; the old and new value are in the job log
  (`re-baselined grouped tools/list budget: …`, likewise for `tiered`). A pull request that changes `tools/list`
  itself still updates the budget by hand.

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

`cmd/bb-mcp/testdata/token-budget/pr-large/` is a synthetic pull request 2 in the same
repository: 8 comments (6 inline, one reply, one resolved, two with suggestion blocks), a
diffstat of 51 files (modified, added, removed, renamed) and 9 commits. Its bodies follow the
shape of Bitbucket's responses and the scrubbed placeholders (users `User A`…, fake UUIDs and
account ids, filler words), and the same leak test covers it. It is not re-recorded; edit it by
hand when a step needs other data, and update the budgets from the table. The Response view
goldens in `internal/view/testdata/golden/` use it too.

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
