---
name: xtwin-setup
description: Use when setting up XTwin (`xtwin`) from scratch, configuring a `solo`, `team`, or `rd-team` workspace, resolving optional CLI adapters (`multica`, `orca`, `omp`, `pi`, `dws`, `lark-cli`), isolating multi-workspace hosts, or running `xtwin doctor` readiness checks.
---

# XTwin Interactive Setup Guide

Follow this 5-step sequence in order. Keep configuration grounded in what actually exists on the user's machine—never enable an optional adapter whose CLI or credentials are missing unless the user explicitly chooses to install and authenticate it first.

## Hard Guardrails

1. **Secrets belong only in `<workspace>/.env`**: Write API keys, bot tokens, and webhook secrets to `<workspace>/.env` (`chmod 600`), keeping `config.yaml` limited to env var *names* (such as `api_key_env: OPENAI_API_KEY`). If the user prefers not to paste a secret in chat, write a placeholder into `.env` and pause for them to fill it locally.
2. **Preserve existing workspaces**: When a target workspace already has `config.yaml`, inspect it first and edit only the requested sections—preserve existing `SOUL.md`, `MEMORY.md`, `.env`, and `data/` without running `xtwin init --force`.
3. **Treat `multica`, `orca`, `omp`, `pi`, `dws`, and `lark-cli` as strictly optional**: Keep unconfigured or absent adapters set to `enabled: false`.
4. **Never claim success without live verification**: Every completed setup must pass Step 4 commands directly.

---

## Step 1: Preflight Host & Conflict Probe (Read-Only)

Before asking any configuration questions, run a single read-only probe in the repository root to inspect the host environment:

```bash
OS="$(uname -s)"
which go make xtwin ollama claude codex gemini omp pi multica orca dws lark-cli docker 2>/dev/null || true
ls -1 ~/Library/LaunchAgents/io.xtwin.*.plist ~/.config/systemd/user/io.xtwin.*.service 2>/dev/null || true
lsof -iTCP:8080 -sTCP:LISTEN 2>/dev/null || ss -tlnp 2>/dev/null | grep ':8080 ' || true
env | awk -F= '/^(OPENAI|DEEPSEEK|ANTHROPIC|GEMINI|TELEGRAM|FEISHU|DINGTALK|GITHUB|GITLAB|XTWIN).*=/ {print $1}'
```

If the user named a target workspace directory in their prompt, also check whether `<target>/config.yaml` already exists and read it.

- **Completion criterion**: Present a concise host-capability summary table to the user (detected binary/repo capabilities, available LLM/coding CLIs, available IM CLIs, existing XTwin services/ports, and present env key *names* only) before moving to Step 2.

---

## Step 2: Scoped Decision Interview

Ask one compact round of questions tailored to the user's goal and Step 1 findings. Do not ask about capabilities the user already specified.

| Decision | `solo` Mode (Personal AI Twin) | `team` / `rd-team` Mode (Team Workforce) |
| :--- | :--- | :--- |
| **Workspace path** | Default outside repo (e.g. `~/my-twin`); confirm whether creating new or updating existing | Default outside repo (e.g. `~/xtwin-team`); confirm new vs incremental update |
| **Preset** | `solo` (`AUTO` gate, direct chat, lightweight) | `team` (general agents) or `rd-team` (with Forge/tracker/scheduler layout; default `ALL_MANUAL`) |
| **Executor** | Recommend built-in zero-CLI `openai` (OpenAI / DeepSeek / Ollama / vLLM / LiteLLM) or detected local `acp`/`cli`; offer `echo` only for dry smoke tests | Recommend detected local backend first (`acp` if `claude`/`codex`/`gemini` is installed, `pi` if `omp`/`pi` is installed, or `openai` / `cli`); keep `multica`/`orca` disabled unless installed or requested |
| **Channel** | Recommend zero-dependency **CLI + embedded Web Console**, or zero-CLI **Telegram Bot** (`TELEGRAM_BOT_TOKEN`); enable Feishu/DingTalk only if requested | Recommend starting with **embedded Web Console** (Phase 1 loop) first, then adding **one** target IM channel (Telegram, Feishu via `lark-cli`, or DingTalk via `dws`) |
| **Deployment** | Prebuilt release binary (Homebrew / `install.sh`), OS daemon (`service install`), or `docker compose` (SQLite) | Local SSOT + non-TCC snapshot (`workspace publish`), OS daemon, or `docker compose --profile postgres` (HA) |
| **Governance** | Optional monthly `budget.monthly_limit_usd` | Confirm `gate.owner_ids` (required for channel approvals under `ALL_MANUAL`) and whether to split config via YAML `includes:` / enable repos or knowledge now or later |

