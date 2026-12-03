#!/usr/bin/env python3
"""Generate a migration guide from the legacy terraform-provider-bitbucket."""

import argparse
import html
import re
import ssl
import sys
import urllib.request
from dataclasses import dataclass, field
from pathlib import Path
from typing import Iterable
from urllib.error import HTTPError, URLError

LEGACY_BASE = "https://raw.githubusercontent.com/DrFaust92/terraform-provider-bitbucket/master"
CURRENT_DOCS_BASE = "https://github.com/FabianSchurig/bitbucket-cli/blob/main/docs"

CURRENT_KIND_PATH = {
    "resource": "resources",
    "data-source": "data-sources",
}

CURRENT_ALIAS = {
    ("resource", "bitbucket_branch_restriction"): ["bitbucket_branch_restrictions"],
    ("resource", "bitbucket_branching_model"): ["bitbucket_branching_model"],
    ("resource", "bitbucket_commit_file"): ["bitbucket_commit_file"],
    ("resource", "bitbucket_default_reviewers"): ["bitbucket_default_reviewers"],
    ("resource", "bitbucket_deploy_key"): ["bitbucket_repo_deploy_keys"],
    ("resource", "bitbucket_deployment"): ["bitbucket_deployments"],
    ("resource", "bitbucket_deployment_variable"): ["bitbucket_deployment_variables"],
    ("resource", "bitbucket_gpg_key"): ["bitbucket_gpg_keys"],
    ("resource", "bitbucket_forked_repository"): ["bitbucket_forked_repository"],
    ("resource", "bitbucket_group"): [],
    ("resource", "bitbucket_group_membership"): [],
    ("resource", "bitbucket_hook"): ["bitbucket_hooks"],
    ("resource", "bitbucket_pipeline_schedule"): ["bitbucket_pipeline_schedules"],
    ("resource", "bitbucket_pipeline_ssh_key"): ["bitbucket_pipeline_ssh_keys"],
    ("resource", "bitbucket_pipeline_ssh_known_host"): ["bitbucket_pipeline_known_hosts"],
    ("resource", "bitbucket_project"): ["bitbucket_projects"],
    ("resource", "bitbucket_project_branching_model"): ["bitbucket_project_branching_model"],
    ("resource", "bitbucket_project_default_reviewers"): ["bitbucket_project_default_reviewers"],
    ("resource", "bitbucket_project_group_permission"): ["bitbucket_project_group_permissions"],
    ("resource", "bitbucket_project_user_permission"): ["bitbucket_project_user_permissions"],
    ("resource", "bitbucket_repository"): [
        "bitbucket_repos",
        "bitbucket_repo_settings",
        "bitbucket_pipeline_config",
    ],
    ("resource", "bitbucket_repository_group_permission"): ["bitbucket_repo_group_permissions"],
    ("resource", "bitbucket_repository_user_permission"): ["bitbucket_repo_user_permissions"],
    ("resource", "bitbucket_repository_variable"): ["bitbucket_pipeline_variables"],
    ("resource", "bitbucket_ssh_key"): ["bitbucket_ssh_keys"],
    ("resource", "bitbucket_workspace_hook"): ["bitbucket_workspace_hooks"],
    ("resource", "bitbucket_workspace_variable"): ["bitbucket_workspace_pipeline_variables"],
    ("data-source", "bitbucket_current_user"): ["bitbucket_current_user"],
    ("data-source", "bitbucket_deployment"): ["bitbucket_deployments"],
    ("data-source", "bitbucket_deployments"): ["bitbucket_deployments"],
    ("data-source", "bitbucket_file"): ["bitbucket_commit_file"],
    ("data-source", "bitbucket_group"): [],
    ("data-source", "bitbucket_group_members"): [],
    ("data-source", "bitbucket_groups"): [],
    ("data-source", "bitbucket_hook_types"): ["bitbucket_hook_types"],
    ("data-source", "bitbucket_ip_ranges"): [],
    ("data-source", "bitbucket_pipeline_oidc_config"): ["bitbucket_pipeline_oidc"],
    ("data-source", "bitbucket_pipeline_oidc_config_keys"): ["bitbucket_pipeline_oidc_keys"],
    ("data-source", "bitbucket_project"): ["bitbucket_projects"],
    ("data-source", "bitbucket_repository"): ["bitbucket_repos"],
    ("data-source", "bitbucket_user"): ["bitbucket_users"],
    ("data-source", "bitbucket_workspace"): ["bitbucket_workspaces"],
    ("data-source", "bitbucket_workspace_members"): ["bitbucket_workspace_members"],
}

