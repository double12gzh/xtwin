---
name: xtwin-ops
description: Use when operating, upgrading, recovering, or troubleshooting an existing XTwin (`xtwin`) workspace or daemon, managing `launchd`/`systemd` or Hub services, accessing Web/Hub Consoles, governing knowledge vaults/plugins/skills, auditing model costs, or backing up SQLite state.
---

# XTwin Day-2 Operations Guide

Use this skill whenever the user wants to **operate, upgrade, recover, inspect, or troubleshoot** an existing XTwin workspace or daemon rather than create a brand-new workspace from scratch (for initial setup, load `xtwin-setup`; for R&D/automation workflows such as `forge`, `task`, `job schedule`, `channel card/broadcast`, `sync`, `node`, and `mcp`, load `xtwin-workflow`).

## Hard Guardrails

1. **Never reveal secrets**: Never print raw values from `<ws>/.env`, API keys, bot tokens, or `xtwin web token --reveal` / `xtwin hub token --reveal` unless the user explicitly asks to inspect their own token; prefer `xtwin web login-url` / `xtwin hub login-url` (30s single-use ticket).
2. **Operate on the right directory (SSOT vs Runtime Snapshot)**:
   - When a workspace uses a Git SSOT source repo + non-TCC runtime snapshot (e.g. `~/.xtwin/xtwin-workspace-<name>`), edit tracked prompts/config in the **SSOT source repo**, then run `workspace verify` -> `workspace publish` (which includes `sync/orchestrator-sync.yaml` when present) -> `skill sync` (local CLI skill directories only) -> `kb sync` -> `service restart` -> `doctor`.
   - If the SSOT repo contains its own `AGENTS.md` or `.agents/skills/` overlay skill, read it alongside `xtwin-ops`.
   - When `sync/orchestrator-sync.yaml` exists and its declared `target_plugin` is enabled, do not stop at local `xtwin skill sync` or `xtwin doctor`: run `xtwin sync verify-drift --live` and reconcile the external orchestrator (agents, descriptions, models, skills, squads, labels, autopilots) via `xtwin sync apply --apply` after confirmation.
   - Store machine-local runtime overrides (`web`, `channels.<name>.enabled`, `executor.type`, local `knowledge.vaults`) in `<runtime>/config.local.yaml` (`chmod 600`) or `<runtime>/.env` (`chmod 600`) so `workspace publish` preserves them.
3. **Never copy/move `data/xtwin.db` while a daemon is running**: Always stop the workspace daemon cleanly (`xtwin service stop --workspace <ws>`) before copying, moving, or restoring SQLite files, or use online `xtwin store backup`.
4. **Always verify with live commands**: Do not claim a service or upgrade succeeded until `xtwin service status` and `xtwin doctor` confirm health.

---

## Operation Router

Read **only** the reference file matching the user's task:

| Scenario / User Intent | Primary Commands | Reference |
| :--- | :--- | :--- |
| Upgrade SSOT workspace -> runtime snapshot, cold recovery, relocate out of macOS TCC, upgrade `xtwin` binary & skills, PATH/LaunchAgent refresh | `workspace list/upgrade/verify/publish`, `skill install/status/sync`, `sync verify-drift/plan/apply` | [`references/upgrade-and-tcc.md`](references/upgrade-and-tcc.md) |
| Start/stop/restart/install/status workspace & Hub OS daemons, multi-workspace fleet & Hub overview, Web Console login link or Bearer token | `service ps/restart/install/start/stop/status`, `hub serve/login-url/token/service`, `web login-url/token`, `-w @<alias>` | [`references/service-and-web.md`](references/service-and-web.md) |
| Knowledge base sync/lint/drafts/graduation/skill-drafts, human approvals, gate switches, plugin locks, skill pack sync, usage catalog/probes/recommendations, model telemetry, security scans | `kb sync/lint/search/drafts/promote/draft-from-task/graduate/skill-drafts`, `gate`, `approval`, `plugin lock/verify/rollback`, `skill`, `usage`, `doctor models`, `security` | [`references/kb-and-governance.md`](references/kb-and-governance.md) |
| Health diagnostics, tracing causal chains, reconciling uncertain outbox effects, replaying deferred events, route eval/capture, logs, SQLite backup & restore | `doctor`, `doctor models`, `why`, `audit`, `effect`, `deferred`, `admission`, `route eval`, `store backup/restore` | [`references/troubleshoot-and-store.md`](references/troubleshoot-and-store.md) |

---

## Quick Preflight Discovery

When the user does not specify `--workspace`, discover active workspaces and installed binaries first:

```bash
which xtwin
xtwin version
xtwin skill status --target agents
xtwin workspace list --deep
xtwin service ps
```

Any workspace alias discovered by `xtwin workspace list` (e.g. `@<alias>`) can be passed directly with `-w @<alias>` on any subcommand (`xtwin -w @<alias> doctor`, `xtwin -w @<alias> web login-url`, etc.).

---

## CLI Output Modes

Every subcommand supports unified output control via global persistent flags (`--format` / `-o auto|pretty|json`, `--detail`, `--no-color`, env `XTWIN_FORMAT` / `NO_COLOR`):
- **Interactive TTY (`auto` default)**: Renders human-readable colored tables, progress bars, and causal timelines (`--detail` expands full paths, payloads, and `request_id`).
- **Piped / Non-TTY / Automation**: Automatically emits canonical indented JSON (`{"ok": ..., "code": ..., "request_id": ...}`). When scripting or parsing output from an agent inside a PTY, pass `-o json` (`--format json`) explicitly for strict JSON guarantees.
