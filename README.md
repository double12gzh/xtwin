# XTwin (`xtwin`)

> **A lightweight, pure-Go, pluggable AI Twin & Digital Workforce Hub.**
> 面向个人与企业的轻量级、可插拔 AI 数字分身与 AI 员工中枢。

[![License](https://img.shields.io/badge/License-Apache--2.0-blue.svg)](LICENSE)
[![Go](https://img.shields.io/badge/Go-1.26+-00ADD8.svg)](https://go.dev/)
[![Pure Go](https://img.shields.io/badge/CGO__ENABLED-0-brightgreen.svg)](Makefile)

---

## Why XTwin?

- **One Microkernel, Two Worlds**:
  - **For Individuals (`solo` preset)**: Configure one workspace file and start your 24/7 personal AI twin in minutes — single binary, embedded SQLite, zero heavy middleware.
  - **For Enterprises (`team` preset)**: Turn on multi-agent routing, human-in-the-loop approval gates (`ALL_MANUAL` / `AUTO_LOW_RISK` / `AUTO`), resource concurrency locks, immutable write audit logs, and sync freshness monitoring.
- **Built-in Security Guardrails**: Untrusted external inputs are strictly fenced (`PromptPayload`), owner whitelists and approval gates run deterministically at zero token cost, and secrets are automatically redacted from logs and diagnostics.
- **Non-Invasive Extensibility (3 Tiers)**:
  - **L1 · Declarative Packs**: Drop `plugin.yaml`, `SOUL.md`, or `SKILL.md` into `plugins/` — zero code.
  - **L2 · Out-of-Process Protocol Plugins**: Extend Hooks, Executors, Channels, or Trackers in **any language** (Python/Node/Go/Rust/Shell) via **HTTP Webhook** or **`stdio` JSON-RPC 2.0**, and attach community **MCP** servers natively.
  - **L3 · Go SDK Composition**: Build custom single-binary distributions via `pkg/sdk` registries (`xcaddy` style) without modifying a single line of XTwin upstream code.

## Architecture

```mermaid
flowchart TD
    subgraph Presets["Casual Users: Preset + Config (5-Min Setup)"]
        P1["solo: 1 Twin + Builtin Executor + SQLite"]
        P2["team: Multi-Role + Gate + Audit + Locks"]
        P1 ~~~ P2
    end

    subgraph Kernel["XTwin Microkernel (Pure Go, CGO_ENABLED=0)"]
        K1["Unified Event Envelope + Dedup + X-Request-Id"]
        K2["Dynamic Router + Whitelist + Approval Gate"]
        K3["SQLite Store: Tasks / Slots / Audit / Cursors"]
        K4["PromptPayload Fencing + Plugin Host + Doctor"]
        K1 --> K2 --> K3 --> K4
    end

    subgraph Plugins["Power Users: Non-Invasive Extension Points"]
        E1["Channel / Trigger (IM & Watchers)"]
        E2["Executor / Tracker (LLM, CLI, Multica, Orca)"]
        E3["MCP Tools & Skills / Governance Hooks"]
        E1 ~~~ E2 ~~~ E3
    end

    Presets --> Kernel --> Plugins
```

## Quickstart (5 Minutes)

### 1. Build

```bash
make build
```

### 2. Initialize a Workspace

Choose `solo` (personal AI twin) or `team` (multi-agent digital workforce):

```bash
./bin/xtwin init --preset solo --dir ./my-twin
```

### 3. Run Actionable Diagnostics

```bash
./bin/xtwin doctor --workspace ./my-twin
```

### 4. Talk to Your Twin (Full Pipeline Smoke Test)

```bash
# Runs Event -> Hooks -> Router -> Gate -> Executor -> Audit Log
./bin/xtwin chat --workspace ./my-twin "Summarize my priorities for today"

# Inspect discovered plugins & audit trail
./bin/xtwin plugin list --workspace ./my-twin
./bin/xtwin audit list --workspace ./my-twin
```

To connect a real LLM (OpenAI, DeepSeek, Ollama, vLLM, LiteLLM, or AIHelms), switch `executor.type: openai` in `my-twin/config.yaml` and export `OPENAI_API_KEY` in `my-twin/.env` — or set `executor.type: cli` to wrap local coding agents like `claude` or `codex`.

## Extending XTwin Without Touching Core Code

### L2 · HTTP Webhook Governance Hook (Python / Any Language)

See [`examples/plugins/webhook-guard/`](examples/plugins/webhook-guard/) for a complete zero-dependency Python plugin that inspects requests at `before_dispatch` and blocks unsafe prompts:

```yaml
# plugins/webhook-guard/plugin.yaml
api_version: xtwin.io/v1alpha1
name: webhook-guard
version: 0.1.0
kind: hook
transport: webhook
endpoint: http://127.0.0.1:8787/hook
hooks:
  - before_dispatch
timeout: 3s
fail_open: false
```

### L3 · Go SDK Custom Distribution

See [`examples/plugins/sdk-custom-build/`](examples/plugins/sdk-custom-build/) to register custom Go `Executor` / `Hook` / `Channel` plugins via `pkg/sdk` and compile your own single binary without forking XTwin.

## Roadmap

- **v0.1**: Pure-Go microkernel, `pkg/sdk`, dynamic config-driven router, `PromptPayload` security fencing, SQLite store (`tasks`, `slots`, `gate`, `audit_logs`, `sync_cursors`), L1/L2/L3 plugin host, built-in `echo`/`openai`/`cli` executors, `init` / `doctor` / `chat` / `plugin` / `gate` / `audit` CLI.
- **v0.2 (Current)**: Built-in zero-hardcoding `pkg/sdk` adapters for **Feishu** (`lark-cli` native Go Sidecar + Card 2.0 + Base Tracker), **Multica**, **Orca**, and **Forge** (**GitHub** + **GitCode** PR & branch convention checks), plus `xtwin serve` daemon, `xtwin forge`, `xtwin task`, and generic `presets/rd-team`.
- **v0.3**: Telegram / Slack / DingTalk Channels, Linear / Notion Trackers, MCP client runtime bridge, Homebrew & Docker official releases.

## Documentation

- [RFC-001: Microkernel & Non-Invasive Plugin Architecture](docs/architecture/RFC-001-microkernel-and-plugins.md)
- [AGENTS.md](AGENTS.md)

## License

Licensed under the [Apache License 2.0](LICENSE).
