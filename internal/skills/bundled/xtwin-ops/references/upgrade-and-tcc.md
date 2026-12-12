# Upgrading Workspaces, Binary, Skills & Avoiding macOS TCC

## 1. Standard SSOT -> Non-TCC Runtime Upgrade Loop

Once a runtime workspace has been published at least once (`xtwin workspace publish --workspace <src> --target <runtime>`), its `.xtwin-release-manifest.json` records `source_root`. You can upgrade directly in one command:

```bash
# Preview or run full SSOT upgrade: verify -> publish -> kb sync -> service restart -> doctor
xtwin workspace upgrade @<alias> --dry-run
xtwin workspace upgrade @<alias>

# Or upgrade every discovered workspace that has a known SSOT source directory:
xtwin workspace upgrade --all
```

Manual step-by-step form (for custom target directories or initial migration):

```bash
SRC=<path-to-ssot-repo>
RUNTIME=~/.xtwin/xtwin-workspace-<name>

# 1. Verify prompts, budgets, fragments, read-only guards, and PII hygiene
xtwin workspace verify --workspace "$SRC"

# 2. Atomically publish non-TCC runtime snapshot (preserves .env, config.local.yaml, data/, logs/)
xtwin workspace publish --workspace "$SRC" --target "$RUNTIME"

# 3. Refresh knowledge index (use --rebuild if vault files changed timestamps or path)
xtwin kb sync --workspace "$RUNTIME"

# 4. Restart the background OS daemon (or run xtwin service restart -w @<alias>)
xtwin service restart --workspace "$RUNTIME"

# 5. Verify live daemon & diagnostics
xtwin service status --workspace "$RUNTIME"
xtwin doctor --workspace "$RUNTIME"
```

### Preserving Machine-Local Settings Across `workspace publish`

`xtwin workspace publish` copies `config.yaml`, `.env` (only if present in `<src>`), `agents/`, and `plugins/`. It preserves `<runtime>/data/`, `<runtime>/logs/`, `<runtime>/.env` (when absent in `<src>`), and `<runtime>/config.local.yaml`.

Use `<runtime>/config.local.yaml` (`chmod 600`) for host-specific overrides such as:
- `executor.type`, `executors.<name>.enabled`
- `channels.<name>.enabled`
- `web.enabled`, `web.addr`
- Local `knowledge.vaults` pointing to `~/.xtwin/xtwin-vault-<name>`

> Note: When overriding a YAML list such as `knowledge.vaults` in `config.local.yaml`, specify the complete list item fields (`id`, `mode`, `root_path`, `drafts_dir`, `published_dir`) because YAML sequences are replaced as a whole rather than merged element-by-element.

---

## 2. Fixing Common `xtwin workspace verify` Violations

- **`pii_personal_path` (`/Users/<user>/...` in agent `*.md`)**: Replace personal home prefixes in `agents/*/SOUL.md` and `agents/*/MEMORY.md` with `~/...`.
- **`readonly_write_command`**: Triggered if an agent's `description` marks it read-only (for example containing `"read-only"` or `"只读"`) while its prompt mentions write/push git commands (`git commit`, `git push`). Either remove write commands from genuinely read-only agents, or adjust writable dev-agent descriptions so they are not misclassified as read-only.

---

## 3. Upgrading the `xtwin` Binary & Bundled Skills

After pulling/updating the `xtwin` repository:

```bash
cd <xtwin-repo>
make fmt && make check
install -m 0755 ./bin/xtwin ~/.local/bin/xtwin

# Sync updated built-in skills (xtwin-setup, xtwin-ops) into ~/.agents/skills/
xtwin skill install
xtwin skill status

# Restart every running workspace daemon on the host so they run the new binary
xtwin service stop --workspace ~/.xtwin/xtwin-workspace-<name>
xtwin service start --workspace ~/.xtwin/xtwin-workspace-<name>
xtwin doctor --workspace ~/.xtwin/xtwin-workspace-<name>
```

> If `which xtwin` resolves to a path different from where `install` placed the binary, update your `LaunchAgent` / `systemd` unit via `xtwin service install --workspace <runtime>` (after changing PATH or running with the target binary) followed by `xtwin service stop && xtwin service start`.