OBJECT_NOTES = {
    ("resource", "bitbucket_repository"): (
        "The legacy repository resource bundled core repository CRUD, pipeline "
        "enablement, and override-settings flags. In the new provider, core CRUD "
        "stays on `bitbucket_repos`, pipeline enablement moves to "
        "`bitbucket_pipeline_config`, and repository settings have their own "
        "`bitbucket_repo_settings` resource."
    ),
    ("resource", "bitbucket_repository_variable"): (
        "Legacy repository variables map to the pipelines variable API. Use "
        "`bitbucket_pipeline_variables` and rename `owner`/`repository` to "
        "`workspace`/`repo_slug`."
    ),
    ("resource", "bitbucket_workspace_variable"): (
        "Workspace variables now live under the pipelines API as "
        "`bitbucket_workspace_pipeline_variables`."
    ),
    ("resource", "bitbucket_deploy_key"): (
        "The generated provider exposes deploy keys as `bitbucket_repo_deploy_keys` "
        "and also has separate project-level deploy key resources."
    ),
    ("data-source", "bitbucket_file"): (
        "The legacy `bitbucket_file` data source maps most closely to "
        "`bitbucket_commit_file`, which reads file content via the commit-file "
        "endpoint."
    ),
    ("data-source", "bitbucket_current_user"): (
        "The legacy data source also fetched `/user/emails`. The generated provider "
        "splits that into `bitbucket_current_user` plus `bitbucket_user_emails` when "
        "you need email addresses."
    ),
    ("resource", "bitbucket_deployment"): (
        "Each `bitbucket_deployments` instance manages one environment: `name`, "
        "`environment_type = { name = ... }` (legacy `stage`) and "
        "`restrictions = { admin_only = ... }`. Renames apply in place; changing "
        "the type replaces the environment. See the "
        "[deployment environments guide](./docs/guides/deployment-environments.md) "
        "for importing existing environments."
    ),
    ("data-source", "bitbucket_deployment"): (
        "Use `bitbucket_deployments` with the identifying path parameters for a "
        "single deployment; omit the single-resource expectation and treat the "
        "response as the generic deployment payload."
    ),
    ("resource", "bitbucket_group"): (
        "Workspace group management is not currently exposed by the generated "
        "provider because those endpoints are not represented in the generated "
        "Terraform docs."
    ),
    ("resource", "bitbucket_group_membership"): (
        "Group membership management is not currently exposed by the generated "
        "provider."
    ),
    ("data-source", "bitbucket_group"): (
        "Group lookup is not currently exposed by the generated provider."
    ),
    ("data-source", "bitbucket_group_members"): (
        "Group member lookup is not currently exposed by the generated provider."
    ),
    ("data-source", "bitbucket_groups"): (
        "Group listing is not currently exposed by the generated provider."
    ),
    ("data-source", "bitbucket_ip_ranges"): (
        "The generated provider does not currently expose Bitbucket IP ranges as a "
        "Terraform data source."
    ),
}

COMMON_RENAMES = [
    (
        "Provider `password`",
        "Provider `token`",
        "The new provider only accepts `token`; `BITBUCKET_PASSWORD` is replaced by "
        "`BITBUCKET_TOKEN`.",
    ),
    (
        "Provider `oauth_client_id`, `oauth_client_secret`, `oauth_token`",
        "No direct equivalent",
        "The generated provider currently supports API tokens and "
        "workspace/repository access tokens only.",
    ),
    (
        "`owner`",
        "`workspace`",
        "Most repository/project scoped resources renamed the workspace path "
        "parameter to match Bitbucket Cloud OpenAPI naming.",
    ),
    (
        "`repository` or legacy repository name/slug fields",
        "`repo_slug`",
        "The generated provider consistently uses the Bitbucket path parameter name "
        "`repo_slug`.",
    ),
    (
        "Singular resource names like `bitbucket_repository`",
        "Plural/group-based names like `bitbucket_repos`",
        "Generated resources follow API operation groups instead of the legacy "
        "hand-written naming scheme.",
    ),
]

@dataclass
class DocObject:
    kind: str
    name: str
    title: str = ""
    doc_link: str = ""
    doc_available: bool = True
    inputs_required: list[str] = field(default_factory=list)
    inputs_optional: list[str] = field(default_factory=list)
    read_only: list[str] = field(default_factory=list)
    endpoints: list[str] = field(default_factory=list)

    @property
    def inputs(self) -> list[str]:
        return dedupe(self.inputs_required + self.inputs_optional)


def dedupe(items: Iterable[str]) -> list[str]:
    seen = set()
    result = []
    for item in items:
        if item and item not in seen:
            seen.add(item)
            result.append(item)
    return result


def fetch(url: str, *, required: bool = True, timeout: int = 20) -> str | None:
    """Fetch UTF-8 text from a URL with timeout and optional missing-file tolerance."""
    request = urllib.request.Request(url, headers={"User-Agent": "bitbucket-cli-migration-generator"})
    try:
        with urllib.request.urlopen(
            request,
            timeout=timeout,
            context=ssl.create_default_context(),
        ) as response:
            return response.read().decode("utf-8")
    except (HTTPError, URLError, TimeoutError) as error:
        if required:
            raise RuntimeError(f"failed to fetch {url}: {error}") from error
        print(f"warning: skipping unavailable URL {url}: {error}", file=sys.stderr)
        return None


def parse_bullets(section: str, current: bool) -> list[str]:
    """Parse top-level markdown bullets and intentionally ignore nested schema bullets."""
    items = []
    for line in section.splitlines():
        line = line.rstrip()
        if current:
            match = re.match(r"- `([^`]+)`", line)
        else:
            match = re.match(r"\* `([^`]+)`", line.strip())
        if match:
            items.append(match.group(1))
    return items


