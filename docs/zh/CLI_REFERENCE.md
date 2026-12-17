# XTwin CLI 命令参考

本文档为全部 **29** 个 `xtwin` 顶层命令、全局标志、输出模式及退出码提供总览索引。如需完整的子命令参数表及多步骤工作流，请点击下方各领域指南链接。

---

## 领域指南

| 领域指南 | 涵盖命令 |
| :--- | :--- |
| [工作区生命周期与多工作区舰队](cli/lifecycle-fleet.md) | `init`, `workspace`, `hub`, `service`, `skill`, `version` |
| [运行时、渠道与 Web 控制台](cli/runtime-web.md) | `chat`, `serve`, `channel`, `web` |
| [治理、审批与成本控制](cli/governance-cost.md) | `gate`, `approval`, `usage`, `security` |
| [可靠性、诊断与路由](cli/reliability-diagnostics.md) | `doctor`, `why`, `audit`, `effect`, `deferred`, `admission`, `route`, `store` |
| [后台任务、任务协作、Forge 与知识库](cli/workforce-knowledge.md) | `job`, `task`, `forge`, `kb` |
| [扩展与远端节点](cli/extensions-node.md) | `plugin`, `mcp`, `node` |

---

## 全局标志与输出模式

每个 `xtwin` 命令均支持以下持久化全局标志：

| 标志 | 环境变量 | 默认值 | 说明 |
| :--- | :--- | :--- | :--- |
| `-w, --workspace <dir\|@alias>` | `XTWIN_WORKSPACE` | `.` | 目标工作区目录或 `~/.xtwin/workspaces.yaml` 中的 `@alias` |
| `-c, --config <path>` | — | — | 显式指定 `config.yaml` 路径（若存在 `config.local.yaml` 则叠加覆盖） |
| `-o, --format <mode>` | `XTWIN_FORMAT` | `auto` | 输出模式：`auto`（TTY 下为 `pretty`，管道中为 `json`）、`pretty` 或 `json` |
| `--detail` | — | `false` | 在 Pretty 模式下展开完整路径、时间戳、元数据与 `request_id` |
| `--no-color` | `NO_COLOR` | `false` | 禁用 Pretty 终端输出中的 ANSI 颜色 |
| `--server-url <url>` | — | — | 将支持的查询或控制操作转发至远端 XTwin Web API |
| `--request-id <id>` | — | auto | 在日志、钩子与审计记录中透传自定义 `X-Request-Id` |
| `--log-level <level>` | — | `info` | 结构化日志级别：`debug \| info \| warn \| error` |

> **TTY 感知输出**：交互式终端会自动输出彩色表格和摘要卡片；在管道和脚本（`| jq`、CI）中会自动输出结构化 JSON，也可随时通过 `-o json` 强制输出 JSON。

---

## 退出码

| 退出码 | 错误类别 | 典型触发条件 |
| :---: | :--- | :--- |
| `0` | `ok` | 命令执行成功 |
| `1` | `param_*`, `config_*`, `unauthorized`, `gate_blocked`, `hook_denied`, `budget_exceeded`, `doctor_failed`, `executor_failed`, `plugin_*`, `task_not_found`, `effect_rejected`, `internal_error` | 参数校验失败、`ALL_MANUAL` 闸门拦截、达到预算上限，或 `doctor` 出现 `danger` 检查项 |
| `2` | `security_high_risk`, `slot_locked`, `slot_mismatch`, `effect_uncertain`, `fingerprint_mismatch` | `security scan` 触发红线告警、并发锁冲突、Outbox 状态不确定，或审批目标漂移 |
| `3` | `store_corrupt` | 启动时或执行 `store restore` 时 SQLite 完整性校验失败 |

---

## 按领域划分的命令索引

### 1. 工作区生命周期与多工作区舰队
完整参数与工作流：[lifecycle-fleet.md](cli/lifecycle-fleet.md)

