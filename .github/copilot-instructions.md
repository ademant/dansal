# Copilot instructions for dansal

**The full and only maintained instructions are in [`CLAUDE.md`](../CLAUDE.md)** at the
repository root; [`AGENTS.md`](../AGENTS.md) has a short start. Don't add rules here — add
them to `CLAUDE.md`.

Quick reference:

- Check every change: `go build ./... && go vet ./... && gofmt -l cmd internal && go test ./...`
- `make build` / `sudo make deploy INSTANCE=<name>` only when asked; all binaries together.
- New UI strings go into all 12 languages of `cmd/dansal_web/i18n.yaml`.
- DB schema changes: a versioned block plus safety net in `migrateDB()` and the same change
  in `createTables()` (`cmd/dansal/main.go`).
- Commits close issues with one `Closes #NNN` line per issue.
