# Go Coding, Logging & Testing Standards

1. **Pure Go Only**: Preserve `CGO_ENABLED=0` compatibility across all packages (`modernc.org/sqlite`, zero CGO).
2. **CLI Purity**:
   - CLI subcommands must emit **pure JSON** on `os.Stdout` via `pkg/response` (`ok`, `code`, `request_id`).
   - Do not enable console logging on CLI subcommands; write rotating structured JSON logs to `logs/xtwin.log` & `logs/xtwin-error.log`.
   - Never call `os.Exit` inside `internal/` packages; return structured `*cli.ExitError` / `*errcode.ErrCode` to `cmd/xtwin/main.go`.
3. **Logging & Secret Redaction**:
   - All `logger.*` messages must start with a **lowercase English letter** (enforced by `check-log-lowercase`).
   - Propagate `X-Request-Id` via `context.Context` across every kernel step, plugin call, and audit entry.
   - Always pass external error strings through `logger.RedactSecrets` before logging or returning diagnostics.
4. **Quality Gate**:
   - Follow `.golangci.yml` strictly (`gci` import grouping: stdlib → third-party → `github.com/double12gzh/xtwin`).
   - Run `make fmt && make check` before finishing any change.
   - Every new package must include `-race`-clean unit tests (`go test -race ./...`).
5. **Commits**:
   - Strictly follow `<type>(<scope>): <subject>` with a **single** module scope (no bare `feat:`, no comma-joined scopes).
   - Allowed types: `feat` / `fix` / `refactor` / `docs` / `test` / `chore` / `perf` (use `chore(ci):` for CI changes).
   - Write concise imperative **English** `subject`, no trailing period, <= 72 characters; prefer single-line commits unless complex context/breaking changes require multi-`-m` body bullets.
