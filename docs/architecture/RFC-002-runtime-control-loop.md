# RFC-002: Runtime Control Loop, Channel-Agnostic Approvals & OS Supervision

- **Status**: Implemented (v0.3 Control-Loop Baseline)
- **Depends On**: [RFC-001: Microkernel & Non-Invasive Plugin Architecture](RFC-001-microkernel-and-plugins.md)
- **Scope**: Generalize human-in-the-loop approvals, 0-Token background reconcilers/watchers/watchdogs, and OS daemon supervision into XTwin's microkernel without leaking Feishu, GitCode, or tenant assumptions into core packages.

---

## 1. Why Not Simply Port Legacy Handlers?

Directly copying legacy bridge handlers (`handle_card`, `reconcile`, `tablewatch`, `watchdog`, `setup`) into XTwin would cause four architectural regressions:

1. **Channel Lock-In**: Hardcoding Feishu Card 2.0 callback JSON inside the approval handler prevents CLI, Slack, Telegram, DingTalk, or Web UI from sharing the same human-in-the-loop gate.
2. **Ad-Hoc Background Loops**: Spawning separate `time.Ticker` goroutines without a unified scheduler loses overlap protection, `X-Request-Id` correlation, freshness tracking, alert cooldowns, and manual CLI dry-runs.
3. **Tenant Status String Leakage**: Hardcoding domain strings (e.g. Chinese workflow statuses or specific bot names like `zx-pm`) inside Go code violates XTwin's zero-tenant-hardcoding invariant.
4. **Single-Tenant Daemon Collisions**: Hardcoding one `launchd` plist label prevents running a personal `solo` twin and one or more enterprise `team` workspaces side by side on the same host.

---

## 2. Target Runtime Control-Loop Architecture

```mermaid
flowchart TD
    subgraph Inbound["Inbound Surfaces (Zero Kernel Coupling)"]
        I1["ServeableChannel (Feishu / Slack / CLI)"]
        I2["InteractiveChannel (Card Buttons / Actions)"]
        I3["0-Token Scheduler (Jobs: Reconcile / Watch / Watchdog)"]
        I1 ~~~ I2 ~~~ I3
    end

    subgraph Kernel["XTwin Runtime Kernel (Pure Go + SQLite)"]
        K1["Unified Event & Action Envelope + Dedup"]
        K2["Approval State Machine (pending -> approved/deferred/rejected)"]
        K3["Job Runner + Sync Cursors + Alert Cooldowns"]
        K4["Immutable Audit Log + Hook Lifecycle"]
        K1 --> K2 --> K3 --> K4
    end

    subgraph Outbound["Pluggable Execution & External Projections"]
        O1["Executor (echo / openai+MCP / cli / multica / orca)"]
        O2["Forge (GitHub / GitCode) & Tracker (Feishu Base / Linear)"]
        O3["OS Supervisor (launchd / systemd: io.xtwin.<ws>)"]
        O1 ~~~ O2 ~~~ O3
    end

    Inbound --> Kernel --> Outbound
```

---

## 3. Four Architectural Primitives

### Primitive 1: Channel-Agnostic Approval State Machine

Every gated operation — whether an `ALL_MANUAL` task dispatch, a `DM_DRAFT` reply confirmation, or a sensitive personal-twin action — becomes a persisted **`ApprovalRequest`** in SQLite (`approvals` table):

| Column | Purpose |
|---|---|
| `id` | Monotonic workspace-scoped ID (e.g. `APR-001`) |
| `kind` | `task_dispatch` \| `draft_reply` \| `tool_approval` \| `custom` |
| `status` | Canonical state: `pending` → `approved` \| `deferred` \| `rejected` \| `expired` |
| `target_agent` | Agent or coordinator role to invoke upon approval (e.g. `roles.coordinator`) |
| `subject` | Human-readable summary shown on card / CLI |
| `payload_json` | Structured business context (task ID, prompt, source metadata) |
| `channel` / `thread_id` / `external_ref` | Origin surface and interactive message/card reference |
| `decided_by` / `decided_at` | Whitelisted operator who acted and UTC timestamp |
| `request_id` | End-to-end `X-Request-Id` trace correlation |

