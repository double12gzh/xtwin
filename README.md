<div align="center">
  <picture>
    <source media="(prefers-color-scheme: dark)" srcset="docs/assets/logo-wordmark-dark.svg">
    <source media="(prefers-color-scheme: light)" srcset="docs/assets/logo-wordmark-light.svg">
    <img alt="XTwin (xtwin)" src="docs/assets/logo-wordmark-light.svg" height="64">
  </picture>

  <p>
    <strong>A lightweight, pure-Go, pluggable AI Twin &amp; Digital Workforce Hub.</strong><br>
    One microkernel for both 5-minute personal AI twins (<code>solo</code>) and governed enterprise AI employee teams (<code>team</code> / <code>rd-team</code>).
  </p>

  <p>
    <a href="README.md">English</a> · <a href="README.zh-CN.md">简体中文</a>
  </p>

  <p>
    <a href="https://github.com/double12gzh/xtwin/actions/workflows/ci.yml"><img alt="CI" src="https://github.com/double12gzh/xtwin/actions/workflows/ci.yml/badge.svg"></a>
    <a href="https://github.com/double12gzh/xtwin/releases"><img alt="Release" src="https://img.shields.io/github/v/release/double12gzh/xtwin"></a>
    <a href="LICENSE"><img alt="License" src="https://img.shields.io/badge/License-Apache--2.0-blue.svg"></a>
    <a href="https://go.dev/"><img alt="Go" src="https://img.shields.io/badge/Go-1.26+-00ADD8.svg"></a>
    <a href="Makefile"><img alt="Pure Go" src="https://img.shields.io/badge/CGO__ENABLED-0-brightgreen.svg"></a>
  </p>
</div>

---

## Quick Demos

### Personal AI Twin (`solo`)

Workspace health check, full-pipeline chat, cache-aware token budget tracking, and multi-workspace discovery (`doctor` → `chat` → `usage summary` → `workspace list`):

<p align="center">
  <img alt="XTwin Personal AI Twin Demo" src="docs/assets/demo-solo.gif" width="100%">
</p>

### Governed AI Workforce (`rd-team`)

Team diagnostics, multi-agent `/triage` routing, deterministic `ALL_MANUAL` approval queue, and end-to-end causal tracing (`doctor` → `chat` → `approval list` → `why`):

<p align="center">
  <img alt="XTwin Governed AI Workforce Demo" src="docs/assets/demo-team.gif" width="100%">
</p>

> 📚 **Full Documentation**
>
> - [Quickstart Guide](docs/QUICKSTART.md) — Personal (`solo`) & enterprise (`team` / `rd-team`) setup
> - [CLI Command Reference](docs/CLI_REFERENCE.md) — All 29 commands & 6 domain manuals
> - [Non-Invasive Plugin Guide](docs/PLUGIN_GUIDE.md) — L1 Packs, L2 Protocol/MCP & L3 Go SDK

---

## Why XTwin?

- **One Microkernel, Two Worlds**:
  - **Personal (`solo` preset)**: Initialize a workspace and launch a 24/7 personal AI twin in 5 minutes — single static `CGO_ENABLED=0` binary, embedded SQLite, native pure-Go **Telegram Bot** (with inline approval buttons), zero external databases or queues.
  - **Enterprise (`team` / `rd-team` presets)**: Multi-agent slash routing, built-in **Feishu (`lark-cli`)** & **DingTalk (`dws`)** Stream channels, **GitHub / GitCode / GitLab** Forge integration, human-in-the-loop approval gates (`ALL_MANUAL` / `AUTO_LOW_RISK` / `AUTO`), concurrency slot locks, 0-Token background reconcilers, and OS daemon supervision (`launchd` / `systemd`).
- **Multi-Workspace Fleet & Embedded Web Console**:
  - Manage multiple isolated workspaces via `@alias` (`xtwin workspace list`), inspect everything from the read-only `xtwin hub serve` dashboard, run the single-binary Web UI (`xtwin serve --web`) with 30s single-use login tickets (`xtwin web login-url`), and layer machine-local settings with `config.local.yaml`.
- **Built-in Reliability, Security & Cost Guardrails**:
  - Persistent inbound deduplication, 3-phase SQLite Outbox ledger (`xtwin effect reconcile`), deferred event replay, prompt fencing, 3-stage plugin/skill security auditing (`xtwin security scan`), and cache-aware token cost tracking with monthly hard-stop circuit breaking (`xtwin usage summary`).
