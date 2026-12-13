# RFC-002: 运行时控制环、渠道无关审批与 OS 进程托管

- **Status**: Implemented（v0.3 控制环基线）
- **Depends On**: [RFC-001: 微内核与非侵入式插件架构](RFC-001-microkernel-and-plugins.md)
- **Scope**: 将人机协同审批（Human-in-the-loop）、0-Token 后台对账/监听/看门狗（Reconciler / Watcher / Watchdog）以及 OS 守护进程托管统一抽象进 XTwin 微内核，且不向核心包泄漏 Feishu、GitCode 或任何租户假设。

---

## 1. 为什么不能直接移植旧版处理器？

直接将旧版桥接处理器（`handle_card`、`reconcile`、`tablewatch`、`watchdog`、`setup`）复制到 XTwin 会引发四项架构倒退：

1. **渠道锁定**：在审批处理器中硬编码 Feishu Card 2.0 回调 JSON，会导致 CLI、Slack、Telegram、DingTalk 或 Web UI 无法共享同一套人工审批闸门。
2. **零散后台循环**：在没有统一调度器的情况下各自启动 `time.Ticker` goroutine，会失去重叠执行保护、`X-Request-Id` 链路关联、同步新鲜度追踪、告警冷却以及手动 CLI 演练（dry-run）能力。
3. **租户状态字符串泄漏**：在 Go 代码中硬编码业务域字符串（例如中文工作流状态或特定机器人名称如 `zx-pm`），会破坏 XTwin 零租户硬编码的核心不变量。
4. **单租户守护进程冲突**：硬编码单个 `launchd` plist 标签，会阻止在同一台主机上同时运行个人 `solo` 分身与一个或多个企业 `team` 工作区。

---

## 2. 目标运行时控制环架构

```mermaid
flowchart TD
    subgraph Inbound["入站平面 (零内核耦合)"]
        I1["ServeableChannel (Feishu / Slack / CLI)"]
        I2["InteractiveChannel (卡片按钮 / 交互动作)"]
        I3["0-Token Scheduler (Jobs: Reconcile / Watch / Watchdog)"]
        I1 ~~~ I2 ~~~ I3
    end

    subgraph Kernel["XTwin 运行时内核 (Pure Go + SQLite)"]
        K1["统一事件与动作信封 + 去重"]
        K2["审批状态机 (pending -> approved/deferred/rejected)"]
        K3["Job Runner + 同步游标 + 告警冷却"]
        K4["不可变审计日志 + Hook 生命周期"]
        K1 --> K2 --> K3 --> K4
    end

    subgraph Outbound["可插拔执行与外部投影"]
        O1["Executor (echo / openai+MCP / cli / multica / orca)"]
        O2["Forge (GitHub / GitCode) & Tracker (Feishu Base / Linear)"]
        O3["OS 进程托管 (launchd / systemd: io.xtwin.<ws>)"]
        O1 ~~~ O2 ~~~ O3
    end

    Inbound --> Kernel --> Outbound
```

---

## 3. 四大架构原语

### 原语 1：渠道无关的审批状态机

每一项受控操作——无论是 `ALL_MANUAL` 任务派发、`DM_DRAFT` 回复确认，还是敏感的个人分身动作——都会成为持久化在 SQLite（`approvals` 表）中的一条 **`ApprovalRequest`**：

| 列名 | 用途 |
|---|---|
| `id` | 工作区作用域内单调递增 ID（如 `APR-001`） |
| `kind` | `task_dispatch` \| `draft_reply` \| `tool_approval` \| `custom` |
| `status` | 规范状态：`pending` → `approved` \| `deferred` \| `rejected` \| `expired` |
| `target_agent` | 审批通过后触发的 Agent 或协调者角色（如 `roles.coordinator`） |
| `subject` | 展示在交互卡片或 CLI 中的人类可读摘要 |
| `payload_json` | 结构化业务上下文（任务 ID、提示词、来源元数据） |
| `channel` / `thread_id` / `external_ref` | 来源渠道以及交互消息/卡片引用 |
| `decided_by` / `decided_at` | 执行审批的白名单操作人与 UTC 时间戳 |
| `request_id` | 端到端 `X-Request-Id` 链路追踪关联标识 |

