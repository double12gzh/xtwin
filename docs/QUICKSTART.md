# XTwin Quickstart Guide

This guide walks you from a fresh binary to a working **personal AI twin (`solo`)**, an **enterprise AI workforce (`team` / `rd-team`)**, budget guardrails, security scanning, and OS daemon supervision. See [CLI Command Reference](CLI_REFERENCE.md) for all 29 commands and flags.

---

## Option A: Automated Setup via Your AI Coding Agent (Recommended)

Prefer guided end-to-end setup? Clone the repo and paste this prompt into your AI coding agent (Antigravity, Claude Code, Codex, Cursor, etc.). It probes installed CLIs (`ollama`, `claude`, `codex`, `gemini`, `omp`, `dws`, `lark-cli`, etc.), avoids multi-workspace port/label conflicts, configures `.env` + `config.yaml`, and verifies `xtwin doctor` + `xtwin chat` — skip Option B if you use this path:

```text
Read .agents/skills/xtwin-setup/SKILL.md in this repository.
1. Probe my local environment and existing XTwin workspaces first.
2. Guide me through choosing solo vs team/rd-team, executor, and channels
   (keeping missing optional CLIs like multica/dws/lark-cli disabled unless
   I ask to configure them).
3. Build xtwin, initialize or incrementally update my workspace, and verify
   readiness with xtwin doctor and a live chat smoke test.
```

---

## Option B: Manual Setup (CLI / Docker)

### 1. Install or Build `xtwin`

#### Build from Source (Go 1.26+)

```bash
git clone https://github.com/double12gzh/xtwin.git
cd xtwin
make build
./bin/xtwin version
```

#### Or Run via Docker / Compose

The official multi-arch image (`ghcr.io/double12gzh/xtwin:latest`, supporting `linux/amd64` and `linux/arm64`) runs as fixed non-root UID/GID `1000:1000` with `tini`, `git`, `openssh-client`, `XTWIN_WORKSPACE=/workspace`, and `EXPOSE 8080`:

```bash
# Quick test with a named volume using the prebuilt GHCR image (recommended on Linux to avoid
# bind-mount UID mismatches; if using a host bind mount, ensure it is writable by UID/GID 1000:1000).
# Optional: to build locally from source instead, run: docker build -t xtwin:local .
docker run --rm -v xtwin-ws:/workspace ghcr.io/double12gzh/xtwin:latest init --preset solo
docker run --rm -v xtwin-ws:/workspace ghcr.io/double12gzh/xtwin:latest doctor

# Start daemon + embedded Web Console (non-loopback binding requires XTWIN_WEB_TOKEN)
docker run -d --name xtwin \
  -p 127.0.0.1:8080:8080 \
  -v xtwin-ws:/workspace \
  -e XTWIN_EXECUTOR_TYPE=openai \
  -e OPENAI_API_KEY="sk-..." \
  -e XTWIN_WEB_TOKEN="$(openssl rand -hex 32)" \
  ghcr.io/double12gzh/xtwin:latest serve --web-addr 0.0.0.0:8080

docker exec xtwin xtwin web login-url --base-url http://127.0.0.1:8080
```

Or use the bundled [`docker-compose.yml`](../docker-compose.yml):

```bash
# Solo SQLite mode (default)
docker compose run --rm xtwin init --preset solo
XTWIN_WEB_TOKEN="$(openssl rand -hex 32)" XTWIN_EXECUTOR_TYPE=openai OPENAI_API_KEY="sk-..." docker compose up -d
docker compose exec xtwin xtwin web login-url --base-url http://127.0.0.1:8080

# Team / Multi-Replica PostgreSQL HA mode (shared session/action-confirm key across pods)
docker compose --profile postgres run --rm xtwin init --preset team
XTWIN_STORE_DRIVER=postgres \
XTWIN_POSTGRES_DSN="postgres://xtwin:xtwin@postgres:5432/xtwin?sslmode=disable" \
XTWIN_WEB_TOKEN="$(openssl rand -hex 32)" \
XTWIN_WEB_SESSION_KEY="$(openssl rand -hex 32)" \
  docker compose --profile postgres up -d
```

