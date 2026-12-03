#!/usr/bin/env python3
"""
enrich_spec.py: Inject operationIds into the Bitbucket OpenAPI spec.

Strategy: slugify(summary) if present, else "{method}_{path_slug}".

operationIds are the primary key of the whole pipeline: they become CLI command
names, MCP tool names and the keys hand-written code (notably
``internal/tfprovider/crud_config.go``) refers to. Deriving them purely from the
live spec makes them unstable — the collision fallback is "first occurrence
wins", so removing one operation silently *renames* an unrelated one (when
Atlassian dropped ``GET /user/permissions/workspaces``, ``GET /user/workspaces``
inherited its ``listWorkspacesForTheCurrentUser`` id).

To make ids stable for good, assignments are persisted in a committed lockfile
(``schema/operation-ids.json``) keyed by ``"<method> <path>"``. Locked
operations always keep their id, ids of operations that disappear stay reserved
so they are never handed to a different endpoint, and only genuinely new
operations get a freshly derived id.

Usage: python3 enrich_spec.py <input.json> <output.json> [--lock <lockfile.json>]
"""

import copy
import json
import re
import sys
from pathlib import Path

# Default location of the committed operationId lockfile, relative to the
# repository root (the parent directory of scripts/).
DEFAULT_LOCK_PATH = Path(__file__).resolve().parent.parent / \
    "schema" / "operation-ids.json"


def safe_path(raw: str, allowed_extensions: set[str]) -> Path:
    """Resolve a CLI argument to a canonical path, guarding against path injection."""
    if "\0" in raw:
        raise ValueError(f"Null byte in path: {raw!r}")
    p = Path(raw).resolve()
    if p.suffix.lower() not in allowed_extensions:
        raise ValueError(
            f"Unexpected file extension {p.suffix!r}, expected one of {allowed_extensions}"
        )
    return p


def to_camel(s: str) -> str:
    """'List pull requests' -> 'listPullRequests'"""
    words = re.sub(r"[^a-zA-Z0-9 ]", "", s).split()
    if not words:
        return ""
    return words[0].lower() + "".join(w.title() for w in words[1:])


def path_slug(path: str, method: str) -> str:
    """/repositories/{workspace}/{repo_slug}/pullrequests' + 'get' -> 'getRepositoriesPullrequests'"""
    parts = [p for p in path.split("/") if p and not p.startswith("{")]
    return method.lower() + "".join(p.title() for p in parts)


# HTTP methods considered operations, in a fixed order for deterministic id
# assignment.
HTTP_METHODS = ("get", "post", "put", "patch", "delete")


# ─── Missing requestBody patches ──────────────────────────────────────────────
# Bitbucket's published OpenAPI spec omits the requestBody on a handful of write
# operations even though the endpoints accept a body. Without a requestBody the
# generators emit HasBody=false and the CLI/MCP/Terraform layers expose no typed
# body fields — only the raw `request_body`/`--body` escape hatch. Injecting the
# body here (before partitioning) is the maintainable fix: it re-applies on every
# schema-sync run, whereas hand-editing schema/*-schema.yaml is silently
# overwritten by the daily partition_spec.py --all regeneration.
#
# Keyed by (method, path). Values are OpenAPI requestBody objects; a $ref to an
# existing components/requestBodies entry is preferred so the injected body stays
# in sync with the schema Atlassian does publish for sibling operations.
REQUEST_BODY_PATCHES: dict[tuple[str, str], dict] = {
    # createAProjectInAWorkspace — POST /workspaces/{workspace}/projects has no
    # requestBody in the live spec, yet it accepts the same project body as the
    # sibling PUT updateAProjectForAWorkspace. Reuse the published
    # requestBodies/project component so key/name/description/is_private become
    # typed fields instead of requiring jsonencode(...).
    ("post", "/workspaces/{workspace}/projects"): {
        "$ref": "#/components/requestBodies/project"
    },
    # update the branching model config (repository + project). The live spec
    # omits the requestBody for both PUTs, so HasBody=false and the settings
    # (development/production/branch_types) are unreachable except via the raw
    # request_body. Reference the published branching_model_settings schema.
    ("put", "/repositories/{workspace}/{repo_slug}/branching-model/settings"): {
        "content": {
            "application/json": {
                "schema": {"$ref": "#/components/schemas/branching_model_settings"}
            }
        },
        "description": "The updated branching model configuration",
        "required": False,
    },
    ("put", "/workspaces/{workspace}/projects/{project_key}/branching-model/settings"): {
        "content": {
            "application/json": {
                "schema": {"$ref": "#/components/schemas/branching_model_settings"}
            }
        },
        "description": "The updated branching model configuration",
        "required": False,
    },
    # repository deploy keys — the add (POST) operation omits its requestBody in
    # the live spec, so HasBody=false and create sends an empty body (400). Only
    # the POST is patched: Bitbucket rejects `key` on the update PUT ("you can't
    # modify the contents of an access key"), and adding a body there would send
    # the immutable key on every update. Deploy keys are effectively immutable.
    ("post", "/repositories/{workspace}/{repo_slug}/deploy-keys"): {
        "content": {
            "application/json": {"schema": {"$ref": "#/components/schemas/deploy_key"}}
        },
        "description": "The deploy key to add",
        "required": False,
    },
    # updateEnvironmentForRepository — the live spec declares no body, yet the
    # endpoint takes the environment fields wrapped as {"change": {...}}
    # (BCLOUD-22876). The body is declared flat here and the wrapper key is
    # carried by OPERATION_EXTENSION_PATCHES, so CLI flags, MCP body fields and
    # Terraform attributes match createEnvironment.
    ("post", "/repositories/{workspace}/{repo_slug}/environments/{environment_uuid}/changes"): {
        "content": {
            "application/json": {
                "schema": {"$ref": "#/components/schemas/deployment_environment"}
            }
        },
        "description": "The environment fields to change",
        "required": True,
    },
}