**核心保障**：
- **原子幂等性**：状态流转通过 SQLite `UPDATE ... WHERE id = ? AND status = 'pending'` 条件更新原子执行。连击 Feishu 卡片按钮或重放 Webhook 回调绝不会触发重复派发。
- **渠道无关性**：任意交互界面均可将用户点击转换为 `sdk.ActionEvent{ApprovalID, Action, ActorID, CallbackToken}`。即使**未配置任何 IM 渠道**，个人用户也能通过 `xtwin approval list|approve|defer|reject` 查看并审批请求。
- **优雅降级**：实现可选接口 `sdk.InteractiveChannel` 的渠道会渲染富交互卡片并就地更新；仅实现基础 `sdk.Channel` 的渠道则会收到包含 `APR-xxx` 引用的格式化文本提示。

### 原语 2：统一 0-Token 后台调度器（`internal/scheduler` + `sdk.Job`）

XTwin 不在 `serve` 中散落各处的 ticker goroutine，而是引入了由 `internal/scheduler` 统一托管的轻量 `sdk.Job` 接口：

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

**`scheduler.Runner` 提供的内置保障**：
1. **单飞重叠保护（Single-Flight Overlap Guard）**：执行较慢的任务绝不会与自身并发重叠运行。
2. **单次触发可追踪性**：每次执行都会分配全新的 `X-Request-Id`（`job-<name>-<shortid>`）。
3. **自动新鲜度水位线**：每次成功运行都会更新 `sync_cursors`（`job:<name>`），直接驱动 `xtwin doctor` 的 `sync_freshness` 检查，确保停滞的后台任务能够被立即暴露。
4. **冷却保护的告警机制**：`JobResult.Alerts` 发出的告警在通过活跃 `sdk.Channel` 通知配置的 `owner_ids` 之前，会先经过 SQLite `alert_cooldowns(alert_key, last_sent_at)` 检查（默认冷却 12 小时），防止告警风暴。
5. **一等 CLI 控制**：`xtwin job list` 和 `xtwin job run <name> [--dry-run]` 支持随时以确定性方式按需触发任意后台任务。
6. **面向深度用户的可扩展性**：L3 Go SDK 插件可通过 `sdk.RegisterJob(...)` 注册自定义 `sdk.Job`，L2 Webhook/stdio 触发器也能以完全相同的调度周期运行。

**三个内置可选任务（`solo` 默认禁用，`team` 可按需配置开启）**：

| 内置任务 | 作用（0-Token） | 接入组件 |
|---|---|---|
| `forge_pr_reconciler` | 通过代码仓库配置的 `sdk.Forge`（**GitHub 或 GitCode**）轮询本地处于 `status = 'pr_open'` 且 `pr_number > 0` 的任务。当 PR 合并或关闭时：更新任务为 `merged`/`closed`、释放仓库并发 `slot`、同步 `sdk.Tracker`，并写入审计日志与 Owner 摘要。 | `store`、`sdk.Forge`、`sdk.Tracker`、`sdk.Channel` |
| `tracker_watcher` | 使用行哈希（row-hash）+ `sync_cursors` 去重机制轮询任意 `sdk.WatchableTracker`（如 `feishu_base`）；命中配置的触发状态时，向 `kernel.Engine` 发出标准 `sdk.Event{Kind: "tracker_row"}`。 | `sdk.WatchableTracker`、`kernel.Engine`、`store` |
| `health_watchdog` | 周期性执行 `doctor.RunWithTools`（检查 Channel 鉴权/OAuth 剩余过期小时数、MCP 服务器、Webhook Hook、同步新鲜度），并在出现 `warning`/`danger` 时发出受冷却保护的 `AlertNotice`。 | `doctor`、`alert_cooldowns`、`sdk.Channel` |

### 原语 3：接口隔离的 Channel 与 Tracker 扩展（`pkg/sdk`）

保持核心 `sdk.Channel` 与 `sdk.Tracker` 最小化，在 `pkg/sdk` 中追加可选能力接口：

1. **`sdk.InteractiveChannel`**（`sdk.Channel` 的可选扩展）：
   - `SendApprovalCard(ctx, threadID, ApprovalCard) (messageRef string, err error)`
   - `UpdateCallbackCard(ctx, callbackToken, ActionOutcome) error`
2. **`sdk.WatchableTracker`**（`sdk.Tracker` 的可选扩展）：
   - `PollRecords(ctx, limit int) ([]TrackerRecord, error)`（通用归一化记录：`RecordID`、`Title`、`Status`、`URL`、`Fields`、`Hash`）
