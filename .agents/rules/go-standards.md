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
6. **Shared Contracts & Anti-MagicCode**:
   - Use `sdk.MetaKey*` (`pkg/sdk`) and `guard.MetaKey*` (`internal/kernel/guard`) for cross-layer metadata keys; never introduce raw metadata key literals when a constant exists or belongs in the shared contract.
   - Use `store.IsCancelledStatus` / `store.IsTerminalTaskStatus` instead of ad-hoc `"canceled"`/`"cancelled"` or terminal-state string switches.
   - Reuse `guard.CompactFenceOpen` / `guard.CompactFenceClose` for untrusted-fence escaping, and route all secret redaction through `logger.RedactSecrets` rather than duplicating local regexes.
   - Extract scoring weights, TTL sentinels, and truncation thresholds into named constants with units/intent; when indexing regexp match spans, check slice length (`len(loc) >= 2`) rather than `loc != nil` (`gocritic` `weakCond`).
7. **Modularity & Anti-GodFile Hygiene**:
   - Keep non-test Go files focused by subdomain (prefer splitting before ~800–1,000 lines when multiple orthogonal responsibilities accumulate).
   - Decompose large Cobra command builders into small per-subcommand constructors rather than nested closures.
   - Reuse `internal/adapters/executil` for shared stdlib adapter utilities (`KeyLocker`, `CleanNonEmpty`, `UniqueStrings`, `FirstNonEmpty`) instead of duplicating across executors.