> **Container & Kubernetes Notes:**
> - **Reverse Proxy & Probes**: Set `XTWIN_WEB_PUBLIC_URL` (e.g. `https://xtwin.example.com`) and optional `XTWIN_WEB_EXPECTED_HOSTS` (CSV). On non-loopback listeners (`0.0.0.0:8080`), `GET`/`HEAD /healthz` automatically permits loopback, RFC1918 private, RFC 6598 CGNAT (`100.64.0.0/10`), and link-local IP `Host` headers so Kubernetes kubelet probes succeed while rejecting unconfigured public hostnames.
> - **Multi-Replica Sessions**: Set `XTWIN_WEB_SESSION_KEY` (at least 16 chars, or 64-char hex from `openssl rand -hex 32`) so Web Console cookies and `/act/{token}` links validate across replicas without a shared RWX volume.
> - **Capability Boundary**: Pure-Go executors (`echo`, `openai`), `Telegram` bot polling, HTTP webhooks, HTTP/SSE MCP, SQLite/PostgreSQL stores, local/Git knowledge vaults, and `git`/`ssh` work out of the box. External CLI adapters (`lark-cli` for Feishu, `dws` for DingTalk, `omp`/`pi`, `multica`, `orca`) are not bundled and require a derived image (`FROM ghcr.io/double12gzh/xtwin:latest`).

---

### 2. Personal AI Twin (`solo` Preset)

Initialize a personal workspace outside the repository:

```bash
./bin/xtwin init --preset solo --dir ~/my-twin
./bin/xtwin doctor --workspace ~/my-twin
./bin/xtwin chat --workspace ~/my-twin "Draft a focused agenda for my afternoon"
```

#### Connect Your LLM Provider

Edit `~/my-twin/config.yaml`:

```yaml
executor:
  type: openai
  model: gpt-4o-mini
  base_url: https://api.openai.com/v1 # Works with DeepSeek, Ollama, vLLM, LiteLLM, etc.
  api_key_env: OPENAI_API_KEY
  timeout: 60s
```

Add your API key to `~/my-twin/.env` (never commit `.env`):

```dotenv
OPENAI_API_KEY=sk-...
```

Re-run diagnostics and chat:

```bash
./bin/xtwin doctor --workspace ~/my-twin
./bin/xtwin chat --workspace ~/my-twin "Summarize what tools you have available"
# Launch the embedded single-binary Web Console (chat, approvals, budget, security scan, doctor)
./bin/xtwin serve --workspace ~/my-twin --web
# Open http://127.0.0.1:8080 in your browser (use --web-addr 0.0.0.0:8080 + XTWIN_WEB_TOKEN for remote access)
# Mint a 30s single-use Web Console login URL (/console/login?ticket=..., never puts XTWIN_WEB_TOKEN in the URL)
./bin/xtwin web login-url --workspace ~/my-twin
```

`GET /metrics` exposes authenticated zero-PII Prometheus metrics alongside the Web Console API.

---

### 3. Enable Token Cost Ledger & Budget Hard-Stop

Add a `budget:` section to `config.yaml` to track cache-aware USD spend, show a budget health card in `xtwin doctor`, and optionally circuit-break requests when the monthly cap is reached:

```yaml
budget:
  monthly_limit_usd: 20.0
  warn_percent: 80
  hard_stop: true
  pricing:
    gpt-4o-mini:
      input_per_1m: 0.15
      output_per_1m: 0.60
      cache_read_per_1m: 0.075
      cache_write_per_1m: 0.15
    default:
      input_per_1m: 1.00
      output_per_1m: 3.00
      cache_read_per_1m: 0.25
```

Inspect spend, linear month-end projections, and per-agent cheaper-model cost recommendations at any time:

```bash
./bin/xtwin usage summary --workspace ~/my-twin
./bin/xtwin usage summary --workspace ~/my-twin --month 2026-11
./bin/xtwin usage recommend --workspace ~/my-twin
```

---

### 4. Enterprise AI Workforce (`team` / `rd-team` Preset)

```bash
./bin/xtwin init --preset rd-team --dir ~/team-workspace
```

An `rd-team` workspace ships with:

- Multi-role agents (`triage`, `pm`, `backend-dev`, `qa`) and slash route prefixes (`/triage`, `/pm`, `/api`, `/qa`).
- Deterministic human-in-the-loop gate (`ALL_MANUAL` default) + atomic `xtwin approval` CLI & interactive Feishu cards.
- GitHub, GitCode & GitLab Forge integration (`xtwin forge pr list|create` and `xtwin forge check-branch`; set `repos.<name>.forge: gitlab` with optional `api_base`, and `block_quick_actions: true` defaults to sanitizing dangerous leading `/merge`, `/approve`, etc.).
- 0-Token background jobs (`forge_pr_reconciler`, `tracker_watcher`, `health_watchdog`, `deferred_replayer`, `data_retention_pruner`, `kb_vault_sync`) testable with `--dry-run`:

```bash
./bin/xtwin job list --workspace ~/team-workspace
./bin/xtwin job run health_watchdog --dry-run --workspace ~/team-workspace
```

---

### 5. Connect an IM Channel (Telegram, DingTalk via `dws`, or Feishu)

XTwin ships with three zero-hardcoding `ServeableChannel` adapters you can enable directly in `config.yaml`:

#### Telegram Bot (Pure Go, Zero External Dependencies)

1. Obtain a token from `@BotFather` and put `TELEGRAM_BOT_TOKEN=...` in `<workspace>/.env`.
2. Enable `channels.telegram` in `config.yaml`:

```yaml
channels:
  telegram:
    enabled: true
    token_env: TELEGRAM_BOT_TOKEN
    default_chat_id: "123456789" # optional proactive alert / approval chat
```

Supports long polling, group `@bot` mention filtering, `/cmd@BotName` normalization, and native Inline Keyboard approval buttons (`Approve` / `Defer` / `Reject`).

#### DingTalk (Strictly via `dws` CLI)

1. Install and sign in with the official DingTalk CLI: `dws auth login`.
2. Enable `channels.dingtalk` in `config.yaml`:

```yaml
channels:
  dingtalk:
    enabled: true
    listen_kind: at-me # at-me | sender | group | all-direct | all-group
    send_as: user      # user | bot (bot requires robot_code)
    reply_mode: quote  # quote (+messages-reply) | send (+messages-send)
    max_command_age: 90s # default 90s; drops stale replayed control commands
    # profile: "corpId:userId" # optional multi-org dws profile
```

`xtwin doctor` runs read-only `dws auth status --readonly --format json`, and `xtwin serve` streams flattened NDJSON events (2 MiB frame buffer, `DWS_DISABLE_KEYCHAIN=1`, `Stdin=nil`) from `dws event +listen-im` (or explicit `dws event consume` keys) with graceful `SIGTERM` cleanup.

---

### 6. Audit Third-Party Plugins & Skills Before Installing

Before copying any third-party skill pack or plugin into `<workspace>/plugins/`, run XTwin's 3-stage security audit:

```bash
# Stage 1 (confined static scan) + Stage 2 (file-role denoiser)
./bin/xtwin security scan /path/to/plugin-or-skill

# Optional Stage 3: budget-capped LLM intent-consistency review (max 6 files / 10,000 chars)
./bin/xtwin security scan /path/to/plugin-or-skill --with-llm --workspace ~/my-twin
```

`high_risk` findings exit with status code `2` (`ErrSecurityHighRisk`) so you can wire `xtwin security scan` directly into CI/CD pipelines.

---

### 7. Run as a Supervised Background Daemon

Generate and inspect the OS service manifest (`launchd` on macOS, `systemd --user` on Linux) before installing:

