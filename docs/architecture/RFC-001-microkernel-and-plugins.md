# RFC-001: XTwin Microkernel & Non-Invasive Plugin Architecture

- **Status**: Accepted (v0.1 Baseline)
- **License**: Apache-2.0
- **Language / Runtime**: Pure Go (`CGO_ENABLED=0`), embedded SQLite (`modernc.org/sqlite`)

## 1. Problem Statement

Existing open-source AI platforms split into two extremes:
1. **Gateway / Governance platforms** manage LLM credentials, budgets, and logs, but do not orchestrate digital twins or human-in-the-loop team workflows.
2. **Coding agents & workflow studios** execute prompts, but lack an IM-native collaboration hub, deterministic approval gates, persistent task/lock state, and lightweight plugin extensibility.

**XTwin** bridges this gap with a single pure-Go microkernel that serves both:
- **Casual / Individual Users (`solo` preset)**: 5-minute setup with a concise `config.yaml`, embedded SQLite, and zero mandatory heavy middleware.
- **Enterprise / Power Users (`team` preset + Plugins)**: Multi-agent routing, approval gates, concurrency slot locks, immutable write audit logs, sync freshness monitoring, and **non-invasive extensibility** without modifying XTwin source code.

## 2. Core Architectural Principles

1. **Zero Tenant Hardcoding**: The binary contains zero company, repo, personal identity, or SaaS-specific defaults. Every tenant/individual is a self-contained Workspace (`config.yaml` + `.env` + `agents/` + `plugins/`).
2. **Local Store as Source of Truth**: Tasks, gate modes, concurrency locks, audit entries, and composite sync cursors (`cursor_time`, `cursor_id`) are persisted locally first; external channels and trackers are downstream projections.
3. **Strict Untrusted Input Fencing**: Every external payload is wrapped in `PromptPayload.UntrustedContent` using dynamically calculated Markdown backtick fences (or sanitized compact markers) separated from trusted system instructions.
4. **Actionable Diagnostics & Secret Redaction**: Every operational check maps failures into structured `{category, title, action_hint, detail}` diagnostics with automatic secret scrubbing.

## 3. Microkernel Pipeline

```mermaid
flowchart TD
    E["Incoming Event (Channel / CLI / Trigger)"]
    D["Idempotency Dedup + X-Request-Id"]
    H1["Hook: before_route"]
    R["Dynamic Config Router + Owner Whitelist"]
    G["Approval Gate (AUTO / AUTO_LOW_RISK / ALL_MANUAL)"]
    H2["Hook: before_dispatch"]
    X["Executor (echo / openai / cli / plugin)"]
    H3["Hook: after_result"]
    A["SQLite Audit Log + Hook: on_audit"]
    E --> D --> H1 --> R --> G --> H2 --> X --> H3 --> A
```

## 4. Three-Tier Non-Invasive Plugin Model

Go's native `plugin` (`.so`) package is explicitly forbidden due to cross-OS breakage and tight Go version coupling. Instead, XTwin defines three progressive extension tiers:

| Tier | Mechanism | Target Audience | Key Properties |
|---|---|---|---|
| **L1 · Declarative** | `plugins/<name>/plugin.yaml` + `SOUL.md` / `SKILL.md` | Casual & mid-level users | Zero code, directory auto-discovery, persona/route/template packs |
| **L2 · Out-of-Process Protocol** | MCP (`stdio` / Streamable HTTP) for tools; **HTTP Webhook** & **`stdio` JSON-RPC 2.0** for Hooks/Executors/Channels/Trackers | Enterprise & polyglot teams (Python/Node/Go/Java/Rust) | Process isolation, language-agnostic, crash containment, `X-Request-Id` propagation, configurable `fail_open` |
| **L3 · Go SDK Composition** | `pkg/sdk` interfaces + compile-time registry (`RegisterExecutor`, `RegisterHook`, `RegisterChannel`, `RegisterTracker`) | Vendors & power builders | `xcaddy`-style single-binary composition with zero upstream fork |

## 5. Standard Extension Points (`pkg/sdk`)

1. `Channel` — Messaging & interactive card surfaces (CLI, Feishu, DingTalk, Slack, Telegram, Web)
2. `Executor` — AI execution backends (`echo`, OpenAI-compatible HTTP API, local CLI runners, Multica, Orca, custom runtimes)
3. `Tracker` — Task ledgers & knowledge bases (local SQLite, Feishu Base, Linear, Jira, Notion)
4. `Hook` — Lifecycle governance interceptors (`before_route`, `before_dispatch`, `after_result`, `on_audit`)
5. `MCP` — Native Model Context Protocol tool servers declared in workspace configuration