When selecting or troubleshooting specific subsystems, load only the relevant reference file:
- Executor selection, YAML schemas, or missing `multica`/`orca`/`omp`/`pi` -> read [`references/executors.md`](references/executors.md)
- Channel selection (`web`, `telegram`, `feishu`, `dingtalk`) or missing `lark-cli`/`dws` -> read [`references/channels.md`](references/channels.md)
- Existing XTwin services/ports detected, updating an existing workspace, or running multiple workspaces on one machine -> read [`references/multi-workspace.md`](references/multi-workspace.md)

If the user asks for an adapter whose external CLI is missing (`multica`, `orca`, `omp`, `pi`, `lark-cli`, or `dws`), offer three clear options:
1. Install the CLI now and pause for the user to complete interactive authentication/login.
2. Skip that adapter for now and start with a zero-dependency alternative (`openai` + embedded Web Console or pure-Go Telegram), adding it later.
3. Switch to another already-installed tool reported in Step 1.

- **Completion criterion**: Workspace path, preset, active executor, active channel(s), and any missing-CLI resolution are confirmed by the user.

---

## Step 3: Install or Locate `xtwin` & Configure Workspace

1. **Locate or install binary (release-first)**:
   - First check whether an up-to-date `xtwin` binary is already available on `PATH` (`command -v xtwin && xtwin version`), and on macOS (`OS == Darwin`) check whether `/Applications/XTwinMenuBar.app` or `~/Applications/XTwinMenuBar.app` is installed.
   - Otherwise, install a prebuilt release binary using one of:
     - **One-line installer (macOS — installs `xtwin` CLI + Universal `XTwinMenuBar.app`, SHA256-verified)**: `curl -fsSL https://raw.githubusercontent.com/double12gzh/xtwin/main/scripts/install.sh | sh -s -- --with-macos-app`
     - **One-line installer (Linux / CLI-only, SHA256-verified)**: `curl -fsSL https://raw.githubusercontent.com/double12gzh/xtwin/main/scripts/install.sh | sh` (passing `--with-macos-app` on non-macOS skips the desktop app automatically)
     - **Homebrew** (macOS / Linux): `brew install double12gzh/tap/xtwin` (plus `install.sh --with-macos-app` or the Universal `.dmg` from GitHub Releases for `XTwinMenuBar.app` on macOS)
     - **GitHub Releases**: download the matching `xtwin_<ver>_<os>_<arch>.tar.gz` archive (and `XTwinMenuBar_<ver>_darwin_universal.dmg` / `.zip` on macOS) and verify against checksums.
   - Only fall back to building from source (`make build` -> `./bin/xtwin`, and `make package-macos-app` on macOS) when developing inside the source repository or when the user explicitly requests a source build. Verify the selected binary with `"$BIN" version`.
2. **Initialize or incrementally update workspace**:
   - **Interactive wizard (recommended on TTY)**: Run `xtwin onboard` (or `xtwin init -i`) to pick a scenario, inspect the 4-state capability readiness matrix, configure executor/channels into `config.local.yaml` (`0600`) and `.env` (`0600`), and verify via `xtwin doctor`.
   - **New workspace (non-interactive)**: Run `xtwin init --preset <solo|team|rd-team> --dir <target>` (or `"$BIN" init ...` if using a local build).
   - **Existing workspace**: Read existing `<target>/config.yaml` and `<target>/.env` first; apply minimal targeted edits only.
3. **Apply multi-workspace collision guards** (if other XTwin workspaces/services exist on this host, following [`references/multi-workspace.md`](references/multi-workspace.md)):
   - Ensure `workspace.name` and `workspace.service_label` (`io.xtwin.<name>`) are unique.
   - Ensure `web.addr` uses a free loopback port (e.g. `127.0.0.1:8081` if `8080` is taken).
   - Keep IM bot tokens/apps separate per independent SQLite workspace.