# ─── View presets ─────────────────────────────────────────────────────────────
# x-bb-view: what bb-mcp shows of a response. "concise" and "detailed" list the
#   dot-path fields of each view in display order (a path through an array
#   applies to every element); "id" the identifier keys of the id format, first
#   present wins; "full_text" text fields the concise view never cuts. Set on
#   the response schema (SCHEMA_EXTENSION_PATCHES), or on the operation when
#   Bitbucket publishes no response schema for it (OPERATION_EXTENSION_PATCHES).
PULLREQUEST_VIEW = {
    "concise": [
        "id",
        "title",
        "state",
        "author.display_name",
        "source.branch.name",
        "destination.branch.name",
        "comment_count",
        "task_count",
        "updated_on",
        "links.html.href",
        "description",
    ],
    "detailed": [
        "id",
        "title",
        "state",
        "draft",
        "author.display_name",
        "source.branch.name",
        "source.commit.hash",
        "destination.branch.name",
        "destination.commit.hash",
        "reviewers.display_name",
        "participants.user.display_name",
        "participants.role",
        "participants.approved",
        "participants.state",
        "comment_count",
        "task_count",
        "close_source_branch",
        "closed_by.display_name",
        "merge_commit.hash",
        "reason",
        "created_on",
        "updated_on",
        "links.html.href",
        "description",
    ],
}

# Review playbooks (comments griller) need every comment's full text.
PULLREQUEST_COMMENT_VIEW = {
    "concise": [
        "id",
        "parent.id",
        "user.display_name",
        "inline.path",
        "inline.from",
        "inline.to",
        "resolution.user.display_name",
        "deleted",
        "created_on",
        "content.raw",
    ],
    "detailed": [
        "id",
        "parent.id",
        "user.display_name",
        "inline.path",
        "inline.start_from",
        "inline.from",
        "inline.start_to",
        "inline.to",
        "resolution.user.display_name",
        "resolution.created_on",
        "pending",
        "deleted",
        "created_on",
        "updated_on",
        "links.html.href",
        "content.raw",
    ],
    "id": ["id"],
    "full_text": ["content.raw"],
}

COMMIT_VIEW = {
    "concise": [
        "hash",
        "author.user.display_name",
        "date",
        "message",
    ],
    "detailed": [
        "hash",
        "author.raw",
        "author.user.display_name",
        "date",
        "parents.hash",
        "links.html.href",
        "message",
    ],
    "id": ["hash"],
}

DIFFSTAT_VIEW = {
    "concise": [
        "status",
        "old.path",
        "new.path",
        "lines_added",
        "lines_removed",
    ],
    "detailed": [
        "status",
        "old.path",
        "new.path",
        "lines_added",
        "lines_removed",
        "old.attributes",
        "new.attributes",
    ],
    "id": ["new.path", "old.path"],
}

