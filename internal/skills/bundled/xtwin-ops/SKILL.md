---
name: xtwin-ops
description: >-
  Day-2 operations guide for XTwin (`xtwin`): upgrade SSOT workspaces and
  non-TCC runtime snapshots, upgrade the `xtwin` binary and installed skills,
  manage launchd/systemd daemons, open or inspect the Web Console, sync and
  govern knowledge vaults, inspect approvals/gates/tasks/usage, and diagnose
  or back up SQLite state.
---

# XTwin Day-2 Operations Guide

Use this skill whenever the user wants to **operate, upgrade, inspect, or troubleshoot** an existing XTwin workspace or daemon rather than create a brand-new workspace from scratch (for initial setup, load `xtwin-setup`).

## Hard Guardrails

1. **Never reveal secrets**: Never print raw values from `<ws>/.env`, API keys, bot tokens, or `xtwin web token --reveal` unless the user explicitly asks to inspect their own token; prefer `xtwin web login-url` (30s single-use ticket).
2. **Operate on the right directory (SSOT vs Runtime Snapshot)**:
   - When a workspace uses a Git SSOT source repo + non-TCC runtime snapshot (e.g. `~/.xtwin/xtwin-workspace-<name>`), edit tracked prompts/config in the **SSOT source repo**, then run `workspace verify` -> `workspace publish` -> `kb sync` -> `service stop` + `service start` -> `doctor`.
   - Store machine-local runtime overrides (`web`, `channels.<name>.enabled`, `executor.type`, local `knowledge.vaults`) in `<runtime>/config.local.yaml` (`chmod 600`) or `<runtime>/.env` (`chmod 600`) so `workspace publish` preserves them.
3. **Never copy/move `data/xtwin.db` while a daemon is running**: Always stop the workspace daemon cleanly (`xtwin service stop --workspace <ws>`) before copying, moving, or restoring SQLite files, or use online `xtwin store backup`.
4. **Always verify with live commands**: Do not claim a service or upgrade succeeded until `xtwin service status` and `xtwin doctor` confirm health.

---

## Operation Router

Read **only** the reference file matching the user's task:

| Scenario / User Intent | Primary Commands | Reference |
| :--- | :--- | :--- |
| Upgrade SSOT workspace -> runtime snapshot, relocate out of macOS TCC, rename/migrate runtime/vault, upgrade `xtwin` binary & skills | `workspace verify`, `workspace publish`, `skill install` | [`references/upgrade-and-tcc.md`](references/upgrade-and-tcc.md) |
| Start/stop/install/status OS daemon, check launchd/systemd, Web Console login link or Bearer token, multi-workspace ports | `service install/start/stop/status`, `web login-url/token`, `--server-url` | [`references/service-and-web.md`](references/service-and-web.md) |
| Knowledge base indexing, wikilink lint, search, drafts/promotion, human approvals, gate switches, tasks, jobs, security/usage | `kb sync/lint/search/drafts/promote`, `gate`, `approval`, `task`, `job`, `usage`, `security` | [`references/kb-and-governance.md`](references/kb-and-governance.md) |
| Health diagnostics, tracing causal chains, inspecting uncertain outbox effects/deferred events/routes, logs, SQLite backup & restore | `doctor`, `why`, `audit`, `effect`, `deferred`, `route`, `admission`, `store backup/restore` | [`references/troubleshoot-and-store.md`](references/troubleshoot-and-store.md) |

---

## Quick Preflight Discovery

When the user does not specify `--workspace`, discover active workspaces and installed binaries first:

```bash
which xtwin
xtwin version
xtwin skill status
ls -1 ~/Library/LaunchAgents/io.xtwin.*.plist ~/.config/systemd/user/io.xtwin.*.service 2>/dev/null || true
```

Inspect any `.plist` / `.service` file for `--workspace <path>` so every command targets the exact runtime workspace.
