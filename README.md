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
    <a href="https://arxiv.org/abs/2612.50241"><img alt="arXiv" src="https://img.shields.io/badge/arXiv-2612.50241-b31b1b.svg"></a>
    <a href="https://github.com/double12gzh/xtwin/actions/workflows/ci.yml"><img alt="CI" src="https://github.com/double12gzh/xtwin/actions/workflows/ci.yml/badge.svg"></a>
    <a href="https://github.com/double12gzh/xtwin/releases"><img alt="Release" src="https://img.shields.io/github/v/release/double12gzh/xtwin"></a>
    <a href="LICENSE"><img alt="License" src="https://img.shields.io/badge/License-Apache--2.0-blue.svg"></a>
    <a href="https://go.dev/"><img alt="Go" src="https://img.shields.io/badge/Go-1.26+-00ADD8.svg"></a>
    <a href="Makefile"><img alt="Pure Go" src="https://img.shields.io/badge/CGO__ENABLED-0-brightgreen.svg"></a>
  </p>
</div>

---

## 5-Minute Quickstart

### Option A · One-Prompt AI Agent Setup (Recommended, Zero Clone Needed)

Paste this single prompt to your AI coding agent (**Antigravity, Claude Code, Codex, Cursor**, etc.) — even on a brand-new machine with no repo cloned:

```text
Install and set up XTwin for me using https://raw.githubusercontent.com/double12gzh/xtwin/main/internal/skills/bundled/xtwin-setup/SKILL.md — install the latest release binary via scripts/install.sh (with `--with-macos-app` on macOS so `XTwinMenuBar.app` is installed too; skip on non-macOS), run `xtwin skill install`, probe my machine's 4-state capabilities, walk me through choosing preset/executor/channels under ~/.xtwin/<name>, verify with `xtwin doctor` and `xtwin serve --web --open`, and open `XTwinMenuBar.app` on macOS.
```

<details>
<summary>Already have a Git SSOT workspace repo? Deploy or upgrade it with one prompt</summary>

Paste this prompt to deploy an existing Git-tracked workspace (e.g. `~/repos/my-xtwin-workspace`) into a non-TCC runtime snapshot (`~/.xtwin/<name>`) while preserving local `.env`, `config.local.yaml`, and `data/`:

```text
Deploy my existing XTwin SSOT workspace at ~/repos/my-xtwin-workspace using https://raw.githubusercontent.com/double12gzh/xtwin/main/internal/skills/bundled/xtwin-ops/SKILL.md (and any workspace-local AGENTS.md or .agents/skills/ overlay) — ensure the latest `xtwin` binary and built-in skills (`xtwin skill install`) are installed without downgrading a newer build, verify the source (`xtwin workspace verify`), publish a non-TCC runtime snapshot to ~/.xtwin/my-workspace (`xtwin workspace publish`), diff only key names from `.env.example`/`config.local.yaml.example` to help me fill local `.env` and `config.local.yaml` (0600) with zero port/service collisions, then run `xtwin skill sync --verify` (local CLI skills), `xtwin kb sync`, confirm before installing/restarting the OS service, verify with `xtwin doctor`, and if `sync/orchestrator-sync.yaml` exists with an enabled `target_plugin`, run `xtwin sync verify-drift --live` (reporting any missing `external_skills` or `unsupported` fields) and reconcile via `xtwin sync apply --apply` after my confirmation.
```

For subsequent updates after editing your SSOT repo, run `xtwin workspace upgrade @<alias> --dry-run` and `xtwin workspace upgrade @<alias>`.

</details>

### Option B · Manual CLI Setup

#### 1. Install

