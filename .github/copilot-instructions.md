# Bitbucket CLI — Project Guidelines

## Overview

A low-maintenance CLI and MCP server for Bitbucket Cloud. Most code is **auto-generated** from the live Bitbucket OpenAPI spec — only a thin hand-written layer ties it together.

## Architecture

```
Bitbucket OpenAPI spec (live)
  → scripts/enrich_spec.py        # inject operationIds (locked in schema/operation-ids.json)
  → scripts/partition_spec.py     # extract paths by group, resolve $refs, retain dropped ops
  → schema/*-schema.yaml          # self-contained OpenAPI specs (one per group)
  → oapi-codegen                  # internal/generated/models.gen.go
  → scripts/gen_commands/main.go  # internal/commands/*.gen.go (CLI)
  → scripts/gen_catalog/main.go   # internal/catalog/catalog.gen.json (MCP operation data)
```

Shared code generation logic lives in `scripts/internal/spec/` (schema types,
body field resolution, operation building).

Hand-written code lives in:
- `cmd/bb-cli/main.go` — CLI entry point, root Cobra command
- `cmd/bb-mcp/main.go` — MCP server entry point (stdio + SSE transports)
- `internal/client/auth.go` — Resty client + auth (Basic or Bearer)
- `internal/handlers/dispatch.go` — generic HTTP dispatcher with pagination
- `internal/operation/operation.go` — `operation.Build`: arguments with explicit presence → dispatch request, shared by CLI, MCP and Terraform
- `internal/commands/builder.go` — builds the Cobra commands, flags and help from the generated operation tables (`internal/commands/*.gen.go` hold data only)
- `internal/output/format.go` — table / markdown / json / id rendering
- `internal/view/view.go` — Response view: what of a response is shown (presets, `fields`, strip rules, truncation) and its encoding
- `internal/workflow/` — Workflow engine: composite tools declared in YAML (`workflows.yaml`), target inference, step kinds registered with `registerKind` (see docs/workflows.md)
- `internal/logextract/` — isolates the errors of a build log (toolchain patterns in `toolchains.yaml`), used by the `log_extract` step kind
- `internal/mcptools/handler.go` — generic MCP tool handler (CRUD-combined dispatch)
- `internal/mcptools/surface.go` — Tool surface: builds tools from the catalog, applies the config policy, registers them

## Critical Rules

1. **Never hand-edit generated files.** `internal/commands/*.gen.go`, `internal/catalog/catalog.gen.json`, and `internal/generated/models.gen.go` are produced by the pipeline. Fix the generator or schema instead.
2. **Minimize hand-written code.** The design goal is near-zero maintenance — new Bitbucket endpoints arrive automatically via schema sync.
3. **Keep the dispatch generic.** `handlers.Dispatch()` and `handlers.DispatchRaw()` handle all operations uniformly. Avoid per-endpoint special cases unless absolutely unavoidable.
4. **Shared schema parsing.** `scripts/internal/spec/` contains shared types and helpers used by `gen_commands`, `gen_catalog` and `gen_terraform`. Changes here affect both generators.

## Environment

- **Dev container**: Ubuntu base, Go 1.24, Python 3.12
- **Go deps**: `cobra` (CLI), `resty/v2` (HTTP), `yaml.v3` (schema parsing), `go-sdk/mcp` (MCP server)
- **Python deps**: `pyyaml` (schema scripts only)
- **Code gen**: `oapi-codegen` for models

## Build & Test

```bash
go build ./...          # build
go test ./...           # test
go run ./cmd/bb-cli --help # run CLI locally
go run ./cmd/bb-mcp       # run MCP server locally
```

## Code Generation (manual)

```bash
python3 scripts/enrich_spec.py <raw-spec.json> <enriched.json>   # updates schema/operation-ids.json
python3 scripts/partition_spec.py <enriched.json> schema/ --all
oapi-codegen --config oapi-codegen.yaml schema/pr-schema.yaml
go run scripts/gen_commands/main.go schema/pr-schema.yaml internal/commands/commands.gen.go
go run scripts/gen_catalog/main.go internal/catalog/catalog.gen.json schema/*-schema.yaml
```

## Conventions

- **Auth**: `BITBUCKET_USERNAME` + `BITBUCKET_TOKEN` (Basic) or `BITBUCKET_TOKEN` alone (workspace/repo access tokens)
- **Flags**: path params → `--workspace`, `--repo-slug`; body fields → flattened with dots (`--source-branch` maps to `source.branch`)
- **Output**: `--output table|json|id`; table is default
- **Pagination**: `handlers.Retrieve` owns the page loop under a `Budget`. CLI: `--all` (default **true**) follows every `next` link, `--all=false` fetches one page, `--limit N` stops after N items. MCP: list results are bounded by `limit` (default 30, max 100) with an opaque `cursor`. Terraform always reads complete lists
- **Versioning**: semver `v1.x.y` — compatible with `go install` / pkg.go.dev; patch is auto-bumped by CI on schema changes
- **CI**: Daily cron at 03:00 UTC fetches spec, regenerates, tests, and releases if changed