PIPELINE_VIEW = {
    "concise": [
        "uuid",
        "build_number",
        "state.name",
        "state.result.name",
        "state.stage.name",
        "target.ref_name",
        "target.commit.hash",
        "trigger.name",
        "creator.display_name",
        "created_on",
        "completed_on",
        "build_seconds_used",
    ],
    "detailed": [
        "uuid",
        "build_number",
        "state.name",
        "state.result.name",
        "state.stage.name",
        "target.type",
        "target.ref_type",
        "target.ref_name",
        "target.commit.hash",
        "target.selector.type",
        "target.selector.pattern",
        "target.source",
        "target.destination",
        "target.pullrequest.id",
        "trigger.name",
        "creator.display_name",
        "variables.key",
        "created_on",
        "completed_on",
        "build_seconds_used",
    ],
    "id": ["uuid"],
}

# name, run_number and duration_in_seconds are returned but not published.
PIPELINE_STEP_VIEW = {
    "concise": [
        "uuid",
        "name",
        "state.name",
        "state.result.name",
        "started_on",
        "completed_on",
        "duration_in_seconds",
    ],
    "detailed": [
        "uuid",
        "name",
        "run_number",
        "state.name",
        "state.result.name",
        "image.name",
        "setup_commands.name",
        "script_commands.name",
        "started_on",
        "completed_on",
        "duration_in_seconds",
    ],
    "id": ["uuid"],
}

REPOSITORY_VIEW = {
    "concise": [
        "full_name",
        "is_private",
        "mainbranch.name",
        "project.key",
        "language",
        "updated_on",
        "description",
    ],
    "detailed": [
        "full_name",
        "uuid",
        "name",
        "is_private",
        "scm",
        "mainbranch.name",
        "project.key",
        "project.name",
        "owner.display_name",
        "parent.full_name",
        "language",
        "size",
        "fork_policy",
        "has_issues",
        "has_wiki",
        "created_on",
        "updated_on",
        "links.html.href",
        "description",
    ],
    "id": ["full_name", "uuid"],
}

WORKSPACE_VIEW = {
    "concise": [
        "slug",
        "name",
        "is_private",
    ],
    "detailed": [
        "slug",
        "name",
        "uuid",
        "is_private",
        "is_personal",
        "forking_mode",
        "created_on",
        "updated_on",
        "links.html.href",
    ],
    "id": ["slug", "uuid"],
}


# ─── Operation extension patches ──────────────────────────────────────────────
# Vendor extensions the generators understand but Atlassian does not publish.
# x-bb-body-envelope: wrap the JSON body under this key on the wire.
# x-bb-multipart-files: send a multipart/form-data request whose file fields
#   are named after their repository path; the query parameters become form
#   fields. The live spec declares no request body for these endpoints.
# x-bb-view: see View presets above.
OPERATION_EXTENSION_PATCHES: dict[tuple[str, str], dict] = {
    ("post", "/repositories/{workspace}/{repo_slug}/environments/{environment_uuid}/changes"): {
        "x-bb-body-envelope": "change",
    },
    # createACommitByUploadingAFile
    ("post", "/repositories/{workspace}/{repo_slug}/src"): {
        "x-bb-multipart-files": True,
    },
    # listCommitsOnAPullRequest
    ("get", "/repositories/{workspace}/{repo_slug}/pullrequests/{pull_request_id}/commits"): {
        "x-bb-view": COMMIT_VIEW,
    },
    # getTheDiffStatForAPullRequest
    ("get", "/repositories/{workspace}/{repo_slug}/pullrequests/{pull_request_id}/diffstat"): {
        "x-bb-view": DIFFSTAT_VIEW,
    },
}


# ─── Risk overlay ─────────────────────────────────────────────────────────────
# x-bb-risk: the tier of an operation whose HTTP method misrepresents its
# effect. Without it the tier follows the method: GET/HEAD read, POST/PUT/PATCH
# write, DELETE destructive. bb-mcp exposes each tier as its own tool, so an
# entry here decides which tool, annotations and read-only policy apply.
#   read:        POSTs that only query.
#   write:       DELETEs that undo a reversible action (unapprove, reopen).
#   destructive: POSTs/PUTs that cannot be undone or that discard data
#                (merge, decline, stop a run, replace a key pair).
RISK_TIERS = ("read", "write", "destructive")

