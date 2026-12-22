# go-admin-pro

## Agent skills

### Issue tracker

GitHub Issues in `go-quick-code/go-admin-pro`, driven by the `gh` CLI. See `docs/agents/issue-tracker.md`.

### Triage labels

The five canonical roles, unchanged: `needs-triage`, `needs-info`, `ready-for-agent`, `ready-for-human`, `wontfix`. See `docs/agents/triage-labels.md`.

### Domain docs & specs

Single-context: `GLOSSARY.md` and `docs/adr/` at the repo root. See `docs/agents/domain.md`.

### Verification

DB-backed changes: `make verify-migration`. See `docs/agents/verification.md`.

### Worktrees & multi-ticket implementation

Per-ticket worktree + integration branch workflow and subagent prompt templates. See `docs/agents/implement-spec-workflow.md`.

### Before committing

Run `make check`. For frontend changes, also run `make web-type-check`.
