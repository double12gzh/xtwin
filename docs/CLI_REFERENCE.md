# XTwin CLI Command Reference

High-level index for all **29** top-level `xtwin` commands, global flags, output modes, and exit codes. Follow the domain guide links below for complete subcommand flag tables and multi-step workflows.

---

## Domain Guides

| Domain Guide | Covered Commands |
| :--- | :--- |
| [Workspace Lifecycle & Multi-Workspace Fleet](cli/lifecycle-fleet.md) | `init`, `workspace`, `hub`, `service`, `skill`, `version` |
| [Runtime, Channels & Web Console](cli/runtime-web.md) | `chat`, `serve`, `channel`, `web` |
| [Governance, Approvals & Cost Control](cli/governance-cost.md) | `gate`, `approval`, `usage`, `security` |
| [Reliability, Diagnostics & Routing](cli/reliability-diagnostics.md) | `doctor`, `why`, `audit`, `effect`, `deferred`, `admission`, `route`, `store` |
| [Background Jobs, Tasks, Forge & Knowledge](cli/workforce-knowledge.md) | `job`, `task`, `forge`, `kb` |
| [Extensions & Remote Node](cli/extensions-node.md) | `plugin`, `mcp`, `node` |

---

## Global Flags & Output Modes

Every `xtwin` command accepts these persistent global flags:

| Flag | Env Var | Default | Description |
| :--- | :--- | :--- | :--- |
| `-w, --workspace <dir\|@alias>` | `XTWIN_WORKSPACE` | `.` | Target workspace directory or `@alias` from `~/.xtwin/workspaces.yaml` |
| `-c, --config <path>` | — | — | Explicit path to `config.yaml` (overlays `config.local.yaml` if present) |
| `-o, --format <mode>` | `XTWIN_FORMAT` | `auto` | Output mode: `auto` (`pretty` on TTY, `json` in pipes), `pretty`, or `json` |
| `--detail` | — | `false` | Expand full paths, timestamps, metadata, and `request_id` in Pretty mode |
| `--no-color` | `NO_COLOR` | `false` | Disable ANSI colors in Pretty terminal output |
| `--server-url <url>` | — | — | Forward supported control queries/actions to a remote XTwin Web API |
| `--request-id <id>` | — | auto | Propagate a custom `X-Request-Id` across logs, hooks, and audit records |
| `--log-level <level>` | — | `info` | Structured log level: `debug \| info \| warn \| error` |

> **TTY-Aware Output**: Interactive terminals automatically receive colorized tables and summary cards. Pipes and scripts (`| jq`, CI) automatically emit structured JSON, or force JSON anytime with `-o json`.

---

## Exit Codes

| Exit Code | Error Categories | Typical Trigger |
| :---: | :--- | :--- |
| `0` | `ok` | Command succeeded |
| `1` | `param_*`, `config_*`, `unauthorized`, `gate_blocked`, `hook_denied`, `budget_exceeded`, `doctor_failed`, `executor_failed`, `plugin_*`, `task_not_found`, `effect_rejected`, `internal_error` | Validation error, `ALL_MANUAL` gate block, budget cap reached, or `doctor` `danger` check |
| `2` | `security_high_risk`, `slot_locked`, `slot_mismatch`, `effect_uncertain`, `fingerprint_mismatch` | `security scan` redline finding, concurrency lock conflict, uncertain Outbox, or approval drift |
| `3` | `store_corrupt` | SQLite integrity check failure during startup or `store restore` |

---

## Command Index by Domain

### 1. Workspace Lifecycle & Multi-Workspace Fleet
Full flags & workflows: [lifecycle-fleet.md](cli/lifecycle-fleet.md)