RISK_PATCHES: dict[tuple[str, str], str] = {
    # listCommitsWithIncludeexclude, listCommitsForRevisionUsingIncludeexclude
    ("post", "/repositories/{workspace}/{repo_slug}/commits"): "read",
    ("post", "/repositories/{workspace}/{repo_slug}/commits/{revision}"): "read",
    # searchCodeInAWorkspace
    ("post", "/workspaces/{workspace}/codesearch"): "read",
    # unapproveAPullRequest, removeChangeRequestForAPullRequest, reopenACommentThread
    ("delete", "/repositories/{workspace}/{repo_slug}/pullrequests/{pull_request_id}/approve"): "write",
    ("delete", "/repositories/{workspace}/{repo_slug}/pullrequests/{pull_request_id}/request-changes"): "write",
    ("delete", "/repositories/{workspace}/{repo_slug}/pullrequests/{pull_request_id}/comments/{comment_id}/resolve"): "write",
    # unapproveACommit
    ("delete", "/repositories/{workspace}/{repo_slug}/commit/{commit}/approve"): "write",
    # stopWatchingASnippet
    ("delete", "/snippets/{workspace}/{encoded_id}/watch"): "write",
    # mergeAPullRequest, declineAPullRequest
    ("post", "/repositories/{workspace}/{repo_slug}/pullrequests/{pull_request_id}/merge"): "destructive",
    ("post", "/repositories/{workspace}/{repo_slug}/pullrequests/{pull_request_id}/decline"): "destructive",
    # stopPipeline
    ("post", "/repositories/{workspace}/{repo_slug}/pipelines/{pipeline_uuid}/stopPipeline"): "destructive",
    # updateRepositoryPipelineKeyPair replaces the private key
    ("put", "/repositories/{workspace}/{repo_slug}/pipelines_config/ssh/key_pair"): "destructive",
}


def apply_risk_patches(spec: dict) -> int:
    """Set x-bb-risk on existing operations without overriding a published one."""
    applied = 0
    for (method, path), tier in RISK_PATCHES.items():
        if tier not in RISK_TIERS:
            raise ValueError(f"x-bb-risk for {method} {path}: unknown tier {tier!r}")
        op = spec.get("paths", {}).get(path, {}).get(method)
        if not isinstance(op, dict) or "x-bb-risk" in op:
            continue
        op["x-bb-risk"] = tier
        applied += 1
    return applied


# ─── Missing schema property patches ──────────────────────────────────────────
# Properties the API accepts and returns but the published component schema
# omits. Without them the only way to create a deployment environment is the
# raw request_body, because Bitbucket rejects a create without
# environment_type.name ("Unknown environment type"). Patched properties are
# added only when absent, so a property Atlassian starts publishing wins.
SCHEMA_PROPERTY_PATCHES: dict[str, dict[str, dict]] = {
    "deployment_environment": {
        "environment_type": {
            "type": "object",
            "description": "The environment type. Required on create; cannot be changed afterwards.",
            "properties": {
                "name": {
                    "type": "string",
                    "description": "The name of the environment type.",
                    "enum": ["Test", "Staging", "Production"],
                },
            },
        },
        "restrictions": {
            "type": "object",
            "description": "Deployment restrictions for the environment.",
            "properties": {
                "admin_only": {
                    "type": "boolean",
                    "description": "Only workspace and repository admins can deploy to this environment.",
                },
            },
        },
    },
}


# ─── Schema extension patches ─────────────────────────────────────────────────
# Vendor extensions on component schemas.
# x-bb-view: see View presets above.
SCHEMA_EXTENSION_PATCHES: dict[str, dict] = {
    "pullrequest": {"x-bb-view": PULLREQUEST_VIEW},
    "pullrequest_comment": {"x-bb-view": PULLREQUEST_COMMENT_VIEW},
    "commit": {"x-bb-view": COMMIT_VIEW},
    # Item schema of commit lists (paginated_changeset).
    "base_commit": {"x-bb-view": COMMIT_VIEW},
    "diffstat": {"x-bb-view": DIFFSTAT_VIEW},
    "pipeline": {"x-bb-view": PIPELINE_VIEW},
    "pipeline_step": {"x-bb-view": PIPELINE_STEP_VIEW},
    "repository": {"x-bb-view": REPOSITORY_VIEW},
    "workspace": {"x-bb-view": WORKSPACE_VIEW},
}


def _refs_resolvable(node, spec: dict) -> bool:
    """Return True when every ``$ref`` in ``node`` resolves within ``spec``.

    Guards apply_request_body_patches against introducing a dangling reference
    (e.g. if Atlassian renames a component), which would break partitioning.
    """
    if isinstance(node, dict):
        ref = node.get("$ref")
        if isinstance(ref, str) and ref.startswith("#/"):
            target = spec
            for part in ref.lstrip("#/").split("/"):
                if isinstance(target, dict) and part in target:
                    target = target[part]
                else:
                    return False
        return all(_refs_resolvable(v, spec) for v in node.values())
    if isinstance(node, list):
        return all(_refs_resolvable(item, spec) for item in node)
    return True


