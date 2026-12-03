---
description: "Use when modifying the HTTP dispatch handler, auth client, or output formatter. Covers hand-written Go runtime code in internal/client, internal/handlers, and internal/output."
applyTo: ["internal/client/**", "internal/handlers/**", "internal/output/**"]
---
# Hand-Written Runtime Code

## Design goals

- **Keep it generic**: `handlers.Dispatch()` handles all API operations uniformly. Avoid per-endpoint branching.
- **Minimize surface area**: The less hand-written code, the less maintenance. Only add code that benefits all operations.
- **Resty for HTTP**: Use `go-resty/resty/v2` — do not introduce additional HTTP libraries.
- **Cobra for CLI**: Use `spf13/cobra` — the root command is in `cmd/bb-cli/main.go`, subcommands are built at runtime from the generated operation tables (`internal/commands/builder.go`).

## Module responsibilities

| Module | Responsibility |
|--------|---------------|
| `internal/client/auth.go` | Resty client factory with Basic/Bearer auth from env vars |
| `internal/handlers/dispatch.go` | Generic HTTP dispatcher: URL templating, query params, pagination, body building |
| `internal/output/format.go` | Render responses as `table`, `json`, or `id` format |

## Pagination

Bitbucket uses cursor-based pagination (`values` array + `next` URL). `handlers.Retrieve(ctx, client, request, Budget, cursor)` owns the page loop: callers state a `Budget` (`Unlimited`, `MaxItems`, `MaxPages`) and get the items, an opaque cursor (`Next`: the resume URL and offset, HMAC-signed per process and bound to the method and path, so it only resumes the request that issued it), Bitbucket's `size` (`Total`) and `Truncated`. Only requests with `Request.Paginated` (set by `operation.Build` from the operation) follow `next`, and only to the request's scheme and host. `DispatchRaw`/`Dispatch` are `Retrieve` with `Unlimited` (Terraform relies on complete lists). The CLI maps `--all` (default `true`) and `--limit` to a budget; MCP list tools use `limit` (default 30, max 100) and `cursor`.

## Auth priority

1. `BITBUCKET_USERNAME` + `BITBUCKET_TOKEN` → HTTP Basic (API tokens, app passwords)
2. `BITBUCKET_TOKEN` alone → HTTP Basic with "x-token-auth" (workspace/repo access tokens)

## Testing

```bash
go test ./internal/...
```
