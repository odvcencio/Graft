# Contributing to Graft

Thank you for contributing to Graft.

## Architecture Overview

Graft separates two layers enforced by CI (`TestLayer1NeverImportsLayer2Coord`):

- **Layer 1 (Pure Chunk-Native VCS)**: `pkg/object`, `pkg/entity`, `pkg/diff`,
  `pkg/diff3`, `pkg/merge`, `pkg/codegraph`, `pkg/tqindex`, `pkg/gitbridge`,
  `pkg/remote`, `pkg/repo`, `pkg/redact`, `pkg/userconfig`. Must never import
  `pkg/coord` or `pkg/coordd`.
- **Layer 2 (Multi-Agent Coordination & Governed Runtime)**: `pkg/coord`,
  `pkg/coordd`, and coordination CLI/MCP commands.

External process execution must route through `repo.RunExternalProcess`
(`TestDirectExecIsConfinedToRuntimeLaunchers`).

## Development Checks

Run the local verification suite before opening a pull request:

```bash
gofmt -l .
go mod tidy && git diff --exit-code go.mod go.sum
go vet ./...
go test ./...
go test -race ./...
```

Verify cross-platform builds when touching OS-level or sandbox code:

```bash
GOOS=windows GOARCH=amd64 CGO_ENABLED=0 go build ./cmd/graft
GOOS=darwin  GOARCH=arm64 CGO_ENABLED=0 go build ./cmd/graft
```

## Pull Requests

- Keep PRs focused, well-tested, and race-clean.
- Add regression tests for every bug fix and security hardening change.
- Update `CHANGELOG.md` for user-visible features or breaking changes.