def apply_request_body_patches(spec: dict) -> int:
    """Inject requestBody objects for operations the live spec leaves bodyless.

    Applies each entry in REQUEST_BODY_PATCHES only when the target operation
    exists, does not already declare a requestBody, and every ``$ref`` inside
    the patch resolves against the current spec — so partitioning never
    encounters a dangling reference.
    """
    applied = 0
    for (method, path), body in REQUEST_BODY_PATCHES.items():
        op = spec.get("paths", {}).get(path, {}).get(method)
        if not op or op.get("requestBody"):
            continue
        if not _refs_resolvable(body, spec):
            continue
        op["requestBody"] = copy.deepcopy(body)
        applied += 1
    return applied


def apply_operation_extension_patches(spec: dict) -> int:
    """Set vendor extensions on existing operations without overriding any."""
    applied = 0
    for (method, path), extensions in OPERATION_EXTENSION_PATCHES.items():
        op = spec.get("paths", {}).get(path, {}).get(method)
        if not isinstance(op, dict):
            continue
        for key, value in extensions.items():
            if key not in op:
                op[key] = copy.deepcopy(value)
                applied += 1
    return applied


def _properties_container(schema: dict) -> dict | None:
    """Return the ``properties`` dict that describes ``schema`` itself.

    Bitbucket components are usually ``allOf: [{$ref: object}, {properties}]``;
    the inline allOf member carries the entity's own properties.
    """
    if isinstance(schema.get("properties"), dict):
        return schema["properties"]
    for member in schema.get("allOf", []):
        if isinstance(member, dict) and "$ref" not in member and isinstance(member.get("properties"), dict):
            return member["properties"]
    return None


def apply_schema_property_patches(spec: dict) -> int:
    """Add missing properties to component schemas; never overwrite existing ones."""
    schemas = spec.get("components", {}).get("schemas", {})
    applied = 0
    for name, props in SCHEMA_PROPERTY_PATCHES.items():
        schema = schemas.get(name)
        if not isinstance(schema, dict):
            continue
        container = _properties_container(schema)
        if container is None:
            continue
        for prop_name, prop in props.items():
            if prop_name not in container:
                container[prop_name] = copy.deepcopy(prop)
                applied += 1
    return applied


def apply_schema_extension_patches(spec: dict) -> int:
    """Set vendor extensions on existing component schemas without overriding any."""
    schemas = spec.get("components", {}).get("schemas", {})
    applied = 0
    for name, extensions in SCHEMA_EXTENSION_PATCHES.items():
        schema = schemas.get(name)
        if not isinstance(schema, dict):
            continue
        for key, value in extensions.items():
            if key not in schema:
                schema[key] = copy.deepcopy(value)
                applied += 1
    return applied


def lock_key(path: str, method: str) -> str:
    """Key used in the operationId lockfile: ``"get /workspaces"``."""
    return f"{method.lower()} {path}"


def load_lock(lock_path: Path) -> dict[str, str]:
    """Load the operationId lockfile, tolerating a missing or empty file.

    A malformed lockfile is a hard error: silently falling back to derived ids
    would rename CLI commands and MCP tools without anyone noticing.
    """
    if not lock_path.exists():
        return {}
    raw = lock_path.read_text().strip()
    if not raw:
        return {}
    def reject_duplicate_keys(pairs):
        data = {}
        for key, value in pairs:
            if key in data:
                raise ValueError(
                    f"Lockfile {lock_path} contains duplicate key {key!r}"
                )
            data[key] = value
        return data

    data = json.loads(raw, object_pairs_hook=reject_duplicate_keys)
    if not isinstance(data, dict):
        raise ValueError(f"Lockfile {lock_path} must contain a JSON object")
    result: dict[str, str] = {}
    ids: set[str] = set()
    for key, value in data.items():
        if not isinstance(key, str) or not key.strip():
            raise ValueError(f"Lockfile {lock_path} contains an invalid key")
        if not isinstance(value, str) or not value.strip():
            raise ValueError(
                f"Lockfile {lock_path} has a non-empty string id for {key!r}"
            )
        if value in ids:
            raise ValueError(
                f"Lockfile {lock_path} reuses operation id {value!r}"
            )
        ids.add(value)
        result[key] = value
    return result


