# XTwin (`xtwin`)

[English](README.md) | [简体中文](README.zh-CN.md)

> **A lightweight, pure-Go, pluggable AI Twin & Digital Workforce Hub.**
> One microkernel for both 5-minute personal AI twins (`solo`) and governed enterprise AI employee teams (`team` / `rd-team`).

[![CI](https://github.com/double12gzh/xtwin/actions/workflows/ci.yml/badge.svg)](https://github.com/double12gzh/xtwin/actions/workflows/ci.yml)
[![Release](https://img.shields.io/github/v/release/double12gzh/xtwin)](https://github.com/double12gzh/xtwin/releases)
[![License](https://img.shields.io/badge/License-Apache--2.0-blue.svg)](LICENSE)
[![Go](https://img.shields.io/badge/Go-1.26+-00ADD8.svg)](https://go.dev/)
[![Pure Go](https://img.shields.io/badge/CGO__ENABLED-0-brightgreen.svg)](Makefile)

---

## Why XTwin?

- **One Microkernel, Two Worlds**:
  - **Individuals (`solo` preset)**: Initialize a workspace, edit `config.yaml`, and start a 24/7 personal AI twin in under 5 minutes — single static binary, embedded SQLite (`CGO_ENABLED=0`), native pure-Go **Telegram Bot** (`getUpdates` + inline approval buttons), zero external database or queue required.
  - **Enterprises (`team` / `rd-team` presets)**: Enable multi-agent slash routing, built-in **Feishu (`lark-cli`)** & **DingTalk (`dws`)** Stream channels (`max_command_age: 90s`), **GitHub / GitCode / GitLab** Forge integration (with Quick Actions anti-injection sanitizer), reasoning `<think>` block stripping (`strip_think_tags`), human-in-the-loop approval gates (`ALL_MANUAL` / `AUTO_LOW_RISK` / `AUTO`), atomic approval cards, repo concurrency slot locks, 0-Token background reconcilers, and OS daemon supervision (`launchd` / `systemd`).
- **Built-in Governance, Reliability & Security Guardrails**:
  - **Production Reliability Kernel**: Persistent `inbound_dedup`, 3-phase SQLite Outbox (`effects`, manual `xtwin effect reconcile`), `deferred_events` replay queue, `target_fingerprint` approval drift guard (`ActorID`-only auth), Stage-1 deterministic noise filter, and per-agent `observe` shadow mode (`xtwin admission test`).
  - **Embedded Web Control Plane**: Single-binary Web UI (`xtwin serve --web`) with CSP/Host/CSRF hardening, 30s single-use `xtwin web login-url` tickets, and zero-PII Prometheus `/metrics`.
  - **Prompt Fencing**: Untrusted inputs are strictly isolated via dynamic-backtick / compact `PromptPayload` fences.
  - **3-Stage Skill & Plugin Security Audit (`xtwin security scan`)**: Confined static scan (`SC01`–`SC05`/`PE01`/`EX01`/`PI01`/`CM01`), file-role contextual denoiser that never downgrades redlines or uninspected artifact findings, and optional budget-capped LLM intent review (`--with-llm`).
  - **Token Cost Ledger & Hard-Stop Budget (`xtwin usage summary`)**: Cache-aware USD pricing (`cache_read_per_1m` / `cache_write_per_1m`), linear month-end spend projection, `doctor` budget health cards, and automatic `ErrBudgetExceeded` circuit-breaking.
- **Universal Knowledge & Memory Flywheel (`internal/knowledge`)**:
  - Markdown files remain the single source of truth across Mode A (local directory / Obsidian Vault with `obsidian://` deep links) and Mode B (isolated `git worktree` + Outbox `kb.git_publish` PR/MR writeback, never `--force`).
  - Zero-middleware SQLite FTS5 + pure-Go CJK 2/3-gram & ASCII 3-way RRF search (with optional Fail-Open embeddings), fenced Pre-Dispatch prompt injection, `kb__*` tools (`kb__search`, `kb__read`, `kb__propose_draft`), `xtwin kb lint`, and approval-gated `xtwin kb promote` with global `[[wikilink]]` rewriting.
- **3-Tier Non-Invasive Plugin Architecture**:
  - **L1 · Declarative Packs**: Drop `plugin.yaml`, `SOUL.md`, and `SKILL.md` into `plugins/` for hot route & prompt injection — zero code.
  - **L2 · Protocol Plugins & Native MCP**: Extend Hooks, Executors, Channels, or Trackers in **any language** over HTTP Webhook or `stdio` JSON-RPC 2.0, and connect community **MCP** servers (`stdio` & Streamable HTTP/SSE) with multi-turn Tool Calling.
  - **L3 · Go SDK Composition (`xcaddy` style)**: Register custom `pkg/sdk` components and launch `pkg/app.Run()` to compile your own single binary without forking upstream XTwin.

## Architecture

<p align="center">
  <picture>
    <source media="(prefers-color-scheme: dark)" srcset="docs/assets/architecture-dark.png">
    <source media="(prefers-color-scheme: light)" srcset="docs/assets/architecture-light.png">
    <img alt="XTwin Architecture" src="docs/assets/architecture-light.png" width="100%">
  </picture>
</p>

<!-- Source template: docs/assets/architecture.html (regenerate via ./docs/assets/render.sh) -->

## 5-Minute Quickstart

### 0. One-Paste Setup via AI Coding Agent

Clone the repository and paste this prompt to your AI coding agent (Antigravity, Claude Code, Codex, Cursor, etc.):

```text
Read .agents/skills/xtwin-setup/SKILL.md in this repository. First probe my machine for installed tools, environment variable names, and any existing XTwin workspaces/ports. Then walk me through choosing solo vs team/rd-team, the executor, and channels (keeping missing optional CLIs like multica/dws/lark-cli disabled unless I choose to set them up), build xtwin, configure or incrementally update my target workspace, and verify everything end-to-end with xtwin doctor and a live chat smoke test.
```

### 1. Build (or run via Docker)

```bash
make build
./bin/xtwin skill install   # optional: install built-in xtwin-setup & xtwin-ops skills into ~/.agents/skills
```

Or build the multi-stage container image:

```bash
docker build -t xtwin:local .
docker run --rm xtwin:local version
```

### 2. Initialize a Workspace

Choose `solo` (personal twin), `team` (general multi-agent team), or `rd-team` (R&D workflow with Forge/Feishu/Scheduler templates):

```bash
./bin/xtwin init --preset solo --dir ./my-twin
```

### 3. Run Actionable Diagnostics

```bash
./bin/xtwin doctor --workspace ./my-twin
```

### 4. Chat, Audit, Budget & Security Scan

```bash
# Full microkernel pipeline smoke test (Event -> Hooks -> Router -> Gate -> Executor -> Audit)
./bin/xtwin chat --workspace ./my-twin "Summarize my top 3 priorities today"

# Audit any third-party skill pack or plugin before installing
./bin/xtwin security scan ./examples/plugins/daily-brief-pack

# Inspect monthly token spend, cache savings, and projected month-end cost
./bin/xtwin usage summary --workspace ./my-twin

# Run unified daemon with the embedded single-binary Web Console (http://127.0.0.1:8080)
./bin/xtwin serve --workspace ./my-twin --web
```

To connect a real LLM (OpenAI, DeepSeek, Ollama, vLLM, LiteLLM, or any OpenAI-compatible gateway), set `executor.type: openai`, configure `executor.model` and `executor.base_url` in `my-twin/config.yaml`, and add your key in `my-twin/.env`.

See [docs/QUICKSTART.md](docs/QUICKSTART.md) for budget guardrails, Feishu/Forge setup, and OS daemon supervision (`xtwin service install`).

## CLI Command Reference

All subcommands default to TTY-aware output via global persistent flags (`--format` / `-o auto|pretty|json`, `--detail`, `--no-color`, env `XTWIN_FORMAT` / `NO_COLOR`): interactive terminals display clean Pretty tables and summaries (with `--detail` expanding full paths and metadata), while non-TTY pipes and automation automatically emit structured JSON (`-o json` always forces JSON).

| Command | Purpose |
| :--- | :--- |
| `xtwin init` | Scaffold a `solo`, `team`, or `rd-team` workspace (`config.yaml`, `.env.example`, `SOUL.md`) |
| `xtwin doctor` | Actionable health checks across config, SQLite, budget, outbox, deferred queue, KB health, plugins, and MCP |
| `xtwin chat` | Send an event through the full microkernel pipeline with JSON output |
| `xtwin serve` | Run the unified daemon (interactive channels + 0-Token scheduled jobs) |
| `xtwin approval` | Create, list, approve, defer, or reject human-in-the-loop approvals |
| `xtwin effect` | List Outbox side-effects and reconcile `running`/`unknown` entries with evidence (`list`, `reconcile`) |
| `xtwin deferred` | Inspect and dry-run/replay deferred inbound events (`list`, `replay`) |
| `xtwin admission` | Offline zero-token Stage-1 noise filter, routing, and `observe` mode preview (`test`) |
| `xtwin web` | Mint 30s single-use Web Console login ticket URLs (`login-url`) and inspect the workspace Bearer token (`token`) |
| `xtwin kb` | Sync, hybrid-search, lint, govern drafts, promote, and archive Markdown/Obsidian/Git vaults |
| `xtwin job` | List or dry-run/execute 0-Token background jobs (`forge_pr_reconciler`, `tracker_watcher`, `health_watchdog`, `deferred_replayer`, `data_retention_pruner`, `kb_vault_sync`) |
| `xtwin service` | Generate, install (`--load`), inspect status, or uninstall OS services (`launchd` / `systemd`: `io.xtwin.<workspace>`) |
| `xtwin security scan` | Run the 3-stage static + denoiser + optional `--with-llm` security audit on plugins/skills/PRs |
| `xtwin usage` | Inspect monthly token cost/forecasts (`summary`) and simulate cheaper per-agent models (`recommend`) |
| `xtwin why` | Trace the chronological causal chain across `request_id`, tasks, approvals, Outbox effects, KB hits, and audits |
| `xtwin store` | Create verified online SQLite backups (`backup`) and atomically restore a backup file (`restore`) |
| `xtwin route` | Run offline zero-side-effect routing and admission benchmark suites (`eval`) |
| `xtwin channel` / `xtwin node` | Inspect channels or sync native slash menus (`list`, `sync-commands`), and serve confined `stdio` remote-node RPC (`--stdio`) |
| `xtwin plugin` / `xtwin mcp` | Inspect loaded L1/L2/L3 plugins and discover or invoke MCP server tools |
| `xtwin gate` / `xtwin audit` | Control `AUTO` / `AUTO_LOW_RISK` / `ALL_MANUAL` gates, pause/resume, and inspect audit logs |
| `xtwin task` / `xtwin forge` | Manage local tasks/concurrency slots and interact with GitHub, GitCode, or GitLab Pull/Merge Requests |

## Non-Invasive Plugin Examples

- **L1 · Declarative Pack**: [`examples/plugins/daily-brief-pack/`](examples/plugins/daily-brief-pack/) — zero-code `/brief` route + `SOUL.md` + `SKILL.md` hot injection.
- **L2 · MCP Tool Server**: [`examples/plugins/mcp-notes-server/`](examples/plugins/mcp-notes-server/) — local MCP tool server wired directly into multi-turn `openai` Tool Calling.
- **L2 · HTTP Webhook Hook**: [`examples/plugins/webhook-guard/`](examples/plugins/webhook-guard/) — zero-dependency Python governance hook blocking unsafe prompts at `before_dispatch`.
- **L3 · Go SDK Custom Binary**: [`examples/plugins/sdk-custom-build/`](examples/plugins/sdk-custom-build/) — independently compilable Go module registering custom `pkg/sdk` plugins via `pkg/app.Run()`.

Read the complete extension tutorial in [docs/PLUGIN_GUIDE.md](docs/PLUGIN_GUIDE.md).

## Documentation

- [Quickstart Guide](docs/QUICKSTART.md)
- [Non-Invasive Plugin Guide (L1 / L2 / L3)](docs/PLUGIN_GUIDE.md)
- [RFC-001: Microkernel & Non-Invasive Plugin Architecture](docs/architecture/RFC-001-microkernel-and-plugins.md)
- [RFC-002: Runtime Control Loop, Channel-Agnostic Approvals & OS Supervision](docs/architecture/RFC-002-runtime-control-loop.md)
- [RFC-003: Direct Pi & Oh-My-Pi (`omp`) Executor & Per-Agent Routing](docs/architecture/RFC-003-pi-executor.md)
- [RFC-004: Production Reliability Kernel & Universal Knowledge Flywheel](docs/architecture/RFC-004-reliability-and-knowledge-flywheel.md)
- [Contributing Guide](CONTRIBUTING.md)
- [AGENTS.md](AGENTS.md)

## License

Licensed under the [Apache License 2.0](LICENSE).
