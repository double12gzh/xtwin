# Workspace Lifecycle & Multi-Workspace Fleet

> Back to [CLI Reference Index](../CLI_REFERENCE.md)

Commands for scaffolding workspaces, discovering and upgrading multi-workspace fleets, running the read-only Hub Console, managing per-workspace OS daemons, and installing built-in skills.

| Command | Summary |
| :--- | :--- |
| [`xtwin init`](#xtwin-init) | Scaffold a `solo`, `team`, or `rd-team` workspace |
| [`xtwin workspace`](#xtwin-workspace) | List, verify, atomically publish, and upgrade workspaces |
| [`xtwin hub`](#xtwin-hub) | Serve or authenticate the read-only multi-workspace Hub Console |
| [`xtwin service`](#xtwin-service) | Install, inspect, start, stop, restart, or uninstall OS daemons |
| [`xtwin skill`](#xtwin-skill) | List, check, install, or uninstall bundled agent skills |
| [`xtwin version`](#xtwin-version) | Print binary version, commit, Go toolchain, and build metadata |

---

## `xtwin init`

Scaffold a ready-to-run XTwin workspace (`config.yaml`, `.env.example`, `SOUL.md`, `data/`, `logs/`, `plugins/`).

```text
xtwin init [flags]
```

| Flag | Type | Default | Description |
| :--- | :--- | :--- | :--- |
| `--preset` | `string` | `"solo"` | Workspace preset: `solo \| team \| rd-team` |
| `--dir` | `string` | `./my-xtwin` | Target directory for the new workspace |
| `--force` | `bool` | `false` | Overwrite existing `config.yaml` if present |

```bash
xtwin init --preset solo --dir ~/my-twin
xtwin init --preset rd-team --dir ~/acme-rd
```

---

## `xtwin workspace`

Discover host workspaces, validate prompt/skill contracts offline, atomically publish non-TCC runtime snapshots, and orchestrate upgrades.

### `xtwin workspace list`

Discover all XTwin workspaces from OS daemon manifests, `~/.xtwin/*/`, and `~/.xtwin/workspaces.yaml`.

```text
xtwin workspace list [flags]
```

| Flag | Type | Default | Description |
| :--- | :--- | :--- | :--- |
| `--deep` | `bool` | `false` | Inspect isolated SQLite gate, approvals, outbox, deferred, KB, and spend |
| `--probe-web` | `bool` | `true` | Probe loopback Web `/healthz` endpoints |

```bash
xtwin workspace list
xtwin workspace list --deep
```

### `xtwin workspace verify`

Validate prompt character budgets, fragments, file references, read-only boundaries, and PII hygiene offline.

```text
xtwin workspace verify [flags]
```

| Flag | Type | Default | Description |
| :--- | :--- | :--- | :--- |
| `--max-prompt-chars` | `int` | `22000` | Maximum expanded `SOUL`/prompt character budget per agent |

```bash
xtwin workspace verify -w @rd
```

### `xtwin workspace publish`

Verify workspace contracts and atomically publish a runtime snapshot outside macOS TCC-protected directories.

```text
xtwin workspace publish [flags]
```

| Flag | Type | Default | Description |
| :--- | :--- | :--- | :--- |
| `--target` | `string` | `~/.xtwin/<workspace>` | Target runtime directory outside macOS TCC paths |
| `--max-prompt-chars` | `int` | `22000` | Maximum expanded `SOUL`/prompt character budget per agent |

```bash
xtwin workspace publish -w ~/src/acme-rd --target ~/.xtwin/acme-rd
```

### `xtwin workspace upgrade`

Verify the SSOT source workspace, publish a snapshot, sync KB vaults, restart the OS daemon, and run `doctor`.

```text
xtwin workspace upgrade [@alias|runtime-dir] [flags]
```

| Flag | Type | Default | Description |
| :--- | :--- | :--- | :--- |
| `--all` | `bool` | `false` | Upgrade all discovered workspaces with a known SSOT source |
| `--dry-run` | `bool` | `false` | Preview upgrade steps without mutating runtime files or restarting |
| `--source` | `string` | — | Explicit SSOT source directory override (single target only) |
| `--max-prompt-chars` | `int` | `22000` | Maximum expanded `SOUL`/prompt character budget per agent |
| `--rebuild-kb` | `bool` | `false` | Force full knowledge base index rebuild during sync |
| `--skip-restart` | `bool` | `false` | Do not restart the OS daemon after publishing |

```bash
xtwin workspace upgrade @rd --dry-run
xtwin workspace upgrade --all
```

---

## `xtwin hub`

Serve or authenticate the read-only multi-workspace Hub Console across all discovered workspaces on the host.

### `xtwin hub serve`

```text
xtwin hub serve [flags]
```

| Flag | Type | Default | Description |
| :--- | :--- | :--- | :--- |
| `--addr` | `string` | `"127.0.0.1:8070"` | Listen address for the Hub Console |
| `--allow-non-loopback` | `bool` | `false` | Allow binding the Hub listener on a non-loopback address |

### `xtwin hub login-url`

Mint a 30s single-use Hub Console login URL without exposing `XTWIN_HUB_TOKEN`.

```text
xtwin hub login-url [flags]
```

| Flag | Type | Default | Description |
| :--- | :--- | :--- | :--- |
| `--addr` | `string` | `"127.0.0.1:8070"` | Hub listen address override |
| `--base-url` | `string` | — | Explicit `http(s)://host:port` base URL override |
| `--ttl` | `duration` | `30s` | Single-use login ticket time-to-live |

### `xtwin hub token`

Inspect the Hub Console Bearer token (masked by default).

```text
xtwin hub token [flags]
```

| Flag | Type | Default | Description |
| :--- | :--- | :--- | :--- |
| `--reveal` | `bool` | `false` | Include the raw Hub Bearer token in output |

### `xtwin hub service`

Manage background OS daemon supervision for the Hub Console (`launchd` on macOS, `systemd --user` on Linux) under label `io.xtwin.hub`.

- `xtwin hub service install`: Generate (and optionally load) `io.xtwin.hub` service files (`--addr`, `--allow-non-loopback`, `--dry-run`, `--load`, `--os`).
- `xtwin hub service start`: Clear maintenance sentinel and start `io.xtwin.hub`.
- `xtwin hub service stop`: Stop `io.xtwin.hub` without uninstalling it.
- `xtwin hub service restart`: Cleanly stop and start `io.xtwin.hub`.
- `xtwin hub service status`: Inspect `io.xtwin.hub` daemon state and PID.
- `xtwin hub service uninstall`: Unload and remove `io.xtwin.hub` service files.

```bash
xtwin hub serve
xtwin hub login-url
xtwin hub service install --load
xtwin hub service status
```

---

## `xtwin service`

Manage per-workspace OS daemon supervision (`launchd` on macOS, `systemd --user` on Linux) under isolated labels (`io.xtwin.<workspace>`).

### Subcommands

- `xtwin service install`: Generate (and optionally load) a `launchd` plist or `systemd` user unit.
  - `--os string` (`"darwin"`): Target OS format (`darwin \| linux`)
  - `--dry-run`: Preview generated service file without writing to OS directories
  - `--load`: Register and start the daemon immediately via `launchctl`/`systemctl`
- `xtwin service ps`: List all XTwin workspace daemons and Web health on this host.
- `xtwin service status`: Check whether this workspace's OS daemon is installed and running.
- `xtwin service start [--all]`: Clear `.manually-stopped` sentinel and start the installed daemon.
- `xtwin service stop [--all]`: Stop the daemon cleanly without uninstalling it and create `.manually-stopped`.
- `xtwin service restart [--all]`: Stop cleanly and restart an installed workspace daemon.
- `xtwin service uninstall`: Unload and delete this workspace's OS daemon service file.

```bash
xtwin service install --dry-run -w @solo
xtwin service install --load -w @solo
xtwin service ps
xtwin service restart -w @rd
```

> **Linux `systemd --user` notes:** Run `sudo loginctl enable-linger "$USER"` on headless servers so user units survive SSH logout and start on boot. Generated units use `StandardOutput=append:` (`systemd >= 240`). In containers without systemd as PID 1, run `xtwin serve` directly instead of `xtwin service`.

---

## `xtwin skill`

Inspect, install, and sync built-in XTwin agent skills (`xtwin-setup`, `xtwin-ops`, `xtwin-workflow`) embedded in the `xtwin` binary as well as workspace L1 skill packs.

### Subcommands & Flags

- `xtwin skill list`: List built-in skills embedded in this binary.
- `xtwin skill status [--target <t>] [--dir <d>] [--skill <names>]`: Check whether installed skills match the binary.
- `xtwin skill install`: Install or update built-in skills.
  - `--target strings` (`"agents"`): Preset directory or comma-separated list (`agents` `~/.agents/skills`, `claude` `~/.claude/skills`, `pi` `~/.pi/agent/skills`, `codex` `~/.codex/skills`, `cursor` `~/.cursor/skills`, or `all`)
  - `--dir string`: Explicit target directory override (overrides `--target`)
  - `--skill strings`: Specific skill name(s) to install (defaults to all bundled skills)
  - `--dry-run`: Preview changes without writing files
  - `--force`: Overwrite matching or symlinked destination directories
- `xtwin skill uninstall [--target <t>] [--dir <d>] [--skill <names>] [--dry-run]`: Remove installed built-in skills.
- `xtwin skill sync`: Validate and atomically sync workspace L1 skill packs (`plugins/*/SKILL.md`) into local agent skill directories.
  - `--target strings` (`"agents"`): Preset directories (`agents`, `claude`, `pi`, `codex`, `cursor`, or `all`)
  - `--dir string`: Explicit target directory override (overrides `--target`)
  - `--dry-run`: Preview file sync without writing
  - `--verify`: Verify destination skill directories match workspace packs without writing

```bash
xtwin skill list
xtwin skill install --target agents,claude
xtwin skill status --target pi
xtwin skill sync -w @rd --verify
```

---

## `xtwin version`

Print XTwin binary version, Git commit/tag, Go runtime, and build metadata.

```bash
xtwin version
xtwin version --detail
```
