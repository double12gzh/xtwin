# RFC-003: Direct Pi & Oh-My-Pi (`omp`) Executor & Per-Agent Routing

- **Status**: Implemented (Phase 1 `--mode json` Baseline)
- **Depends On**: [RFC-001: Microkernel & Non-Invasive Plugin Architecture](RFC-001-microkernel-and-plugins.md), [RFC-002: Runtime Control Loop](RFC-002-runtime-control-loop.md)
- **Scope**: Enable headless, direct integration with `pi` (`@earendil-works/pi-coding-agent`) and `oh-my-pi` (`omp`) without requiring Orca or Multica, while preserving XTwin's lightweight built-in `openai` / `cli` executors, budget guardrails, security fencing, and SQLite source-of-truth invariants.

---

## 1. Motivation

Previously, XTwin's execution backends fell into two extremes:
1. **Built-in lightweight (`openai`, `cli`)**: Zero heavy dependencies, but `openai` only supports bounded HTTP MCP tool calling and `cli` is a stateless `stdin -> stdout` pipe without `SOUL.md` injection, session continuity, working directory binding, or token accounting.
2. **External orchestrators (`orca`, `multica`)**: Feature-rich, but require external desktop/daemon/SaaS infrastructure and do not fit headless Linux servers, containers, or lightweight `solo` / `rd-team` workspaces.

Supporting `pi` and `omp` directly bridges this gap with a single dialect-aware adapter (`internal/adapters/pi`) while allowing per-agent hybrid routing (e.g. `triage` on `openai`, `backend-dev` on `pi`).

---

## 2. Architecture

```mermaid
flowchart TD
    IM["IM / CLI / Trigger Event"]
    K["Kernel: Router + Gate + Budget"]
    R["Per-Agent Executor Resolver"]

    subgraph PiAdapter["internal/adapters/pi"]
        S["SQLite agent_sessions + Key Lock"]
        D["Dialect Builder (pi vs omp)"]
        P["jsonRunner (--mode json)"]
        J["Strict LF JSONL Stream Parser"]
        S --> D --> P --> J
    end

    OUT["DispatchResult (Output + Usage)"]
    AUD["SQLite: usage_logs + audit_logs"]

    IM --> K --> R --> PiAdapter --> OUT --> AUD
```

### Key Design Decisions

1. **Executor Resolution Priority**: `agents.<name>.executor` overrides the workspace default (`gate_state.executor_type` / `executor.type`), allowing safe hybrid workspaces where read-only triage stays on `openai` while engineering specialists run on `pi`.
2. **Unified Adapter, Explicit Dialects (`auto` | `pi` | `omp`)**:
   - Both dialects share `--mode json`, `--append-system-prompt <tmpFile>`, `--session-dir`, `--tools`, and the JSONL event stream format.
   - `pi` resumes via `--session-id <id>` and supports `--exclude-tools`.
   - `omp` resumes via `--resume <id>`, passes `--cwd`, `--no-title`, `--approval-mode` (default `yolo` for headless operation guarded upstream by XTwin's approval gate), and optional `--max-cost`.
3. **Untrusted Input & `@file` Injection Defense**:
   - `pi` and `omp` interpret positional `@path` arguments as local file/image attachments.
   - XTwin **never** passes untrusted user text as CLI arguments; the fenced `RenderedPrompt` is strictly piped via `stdin`, paired with a fixed trusted instruction after `--`.
   - `SOUL.md` / `MEMORY.md` / L1 `SKILL.md` addenda are written to an ephemeral `0600` temp file passed via `--append-system-prompt` and deleted immediately after the run.
4. **Strict LF Framing & Cache-Aware Cost Accounting**:
   - The JSONL parser uses `bufio.Reader.ReadBytes('\n')` to handle >64KB tool payloads and ignore Unicode separators (`U+2028`/`U+2029`) inside JSON strings.
   - Assistant `message_end` events aggregate `input`, `output`, `cacheRead`, `cacheWrite`, `totalTokens`, and provider-reported `cost.total` (`UsageMetrics.CostUSD`), feeding directly into `usage_logs` and `BudgetConfig` hard-stop checks.
5. **SQLite Session Persistence & `/reset`**:
   - Additive table `agent_sessions(session_key, executor, agent_name, session_id, cwd, turn_count, updated_at)` maps `(channel, thread_id, agent_name)` to a Pi/OMP session ID with TTL expiry, CWD-change invalidation, per-session mutex serialization, and zero-token `/reset` (or `/new`) clearing.
6. **Long-Running Daemon Deadlines**:
   - `xtwin serve` derives per-event timeouts from `Config.EventTimeoutDuration()` (respecting `executors.pi.timeout`, default `10m`) instead of a hardcoded 90-second cap.

---

## 3. Configuration Example

```yaml
executor:
  type: openai
  model: gpt-4o-mini

executors:
  pi:
    enabled: true
    cli_bin: omp            # pi | omp (or override with PI_CLI_COMMAND)
    dialect: auto           # auto | pi | omp
    mode: json
    session_ttl: 24h
    timeout: 10m
    approval_mode: yolo

agents:
  triage:
    route_prefix: /triage
    # Inherits workspace default (openai)
  backend-dev:
    executor: pi
    cwd: ./repos/backend
    tools: [read, grep, edit, write, bash] # Note: pi also supports find/ls; omp uses glob
    route_prefix: /api
```

---

## 4. Phase 2 Roadmap (`--mode rpc`)

The adapter isolates subprocess execution behind an internal `Runner` interface. Phase 2 can add an `rpcRunner` managing a bounded, TTL-evicted pool of `--mode rpc` subprocesses to support mid-run `steer` follow-ups and `/abort` cancellation without changing `config.yaml` schemas or the JSONL event parser.
