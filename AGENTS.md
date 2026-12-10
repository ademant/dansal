# Agent instructions for dansal

This file follows the `AGENTS.md` convention for AI coding agents (OpenAI Codex, etc.).
**The full and only maintained instructions are in [`CLAUDE.md`](CLAUDE.md)** — read it before
changing anything. This file only repeats what an agent needs to get started; when in doubt,
`CLAUDE.md` wins. Don't add rules here — add them to `CLAUDE.md`.

## What this project is

**dansal** is a self-hosted bal-folk / folk-dance event calendar in Go: a REST API
(`cmd/dansal`), a web frontend with ActivityPub (`cmd/dansal_web`), an admin CLI
(`cmd/dansal_admin`), a web admin UI (`cmd/dansal_webmin`) and a docs server
(`cmd/dansal_doc`), built from one module. Go version: see `go.mod`.

## Check every change

```bash
go build ./... && go vet ./... && gofmt -l cmd internal && go test ./...
```

Build (`make build`) and deploy (`sudo make deploy INSTANCE=<name>`) only when asked;
always all binaries together, never `go build ./cmd/...` plus a manual copy.

## Workflow

Discuss → GitHub issue (only after an explicit ok) → implement → commit with one
`Closes #NNN` line per issue. Details, the codebase rules (migrations, i18n in all
12 languages, dedup tiers, ActivityPub, …) and where things live: [`CLAUDE.md`](CLAUDE.md).
Further docs: [`docs/README.md`](docs/README.md).