- **Universal Knowledge & Memory Flywheel**:
  - Markdown files remain the single source of truth across local/Obsidian vaults and Git-backed team repositories (isolated worktree PR/MR writeback), powered by pure-Go CJK/ASCII SQLite FTS5 hybrid search, pre-dispatch fenced injection, `kb__*` tools, `xtwin kb lint`, and approval-gated `xtwin kb promote`.
- **3-Tier Non-Invasive Plugin Architecture**:
  - **L1 · Declarative Packs**: Drop `plugin.yaml`, `SOUL.md`, and `SKILL.md` into `plugins/` for hot route & prompt injection — zero code.
  - **L2 · Protocol Plugins & Native MCP**: Extend Hooks, Executors, Channels, or Trackers in any language over HTTP Webhook or `stdio` JSON-RPC 2.0, and connect **MCP** servers with multi-turn Tool Calling.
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

## Embedded Web Console

Start the single-binary Web UI with `xtwin serve --web` and sign in via 30s single-use tickets (`xtwin web login-url`) to manage Attention Inbox, Approvals, Live Chat, Token Budget, and Why Causal Traces — or monitor all workspaces together via read-only `xtwin hub serve`:

<p align="center">
  <img alt="XTwin Embedded Web Console Demo" src="docs/assets/demo-web.gif" width="100%">
</p>

## 5-Minute Quickstart

Choose **either** Option A (AI-guided end-to-end setup) **or** Option B (manual CLI / Docker setup).

### Option A · AI Agent Guided Setup (Recommended)

Clone the repository and paste this prompt to your AI coding agent (Antigravity, Claude Code, Codex, Cursor, etc.). It handles host probing, building, workspace setup, and end-to-end verification — skip Option B if you use this path:

```text
Read .agents/skills/xtwin-setup/SKILL.md in this repository.
1. Probe my machine (read-only) for installed CLIs, env var names, and any
   existing XTwin workspaces or ports.
2. Walk me through choosing solo vs team/rd-team, executor, and channels
   (keeping missing optional CLIs like multica/dws/lark-cli disabled unless
   I ask to set them up).
3. Build xtwin, create or incrementally update my target workspace, and verify
   readiness with xtwin doctor and a live chat smoke test.
```

### Option B · Manual Setup (CLI / Docker)

#### 1. Build (or run via Docker)

```bash
make build

# Optional: install built-in xtwin-setup, xtwin-ops & xtwin-workflow skills into ~/.agents/skills
./bin/xtwin skill install
```

Or run directly with the prebuilt multi-arch GHCR image (`ghcr.io/double12gzh/xtwin:latest` for `linux/amd64` + `linux/arm64`; non-root `1000:1000`, `XTWIN_WORKSPACE=/workspace`, `EXPOSE 8080`):

```bash
# Pull & run the prebuilt multi-arch image (or pin a release tag like :0.6.1)
docker pull ghcr.io/double12gzh/xtwin:latest
docker run --rm ghcr.io/double12gzh/xtwin:latest version
# Optional: build locally from source instead -> docker build -t xtwin:local .

# Quickstart with Compose (Solo SQLite or `--profile postgres` HA mode; see docs/QUICKSTART.md)
docker compose run --rm xtwin init --preset solo
XTWIN_WEB_TOKEN="$(openssl rand -hex 32)" XTWIN_EXECUTOR_TYPE=openai OPENAI_API_KEY="sk-..." docker compose up -d
```

#### 2. Initialize a Workspace

Choose `solo` (personal twin), `team` (multi-agent team), or `rd-team` (R&D workflow with Forge/Feishu/Scheduler templates):

```bash
./bin/xtwin init --preset solo --dir ~/my-twin
```

#### 3. Run Actionable Diagnostics

```bash
./bin/xtwin doctor --workspace ~/my-twin
```

#### 4. Chat, Audit, Budget & Web Console

```bash
# Full microkernel pipeline smoke test
./bin/xtwin chat -w ~/my-twin "Summarize my top 3 priorities today"

# Audit any third-party skill pack or plugin before installing
./bin/xtwin security scan ./examples/plugins/daily-brief-pack

# Inspect monthly token spend, cache savings, and projected cost
./bin/xtwin usage summary -w ~/my-twin

# Run unified daemon with the embedded Web Console (http://127.0.0.1:8080)
./bin/xtwin serve -w ~/my-twin --web
```

