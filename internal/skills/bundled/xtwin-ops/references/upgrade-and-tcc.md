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

```bash
# Option A: Build from source repo
cd <xtwin-repo>
git pull --ff-only origin main
make fmt && make check
install -m 0755 ./bin/xtwin "$(which xtwin || echo ~/.local/bin/xtwin)"

# Option B: Or verify a downloaded release binary
xtwin version

# Sync built-in skills (xtwin-setup, xtwin-ops, xtwin-workflow) into local agent directories
xtwin skill install --target agents   # or --target agents,claude,pi,codex,cursor / --target all
xtwin skill status --target agents
```

### Step 2: Pull & Verify the SSOT Workspace Source

```bash
SRC=<path-to-ssot-repo>
cd "$SRC"
# git pull --ff-only origin main   # if tracking a remote

xtwin workspace verify --workspace "$SRC"

# If the workspace defines declarative orchestrator sync manifests:
xtwin sync verify-drift --workspace "$SRC"
```

### Step 3: Publish Runtime Snapshot & Sync Local Assets

```bash
RUNTIME=~/.xtwin/xtwin-workspace-<name>

# 1) Atomically publish config.yaml, confined YAML includes, agents/, and plugins/
#    Preserves <runtime>/.env, <runtime>/config.local.yaml, data/, and logs/
xtwin workspace publish --workspace "$SRC" --target "$RUNTIME"

# 2) If sync/orchestrator-sync.yaml is used at runtime, copy it into the runtime snapshot
# mkdir -p "$RUNTIME/sync" && cp "$SRC/sync/orchestrator-sync.yaml" "$RUNTIME/sync/orchestrator-sync.yaml"

# 3) Validate and atomically sync workspace L1 skill packs (plugins/*/SKILL.md)
xtwin skill sync --workspace "$RUNTIME"
xtwin skill sync --workspace "$RUNTIME" --verify

# 4) Refresh knowledge index (add --rebuild if vault directory moved or mtimes changed)
xtwin kb sync --workspace "$RUNTIME"

# 5) Optional: lock plugin digests & save an atomic rollback snapshot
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

### Step 5: Optional External Orchestrator Sync (`xtwin sync`)

If the workspace syncs declarative agent/autopilot manifests to an external orchestrator:

```bash
xtwin sync verify-drift --workspace "$RUNTIME" --live
xtwin sync plan --workspace "$RUNTIME"
# Review diff, then apply (apply defaults to --dry-run=true unless --apply is passed):
xtwin sync apply --workspace "$RUNTIME" --apply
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

`xtwin workspace publish` copies `config.yaml`, confined `includes`, `.env` (only if present in `<src>`), `agents/`, and `plugins/`. It preserves `<runtime>/data/`, `<runtime>/logs/`, `<runtime>/.env` (when absent in `<src>`), and `<runtime>/config.local.yaml`.

Use `<runtime>/config.local.yaml` (`chmod 600`) for host-specific overrides such as:
- `executor.type`, `executors.<name>.enabled`
- `channels.<name>.enabled`
- `web.enabled`, `web.addr`
- Local `knowledge.vaults` pointing to `~/.xtwin/xtwin-vault-<name>`
- `knowledge.lint.code_drift_severity: info` (when runbook `code_refs` point to remote hosts not mounted locally)

> Note: When overriding a YAML list such as `knowledge.vaults` in `config.local.yaml`, specify the complete list item fields (`id`, `mode`, `root_path`, `drafts_dir`, `published_dir`) because YAML sequences are replaced as a whole rather than merged element-by-element.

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