```bash
./bin/xtwin service install --dry-run --workspace ~/team-workspace
./bin/xtwin service install --load --workspace ~/team-workspace
./bin/xtwin service status --workspace ~/team-workspace
```

Each workspace gets its own isolated label (`io.xtwin.<workspace>`) so multiple workspaces can run side-by-side cleanly.

> **Linux `systemd --user` Notes:**
> - On headless Linux servers, enable user lingering so the daemon survives SSH logout and auto-starts on boot: `sudo loginctl enable-linger "$USER"`.
> - The generated unit uses `StandardOutput=append:` (`systemd >= 240`, e.g., Ubuntu 20.04+, Debian 10+, RHEL 8+); older distros such as CentOS 7 should adjust log directives or run via Docker.

---

### 8. Production Reliability: Outbox, Deferred Queue, `target_fingerprint` & `observe` Mode

XTwin persists inbound deduplication (`inbound_dedup`), external write side-effects (`effects` Outbox ledger), and deferred inbound events (`deferred_events`) in embedded SQLite.

#### Outbox Side-Effects (`xtwin effect list|reconcile`)

External writes (IM replies, Forge PR/MR creation, Git KB writeback) run through XTwin's 3-phase `EffectRunner` (`Reserve` TX → external I/O outside TX → `Finalize` TX). If an external call times out or crashes mid-flight, the effect transitions to `unknown` and blocks blind auto-retries (`ErrEffectUncertain` / doctor card `outbox_uncertain`). Verify the external system first, then reconcile manually with non-empty evidence:

```bash
./bin/xtwin effect list --status uncertain --workspace ~/team-workspace
./bin/xtwin effect reconcile EFF-... --to succeeded --evidence "MR #42 confirmed on GitLab" --workspace ~/team-workspace
```

`data_retention_pruner` only prunes terminal effects (`succeeded`/`dropped`) after `outbox.retention_days` (default `30`) and never deletes `running` or `unknown` entries.

#### Deferred Event Queue (`xtwin deferred list|replay`)

When a remote read dependency is temporarily unreachable, XTwin queues inbound events in `deferred_events` (`outbox.deferred_ttl: 24h`, `outbox.deferred_max_items: 200`) instead of creating duplicate tasks (monitored by doctor card `deferred_queue`):

```bash
./bin/xtwin deferred list --workspace ~/team-workspace
./bin/xtwin deferred replay --dry-run --workspace ~/team-workspace
./bin/xtwin deferred replay --workspace ~/team-workspace
```

#### Stage-1 Noise Filter & Per-Agent `observe` Shadow Mode

Enable zero-token deterministic noise filtering (`filter_pure_ack`, `min_length`, `ignore_patterns`, `max_inline_chars`) and dry-run an agent route safely with `admission_mode: observe` (logs `event.observe_shadow` in `audit_logs` with zero LLM tokens and zero outbound replies):

```yaml
admission:
  enabled: true
  filter_pure_ack: true
  min_length: 2
  max_inline_chars: 16384
  ignore_patterns:
    - "(?i)^FYI:"

agents:
  triage:
    admission_mode: observe # auto | observe
```

Preview filter verdicts and routing offline with zero tokens and zero DB writes:

```bash
./bin/xtwin admission test "/triage check build status" --channel dingtalk --actor user-123 --workspace ~/team-workspace
```

#### Approval `target_fingerprint` Guard

Approvals compute a deterministic SHA-256 `target_fingerprint` over the approved action target (`ActorID`-only authorization) and bind execution to the Outbox idempotency key `approval:<approval_id>:<target_fingerprint>`, rejecting target drift (`ErrFingerprintMismatch`).

---

### 9. Knowledge & Memory Flywheel (Local / Obsidian & Mode B Git)

Markdown files on disk or Git remain the single authoritative source of truth; SQLite FTS5 (`kb_notes`, `kb_notes_fts`) acts as a rebuildable zero-middleware search index using pure-Go CJK 2/3-gram + ASCII identifier tokenization, 3-way RRF (`k=60`) ranking, and optional Fail-Open embeddings.

