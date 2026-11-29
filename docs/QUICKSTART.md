# XTwin Quickstart Guide

This guide walks you from a fresh binary to a working **personal AI twin (`solo`)**, an **enterprise AI workforce (`team` / `rd-team`)**, budget guardrails, security scanning, and OS daemon supervision.

---

## 1. Install or Build `xtwin`

### Option A: Build from Source (Go 1.26+)

```bash
git clone https://github.com/double12gzh/xtwin.git
cd xtwin
make build
./bin/xtwin version
```

### Option B: Docker Container

```bash
docker build -t xtwin:local .
docker run --rm -v "$(pwd)/my-twin:/workspace" xtwin:local init --preset solo --dir /workspace
docker run --rm -v "$(pwd)/my-twin:/workspace" xtwin:local doctor
```

---

## 2. Personal AI Twin (`solo` Preset)

Initialize a personal workspace outside the repository:

```bash
./bin/xtwin init --preset solo --dir ~/my-twin
./bin/xtwin doctor --workspace ~/my-twin
./bin/xtwin chat --workspace ~/my-twin "Draft a focused agenda for my afternoon"
```

### Connect Your LLM Provider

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
```

---

## 3. Enable Token Cost Ledger & Budget Hard-Stop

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

Inspect spend and linear month-end projections at any time:

```bash
./bin/xtwin usage summary --workspace ~/my-twin
./bin/xtwin usage summary --workspace ~/my-twin --month 2026-11
```

---

## 4. Enterprise AI Workforce (`team` / `rd-team` Preset)

```bash
./bin/xtwin init --preset rd-team --dir ~/team-workspace
```

An `rd-team` workspace ships with:

- Multi-role agents (`pm`, `coder`, `reviewer`) and slash route prefixes (`/pm`, `/code`, `/review`).
- Deterministic human-in-the-loop gate (`ALL_MANUAL` default) + atomic `xtwin approval` CLI & interactive Feishu cards.
- GitHub & GitCode Forge integration (`xtwin forge pr list|get|create|comment`).
- 0-Token background jobs (`forge_pr_reconciler`, `tracker_watcher`, `health_watchdog`) testable with `--dry-run`:

```bash
./bin/xtwin job list --workspace ~/team-workspace
./bin/xtwin job run health_watchdog --dry-run --workspace ~/team-workspace
```

---

## 5. Connect an IM Channel (Telegram, DingTalk via `dws`, or Feishu)

XTwin ships with three zero-hardcoding `ServeableChannel` adapters you can enable directly in `config.yaml`:

### Telegram Bot (Pure Go, Zero External Dependencies)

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

### DingTalk (Strictly via `dws` CLI)

1. Install and sign in with the official DingTalk CLI: `dws auth login`.
2. Enable `channels.dingtalk` in `config.yaml`:

```yaml
channels:
  dingtalk:
    enabled: true
    listen_kind: at-me # at-me | sender | group | all-direct | all-group
    send_as: user      # user | bot (bot requires robot_code)
    reply_mode: quote  # quote (+messages-reply) | send (+messages-send)
    # profile: "corpId:userId" # optional multi-org dws profile
```

`xtwin doctor` runs read-only `dws auth status --readonly --format json`, and `xtwin serve` streams flattened NDJSON events from `dws event +listen-im` (or explicit `dws event consume` keys) with graceful `SIGTERM` cleanup.

---

## 6. Audit Third-Party Plugins & Skills Before Installing

Before copying any third-party skill pack or plugin into `<workspace>/plugins/`, run XTwin's 3-stage security audit:

```bash
# Stage 1 (confined static scan) + Stage 2 (file-role denoiser)
./bin/xtwin security scan /path/to/plugin-or-skill

# Optional Stage 3: budget-capped LLM intent-consistency review (max 6 files / 10,000 chars)
./bin/xtwin security scan /path/to/plugin-or-skill --with-llm --workspace ~/my-twin
```

`high_risk` findings exit with status code `2` (`ErrSecurityHighRisk`) so you can wire `xtwin security scan` directly into CI/CD pipelines.

---

## 7. Run as a Supervised Background Daemon

Generate and inspect the OS service manifest (`launchd` on macOS, `systemd --user` on Linux) before installing:

```bash
./bin/xtwin service install --dry-run --workspace ~/team-workspace
./bin/xtwin service install --workspace ~/team-workspace
./bin/xtwin service status --workspace ~/team-workspace
```

Each workspace gets its own isolated label (`io.xtwin.<workspace>`) so multiple workspaces can run side-by-side cleanly.