4. **Configure executor, channels, and `.env`**:
   - Use `xtwin enable --list` to inspect all capability states, `xtwin enable <capability-id> --env KEY=VAL` to turn capabilities on in `config.local.yaml` (`0600`) + `.env` (`0600`) without touching `config.yaml` comments, `xtwin disable <capability-id>` to dismiss unwanted capabilities, or `xtwin doctor --fix` on a TTY to walk through missing prerequisites interactively.
   - Or patch `<target>/config.yaml` directly using exact field schemas from `references/executors.md` and `references/channels.md`.
   - For `team` / `rd-team`, confirm `gate.mode` and populate `gate.owner_ids` (or clearly inform the user that Web Console / CLI approvals remain active when `owner_ids` is empty).
   - Write secrets to `<target>/.env` and set permissions `chmod 600 <target>/.env`. If external CLI login is required (`lark-cli` or `dws`), pause and ask the user to authenticate, then verify login status before proceeding.

- **Completion criterion**: `<target>/config.yaml` and `<target>/.env` (`0600`) are saved with zero inline secrets and zero port/service-label collisions.

---

## Step 4: End-to-End Verification Gate

Run live checks against the configured workspace (never rely on config inspection alone):

```bash
BIN="$(command -v xtwin || echo ./bin/xtwin)"
WS=<target>

# 1. Config, SQLite, plugins, budget, and channel/MCP probes
"$BIN" doctor --workspace "$WS"

# 2. Full microkernel pipeline smoke test
"$BIN" chat --workspace "$WS" "Reply with a short confirmation that you are ready and list any configured tools."
```

Additional checks by mode:
- **CLI Output Format**: Human terminals default to compact Pretty tables/summaries (`--detail` expands full diagnostic payloads; `--no-color` / `NO_COLOR` disables ANSI color), while non-TTY pipes and scripts automatically receive JSON. Pass `-o json` when parsing output strictly from a PTY.
- **If Web Console is configured (`web.enabled: true`)**: Start `"$BIN" serve --workspace "$WS" --web` briefly in a subshell or test harness, confirm `curl -fsS http://<web.addr>/healthz` returns OK and `"$BIN" web login-url --workspace "$WS"` generates a valid ticket URL, then stop the temporary foreground process cleanly before Step 5.
- **If `team` / `rd-team`**: Run `"$BIN" job list --workspace "$WS"` and verify `gate.mode` / `owner_ids` match user intent.

If any check reports errors or misconfigurations, fix the workspace config and re-run Step 4 until clean.

- **Completion criterion**: `xtwin doctor` reports zero errors, `xtwin chat` returns `"ok": true` with an actual reply from the configured executor, and enabled Web/channel probes succeed.

---

## Step 5: Optional OS Daemon, macOS Menu Bar Launch & Handover

Ask explicitly before registering a background OS service:
- If the user wants 24/7 background operation, run `"$BIN" service install --load --workspace <target>` and confirm via `"$BIN" service status --workspace <target>`.

On **macOS (`OS == Darwin`)**, launch `XTwinMenuBar.app` if installed so the menu bar companion attaches to the active workspace automatically:
- `open /Applications/XTwinMenuBar.app 2>/dev/null || open ~/Applications/XTwinMenuBar.app 2>/dev/null || true`

Present a concise handover summary:
1. Binary, macOS app (if installed), & workspace paths (`<target>/config.yaml`, `<target>/.env`).
2. Active preset, executor/model, enabled channels, and safety gate (`mode`, `owner_ids`).
3. Ready-to-run commands for daily use (`chat`, `serve --web`, `web login-url`, `doctor`, `usage summary`, `why`), plus any deferred optional adapters and how to enable them later.
4. Recommend running `"$BIN" skill install` (supports `--target agents,claude,pi,codex,cursor` or `--target all`) so `xtwin-setup`, `xtwin-ops`, and `xtwin-workflow` are available across sessions for upgrades, service control, KB governance, Forge/task workflows, and troubleshooting.