def _derive_id(op: dict, path: str, method: str) -> str:
    """Derive a candidate operationId for an operation without a locked id."""
    operation_id = op.get("operationId")
    if isinstance(operation_id, str) and operation_id:
        return operation_id
    summary = op.get("summary", "")
    return to_camel(summary) if isinstance(summary, str) and summary else path_slug(
        path, method
    )


def _unique_id(candidate: str, path: str, method: str, taken: set[str]) -> str:
    """Return ``candidate`` or a collision-free variant of it."""
    if candidate and candidate not in taken:
        return candidate
    slug = path_slug(path, method)
    if slug not in taken:
        return slug
    suffix = 2
    while f"{slug}{suffix}" in taken:
        suffix += 1
    return f"{slug}{suffix}"


def assign_operation_ids(spec: dict, lock: dict[str, str]) -> tuple[int, dict[str, str]]:
    """Assign stable operationIds to every operation in ``spec``.

    Locked operations keep their recorded id. Ids belonging to operations that
    vanished from the published spec stay reserved, so a brand-new or renamed
    endpoint can never inherit an id that already means something else — the
    failure mode that renamed ``getUserWorkspaces`` when Atlassian dropped a
    sibling path. New operations derive an id from their summary and fall back
    to a path-based slug on collision.

    Returns the number of operations processed and the updated lock mapping.
    """
    updated = dict(lock)
    # Every id ever handed out stays reserved, including ids of operations that
    # are no longer published.
    taken = set(lock.values())
    pending: list[tuple[str, str, dict]] = []

    count = 0
    # Iterate in a spec-order-independent order so ids do not depend on how
    # Atlassian happens to serialize the document.
    for path in sorted(spec.get("paths", {})):
        path_item = spec["paths"][path]
        if not isinstance(path_item, dict):
            continue
        for method in HTTP_METHODS:
            op = path_item.get(method)
            if not isinstance(op, dict):
                continue
            count += 1
            locked = lock.get(lock_key(path, method))
            if locked:
                op["operationId"] = locked
            else:
                pending.append((path, method, op))

    for path, method, op in pending:
        oid = _unique_id(_derive_id(op, path, method), path, method, taken)
        op["operationId"] = oid
        taken.add(oid)
        updated[lock_key(path, method)] = oid

    return count, dict(sorted(updated.items()))


def write_lock(lock: dict[str, str], lock_path: Path) -> None:
    """Persist the lockfile with stable ordering and a trailing newline."""
    lock_path.write_text(json.dumps(dict(sorted(lock.items())), indent=2) + "\n")


def main():
    args = sys.argv[1:]
    lock_path = DEFAULT_LOCK_PATH
    if "--lock" in args:
        i = args.index("--lock")
        if i + 1 >= len(args):
            print("Error: --lock requires a path", file=sys.stderr)
            sys.exit(1)
        lock_path = safe_path(args[i + 1], {".json"})
        del args[i:i + 2]

    if len(args) != 2:
        print(
            f"Usage: {sys.argv[0]} <input.json> <output.json> [--lock <lockfile.json>]",
            file=sys.stderr,
        )
        sys.exit(1)

    input_path = safe_path(args[0], {".json"})
    output_path = safe_path(args[1], {".json"})

    spec = json.loads(input_path.read_text())

    lock = load_lock(lock_path)
    count, updated_lock = assign_operation_ids(spec, lock)
    new_ids = len(updated_lock) - len(lock)

    patched = apply_request_body_patches(spec)
    extended = apply_operation_extension_patches(spec)
    risks = apply_risk_patches(spec)
    properties = apply_schema_property_patches(spec)
    schema_extensions = apply_schema_extension_patches(spec)

    output_path.write_text(json.dumps(spec, indent=2))
    write_lock(updated_lock, lock_path)
    print(f"Enriched {count} operations, wrote to {output_path}")
    print(
        f"operationId lock: {len(updated_lock)} entries "
        f"({new_ids} new), wrote to {lock_path}"
    )
    if patched:
        print(f"Injected {patched} missing requestBody object(s)")
    if extended:
        print(f"Injected {extended} operation extension(s)")
    if risks:
        print(f"Injected {risks} x-bb-risk tier(s)")
    if properties:
        print(f"Injected {properties} missing schema propert(y/ies)")
    if schema_extensions:
        print(f"Injected {schema_extensions} schema extension(s)")


if __name__ == "__main__":
    main()
