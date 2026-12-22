# ego

Scores AI agents' behavior from OpenTelemetry traces (Go, UI in `ui/`).
`docs/STATUS.md` is the source of truth for what is supported: check it first and
update it. Architecture: `docs/agent-notes.md`.

## Rules

- `make build-ui` before any Go build or test. Then `make test`, `go vet ./...`,
  `gofmt -l .` (must print nothing).
- Define MCP tools only in `internal/mcptools`. Model calls go through `judge.Model`.
- No CGO. No accounts, billing or product names in ego itself.
- Comments say why.

## Memory: X-Ray

X-Ray (MCP) is the memory. Before answering or changing unread code, use `recall`
(past decisions), `search_graph` and `search_graph_docs` with `map: "ego"`.
After editing a file, call `update_code_graph`. Save lessons with `remember`,
not in this file. Without X-Ray, say so and read the files.