**Key Guarantees**:
- **Atomic Idempotency**: State transitions execute inside a SQLite `UPDATE ... WHERE id = ? AND status = 'pending'` check. Double-clicking a Feishu card button or re-sending a webhook callback can never trigger duplicate dispatches.
- **Channel Agnosticism**: Any interactive surface translates user clicks into `sdk.ActionEvent{ApprovalID, Action, ActorID, CallbackToken}`. Even with **no IM channel configured**, solo users can inspect and decide approvals via `xtwin approval list|approve|defer|reject`.
- **Graceful Degradation**: Channels implementing optional `sdk.InteractiveChannel` render rich interactive cards and update them in place; plain `sdk.Channel` implementations receive a formatted text prompt referencing `APR-xxx`.

### Primitive 2: Unified 0-Token Background Scheduler (`internal/scheduler` + `sdk.Job`)

Instead of ad-hoc ticker goroutines inside `serve`, XTwin introduces a tiny `sdk.Job` interface managed by `internal/scheduler`:

```go
type JobResult struct {
    Checked        int               `json:"checked"`
    Changed        int               `json:"changed"`
    Summary        string            `json:"summary"`
    NextCursorTime string            `json:"next_cursor_time,omitempty"`
    NextCursorID   string            `json:"next_cursor_id,omitempty"`
    Alerts         []AlertNotice     `json:"alerts,omitempty"`
    Metadata       map[string]string `json:"metadata,omitempty"`
}

type Job interface {
    Name() string
    Interval() time.Duration
    Run(ctx context.Context, dryRun bool) (JobResult, error)
}
```

**Built-in Guarantees Provided by `scheduler.Runner`**:
1. **Single-Flight Overlap Guard**: A slow job never overlaps with itself.
2. **Per-Tick Traceability**: Every execution receives a fresh `X-Request-Id` (`job-<name>-<shortid>`).
3. **Automatic Freshness Watermark**: Every successful run updates `sync_cursors` (`job:<name>`), directly powering `xtwin doctor`'s `sync_freshness` check so stalled background jobs are surfaced immediately.
4. **Cooldown-Guarded Alerting**: Alerts emitted in `JobResult.Alerts` pass through SQLite `alert_cooldowns(alert_key, last_sent_at)` (default 12h cooldown) before notifying configured `owner_ids` via active `sdk.Channel`, preventing alert storms.
5. **First-Class CLI Control**: `xtwin job list` and `xtwin job run <name> [--dry-run]` execute any background job deterministically on demand.
6. **Extensible by Depth Users**: L3 Go SDK plugins can register custom `sdk.Job`s via `sdk.RegisterJob(...)`, and L2 Webhook/stdio triggers can run on the exact same schedule.

**Three Built-In Opt-In Jobs (Disabled by Default in `solo`, Configurable in `team`)**:

| Built-In Job | What It Does (0-Token) | Plugs Into |
|---|---|---|
| `forge_pr_reconciler` | Polls local tasks with `status = 'pr_open'` and `pr_number > 0` via the repo's configured `sdk.Forge` (**GitHub or GitCode**). When merged/closed: updates task to `merged`/`closed`, releases repo concurrency `slot`, syncs `sdk.Tracker`, emits audit + owner summary. | `store`, `sdk.Forge`, `sdk.Tracker`, `sdk.Channel` |
| `tracker_watcher` | Polls any `sdk.WatchableTracker` (e.g. `feishu_base`) using row-hash + `sync_cursors` dedup; emits canonical `sdk.Event{Kind: "tracker_row"}` into `kernel.Engine` when matching configured trigger statuses. | `sdk.WatchableTracker`, `kernel.Engine`, `store` |
| `health_watchdog` | Periodically runs `doctor.RunWithTools` (checking Channel auth/OAuth expiry hours, MCP servers, Webhook hooks, sync freshness) and emits cooldown-guarded `AlertNotice`s on `warning`/`danger`. | `doctor`, `alert_cooldowns`, `sdk.Channel` |

### Primitive 3: Interface-Segregated Channel & Tracker Extensions (`pkg/sdk`)

Keep core `sdk.Channel` and `sdk.Tracker` minimal; add optional capability interfaces in `pkg/sdk`:

1. **`sdk.InteractiveChannel`** (optional extension of `sdk.Channel`):
   - `SendApprovalCard(ctx, threadID, ApprovalCard) (messageRef string, err error)`
   - `UpdateCallbackCard(ctx, callbackToken, ActionOutcome) error`
2. **`sdk.WatchableTracker`** (optional extension of `sdk.Tracker`):
   - `PollRecords(ctx, limit int) ([]TrackerRecord, error)` (generic normalized records: `RecordID`, `Title`, `Status`, `URL`, `Fields`, `Hash`)