| Command | Key Subcommands | Purpose |
| :--- | :--- | :--- |
| [`xtwin init`](cli/lifecycle-fleet.md#xtwin-init) | — | Scaffold a `solo`, `team`, or `rd-team` workspace |
| [`xtwin workspace`](cli/lifecycle-fleet.md#xtwin-workspace) | `list`, `verify`, `publish`, `upgrade` | Discover host workspaces, verify contracts, and publish/upgrade |
| [`xtwin hub`](cli/lifecycle-fleet.md#xtwin-hub) | `serve`, `login-url`, `token` | Serve or authenticate the read-only multi-workspace Hub Console |
| [`xtwin service`](cli/lifecycle-fleet.md#xtwin-service) | `install`, `ps`, `status`, `start`, `stop`, `restart`, `uninstall` | Manage per-workspace OS daemon supervision (`launchd` / `systemd`) |
| [`xtwin skill`](cli/lifecycle-fleet.md#xtwin-skill) | `list`, `status`, `install`, `uninstall` | Install or inspect bundled `xtwin-setup` and `xtwin-ops` skills |
| [`xtwin version`](cli/lifecycle-fleet.md#xtwin-version) | — | Print XTwin binary version, Git commit, and Go build metadata |

### 2. Runtime, Channels & Web Console
Full flags & workflows: [runtime-web.md](cli/runtime-web.md)

| Command | Key Subcommands | Purpose |
| :--- | :--- | :--- |
| [`xtwin chat`](cli/runtime-web.md#xtwin-chat) | — | Send a message through the full microkernel pipeline |
| [`xtwin serve`](cli/runtime-web.md#xtwin-serve) | — | Run unified daemon (IM channels + 0-Token scheduler + `--web` UI) |
| [`xtwin channel`](cli/runtime-web.md#xtwin-channel) | `list`, `sync-commands`, `broadcast` | Inspect channel health, sync slash menus, or send DingTalk broadcasts |
| [`xtwin web`](cli/runtime-web.md#xtwin-web) | `login-url`, `token` | Mint 30s single-use Web Console login URLs and inspect Bearer tokens |

### 3. Governance, Approvals & Cost Control
Full flags & workflows: [governance-cost.md](cli/governance-cost.md)

| Command | Key Subcommands | Purpose |
| :--- | :--- | :--- |
| [`xtwin gate`](cli/governance-cost.md#xtwin-gate) | `status`, `set`, `pause`, `resume` | Switch approval gate modes and trigger emergency dispatch pause |
| [`xtwin approval`](cli/governance-cost.md#xtwin-approval) | `list`, `create`, `decide`, `approve`, `defer`, `reject` | Manage channel-agnostic human-in-the-loop approvals |
| [`xtwin usage`](cli/governance-cost.md#xtwin-usage) | `summary`, `recommend`, `catalog`, `probe` | Track monthly spend, simulate cheaper models, and run T0–T4 probes |
| [`xtwin security`](cli/governance-cost.md#xtwin-security) | `scan` | Run 3-stage static + denoiser + optional LLM audit on plugins/skills |

### 4. Reliability, Diagnostics & Routing
Full flags & workflows: [reliability-diagnostics.md](cli/reliability-diagnostics.md)

| Command | Key Subcommands | Purpose |
| :--- | :--- | :--- |
| [`xtwin doctor`](cli/reliability-diagnostics.md#xtwin-doctor) | — | Run actionable health checks across config, SQLite, budget, KB, and MCP |
| [`xtwin why`](cli/reliability-diagnostics.md#xtwin-why) | — | Trace chronological causal chain across `request_id`, tasks, and effects |
| [`xtwin audit`](cli/reliability-diagnostics.md#xtwin-audit) | `list` | Query immutable local write and execution audit logs |
| [`xtwin effect`](cli/reliability-diagnostics.md#xtwin-effect) | `list`, `reconcile` | Inspect Outbox side-effects and reconcile `running`/`unknown` entries |
| [`xtwin deferred`](cli/reliability-diagnostics.md#xtwin-deferred) | `list`, `replay` | Inspect and FIFO-replay deferred inbound events |
| [`xtwin admission`](cli/reliability-diagnostics.md#xtwin-admission) | `test` | Preview Stage-1 noise filtering and routing offline with zero tokens |
| [`xtwin route`](cli/reliability-diagnostics.md#xtwin-route) | `eval`, `eval capture` | Evaluate routing accuracy and export redacted golden fixtures |
| [`xtwin store`](cli/reliability-diagnostics.md#xtwin-store) | `backup`, `restore` | Create online `VACUUM INTO` backups and integrity-checked restores |

### 5. Background Jobs, Tasks, Forge & Knowledge
Full flags & workflows: [workforce-knowledge.md](cli/workforce-knowledge.md)

| Command | Key Subcommands | Purpose |
| :--- | :--- | :--- |
| [`xtwin job`](cli/workforce-knowledge.md#xtwin-job) | `list`, `run`, `schedule`, `scheduled`, `cancel` | Manage 0-Token background jobs and one-shot scheduled actions |
| [`xtwin task`](cli/workforce-knowledge.md#xtwin-task) | `create`, `list`, `update`, `slot-acquire`, `slot-release`, `review-inspect`, `review` | Manage SQLite tasks, concurrency locks, and independent review verdicts |
| [`xtwin forge`](cli/workforce-knowledge.md#xtwin-forge) | `check-branch`, `pr list`, `pr create`, `pr inspect` | Validate branches and operate GitHub/GitCode/GitLab PRs/MRs |
| [`xtwin kb`](cli/workforce-knowledge.md#xtwin-kb) | `sync`, `search`, `lint`, `index`, `drafts`, `draft-from-task`, `promote`, `supersede`, `archive`, `graduate` | Sync, hybrid-search, lint, and govern Markdown/Obsidian/Git vaults |

### 6. Extensions & Remote Node
Full flags & workflows: [extensions-node.md](cli/extensions-node.md)

| Command | Key Subcommands | Purpose |
| :--- | :--- | :--- |
| [`xtwin plugin`](cli/extensions-node.md#xtwin-plugin) | `list`, `check`, `lock`, `verify`, `rollback` | Inspect, health-check, integrity-lock, and roll back plugins |
| [`xtwin mcp`](cli/extensions-node.md#xtwin-mcp) | `list`, `call`, `serve` | List, test-invoke, and serve built-in and workspace MCP tools |
| [`xtwin sync`](cli/extensions-node.md#xtwin-sync) | `plan`, `apply`, `verify-drift` | Reconcile declared manifest fields to the `target_plugin` orchestrator and verify drift |
| [`xtwin node`](cli/extensions-node.md#xtwin-node) | — | Run confined `stdio` or Unix-socket remote-node RPC host |
