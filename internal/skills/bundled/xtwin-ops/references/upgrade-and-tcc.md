# Upgrading Workspaces, Binary, Skills & Cold Recovery

## 1. One-Command SSOT -> Non-TCC Runtime Upgrade

Once a runtime workspace has been published at least once (`xtwin workspace publish --workspace <src> --target <runtime>`), its `.xtwin-release-manifest.json` records `source_root`. Upgrade directly in one command:

```bash
# Preview or run full SSOT upgrade: verify -> publish -> kb sync -> service restart -> doctor
xtwin workspace upgrade @<alias> --dry-run
xtwin workspace upgrade @<alias>

# Or upgrade every discovered workspace that has a known SSOT source directory:
xtwin workspace upgrade --all
```

Common flags:
- `--source <dir>`: Override the recorded SSOT source directory for a single target.
- `--rebuild-kb`: Force a full KB index rebuild during sync.
- `--skip-restart`: Publish and sync without restarting the background OS daemon.

---

## 2. Full 5-Step Manual Upgrade & Migration SOP

Use this step-by-step sequence when upgrading the `xtwin` binary alongside a workspace, migrating to a new machine, or syncing workspace skill packs and external orchestrator manifests.

### Step 1: Upgrade the `xtwin` Binary & Built-In Skills

#### Binary Install & No-Downgrade Policy

- **Primary (built-in transactional self-upgrade — zero Go toolchain required)**:
  ```bash
  # Check latest release or preview transactional plan (SQLite backups, service stop/restart, skill refresh)
  xtwin upgrade --check
  xtwin upgrade --dry-run

  # Upgrade to latest release (verifies SHA-256 checksum, backs up SQLite workspaces, swaps atomically, auto-rollbacks on failure)
  xtwin upgrade
  # Or pin a specific release:
  xtwin upgrade --version v1.2.3
  ```
- **Manual release archive download**:
  1. Query the latest release tag via `https://api.github.com/repos/double12gzh/xtwin/releases/latest`.
  2. Download `xtwin_<ver>_<os>_<arch>.tar.gz` (`darwin`/`linux`, `amd64`/`arm64`) and `checksums.txt` from `https://github.com/double12gzh/xtwin/releases/download/<tag>/` into a temporary directory.
  3. Verify SHA-256 against `checksums.txt` (`shasum -a 256` on macOS or `sha256sum` on Linux) before extracting.
  4. Install to `~/.local/bin/xtwin` (`install -m 0755 xtwin ~/.local/bin/xtwin`), then run `xtwin version` and `xtwin skill install`.
- **Fallback (source build)**:
  ```bash
  cd <xtwin-repo>
  git pull --ff-only origin main
  make fmt && make check
  install -m 0755 ./bin/xtwin "$(which xtwin || echo ~/.local/bin/xtwin)"
  ```
- **No silent downgrade**: Before replacing an existing `xtwin`, check `which xtwin && xtwin version`. If the installed binary is a local `git describe` dev build whose base semver is `>=` the latest release, reuse it as-is and never overwrite/downgrade it with a release tarball.
- **Post-upgrade alignment**:
  ```bash
  # Sync built-in skills (xtwin-setup, xtwin-ops, xtwin-workflow) into local agent directories
  xtwin skill install --target agents   # or --target agents,claude,pi,codex,cursor / --target all
  xtwin skill status --target agents
  ```
  If `which xtwin` changed, re-run `xtwin service install --workspace "$RUNTIME"` before restarting the target daemon, and check `xtwin service ps` so any other running workspaces are restarted onto the new binary.

### Step 2: Pull & Verify the SSOT Workspace Source

```bash
SRC=<path-to-ssot-repo>
cd "$SRC"
# git pull --ff-only origin main   # if tracking a remote

xtwin workspace verify --workspace "$SRC"

# If the workspace defines declarative orchestrator sync manifests:
xtwin sync verify-drift --workspace "$SRC"
```

- **Template Key Diffing**: If `.env.example` or `config.local.yaml.example` changed in `<src>`, compare only key names against `<runtime>/.env` and `<runtime>/config.local.yaml` to surface new required keys—never overwrite existing local override files or print secret values.