def split_section(text: str, start: str, stops: list[str]) -> str:
    if start not in text:
        return ""
    tail = text.split(start, 1)[1]
    end = len(tail)
    for stop in stops:
        index = tail.find(stop)
        if index != -1:
            end = min(end, index)
    return tail[:end]


def get_legacy_doc_url(kind: str, name: str) -> str:
    base = name.removeprefix("bitbucket_")
    return (
        "https://github.com/DrFaust92/terraform-provider-bitbucket/blob/master/docs/"
        f"{CURRENT_KIND_PATH[kind]}/{base}.md"
    )


def get_current_doc_url(kind: str, name: str) -> str:
    base = name.removeprefix("bitbucket_").replace("_", "-")
    return f"{CURRENT_DOCS_BASE}/{CURRENT_KIND_PATH[kind]}/{base}.md"


def parse_current_doc(path: Path, kind: str) -> DocObject:
    """Parse one generated doc in ./docs/resources or ./docs/data-sources."""
    text = path.read_text()
    title_match = re.search(r"^#\s+(.+)$", text, re.M)
    if title_match is None:
        raise ValueError(f"missing Terraform object heading in {path}")
    title = title_match.group(1)
    name_match = re.search(r"(bitbucket_[^\s]+)", title)
    if name_match is None:
        raise ValueError(f"missing Terraform object name in heading for {path}")
    name = name_match.group(1)
    doc = DocObject(kind=kind, name=name, title=title, doc_link=get_current_doc_url(kind, name))
    doc.inputs_required = parse_bullets(
        split_section(text, "### Required", ["### Optional", "### Read-Only", "##"]),
        True,
    )
    doc.inputs_optional = parse_bullets(
        split_section(text, "### Optional", ["### Read-Only", "##"]),
        True,
    )
    doc.read_only = parse_bullets(split_section(text, "### Read-Only", ["##"]), True)
    for line in text.splitlines():
        if (
            line.startswith("| ")
            and "`" in line
            and not line.startswith("| Operation")
            and not line.startswith("|-----------")
        ):
            cols = [col.strip() for col in line.strip("|").split("|")]
            if len(cols) >= 3 and cols[1].startswith("`"):
                doc.endpoints.append(
                    f"{cols[0]} {cols[1].strip('`')} {cols[2].strip('`')}"
                )
    doc.endpoints = dedupe(doc.endpoints)
    return doc


def parse_legacy_doc(kind: str, name: str) -> DocObject:
    """Parse one legacy markdown doc from the DrFaust92 provider, if it exists."""
    base = name.removeprefix("bitbucket_")
    doc_url = f"{LEGACY_BASE}/docs/{CURRENT_KIND_PATH[kind]}/{base}.md"
    link = get_legacy_doc_url(kind, name)
    text = fetch(doc_url, required=False)
    if text is None:
        return DocObject(kind=kind, name=name, title=name, doc_link=link, doc_available=False)
    title_match = re.search(r"^#\s+([^\n]+)", text, re.M)
    title = name
    if title_match:
        title = html.unescape(title_match.group(1).replace("\\_", "_"))
    doc = DocObject(kind=kind, name=name, title=title, doc_link=link)
    args = split_section(
        text,
        "## Argument Reference",
        ["## Attributes Reference", "## Import", "## Attributes", "### "],
    )
    attrs = split_section(text, "## Attributes Reference", ["## Import", "### "])
    for line in args.splitlines():
        match = re.match(r"\* `([^`]+)` - \((Required|Optional)\)", line.strip())
        if not match:
            continue
        if match.group(2) == "Required":
            doc.inputs_required.append(match.group(1))
        else:
            doc.inputs_optional.append(match.group(1))
    doc.read_only = parse_bullets(attrs, False)
    return doc

def current_objects(repo_root: Path) -> dict[tuple[str, str], DocObject]:
    docs = {}
    for kind, subdir in CURRENT_KIND_PATH.items():
        for path in sorted((repo_root / "docs" / subdir).glob("*.md")):
            doc = parse_current_doc(path, kind)
            docs[(kind, doc.name)] = doc
    return docs


def legacy_names() -> dict[str, list[str]]:
    provider = fetch(f"{LEGACY_BASE}/bitbucket/provider.go")
    return {
        "resource": re.findall(r'"(bitbucket_[^"]+)":\s+resource', provider),
        "data-source": re.findall(r'"(bitbucket_[^"]+)":\s+data', provider),
    }


def current_targets(kind: str, name: str) -> list[str]:
    """Current equivalents of a legacy object; [] (legacy-only) when unmapped.

    The legacy provider's object list is fetched live, so a resource added
    upstream must not crash the generator before someone maps it.
    """
    return CURRENT_ALIAS.get((kind, name), [])


def mapped_current_objects(
    kind: str, name: str, current: dict[tuple[str, str], DocObject]
) -> list[DocObject]:
    mapped_names = current_targets(kind, name)
    return [
        current[(kind, mapped_name)]
        for mapped_name in mapped_names
        if (kind, mapped_name) in current
    ]


def format_doc_link(doc: DocObject) -> str:
    if doc.doc_available:
        return f"[`{doc.name}`]({doc.doc_link})"
    return f"`{doc.name}` (legacy doc not available)"