3. **Feishu Adapter Upgrade (`internal/adapters/feishu`)**:
   - Implements `sdk.InteractiveChannel` (Card 2.0 approval cards + `card.action.trigger` event parsing → `sdk.ActionEvent` + `UpdateCardByToken`).
   - Implements `sdk.WatchableTracker` (`base +record-list --format json` matrix normalization + row hashing).
   - Enhances `Channel.Health(ctx)` with structured OAuth `refreshExpiresAt` countdown (`warn_hours` configurable, default `48h`) and `event status` consumer count check.
   - Adds `SyncSlashCommands(ctx, cfg, dryRun)` dynamically driven by `cfg.Agents`, plus `FetchDoc` / `CreateDoc` helpers.

### Primitive 4: Multi-Workspace OS Service Supervision (`internal/service`)

Replace hardcoded single-tenant service definitions with a clean cross-platform supervisor generator:

- **macOS (`launchd`)**: Writes `~/Library/LaunchAgents/<label>.plist` (default label `io.xtwin.<workspace-name>`, configurable via `workspace.service_label`) invoking `<abs-xtwin-bin> serve --workspace <abs-workspace-dir>` with `KeepAlive: true` and `RunAtLoad: true`.
- **Linux (`systemd`)**: Writes `~/.config/systemd/user/<label>.service` (`Restart=on-failure`, `RestartSec=5`).
- **CLI Commands**:
  - `xtwin service install [--dry-run] [--load]` — renders (and optionally registers/starts) the OS service definition.
  - `xtwin service status` — queries OS service manager state (`launchctl print` / `systemctl --user status`) cleanly.
  - `xtwin service uninstall` — unloads and removes only this workspace's service file.
- **Multi-Workspace Coexistence**: Running `xtwin service install --workspace ~/personal-twin` and `xtwin service install --workspace ~/team-hub` produces two completely isolated daemons (`io.xtwin.personal-twin` and `io.xtwin.team-hub`) with separate SQLite DBs, logs, and credentials.

---

## 4. Zero-Downtime Cutover Plan (Legacy Bridge → `xtwin`)

When migrating an existing Feishu bot that enforces a single active WebSocket Event Bus per `app_id` (`online_instance_cnt <= 1`), follow a strict 3-step switchover (never run two consumers for the same `app_id` simultaneously):

1. **Shadow Verification (Current Live Bot Untouched)**:
   - Run `xtwin doctor`, `xtwin job run forge_pr_reconciler --dry-run`, `xtwin job run tracker_watcher --dry-run`, `xtwin job run health_watchdog --dry-run`, and `xtwin service install --dry-run` against your external workspace directory.
2. **Controlled Cutover (Operator-Triggered)**:
   - Stop the legacy daemon cleanly (`launchctl bootout ...` or `systemctl --user stop ...`) so the IM event bus releases its WebSocket slot.
   - Run `xtwin service install --workspace <workspace-dir> --load` to launch `io.xtwin.<workspace>`.
   - Verify active event consumers and run a live smoke test.
3. **Instant Rollback (If Needed)**:
   - Run `xtwin service uninstall --workspace <workspace-dir>` and re-bootstrap the legacy daemon.

---

## 5. Implementation Phases

1. **Step A — Store & SDK Contracts**: Add `approvals` & `alert_cooldowns` tables + `tasks` PR/repo fields in `internal/store`; add `sdk.Job`, `sdk.InteractiveChannel`, `sdk.WatchableTracker`, `sdk.ActionEvent`, and `sdk.RegisterJob` in `pkg/sdk`.
2. **Step B — Kernel Approval State Machine & Scheduler**: Implement `internal/kernel/approval.go`, `internal/scheduler/runner.go`, and built-in jobs (`forge_pr_reconciler`, `tracker_watcher`, `health_watchdog`) with full `-race` unit tests.
3. **Step C — Feishu Adapter Full Capabilities**: Implement `sdk.InteractiveChannel` (approval card + `card.action.trigger` + `UpdateCardByToken`), `sdk.WatchableTracker`, OAuth expiry health calculation, and dynamic `SyncSlashCommands`.
4. **Step D — `xtwin serve` Integration, `xtwin approval` / `xtwin job` / `xtwin service` CLI**: Wire scheduler & interactive callbacks into `xtwin serve`, add cross-platform `launchd`/`systemd` installer, and verify shadow `--dry-run` regression against external team workspaces.