3. **Feishu 适配器升级（`internal/adapters/feishu`）**：
   - 实现 `sdk.InteractiveChannel`（Card 2.0 审批卡片 + `card.action.trigger` 事件解析 → `sdk.ActionEvent` + `UpdateCardByToken`）。
   - 实现 `sdk.WatchableTracker`（`base +record-list --format json` 矩阵归一化 + 行哈希）。
   - 增强 `Channel.Health(ctx)`，支持结构化 OAuth `refreshExpiresAt` 倒计时（`warn_hours` 可配置，默认 `48h`）及 `event status` 消费者数量检查。
   - 新增由 `cfg.Agents` 动态驱动的 `SyncSlashCommands(ctx, cfg, dryRun)`，以及 `FetchDoc` / `CreateDoc` 辅助方法。

### 原语 4：多工作区 OS 服务托管（`internal/service`）

使用干净的跨平台守护进程生成器替代硬编码的单租户服务定义：

- **macOS（`launchd`）**：写入 `~/Library/LaunchAgents/<label>.plist`（默认标签为 `io.xtwin.<workspace-name>`，可通过 `workspace.service_label` 配置），以 `KeepAlive: true` 和 `RunAtLoad: true` 调用 `<abs-xtwin-bin> serve --workspace <abs-workspace-dir>`。
- **Linux（`systemd`）**：写入 `~/.config/systemd/user/<label>.service`（`Restart=on-failure`、`RestartSec=5`）。
- **CLI 命令**：
  - `xtwin service install [--dry-run] [--load]` — 渲染（并可选注册/启动）OS 服务定义。
  - `xtwin service status` — 清晰查询 OS 服务管理器状态（`launchctl print` / `systemctl --user status`）。
  - `xtwin service uninstall` — 仅卸载并移除当前工作区的服务文件。
- **多工作区共存**：分别运行 `xtwin service install --workspace ~/personal-twin` 与 `xtwin service install --workspace ~/team-hub`，将生成两个完全隔离的守护进程（`io.xtwin.personal-twin` 与 `io.xtwin.team-hub`），各自拥有独立的 SQLite 数据库、日志与凭证。

---

## 4. 零停机切换方案（旧版桥接服务 → `xtwin`）

当迁移一个对每个 `app_id` 强制限制单条活跃 WebSocket 事件总线（`online_instance_cnt <= 1`）的现有 Feishu 机器人时，请严格遵循以下 3 步切换流程（绝不同时为同一个 `app_id` 运行两个消费者）：

1. **影子验证（保持线上旧机器人不受影响）**：
   - 针对外部工作区目录运行 `xtwin doctor`、`xtwin job run forge_pr_reconciler --dry-run`、`xtwin job run tracker_watcher --dry-run`、`xtwin job run health_watchdog --dry-run` 以及 `xtwin service install --dry-run`。
2. **受控切换（由运维人员触发）**：
   - 干净停止旧版守护进程（`launchctl bootout ...` 或 `systemctl --user stop ...`），使 IM 事件总线释放其 WebSocket 槽位。
   - 运行 `xtwin service install --workspace <workspace-dir> --load` 启动 `io.xtwin.<workspace>`。
   - 核验活跃事件消费者状态并执行线上冒烟测试。
3. **即时回滚（如有需要）**：
   - 运行 `xtwin service uninstall --workspace <workspace-dir>` 并重新拉起旧版守护进程。

---

## 5. 实施阶段

1. **Step A — 存储与 SDK 契约**：在 `internal/store` 中新增 `approvals` 与 `alert_cooldowns` 表及 `tasks` 的 PR/仓库字段；在 `pkg/sdk` 中新增 `sdk.Job`、`sdk.InteractiveChannel`、`sdk.WatchableTracker`、`sdk.ActionEvent` 与 `sdk.RegisterJob`。
2. **Step B — 内核审批状态机与调度器**：实现 `internal/kernel/approval.go`、`internal/scheduler/runner.go` 及内置任务（`forge_pr_reconciler`、`tracker_watcher`、`health_watchdog`），配套完整的 `-race` 单元测试。
3. **Step C — Feishu 适配器完整能力**：实现 `sdk.InteractiveChannel`（审批卡片 + `card.action.trigger` + `UpdateCardByToken`）、`sdk.WatchableTracker`、OAuth 过期健康度计算以及动态 `SyncSlashCommands`。
4. **Step D — `xtwin serve` 集成、`xtwin approval` / `xtwin job` / `xtwin service` CLI**：将调度器与交互式回调接入 `xtwin serve`，新增跨平台 `launchd`/`systemd` 安装器，并针对外部团队工作区完成影子 `--dry-run` 回归验证。