#### Mode A: Local Directory or Obsidian Vault

> **Note:** `root_path` must be an absolute path (e.g. `/Users/you/Documents/MyObsidianVault`) or a workspace-relative path (e.g. `./vault`); leading `~` is not shell-expanded in `config.yaml`.

```yaml
knowledge:
  enabled: true
  vaults:
    - id: default
      mode: local
      root_path: /path/to/MyObsidianVault # absolute path or workspace-relative (e.g. ./vault); ~ is not shell-expanded
      obsidian_vault_name: "MyObsidianVault" # emits obsidian://open?vault=...&file=... links
      drafts_dir: "00-Drafts"
      published_dir: "01-Notes"
  inject:
    enabled: true
    top_k: 3
    max_chars: 2400
    include_curated_drafts: false
```

#### Mode B: Team Git Knowledge Base

Switch `mode: git` to sync via `git fetch` / `git diff` (`sync_cursors`) and write back inside an isolated `git worktree` via Outbox `kb.git_publish` (`pr_branch`, `direct_push` with 3-retry PR fallback, or `readonly`; never uses `git push --force`):

```yaml
knowledge:
  enabled: true
  vaults:
    - id: team-kb
      mode: git
      git_remote_url: "https://gitlab.example.com/org/team-kb.git"
      git_default_branch: "main"
      git_write_strategy: "pr_branch" # pr_branch | direct_push | readonly
      drafts_dir: "00-Drafts"
      published_dir: "01-Notes"
```

#### Pre-Dispatch Injection, `kb__*` Tools, CLI & Doctor Cards

When enabled, XTwin injects fenced knowledge hits before dispatch, exposes `kb__search`, `kb__read`, and `kb__propose_draft` via `sdk.ToolProvider` alongside MCP tools, runs `kb_vault_sync` in the background, and enables `kb_index_freshness` and `kb_health` in `xtwin doctor`:

```bash
./bin/xtwin kb sync --workspace ~/my-twin                 # incremental sync (--rebuild for full re-index)
./bin/xtwin kb search "SQLite WAL" --top-k 5 --workspace ~/my-twin
./bin/xtwin kb lint --stale-days 90 --workspace ~/my-twin # broken [[wikilink]], invalid frontmatter, expired/zombie notes
./bin/xtwin kb drafts --status pending_review --workspace ~/my-twin
./bin/xtwin kb promote KBD-... --workspace ~/my-twin      # approval-gated move + global [[wikilink]] rewrite
./bin/xtwin kb archive 01-Notes/old.md --workspace ~/my-twin
```

---

### 10. Control-Plane API & Runtime Hardening Summary

- **Web Console Security & Tickets**: Enforces CSP (`frame-ancestors 'none'`), `X-Frame-Options: DENY`, `X-Content-Type-Options: nosniff`, `Cache-Control: no-store`, `web.expected_hosts` Host validation (loopback-only default), `HttpOnly; SameSite=Strict` session cookies + `X-XTwin-CSRF` double-submit (`GET /console/login?ticket=...`), and Bearer compatibility.
- **Observability & Operations APIs**:
  - `GET /metrics` — Authenticated zero-PII Prometheus metrics.
  - `GET /api/v1/effects` & `POST /api/v1/effects/{id}/reconcile` — Inspect and reconcile Outbox effects.
  - `GET /api/v1/deferred` & `POST /api/v1/deferred/replay` — Inspect and replay deferred inbound events.
  - `POST /api/v1/kb/search`, `POST /api/v1/kb/sync`, `GET /api/v1/kb/lint`, `GET /api/v1/kb/drafts` — Query and govern knowledge vaults.
- **Reasoning Output Hygiene**: `executor.strip_think_tags` defaults to `true` to strip `<think>...</think>` reasoning blocks in `OpenAIExecutor`.