| 命令 | 核心子命令 | 用途 |
| :--- | :--- | :--- |
| [`xtwin init`](cli/lifecycle-fleet.md#xtwin-init) | — | 初始化 `solo`、`team` 或 `rd-team` 工作区脚手架 |
| [`xtwin workspace`](cli/lifecycle-fleet.md#xtwin-workspace) | `list`, `verify`, `publish`, `upgrade` | 发现宿主机工作区、校验契约并发布或升级 |
| [`xtwin hub`](cli/lifecycle-fleet.md#xtwin-hub) | `serve`, `login-url`, `token` | 启动或鉴权只读多工作区聚合台（Hub Console） |
| [`xtwin service`](cli/lifecycle-fleet.md#xtwin-service) | `install`, `ps`, `status`, `start`, `stop`, `restart`, `uninstall` | 管理按工作区隔离的 OS 守护进程托管（`launchd` / `systemd`） |
| [`xtwin skill`](cli/lifecycle-fleet.md#xtwin-skill) | `list`, `status`, `install`, `uninstall` | 安装或查看内置的 `xtwin-setup` 与 `xtwin-ops` 技能 |
| [`xtwin version`](cli/lifecycle-fleet.md#xtwin-version) | — | 输出 XTwin 二进制版本、Git commit 与 Go 构建元数据 |

### 2. 运行时、渠道与 Web 控制台
完整参数与工作流：[runtime-web.md](cli/runtime-web.md)

| 命令 | 核心子命令 | 用途 |
| :--- | :--- | :--- |
| [`xtwin chat`](cli/runtime-web.md#xtwin-chat) | — | 通过完整微内核流水线发送一条消息 |
| [`xtwin serve`](cli/runtime-web.md#xtwin-serve) | — | 运行统一守护进程（IM 渠道 + 0-Token 调度器 + `--web` 控制台） |
| [`xtwin channel`](cli/runtime-web.md#xtwin-channel) | `list`, `sync-commands`, `broadcast` | 检查渠道健康状态、同步斜杠菜单或发送钉钉广播 |
| [`xtwin web`](cli/runtime-web.md#xtwin-web) | `login-url`, `token` | 签发 30 秒一次性 Web 控制台登录 URL 并查看 Bearer Token |

### 3. 治理、审批与成本控制
完整参数与工作流：[governance-cost.md](cli/governance-cost.md)

| 命令 | 核心子命令 | 用途 |
| :--- | :--- | :--- |
| [`xtwin gate`](cli/governance-cost.md#xtwin-gate) | `status`, `set`, `pause`, `resume` | 切换审批闸门模式并触发紧急派发暂停 |
| [`xtwin approval`](cli/governance-cost.md#xtwin-approval) | `list`, `create`, `decide`, `approve`, `defer`, `reject` | 管理跨渠道一致的人工介入（Human-in-the-Loop）审批 |
| [`xtwin usage`](cli/governance-cost.md#xtwin-usage) | `summary`, `recommend`, `catalog`, `probe` | 追踪月度花费、模拟低成本模型并运行 T0–T4 探针 |
| [`xtwin security`](cli/governance-cost.md#xtwin-security) | `scan` | 对插件与技能包执行三阶段静态扫描 + 降噪 + 可选 LLM 审计 |

### 4. 可靠性、诊断与路由
完整参数与工作流：[reliability-diagnostics.md](cli/reliability-diagnostics.md)

| 命令 | 核心子命令 | 用途 |
| :--- | :--- | :--- |
| [`xtwin doctor`](cli/reliability-diagnostics.md#xtwin-doctor) | — | 对配置、SQLite、预算、知识库与 MCP 运行可操作的健康检查 |
| [`xtwin why`](cli/reliability-diagnostics.md#xtwin-why) | — | 按时间线追踪跨 `request_id`、任务与副作用的完整因果链 |
| [`xtwin audit`](cli/reliability-diagnostics.md#xtwin-audit) | `list` | 查询不可变的本地写操作与执行审计日志 |
| [`xtwin effect`](cli/reliability-diagnostics.md#xtwin-effect) | `list`, `reconcile` | 检查 Outbox 副作用并对 `running`/`unknown` 条目进行对账 |
| [`xtwin deferred`](cli/reliability-diagnostics.md#xtwin-deferred) | `list`, `replay` | 查看并按 FIFO 顺序重放延迟入站事件 |
| [`xtwin admission`](cli/reliability-diagnostics.md#xtwin-admission) | `test` | 离线零 Token 预览阶段 1 噪声过滤与路由判定 |
| [`xtwin route`](cli/reliability-diagnostics.md#xtwin-route) | `eval`, `eval capture` | 评测路由准确率并导出脱敏后的黄金测试夹具 |
| [`xtwin store`](cli/reliability-diagnostics.md#xtwin-store) | `backup`, `restore` | 创建在线 `VACUUM INTO` 备份及带完整性校验的恢复 |

### 5. 后台任务、任务协作、Forge 与知识库
完整参数与工作流：[workforce-knowledge.md](cli/workforce-knowledge.md)

| 命令 | 核心子命令 | 用途 |
| :--- | :--- | :--- |
| [`xtwin job`](cli/workforce-knowledge.md#xtwin-job) | `list`, `run`, `schedule`, `scheduled`, `cancel` | 管理 0-Token 后台任务与一次性定时动作 |
| [`xtwin task`](cli/workforce-knowledge.md#xtwin-task) | `create`, `list`, `update`, `slot-acquire`, `slot-release`, `review-inspect`, `review` | 管理 SQLite 任务、并发锁与独立评审结论 |
| [`xtwin forge`](cli/workforce-knowledge.md#xtwin-forge) | `check-branch`, `pr list`, `pr create`, `pr inspect` | 校验分支并操作 GitHub / GitCode / GitLab 的 PR/MR |
| [`xtwin kb`](cli/workforce-knowledge.md#xtwin-kb) | `sync`, `search`, `lint`, `index`, `drafts`, `draft-from-task`, `promote`, `supersede`, `archive`, `graduate` | 同步、混合检索、体检并治理 Markdown / Obsidian / Git 知识库 |

### 6. 扩展与远端节点
完整参数与工作流：[extensions-node.md](cli/extensions-node.md)

| 命令 | 核心子命令 | 用途 |
| :--- | :--- | :--- |
| [`xtwin plugin`](cli/extensions-node.md#xtwin-plugin) | `list`, `check`, `lock`, `verify`, `rollback` | 查看、健康检查、完整性锁定并回滚插件 |
| [`xtwin mcp`](cli/extensions-node.md#xtwin-mcp) | `list`, `call`, `serve` | 列出、测试调用并提供内置与工作区 MCP 工具服务 |
| [`xtwin sync`](cli/extensions-node.md#xtwin-sync) | `plan`, `apply`, `verify-drift` | 将清单声明字段同步到 `target_plugin` 编排器并校验漂移 |
| [`xtwin node`](cli/extensions-node.md#xtwin-node) | — | 运行受限的 `stdio` 或 Unix Socket 远端节点 RPC 宿主 |