```bash
# macOS / Linux (Homebrew CLI)
brew install double12gzh/tap/xtwin

# macOS Menu Bar Companion App (Homebrew Cask; pass --no-quarantine for ad-hoc signed builds)
brew install --cask --no-quarantine double12gzh/tap/xtwin-menubar

# macOS: install both xtwin CLI and Universal XTwinMenuBar.app (SHA256-verified)
curl -fsSL https://raw.githubusercontent.com/double12gzh/xtwin/main/scripts/install.sh | sh -s -- --with-macos-app

# Linux / macOS CLI-only (SHA256-verified release binary)
curl -fsSL https://raw.githubusercontent.com/double12gzh/xtwin/main/scripts/install.sh | sh
```

> On macOS, you can also download the Universal `XTwinMenuBar_<version>_darwin_universal.dmg` (or `.zip`) directly from [GitHub Releases](https://github.com/double12gzh/xtwin/releases) — see [macOS Menu Bar Companion](apps/macos-menubar/README.md).

<details>
<summary>Alternative install: Docker / Compose or build from source</summary>

```bash
# Prebuilt multi-arch GHCR image (linux/amd64 + linux/arm64, non-root 1000:1000)
docker pull ghcr.io/double12gzh/xtwin:latest
docker run --rm ghcr.io/double12gzh/xtwin:latest version

# Or build from source (pure Go, CGO_ENABLED=0)
make build
```

See [docs/QUICKSTART.md](docs/QUICKSTART.md) for Docker Compose (Solo SQLite & `--profile postgres` HA mode).

</details>

#### 2. Onboard, Verify & Open Web Console

`xtwin onboard` (or `xtwin init`) defaults to `~/.xtwin/<name>` (avoiding macOS TCC-protected folders) and remembers your active workspace automatically:

```bash
# 1. Interactive 4-state onboarding wizard (or non-interactive: `xtwin init --preset solo`)
xtwin onboard

# 2. Verify config, SQLite store, budget, and 4-state capability readiness
xtwin doctor
xtwin enable --list

# 3. Run the daemon + embedded Web Console and auto-open with a 30s login link
#    Manage executors, channels, knowledge, and gates visually in the Capabilities tab
xtwin serve --web --open
```

To connect a real LLM (OpenAI, DeepSeek, Ollama, vLLM, LiteLLM, or any OpenAI-compatible gateway), configure it during `xtwin onboard`, in the Web Console **Capabilities** tab, or via `xtwin enable executor.openai --env OPENAI_API_KEY="sk-..."`, then run:

```bash
xtwin chat "Summarize my top 3 priorities today"
```

> 📚 **Full Documentation**
>
> - [Quickstart Guide](docs/QUICKSTART.md) — Personal (`solo`) & enterprise (`team` / `rd-team`) setup, Docker Compose, channels & OS daemons
> - [CLI Command Reference](docs/CLI_REFERENCE.md) — All 36 commands & 6 domain manuals
> - [Non-Invasive Plugin Guide](docs/PLUGIN_GUIDE.md) — L1 Packs, L2 Protocol/MCP & L3 Go SDK

---

## 3 Ready-to-Use Recipes

### 1. Personal Knowledge Twin (`solo`)

Ground a 24/7 personal assistant in your local or Obsidian Markdown vault with Telegram Bot inline approvals and monthly budget caps:

```bash
xtwin init --preset solo --name personal
# Configure `knowledge.vaults` and `channels.telegram` in ~/.xtwin/personal/config.yaml
xtwin kb sync
xtwin serve --web --open   # or `xtwin service install` for background launchd/systemd
```

### 2. R&D PR Triage (`rd-team`)

Run multi-agent `/triage` and code review across GitHub, GitCode, or GitLab with isolated worktrees and `ALL_MANUAL` approval gates before posting comments or merging:

```bash
xtwin init --preset rd-team --name eng-team
# Configure `forge` and `executor` in ~/.xtwin/eng-team/config.yaml & .env
xtwin forge pr list --repo acme/order-api
xtwin chat "/triage review PR #42 on acme/order-api"
xtwin approval list
```

### 3. Team IM On-Call (`team`)

Deploy a governed Feishu (`lark-cli`) or DingTalk (`dws`) team assistant with Stage-1 admission filtering, 0-Token background reconcilers, and end-to-end causal tracing (`xtwin why`):

```bash
xtwin init --preset team --name ops-team
# Enable `channels.feishu` or `channels.dingtalk` + `admission` rules in ~/.xtwin/ops-team/config.yaml
xtwin admission test --channel feishu --actor ops-bot "Investigate latency spike on sample-service"
xtwin service install
xtwin hub serve --open     # read-only fleet console across all local workspaces
```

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

## Embedded Web Console

Launch the single-binary Web UI with `xtwin serve --web --open` (or open anytime via `xtwin web open` / `xtwin web login-url`) to manage Attention Inbox, Approvals, Live Chat, Token Budget, and Why Causal Traces — or monitor all workspaces together via `xtwin hub serve --open`:

<p align="center">
  <img alt="XTwin Embedded Web Console Demo" src="docs/assets/demo-web.gif" width="100%">
</p>

## Why XTwin?

- **One Microkernel, Two Worlds**: Single static `CGO_ENABLED=0` binary with embedded SQLite and zero mandatory middleware — scales from a 5-minute `solo` personal twin (pure-Go **Telegram Bot**) to governed `team` / `rd-team` fleets (**Feishu**, **DingTalk**, **GitHub / GitCode / GitLab** Forge, approval gates, slot locks, and `launchd` / `systemd` supervision).
- **Multi-Workspace Fleet & Embedded Web UI**: Switch active workspaces (`xtwin workspace use`), manage isolated instances via `@alias`, inspect everything in `xtwin hub serve`, and layer machine-local overrides in `config.local.yaml`.
- **Reliability, Security & Cost Guardrails**: Inbound deduplication, 3-phase SQLite Outbox ledger (`xtwin effect`), deferred event replay, untrusted prompt fencing, 3-stage plugin/skill security scanning (`xtwin security scan`), and cache-aware monthly budget caps (`xtwin usage`).
- **Universal Knowledge Flywheel**: Markdown files stay the single source of truth across local/Obsidian vaults and Git-backed team repos, indexed with pure-Go CJK/ASCII SQLite FTS5 hybrid search (`xtwin kb`).
- **3-Tier Non-Invasive Plugins**: Extend with zero-code **L1** declarative packs, any-language **L2** HTTP/stdio protocol plugins & **MCP** servers, or **L3** compile-time `pkg/sdk` composition — see [docs/PLUGIN_GUIDE.md](docs/PLUGIN_GUIDE.md).

## Architecture

<p align="center">
  <picture>
    <source media="(prefers-color-scheme: dark)" srcset="docs/assets/architecture-dark.png">
    <source media="(prefers-color-scheme: light)" srcset="docs/assets/architecture-light.png">
    <img alt="XTwin Architecture" src="docs/assets/architecture-light.png" width="100%">
  </picture>
</p>

See the [Architecture RFCs](docs/architecture/RFC-001-microkernel-and-plugins.md) for microkernel invariants, control loops, executor routing, and reliability kernel internals.

<!-- Source template: docs/assets/architecture.html (regenerate via ./docs/assets/render.sh) -->

## Core CLI Commands

`xtwin --help` displays a concise view of Core & primary Workflow commands by default; pass `xtwin --help-all` (or `xtwin help --all`) to list all **36** top-level commands across all 5 groups. All subcommands support TTY-aware output (`-o auto|pretty|json`, `--detail`, `--no-color`).

| Command | Purpose |
| :--- | :--- |
| `xtwin init` | Scaffold a `solo`, `team`, or `rd-team` workspace (defaults to `~/.xtwin/<name>`) |
| `xtwin doctor` | Run health checks across config, SQLite, budget, outbox, deferred queue, KB, plugins, and MCP |
| `xtwin chat` | Send a message through the full microkernel pipeline (`Hooks -> Router -> Gate -> Executor -> Audit`) |
| `xtwin serve` | Run the unified daemon (interactive channels, 0-Token scheduler, and `--web` / `--open` console) |
| `xtwin approval` | Create, list, approve, defer, or reject human-in-the-loop approvals |
| `xtwin kb` | Synchronize, search, lint, and govern local/Obsidian or Git-backed Markdown knowledge vaults |
| `xtwin task` | Manage local SQLite source-of-truth tasks and concurrency resource slots |
| `xtwin workspace` / `hub` | Discover/switch host workspaces (`list`, `use`), verify/publish snapshots, or run `hub serve` |

See the [Full CLI Command Reference](docs/CLI_REFERENCE.md) for all **36** top-level commands (`onboard`, `enable`, `disable`, `upgrade`, `export`, `import`, `usage`, `security`, `why`, `effect`, `deferred`, `admission`, `route`, `service`, `skill`, `forge`, `mcp`, `node`, `store`, etc.).

## Non-Invasive Plugin Examples

- **L1 · Declarative Pack**: [`examples/plugins/daily-brief-pack/`](examples/plugins/daily-brief-pack/) — zero-code `/brief` route + `SOUL.md` + `SKILL.md` hot injection.
- **L2 · MCP Tool Server**: [`examples/plugins/mcp-notes-server/`](examples/plugins/mcp-notes-server/) — local MCP tool server wired directly into multi-turn `openai` Tool Calling.
- **L2 · HTTP Webhook Hook**: [`examples/plugins/webhook-guard/`](examples/plugins/webhook-guard/) — zero-dependency Python governance hook blocking unsafe prompts at `before_dispatch`.
- **L3 · Go SDK Custom Binary**: [`examples/plugins/sdk-custom-build/`](examples/plugins/sdk-custom-build/) — independently compilable Go module registering custom `pkg/sdk` plugins via `pkg/app.Run()`.

Read the complete extension tutorial in [docs/PLUGIN_GUIDE.md](docs/PLUGIN_GUIDE.md).

## Documentation

- [Technical Report (arXiv:2612.50241)](https://arxiv.org/abs/2612.50241) — *XTwin: A Zero-Middleware Governance and Reliability Microkernel for Always-On LLM Agents*
- [Quickstart Guide](docs/QUICKSTART.md)
- [CLI Command Reference (All 36 Commands)](docs/CLI_REFERENCE.md)
- [Non-Invasive Plugin Guide (L1 / L2 / L3)](docs/PLUGIN_GUIDE.md)
- Built-in Agent Skills: [`xtwin-setup`](.agents/skills/xtwin-setup/SKILL.md) · [`xtwin-ops`](.agents/skills/xtwin-ops/SKILL.md) · [`xtwin-workflow`](.agents/skills/xtwin-workflow/SKILL.md)
- [RFC-001: Microkernel & Non-Invasive Plugin Architecture](docs/architecture/RFC-001-microkernel-and-plugins.md)
- [RFC-002: Runtime Control Loop, Channel-Agnostic Approvals & OS Supervision](docs/architecture/RFC-002-runtime-control-loop.md)
- [RFC-003: Direct Pi & Oh-My-Pi (`omp`) Executor & Per-Agent Routing](docs/architecture/RFC-003-pi-executor.md)
- [RFC-004: Production Reliability Kernel & Universal Knowledge Flywheel](docs/architecture/RFC-004-reliability-and-knowledge-flywheel.md)
- [Contributing Guide](CONTRIBUTING.md)
- [AGENTS.md](AGENTS.md)

## Citation

If you find XTwin or its microkernel governance primitives useful in your research or engineering systems, please cite our [technical report](https://arxiv.org/abs/2612.50241):

```bibtex
@article{guan2026xtwin,
  title   = {{XTwin}: A Zero-Middleware Governance and Reliability Microkernel for Always-On {LLM} Agents},
  author  = {Guan, Zenghui},
  journal = {arXiv preprint arXiv:2612.50241},
  year    = {2026},
  url     = {https://arxiv.org/abs/2612.50241}
}
```

## License

Licensed under the [Apache License 2.0](LICENSE).