### Step 3: Publish Runtime Snapshot & Sync Local Assets

```bash
RUNTIME=~/.xtwin/xtwin-workspace-<name>

# 1) Atomically publish config.yaml, confined YAML includes, agents/, plugins/,
#    and sync/orchestrator-sync.yaml (when present).
#    Preserves <runtime>/.env, <runtime>/config.local.yaml, data/, and logs/
xtwin workspace publish --workspace "$SRC" --target "$RUNTIME"

# 2) Validate and atomically sync workspace L1 skill packs (plugins/*/SKILL.md)
#    to LOCAL agent CLI directories only (does not upload to remote orchestrators)
xtwin skill sync --workspace "$RUNTIME"
xtwin skill sync --workspace "$RUNTIME" --verify

# 3) Refresh knowledge index (add --rebuild if vault directory moved or mtimes changed)
xtwin kb sync --workspace "$RUNTIME"

# 4) Optional: lock plugin digests & save an atomic rollback snapshot
xtwin plugin lock --workspace "$RUNTIME"
xtwin plugin verify --workspace "$RUNTIME"
```

### Step 4: Refresh PATH / Daemon & Verify Live Health

```bash
RUNTIME=~/.xtwin/xtwin-workspace-<name>

# Ensure external CLIs (such as dws or lark-cli) live on a stable non-nvm PATH
# before refreshing the LaunchAgent / systemd unit when binary or PATH changed:
xtwin service install --workspace "$RUNTIME"

# Cleanly restart daemon (clears .manually-stopped and applies SQLite migrations)
xtwin service restart --workspace "$RUNTIME"

# Live verification gate
xtwin service status --workspace "$RUNTIME"
xtwin doctor --workspace "$RUNTIME"
xtwin workspace verify --workspace "$RUNTIME"

# Optional dry-run broadcast check if dingtalk_broadcast targets are configured
# xtwin channel broadcast --workspace "$RUNTIME" --target <target-id> --title "smoke" --body "ok" --dry-run=true
```

### Step 5: External Orchestrator Sync (Required When `sync/orchestrator-sync.yaml` + `target_plugin` Are Active)

Do not stop at `xtwin doctor` when `$RUNTIME/sync/orchestrator-sync.yaml` exists and its declared `target_plugin` is enabled (e.g. `executors.<name>.enabled: true`). `xtwin doctor` validates the manifest offline, while live remote drift is reconciled via `xtwin sync`:

```bash
xtwin sync verify-drift --workspace "$RUNTIME" --live
xtwin sync plan --workspace "$RUNTIME"
```

Before applying, review and resolve any prerequisites surfaced by `verify-drift --live` and `plan`:
- **`remote_missing_external_skill`**: Shared skills listed under `external_skills` must be imported into the orchestrator before `apply`; otherwise agent skill binding fails with `unresolved skill`.
- **`unsupported` declared fields** (for example read-only `workspace_settings.*`): adjust them in the orchestrator UI or pass `--skip-unsupported` to apply all writable fields.
- **Confirm diff summary**: Present planned agent/skill/squad/project/label/autopilot changes (including any runtime, model, or skill updates) to the user for confirmation.

```bash
# Apply declared fields (`apply` defaults to --dry-run=true unless --apply is passed):
xtwin sync apply --workspace "$RUNTIME" --apply
# Or skip read-only/unsupported fields explicitly:
xtwin sync apply --workspace "$RUNTIME" --apply --skip-unsupported

# Re-verify zero writable drift:
xtwin sync verify-drift --workspace "$RUNTIME" --live
```

---

## 3. Cold Recovery / Rebuilding a Runtime Directory

When bootstrapping a runtime directory on a new host or recovering from a deleted `~/.xtwin/xtwin-workspace-<name>`:

```bash
RUNTIME=~/.xtwin/xtwin-workspace-<name>
SRC=<path-to-ssot-repo>

mkdir -p "$RUNTIME" && chmod 700 "$RUNTIME"
# Restore machine-local secrets and overrides from your encrypted backup with strict 0600 permissions:
# cp <backup>/.env "$RUNTIME/.env" && chmod 600 "$RUNTIME/.env"
# cp <backup>/config.local.yaml "$RUNTIME/config.local.yaml" && chmod 600 "$RUNTIME/config.local.yaml"

xtwin workspace publish --workspace "$SRC" --target "$RUNTIME"
xtwin skill sync --workspace "$RUNTIME"
xtwin kb sync --workspace "$RUNTIME" --rebuild
xtwin service install --load --workspace "$RUNTIME"
xtwin doctor --workspace "$RUNTIME"
```

### Preserving Machine-Local Settings Across `workspace publish`

`xtwin workspace publish` copies `config.yaml`, confined `includes`, `.env` (only if present in `<src>`), `agents/`, `plugins/`, and `sync/orchestrator-sync.yaml` (when present). It preserves `<runtime>/data/`, `<runtime>/logs/`, `<runtime>/.env` (when absent in `<src>`), and `<runtime>/config.local.yaml`.

Use `<runtime>/config.local.yaml` (`chmod 600`) for host-specific overrides such as:
- `executor.type`, `executors.<name>.enabled`
- `channels.<name>.enabled`
- `web.enabled`, `web.addr`
- Local `knowledge.vaults` pointing to `~/.xtwin/xtwin-vault-<name>`
- `knowledge.lint.code_drift_severity: info` (when runbook `code_refs` point to remote hosts not mounted locally)

> Note: When overriding a YAML list such as `knowledge.vaults` in `config.local.yaml`, specify the complete list item fields (`id`, `mode`, `root_path`, `drafts_dir`, `published_dir`) because YAML sequences are replaced as a whole rather than merged element-by-element.

### Pause / Stop Without Deleting Data

To temporarily pause a workspace daemon without deleting `.env`, `config.local.yaml`, `data/`, or vaults:

```bash
RUNTIME=~/.xtwin/xtwin-workspace-<name>

# Unload and remove only the OS service unit
xtwin service uninstall --workspace "$RUNTIME"
# Check for any orphaned channel stream child processes started by this workspace before switching hosts
```

To resume later using existing local state:

```bash
xtwin service install --workspace "$RUNTIME"
xtwin service start --workspace "$RUNTIME"
xtwin service status --workspace "$RUNTIME"
xtwin doctor --workspace "$RUNTIME"
xtwin web login-url --workspace "$RUNTIME"
```

---

## 4. Boundary Between `xtwin-ops` and Per-Workspace Runbooks

Keep generic XTwin lifecycle steps here in `xtwin-ops`. Keep only **workspace-specific overlays** inside each workspace's own thin runbook or L1 skill:
- Expected workspace Git commit baselines, agent/plugin counts, or custom L2 plugin self-test commands.
- Local secret/backup restore paths and machine-specific `.env` key notes.
- Migration cleanup for retired legacy scripts or workspace-specific broadcast smoke targets.

---

## 5. Fixing Common `workspace verify` & `doctor` Violations

- **`pii_personal_path` (`/Users/<user>/...` in agent `*.md`)**: Replace personal home prefixes in `agents/*/SOUL.md` and `agents/*/MEMORY.md` with `~/...`.
- **`readonly_write_command`**: Triggered if an agent's `description` marks it read-only (e.g. `"read-only"`) while its prompt mentions write/push git commands (`git commit`, `git push`). Remove write commands from read-only agents, or adjust writable dev-agent descriptions.
- **`unresolved_env_vars`**: Define missing `${VAR}` placeholders in `<runtime>/.env` (`chmod 600`) or remove unused template references.
- **`kb_health` (`code_drift`)**: When KB notes reference remote-host code paths not present locally, set `knowledge.lint.code_drift_severity: info` in `<runtime>/config.local.yaml` to retain references without warning noise.
- **`dingtalk_owner_dm`**: Set `gate.owner_dm_thread_id` to `dm:<openDingTalkId>`, not a group `cid_*`.
- **`LaunchAgent` stale binary PATH**: If `which xtwin` changed after installing a new binary, run `xtwin service install --workspace "$RUNTIME"` followed by `xtwin service restart --workspace "$RUNTIME"`.
