# AGENTS.md

<!-- Keep concise. Detailed rules live in .agents/rules/ -->

## Project Overview

**XTwin (`xtwin`)** is a lightweight, pure-Go (`CGO_ENABLED=0`), pluggable AI Twin & Digital Workforce Hub that serves both individual users (`solo` preset) and enterprise AI agent teams (`team` / `rd-team` presets).

## Directory Layout

- `cmd/xtwin/` — Minimal binary entrypoint (~15 lines)
- `pkg/sdk/` — Public, stable, non-invasive plugin SDK interfaces (`Channel`, `ServeableChannel`, `InteractiveChannel`, `MenuCardContextChannel`, `OwnerDMChannel`, `CardRefChannel`, `ProgressChannel`, `Executor`, `Tracker`, `WatchableTracker`, `Forge`, `Job`, `Hook`, `ToolProvider`, `SyncTarget`), `ApprovalCardView` / `BuildApprovalCardView`, & L3 compile-time registry
- `pkg/app/` — Public CLI launcher (`app.Run()`) for external L3 Go SDK custom distributions
- `pkg/{errcode,logger,response,version}/` — Shared error codes, structured `X-Request-Id` logging, JSON response contract, build metadata
- `internal/config/` — Layered `config.yaml` + `.env` loader including cache-aware `BudgetConfig` pricing (zero company/personal hardcoding)
- `internal/kernel/` — Microkernel: core orchestration (`Engine`, dispatch pipeline, atomic approval state machine, async tasks, `MenuService`, `RadarService`) + subpackages `guard/` (command/policy/prompt fences), `intake/` (admission, router, intent classifier, storm coalescer, vision, watermarks), `execrt/` (outbox, proc budget, ingress dispatcher, handoff), and `tools/` (built-in tool providers)
- `internal/scheduler/` — Unified 0-Token background job runner (overlap guard, `sync_cursors` freshness, `alert_cooldowns`, built-in reconciler/watcher/watchdog jobs)
- `internal/service/` — Cross-platform per-workspace OS daemon supervisor (`launchd` / `systemd`: `io.xtwin.<workspace>`)
- `internal/security/` — Clean-room 3-stage plugin/skill/PR security audit pipeline (confined static scan, file-role contextual denoiser, optional budget-capped LLM intent review)
- `internal/web/` — Single-binary embedded Web Console (`embed.FS` SPA + authenticated JSON control-plane API for `xtwin serve --web`)
- `internal/discovery/` — Read-only multi-workspace scanner (OS daemons, `~/.xtwin/*`, `workspaces.yaml`, conflict detection, loopback `/healthz` probe, isolated SQLite deep summary)
- `internal/hub/` — Embedded read-only multi-workspace Hub Console (`xtwin hub serve` + 30s HMAC login tickets + peer console ticket minting)
- `internal/mcp/` — Pure-Go MCP Client runtime (`stdio` & Streamable HTTP / SSE) wired into `OpenAIExecutor` multi-turn tool calling
- `internal/store/` — Pure-Go SQLite + optional PostgreSQL (`internal/store/postgres`) state store (`tasks`, `slots`, `gate_state`, `approvals`, `effects`, `deferred_events`, `inbound_dedup`, `kb_notes`/`kb_drafts`, `agent_sessions`, `scheduled_actions`, `alert_cooldowns`, `audit_logs`, `sync_cursors`, `usage_logs`)
- `internal/orchsync/` — Orchestrator-neutral `xtwin sync` layer (manifest validation, SOUL+MEMORY persona rendering, skill-pack discovery, declared-field diff, unsupported-field and drift reporting) driving `sdk.SyncTarget` adapters
- `internal/pluginhost/` — L1 declarative pack loader (with path-traversal guard + hot route/`SOUL.md`/`SKILL.md` injection), L2 `stdio` JSON-RPC / HTTP Webhook host, L3 `pkg/sdk` bridge
- `internal/knowledge/` — Knowledge vault subsystem (local & git-backed vaults, incremental sync, graduated drafts, hybrid search, embedder, lint/govern)
- `internal/node/` — Confined remote-node agent (NDJSON-RPC over SSH, allowlisted FS/git operations with symlink containment)
- `internal/gitutil/` — Sanitized git invocation helpers (dangerous env/config detection, worktree-safe plumbing)
- `internal/doctor/` — Actionable health, budget status, live MCP probe, and sync freshness diagnostics with secret redaction
- `internal/builtin/` — Zero-dependency built-in executors (`echo`, `openai` with multi-turn MCP tool calling + cache-token tracking, `cli`)
- `internal/adapters/` — Optional zero-hardcoding `pkg/sdk` adapters (`feishu` InteractiveChannel + WatchableTracker, `telegram` pure-Go Bot API InteractiveChannel, `dingtalk` `dws`-backed ServeableChannel, `pi` headless `pi`/`omp` JSONL executor, `multica`, `orca`, `forge` for GitHub, GitCode & GitLab)
- `internal/cli/` — Cobra CLI subcommands (`init`, `doctor`, `chat`, `serve`, `admission`, `channel`, `plugin`, `mcp`, `gate`, `approval`, `effect`, `deferred`, `job`, `service`, `skill`, `workspace`, `web`, `hub`, `audit`, `usage`, `security`, `task`, `forge`, `kb`, `node`, `why`, `route`, `store`, `version`)
- `presets/` — Out-of-the-box workspace templates (`solo`, `team`, `rd-team`)
- `examples/plugins/` — Runnable L1 (`daily-brief-pack`), L2 (`webhook-guard`, `mcp-notes-server`), and L3 (`sdk-custom-build`) plugin examples

## Common Commands

```bash
make fmt        # gofmt -w -s . && goimports -w .
make lint       # golangci-lint v1.64.5
make test       # go test -race -v ./...
make build      # CGO_ENABLED=0 go build -> bin/xtwin
make check      # lint + test + build + smoke check
```

## Commit Convention

Format: `<type>(<scope>): <subject>` (**single `<scope>` required**; never omit scope or join multiple scopes with commas).

Types: `feat` / `fix` / `refactor` / `docs` / `test` / `chore` / `perf` (use `chore(ci):` for CI changes).

Recommended scopes: `kernel`, `sdk`, `config`, `store`, `plugin`, `mcp`, `scheduler`, `service`, `security`, `budget`, `web`, `adapters`, `channels`, `feishu`, `telegram`, `dingtalk`, `pi`, `forge`, `multica`, `orca`, `knowledge`, `node`, `cli`, `docs`, `ci`, `release`

Examples:
- `feat(telegram): add pure-Go Telegram Bot channel and inline approvals`
- `feat(dingtalk): add dws-backed DingTalk Stream channel adapter`
- `fix(feishu): parse flat lark-cli events and guard against bot loops`
- `chore(ci): build golangci-lint with Go 1.26 and publish GHCR images`

Rules: write concise imperative **English** `subject`, no trailing period, <= 72 characters; prefer single-line commits and add multi-`-m` bullet bodies only for complex context or breaking changes.

## Detailed Rules

- Architecture invariants & plugin boundaries → `.agents/rules/architecture-rules.md`
- Go coding, logging & testing standards → `.agents/rules/go-standards.md`