To connect a real LLM (OpenAI, DeepSeek, Ollama, vLLM, LiteLLM, or any OpenAI-compatible gateway), set `executor.type: openai`, configure `executor.model` and `executor.base_url` in `~/my-twin/config.yaml`, and add your API key to `~/my-twin/.env`.

See [docs/QUICKSTART.md](docs/QUICKSTART.md) for budget guardrails, Telegram/Feishu/DingTalk channels, Forge setup, and OS daemon supervision (`xtwin service install`).

## Core CLI Commands

All subcommands use TTY-aware output via global flags (`-o auto|pretty|json`, `--detail`, `--no-color`, env `XTWIN_FORMAT` / `NO_COLOR`): interactive terminals render colorized Pretty tables and summary cards (use `--detail` for full paths and metadata), while non-TTY pipes automatically emit structured JSON.

| Command | Purpose |
| :--- | :--- |
| `xtwin init` | Scaffold a `solo`, `team`, or `rd-team` workspace (`config.yaml`, `.env.example`, `SOUL.md`) |
| `xtwin doctor` | Run health checks across config, SQLite, budget, outbox, deferred queue, KB, plugins, and MCP |
| `xtwin chat` | Send a message through the full microkernel pipeline (`Hooks -> Router -> Gate -> Executor -> Audit`) |
| `xtwin serve` | Run the unified daemon (interactive channels, 0-Token scheduler, and optional `--web` console) |
| `xtwin approval` | Create, list, approve, defer, or reject human-in-the-loop approvals |
| `xtwin usage` | Inspect monthly token spend/forecasts (`summary`) and simulate cheaper models (`recommend`) |
| `xtwin security scan` | Run the 3-stage static + contextual denoiser + optional `--with-llm` audit on plugins/skills |
| `xtwin workspace` / `hub` | Discover all host workspaces (`list`), verify/publish snapshots, or launch read-only `hub serve` |

See the [Full CLI Command Reference](docs/CLI_REFERENCE.md) for all **30** top-level commands, subcommands, and flags (`why`, `kb`, `effect`, `deferred`, `admission`, `route`, `service`, `skill`, `forge`, `task`, `mcp`, `node`, `store`, etc.).

## Non-Invasive Plugin Examples

- **L1 · Declarative Pack**: [`examples/plugins/daily-brief-pack/`](examples/plugins/daily-brief-pack/) — zero-code `/brief` route + `SOUL.md` + `SKILL.md` hot injection.
- **L2 · MCP Tool Server**: [`examples/plugins/mcp-notes-server/`](examples/plugins/mcp-notes-server/) — local MCP tool server wired directly into multi-turn `openai` Tool Calling.
- **L2 · HTTP Webhook Hook**: [`examples/plugins/webhook-guard/`](examples/plugins/webhook-guard/) — zero-dependency Python governance hook blocking unsafe prompts at `before_dispatch`.
- **L3 · Go SDK Custom Binary**: [`examples/plugins/sdk-custom-build/`](examples/plugins/sdk-custom-build/) — independently compilable Go module registering custom `pkg/sdk` plugins via `pkg/app.Run()`.

Read the complete extension tutorial in [docs/PLUGIN_GUIDE.md](docs/PLUGIN_GUIDE.md).

## Documentation

- [Quickstart Guide](docs/QUICKSTART.md)
- [CLI Command Reference (All 30 Commands)](docs/CLI_REFERENCE.md)
- [Non-Invasive Plugin Guide (L1 / L2 / L3)](docs/PLUGIN_GUIDE.md)
- Built-in Agent Skills: [`xtwin-setup`](.agents/skills/xtwin-setup/SKILL.md) · [`xtwin-ops`](.agents/skills/xtwin-ops/SKILL.md) · [`xtwin-workflow`](.agents/skills/xtwin-workflow/SKILL.md)
- [RFC-001: Microkernel & Non-Invasive Plugin Architecture](docs/architecture/RFC-001-microkernel-and-plugins.md)
- [RFC-002: Runtime Control Loop, Channel-Agnostic Approvals & OS Supervision](docs/architecture/RFC-002-runtime-control-loop.md)
- [RFC-003: Direct Pi & Oh-My-Pi (`omp`) Executor & Per-Agent Routing](docs/architecture/RFC-003-pi-executor.md)
- [RFC-004: Production Reliability Kernel & Universal Knowledge Flywheel](docs/architecture/RFC-004-reliability-and-knowledge-flywheel.md)
- [Contributing Guide](CONTRIBUTING.md)
- [AGENTS.md](AGENTS.md)

## License

Licensed under the [Apache License 2.0](LICENSE).
