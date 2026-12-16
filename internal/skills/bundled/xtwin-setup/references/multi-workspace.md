# Multi-Workspace Coexistence & Incremental Update Rules

XTwin isolates SQLite (`data/`), cross-process locks (`data/locks/`), logs (`logs/`), plugins (`plugins/`), `.env`, and OS daemon definitions per workspace directory. When hosting multiple workspaces on the same machine, prevent collisions across the four shared host-level resources below.

## 1. Detect Existing Workspaces Before Writing Config

Check both running services and common workspace directories:

```bash
# macOS LaunchAgents
ls -1 ~/Library/LaunchAgents/io.xtwin.*.plist 2>/dev/null || true
# Linux systemd user units
ls -1 ~/.config/systemd/user/io.xtwin.*.service 2>/dev/null || true
# Occupied local Web Console ports (8080-8090)
lsof -iTCP:8080-8090 -sTCP:LISTEN 2>/dev/null || ss -tlnp 2>/dev/null | grep -E ':(808[0-9]|8090)\b' || true
```

Inspect any discovered `.plist` / `.service` files for `--workspace <path>` and read their `config.yaml` (`workspace.name`, `workspace.service_label`, `web.addr`, `channels`) before choosing values for a new workspace.

## 2. Four Mandatory Isolation Checks

1. **Unique `workspace.name` and `workspace.service_label`**:
   - Default `service_label` is `io.xtwin.<workspace.name>`.
   - If two directories share a basename (e.g. `~/a/xtwin-workspace` and `~/b/xtwin-workspace`), explicitly set distinct `workspace.name` (and/or `workspace.service_label`, e.g. `io.xtwin.personal`, `io.xtwin.rd-team`) in each `config.yaml` so `xtwin service install` never overwrites an existing daemon unit.
2. **Distinct `web.addr` ports**:
   - Default `web.addr` is `127.0.0.1:8080`.
   - Assign an unused loopback port (`127.0.0.1:8081`, `127.0.0.1:8082`, ...) when a prior workspace already binds `:8080`.
3. **Separate IM Bot credentials per independent SQLite workspace**:
   - Never share the same Telegram bot token, Feishu app, or DingTalk stream consumer across two independent local SQLite workspaces (they will steal or conflict on inbound updates).
   - Multi-instance HA sharing a single channel requires a shared PostgreSQL store (`store.driver: postgres`), not separate SQLite directories.
4. **Separate host-local paths & macOS TCC isolation**:
   - Keep `remote_nodes.<name>.unix_socket`, writable `knowledge.vaults`, and repository worktree roots disjoint across workspaces.
   - On macOS, if your Git SSOT workspace repo lives inside a TCC-protected folder (`~/Documents`, `~/Desktop`, `~/Downloads`), do **not** run `launchd` directly from that directory. Publish a non-TCC runtime snapshot and place the live vault alongside it:
     - Snapshot: `~/.xtwin/xtwin-workspace-<name>` (published via `xtwin workspace publish --workspace <src> --target ~/.xtwin/xtwin-workspace-<name>`)
     - Vault: `~/.xtwin/xtwin-vault-<name>` (referenced via `XTWIN_KB_VAULT_PATH` in `.env` or `config.local.yaml`)
     - Put machine-local runtime switches (`executor.type`, `channels.<name>.enabled`, `web.addr`, `knowledge.vaults`) in `<runtime>/config.local.yaml` (`chmod 600`) so future `xtwin workspace publish` upgrades preserve them.
   - Modular YAML `includes:` referenced by `config.yaml` (confined inside the workspace root) are verified and published automatically by `xtwin workspace verify` and `xtwin workspace publish`.

## 3. Incremental Update Rules for Existing Workspaces

When `<target>/config.yaml` already exists:
1. Back up `config.yaml` to a timestamped copy only if making structural changes, or inspect `git diff` / direct diff carefully.
2. Merge only the requested fields (`executor`, `channels.<name>`, `web`, `gate.owner_ids`, `budget`) instead of regenerating `config.yaml`.
3. Keep `agents/*/SOUL.md`, `agents/*/MEMORY.md`, `plugins/`, `data/`, and existing `.env` keys intact.
4. Re-run `xtwin doctor --workspace <target>` and `xtwin chat --workspace <target> "..."` after every modification.

## 4. Hub Daemon & Containerized Deployment Options

- **Persistent Read-Only Hub**: When managing multiple local workspaces, install the background Hub OS daemon (`io.xtwin.hub`, default `127.0.0.1:8070`) via `xtwin hub service install --load` and open it with `xtwin hub login-url`.
- **Docker / Compose (Solo SQLite or HA Postgres)**: Run `docker compose run --rm xtwin init --preset solo`, pass `XTWIN_WEB_TOKEN` and LLM env vars (`XTWIN_EXECUTOR_TYPE=openai`, `OPENAI_API_KEY`), and start with `docker compose up -d` (or add `--profile postgres` for multi-instance shared PostgreSQL storage). In containers without systemd as PID 1, run `xtwin serve` directly instead of `xtwin service`.