def make_overview(
    kind: str, legacy: list[str], current: dict[tuple[str, str], DocObject]
) -> tuple[list[str], list[str], list[str]]:
    matched = []
    legacy_only = []
    mapped_current = set()
    for name in legacy:
        targets = current_targets(kind, name)
        if targets:
            matched.append(name)
            mapped_current.update(targets)
        else:
            legacy_only.append(name)
    current_names = sorted(name for doc_kind, name in current if doc_kind == kind)
    new_only = [name for name in current_names if name not in mapped_current]
    return matched, legacy_only, new_only


# Changes to bb-mcp and bb-cli that users must act on, rendered after the
# Terraform guide in this order. Each entry is (heading, markdown body).
RELEASE_NOTES: list[tuple[str, str]] = [
    (
        "`bb-mcp`: `mcp_config.yaml` is merged over the defaults",
        """\
Earlier `bb-mcp` releases used a user `mcp_config.yaml` *instead of* the embedded default configuration. It is now merged over the defaults, so a file with a single `tool_overrides` entry keeps the default `DELETE` denial and the hidden `bitbucket_addon` / `bitbucket_properties` tools.

If you relied on the old replace semantics:

- To expose `DELETE`, set `server.allowed_methods` explicitly, e.g. `["GET", "POST", "PUT", "PATCH", "DELETE"]`.
- To show every tool, set `server.ignored_tools: []`.
- Default description overrides stay unless you override them; set `description: ""` to fall back to the generated description.
- `allowed_methods: []` used to allow every method and is now a startup error. List the methods you want explicitly.

See [Configuration merge semantics](./docs/mcp.md#configuration-merge-semantics).""",
    ),
    (
        "`bb-mcp`: operation description overrides reach clients",
        """\
`tool_overrides.<tool>.operations.<id>.description` used to appear only in [tools-reference.md](docs/tools-reference.md). It now also replaces the operation's summary in the `operation` parameter description that clients receive in `tools/list`. With the default configuration this adds the curated guidance for 23 operations across 7 tools (about 4 KB). To keep the old text for an operation, set its override to `""` in your `mcp_config.yaml`.""",
    ),
    (
        "`bb-mcp`: list results are bounded",
        """\
Earlier `bb-mcp` releases followed every page of a list, so listing pull requests or repositories could return hundreds of items. List operations now return at most `limit` items (default 30, max 100) and end with a `# showing 30 of 76 — pass cursor=…` line when more items exist.

- To get more items, pass the `cursor` from that line with the same operation and parameters, or raise `limit`.
- Prefer narrowing with Bitbucket's `q` filter over paging through long lists.
- `bb-cli` still returns every page by default (`--all=true`) and gains `--limit`. The Terraform provider always reads complete lists.

See [List results are bounded](./docs/mcp.md#list-results-are-bounded).""",
    ),
    (
        "`bb-mcp`: concise results by default",
        """\
Tool results used to contain the whole Bitbucket response. They now default to `view: "concise"`: pull requests show their key fields (getting one drops from about 6,200 to about 720 tokens on the test fixture), and other responses leave out links other than the web page, avatars, server-rendered HTML, summaries that repeat the description, and empty values. Long text is cut and a `# truncated: …` footer says how to get it.

- To get the previous output for a call, pass `view: "full"`. To choose fields, pass `fields`, e.g. `["id","title","author.display_name"]`; an unknown field returns an error listing the valid keys.
- With `--output json`, shaped results are compact JSON; `view: "full"` keeps the previous indented JSON.
- Markdown tables are no longer padded to a common column width, and multi-line values in tables are put on one line, in `bb-mcp` and in `bb-cli --output markdown`. `bb-cli` otherwise still shows the full response, and `--output json` is unchanged.
- `tools/list` grows by about 1,600 tokens (the two arguments on every tool).

See [Concise results](./docs/mcp.md#concise-results).""",
    ),
    (
        "`bb-mcp`: switching to tiered tools",
        """\
`grouped` stays the default mode and its tools are unchanged, apart from the corrected `bitbucket_deployments` operation guidance (it named the non-existent operations `findDeployments` and `findEnvironments`; it now describes `getDeploymentsForRepository` and `getEnvironmentsForRepository`).

To switch, set `server.mode: tiered` in `mcp_config.yaml` or start `bb-mcp --mode tiered`. Then:

- Each `bitbucket_<group>` tool becomes up to three tools, `bitbucket_<group>_read`, `_write` and `_destructive`, annotated with `readOnlyHint` / `destructiveHint`. Merge and decline move to `bitbucket_pr_destructive`.
- Pass the request body as one `body` object, e.g. `{"title": "T", "source": {"branch": {"name": "feature"}}}`, instead of `body_title` and `body_source_branch_name`. Tiered tools do not advertise `body_*` fields.
- `tool_overrides` and `ignored_tools` keyed by `bitbucket_<group>` keep working and apply to every tier of the group. Clients or prompts that call tools by name must use the tier names; the built-in Playbooks resolve them automatically.

New settings that work in both modes: `read_only` / `--read-only`, `toolsets` / `--toolsets` and `exclude_tools` / `--exclude-tools`. The default `allowed_methods` blocks `DELETE` but not merge or decline, which are `POST`s; use `--read-only` or `exclude_tools: [bitbucket_pr_destructive]` to block them. See [Tool modes](./docs/mcp.md#tool-modes).""",
    ),
    (
        "`bb-mcp`: CSV results and more view presets",
        """\
Tool results are now encoded as CSV by default (`--output csv`): a list is a header row of dot paths and one row per item, a single object `field: value` lines. On the test fixtures this is the smallest encoding, e.g. a diffstat of 51 files costs about 1,060 tokens instead of 1,250 as a markdown table (7,900 for the full response).

- To keep the previous encoding, start the server with `--output markdown`.
- A truncated list ends with `# total: 76` and `# next: <cursor>` lines instead of `# showing 30 of 76 — pass cursor=…`; pass the `next` value as `cursor`. The other formats keep the old footer.
- PR comments, commits, diffstat, pipelines, pipeline steps, repositories and workspaces have `concise`/`detailed` presets now, like pull requests. Comment text is never cut. Pass `view: "full"` for the whole response.
- `--output id` uses each resource's identifier, e.g. the file path for diffstat entries, which previously returned an error.
- Patches, diffs and logs longer than 32,000 bytes are cut at a line end in the `concise` view, with a `# truncated: showing lines 1-N of M …` note; pass `view: "full"` for the whole text.

See [Encodings](./docs/mcp.md#encodings) and [View presets](./docs/mcp.md#view-presets).""",
    ),
    (
        "`bb-mcp`: catalog mode",
        """\
A third tool mode, `catalog` (`server.mode: catalog` or `bb-mcp --mode catalog`), lists about 1,550 tokens of tools instead of about 37,200 (`grouped`) or 15,000 (`tiered`), and still reaches every operation. `grouped` stays the default.

- `bitbucket_discover(query, group?)` returns the 5 best operation ids for a plain-language query, with their inputs; `bitbucket_describe(operation)` shows the full parameters and body schema.
- `bitbucket_execute_read`, `_write` and `_destructive` run an operation by id: parameters and `body` go into `inputs`, `limit`, `cursor`, `view` and `fields` next to it. A call with the wrong tier names the right tool; an unknown id returns the 3 closest ids.
- `server.primary_tools` (default `listPullRequests`, `getAPullRequest`, `listCommentsOnAPullRequest`, `getPipelinesForRepository`) adds a dedicated `bitbucket_<operation id>` tool per listed operation.
- All policy settings apply. `--read-only` removes `bitbucket_execute_write` and `bitbucket_execute_destructive`, and `exclude_tools: [bitbucket_execute_destructive]` hides destructive operations in every mode.

Clients or prompts that call tools by name must use the catalog names; the built-in Playbooks resolve them automatically. See [Catalog mode](./docs/mcp.md#catalog-mode).""",
    ),
    (
        "`bb-mcp`: `bitbucket_comments_griller` is now the `triage_pr_comments` workflow",
        """\
The `bitbucket_comments_griller` Playbook prompt is replaced by the `triage_pr_comments` prompt. It calls the new `triage_pr_comments` tool, which fetches the open tasks and unresolved human comments of the pull request in one call, instead of telling the model to list and filter comments itself. The grilling guidance is unchanged.

- Clients that request the prompt by name need to use `triage_pr_comments`.
- The tool infers the pull request from the checked-out branch, so the prompt's `pull_request_id` argument is now optional.
- Hide the tool and its prompt with `exclude_tools: [triage_pr_comments]`.

See [Workflow tools](./docs/mcp.md#workflow-tools) and [Workflows](./docs/workflows.md).""",
    ),
    (
        "`bb-mcp` and workflows: `bitbucket_pr_reviewer` is now `pr_review_context` and `get_pr_diff_chunk`",
        """\
Two new workflows (exposed as MCP tools, MCP prompt and `bb-cli wf` commands) let a review agent read a pull request in bounded pieces instead of fetching its whole patch (210,000 tokens for one real pull request):

- `pr_review_context` (MCP tool, MCP prompt replacing the `bitbucket_pr_reviewer` Playbook, and `bb-cli wf pr-review-context`) returns the summary, the changed files as a CSV table (path, status, lines added and removed), build statuses and the open blockers within 4,000 tokens; on the 51-file test fixture it costs about 1,640. Lockfiles and generated files are not listed but counted and named in one `# note: excluded …` line.
- `get_pr_diff_chunk` (MCP tool with `file`, `hunk`, `cursor`, and `bb-cli wf get-pr-diff-chunk [--file <path>] [--hunk <n>]`) returns the diff one file and hunk at a time; long hunks come in parts with their own `@@` line numbers. Without `file` it walks every listed file and skips files with a `Code generated … DO NOT EDIT` or `@generated` header. Its cursor fails once the pull request gets new commits; start again without it.
- Clients that requested the `bitbucket_pr_reviewer` prompt need to use `pr_review_context`. Because the workflow infers the pull request from the checked-out branch, `pull_request_id` is now optional. Hide either tool with `exclude_tools` (hiding `get_pr_diff_chunk` also hides the `pr_review_context` prompt).
- Truncated pull request diffs and patches (`getThePatchForAPullRequest`, `listChangesInAPullRequest`) now point at `get_pr_diff_chunk` instead of `view=full`.
- The exclusion globs are the workflows' `vars.exclude`; to change them, copy both workflows into your user workflow file.

User workflow files can use the new building blocks: `inputs` (typed MCP tool properties and CLI flags), `${input.<name>}`, `${steps.<id>.<path>}`, `output.sections` (with `table` and `verbatim`), `{{tool "<workflow>"}}` in prompts, and the step kinds `diff_filter` and `diff_split`. See [Workflow tools](./docs/mcp.md#workflow-tools) and [Workflows](./docs/workflows.md).""",
    ),
    (
        "`bb-cli` and `bb-mcp`: `diagnose_pipeline_failure` workflow",
        """\
A new workflow explains a failed pipeline without downloading its logs. The `diagnose_pipeline_failure` MCP tool (optional `pipeline`, `cursor`) and `bb-cli wf diagnose-pipeline-failure [--pipeline <uuid>]` take the latest `FAILED` or `ERROR` pipeline of the checked-out branch (or the pipeline given) and return its failed steps, the failed tests of published test reports, and otherwise the error lines of each step log with three lines of context. It reads only the last 256 KB of a log with an HTTP `Range` request (1 MB when nothing matched); on the test fixture a 3 MB log costs about 400 tokens.

- The tool is read-only and listed only when the configuration exposes the pipeline operations it calls (`read_only`, `toolsets`, `exclude_tools`, `allowed_methods`); hide it with `exclude_tools: [diagnose_pipeline_failure]`.
- The error patterns (gcc/clang, Go, pytest, Maven, npm and a generic `exit code N`) are YAML: set `toolchains` on the `log_extract` step in your user workflow file to change them.
- User workflow files can use the new step kinds `pipeline_select`, `pipeline_steps`, `test_reports` and `log_extract`, and `output.max_text`.

See [Workflow tools](./docs/mcp.md#workflow-tools) and [Workflows](./docs/workflows.md).""",
    ),
    (
        "`bb-mcp` & `bb-cli`: write workflows with stateless confirmation (`prepare_pr_context`, `open_pr`)",
        """\
Workflows now support write and destructive steps with stateless confirmation, plus a `git` step kind and two new built-in workflows: `prepare_pr_context` (`read`) and `open_pr` (`write`).

- Calling a write workflow without a confirmation token performs no git push and no API write: it returns the resolved plan and an HMAC confirmation token (`BB_MCP_WORKFLOW_KEY`, falling back to a random per-process key; 10-minute expiry). Retries run writes only if the freshly resolved plan hashes to the same value.
- `bb-mcp` maps confirmation-required results to MCP `input_required` (`InputRequests` + `RequestState`) for clients supporting form elicitation, or returns `# confirm: <token>` for `confirm` retries. `bb-cli wf open-pr` prints the plan and prompts `Proceed? [y/N]: ` (`--yes` skips the prompt).
- User-defined write workflows are allowed by default whenever policy exposes their operations; destructive workflows require `server.allow_destructive_workflows: true` in `mcp_config.yaml`.
- `createAPullRequest` and `updateAPullRequest` now expose `source.branch.name` and `destination.branch.name` in the catalog, CLI flags (`--source-branch-name`, `--destination-branch-name`) and Terraform provider.

See [Write workflows and stateless confirmation](./docs/workflows.md#write-workflows-and-stateless-confirmation).""",
    ),
    (
        "`bb-mcp` and workflows: `apply_pr_feedback` maps review comments onto local lines",
        """\
A new workflow, `apply_pr_feedback` (exposed as an MCP tool, an MCP prompt extending the Comments Griller flow, and `bb-cli wf apply-pr-feedback`), maps unresolved human review comments from the commit they were written on onto the current local git working tree:

- Uses the new `map_anchors` step kind (`git diff -M -U0 <commit> HEAD` composed with uncommitted working-tree edits) to walk hunks, follow renames, and classify each inline comment as `exact`, `shifted` (with `shift` delta), `fuzzy` (with `original_line` and `reason`), or `lost` (deleted line/file, binary change, or missing commit).
- Groups output by local file (`output.group_by: path`, general comments under `(general)`) with replies kept immediately after their thread root, comment bodies framed as quoted data (`>`), thread links, and a stateless `# note: handle: <workspace>/<repo>#<id>@<commit>` for follow-up thread resolution.
- Infers workspace, repository and pull request from the current git checkout with zero arguments, and stays within 3,000 tokens per page (about 854 tokens on the benchmark pull request fixture). Hide the tool and prompt with `exclude_tools: [apply_pr_feedback]`.

See [Workflow tools](./docs/mcp.md#workflow-tools) and [Workflows](./docs/workflows.md).""",
    ),
    (
        "`bb-cli`: everyday commands (`pr checkout`, `pr create --fill`, `pipeline logs --failed`) and short aliases",
        """\
`bb-cli` now adds `gh`-style everyday commands and short command aliases backed by the same workflows and `operation.Build` request pipeline as `bb-mcp`:

- `bb-cli pr checkout <id> [--worktree] [--worktree-dir <dir>]` fetches the PR source branch via `getAPullRequest` and checks it out locally via the `git` step kind (`workflow.GitCheckout`), refusing when the working tree has uncommitted changes unless `--worktree` is passed.
- `bb-cli pr create --fill [--yes]` runs `prepare_pr_context` then `open_pr`, pre-filling the title, description and destination branch from local commits and the Jira key in the branch name, showing the write plan and asking `Proceed? [y/N]: ` before pushing or creating the PR.
- `bb-cli pipeline logs --failed [--pipeline <uuid>] [--raw]` wraps `diagnose_pipeline_failure` with human-friendly terminal output (`--raw` prints only the extracted log sections; `--output json` outputs the exact workflow data).
- Short aliases (`bb-cli pr list`, `pr view`, `pr merge`, `pipeline list`, `repo view`, singular group aliases such as `pipeline` and `repo`, and `workflow` for `wf`) appear in `--help` and shell completion without breaking any existing canonical command names.

See [Everyday commands](./docs/cli.md#everyday-commands).""",
    ),
]


def render_release_notes() -> list[str]:
    """Render RELEASE_NOTES as markdown lines."""
    lines: list[str] = []
    for heading, body in RELEASE_NOTES:
        lines.append(f"## {heading}")
        lines.append("")
        lines.extend(body.split("\n"))
        lines.append("")
    return lines


def render(repo_root: Path) -> str:
    current = current_objects(repo_root)
    legacy = legacy_names()
    res_matched, res_legacy_only, res_new_only = make_overview(
        "resource", legacy["resource"], current
    )
    ds_matched, ds_legacy_only, ds_new_only = make_overview(
        "data-source", legacy["data-source"], current
    )

    lines = []
    lines.append("# Migration from `DrFaust92/terraform-provider-bitbucket`")
    lines.append("")
    lines.append(
        "This guide compares the legacy hand-written provider with the generated "
        "`FabianSchurig/bitbucket` provider in this repository."
    )
    lines.append("")
    lines.append(
        "It intentionally avoids generated field-by-field or HCL diffs. Nested fields, "
        "computed attributes, and generated doc structure can otherwise produce "
        "misleading migration advice."
    )
    lines.append("")
    lines.append(
        "It was generated with `python3 scripts/gen_migration.py --output MIGRATION.md`, "
        "using:"
    )
    lines.append("")
    lines.append("- current docs from `./docs/`")
    lines.append(
        "- legacy docs and source from "
        "`https://github.com/DrFaust92/terraform-provider-bitbucket/tree/master`"
    )
    lines.append("")
    lines.append("## What changes first")
    lines.append("")
    lines.append("1. Switch the provider source to `FabianSchurig/bitbucket`.")
    lines.append("2. Update provider authentication fields.")
    lines.append("3. Rename legacy resources/data sources to the generated equivalents below.")
    lines.append(
        "4. Rename common path inputs like `owner` → `workspace` and "
        "`repository` → `repo_slug`."
    )
    lines.append(
        "5. Review objects that split into multiple generated resources, especially "
        "repositories and variables."
    )
    lines.append("")
    lines.append("## Importing existing resources")
    lines.append("")
    lines.append(
        "Every resource with a Read operation supports `terraform import`. The import "
        "ID is the slash-separated list of the resource's path parameter values, in "
        "URL order — the same values you would put in the resource block. Each "
        "resource's doc page under `docs/resources/` shows its exact import ID and a "
        "ready-to-copy example."
    )
    lines.append("")
    lines.append("Common formats:")
    lines.append("")
    lines.append("| Resource | Import ID | Example |")
    lines.append("|---|---|---|")
    lines.append("| `bitbucket_projects` | `workspace/project_key` | `my-workspace/PROJ` |")
    lines.append("| `bitbucket_repos` | `workspace/repo_slug` | `my-workspace/my-repo` |")
    lines.append("| `bitbucket_pipeline_config` | `workspace/repo_slug` | `my-workspace/my-repo` |")
    lines.append("| `bitbucket_branch_restrictions` | `workspace/repo_slug/id` | `my-workspace/my-repo/1` |")
    lines.append("")
    lines.append(
        "Recommended flow: write the resource block with the desired configuration, "
        "add an `import` block (Terraform 1.5+) or run `terraform import`, then "
        "`terraform plan` to review and reconcile any drift."
    )
    lines.append("")
    lines.append("```hcl")
    lines.append("# 1. Declare the resource with the config you want to enforce")
    lines.append('resource "bitbucket_repos" "app" {')
    lines.append("  workspace   = \"my-workspace\"")
    lines.append("  repo_slug   = \"my-repo\"")
    lines.append("  description = \"Managed by Terraform\"")
    lines.append("  is_private  = true")
    lines.append("}")
    lines.append("")
    lines.append("# 2. Import the existing resource (Terraform 1.5+)")
    lines.append("import {")
    lines.append("  to = bitbucket_repos.app")
    lines.append('  id = "my-workspace/my-repo"')
    lines.append("}")
    lines.append("```")
    lines.append("")
    lines.append(
        "> Tip: for a large estate, generate one `import` block per repository/project "
        "from your existing inventory, run `terraform plan -generate-config-out=…` to "
        "scaffold the resource blocks, then trim them down to the fields you want to "
        "manage."
    )
    lines.append("")
    lines.append("## Provider block changes")
    lines.append("")
    lines.append("### Example")
    lines.append("")
    lines.append("```hcl")
    lines.append("terraform {")
    lines.append("  required_providers {")
    lines.append("    bitbucket = {")
    lines.append('      source = "FabianSchurig/bitbucket"')
    lines.append("    }")
    lines.append("  }")
    lines.append("}")
    lines.append("")
    lines.append('provider "bitbucket" {')
    lines.append(
        "  username = var.bitbucket_username # optional for workspace/repo access tokens"
    )
    lines.append("  token    = var.bitbucket_token")
    lines.append("}")
    lines.append("```")
    lines.append("")
    lines.append("### Provider-level renames and removals")
    lines.append("")
    lines.append("| Legacy | New | Notes |")
    lines.append("|---|---|---|")
    for old, new, note in COMMON_RENAMES:
        lines.append(f"| {old} | {new} | {note} |")
    lines.append("")
    lines.append("## Coverage summary")
    lines.append("")
    lines.append(f"- Matched legacy resources: **{len(res_matched)} / {len(legacy['resource'])}**")
    lines.append(f"- Legacy-only resources: **{len(res_legacy_only)}**")
    lines.append(f"- New-only resources: **{len(res_new_only)}**")
    lines.append(
        f"- Matched legacy data sources: **{len(ds_matched)} / {len(legacy['data-source'])}**"
    )
    lines.append(f"- Legacy-only data sources: **{len(ds_legacy_only)}**")
    lines.append(f"- New-only data sources: **{len(ds_new_only)}**")
    lines.append("")
    lines.append("## Quick rename table for matched resources")
    lines.append("")
    lines.append("| Legacy resource | New resource(s) |")
    lines.append("|---|---|")
    for name in res_matched:
        targets = ", ".join(f"`{target}`" for target in current_targets("resource", name))
        lines.append(f"| `{name}` | {targets} |")
    lines.append("")
    lines.append("## Quick rename table for matched data sources")
    lines.append("")
    lines.append("| Legacy data source | New data source(s) |")
    lines.append("|---|---|")
    for name in ds_matched:
        targets = ", ".join(
            f"`{target}`" for target in current_targets("data-source", name)
        )
        lines.append(f"| `{name}` | {targets} |")
    lines.append("")

    for section_title, kind, names in [
        ("Matched legacy resources", "resource", res_matched),
        ("Legacy-only resources", "resource", res_legacy_only),
        ("Matched legacy data sources", "data-source", ds_matched),
        ("Legacy-only data sources", "data-source", ds_legacy_only),
    ]:
        lines.append(f"## {section_title}")
        lines.append("")
        for name in names:
            legacy_doc = parse_legacy_doc(kind, name)
            current_docs = mapped_current_objects(kind, name, current)
            lines.append(f"### `{name}`")
            lines.append("")
            if current_docs:
                lines.append(
                    "- New equivalent(s): "
                    + ", ".join(f"`{doc.name}`" for doc in current_docs)
                )
            else:
                lines.append("- New equivalent(s): none")
            lines.append(f"- Legacy docs: {format_doc_link(legacy_doc)}")
            if current_docs:
                lines.append(
                    "- New docs: "
                    + ", ".join(format_doc_link(doc) for doc in current_docs)
                )
            note = OBJECT_NOTES.get((kind, name))
            if note:
                lines.append(f"- Notes: {note}")
            lines.append("")

    lines.append("## New provider-only resources")
    lines.append("")
    for name in res_new_only:
        lines.append(f"- {format_doc_link(current[('resource', name)])}")
    lines.append("")
    lines.append("## New provider-only data sources")
    lines.append("")
    for name in ds_new_only:
        lines.append(f"- {format_doc_link(current[('data-source', name)])}")
    lines.append("")
    lines.append("## Can this be automated?")
    lines.append("")
    lines.append(
        "Only partly. The rename tables are useful, but the actual migration still "
        "needs a human review against the authoritative docs."
    )
    lines.append("")
    lines.append("Good candidates for an automated rewrite later:")
    lines.append("")
    lines.append("- provider source replacement")
    lines.append("- provider auth field rename (`password` → `token`)")
    lines.append("- direct resource/data source renames where there is a 1:1 mapping")
    lines.append("")
    lines.append("Cases that still need manual review:")
    lines.append("")
    lines.append("- legacy objects that split into multiple generated resources")
    lines.append("- objects missing from one provider or the other")
    lines.append("- nested or computed fields")
    lines.append("- fields whose semantics changed even when the name looks similar")
    lines.append("")
    lines.extend(render_release_notes())
    return "\n".join(lines) + "\n"


def main() -> int:
    parser = argparse.ArgumentParser(
        description="Generate a migration guide from the legacy Terraform provider."
    )
    parser.add_argument(
        "--repo-root",
        default=Path(__file__).resolve().parents[1],
        type=Path,
    )
    parser.add_argument(
        "--output",
        type=Path,
        help="Write markdown to this file instead of stdout.",
    )
    args = parser.parse_args()

    text = render(args.repo_root).rstrip("\n") + "\n"
    if args.output:
        args.output.write_text(text)
    else:
        sys.stdout.write(text)
    return 0


if __name__ == "__main__":
    raise SystemExit(main())
