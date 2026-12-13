# RFC-003: 直连 Pi 与 Oh-My-Pi（`omp`）Executor 及按 Agent 路由

- **Status**: Implemented（Phase 1 `--mode json` 基线）
- **Depends On**: [RFC-001: 微内核与非侵入式插件架构](RFC-001-microkernel-and-plugins.md), [RFC-002: 运行时控制环](RFC-002-runtime-control-loop.md)
- **Scope**: 无需依赖 Orca 或 Multica，即可实现与 `pi`（`@earendil-works/pi-coding-agent`）及 `oh-my-pi`（`omp`）的无头直连集成，同时完整保留 XTwin 轻量内置 `openai` / `cli` Executor、预算护栏、安全围栏隔离以及以 SQLite 为唯一真源的不变量。

---

## 1. 动机

此前，XTwin 的执行后端处于两个极端：
1. **内置轻量级后端（`openai`、`cli`）**：零重型依赖，但 `openai` 仅支持有界 HTTP MCP 工具调用，而 `cli` 是无状态的 `stdin -> stdout` 管道，缺少 `SOUL.md` 注入、会话连续性、工作目录绑定与 Token 计量能力。
2. **外部编排器（`orca`、`multica`）**：功能丰富，但依赖外部桌面端、守护进程或 SaaS 基础设施，不适合无头 Linux 服务器、容器环境或轻量级 `solo` / `rd-team` 工作区。

直接支持 `pi` 与 `omp` 可以通过单个具备方言感知能力的适配器（`internal/adapters/pi`）弥合这一差距，并支持按 Agent 混合路由（例如 `triage` 走 `openai`，`backend-dev` 走 `pi`）。

---

## 2. 架构

```mermaid
flowchart TD
    IM["IM / CLI / Trigger 事件"]
    K["内核: 路由 + 审批闸门 + 预算"]
    R["按 Agent 解析 Executor"]

    subgraph PiAdapter["internal/adapters/pi"]
        S["SQLite agent_sessions + Key 锁"]
        D["方言构造器 (pi vs omp)"]
        P["jsonRunner (--mode json)"]
        J["严格 LF JSONL 流解析器"]
        S --> D --> P --> J
    end

    OUT["DispatchResult (输出 + 用量)"]
    AUD["SQLite: usage_logs + audit_logs"]

    IM --> K --> R --> PiAdapter --> OUT --> AUD
```

### 核心设计决策

1. **Executor 解析优先级**：`agents.<name>.executor` 覆盖工作区默认值（`gate_state.executor_type` / `executor.type`），从而构建安全的混合工作区——只读分诊（triage）保留在 `openai` 上，工程专家角色则运行在 `pi` 上。
2. **统一适配器与显式方言（`auto` | `pi` | `omp`）**：
   - 两种方言共享 `--mode json`、`--append-system-prompt <tmpFile>`、`--session-dir`、`--tools` 以及 JSONL 事件流格式。
   - `pi` 通过 `--session-id <id>` 恢复会话，并支持 `--exclude-tools`。
   - `omp` 通过 `--resume <id>` 恢复会话，并传递 `--cwd`、`--no-title`、`--approval-mode`（在无头模式下默认设为 `yolo`，上游由 XTwin 审批闸门兜底防护）以及可选的 `--max-cost`。
3. **不可信输入与 `@file` 注入防御**：
   - `pi` 与 `omp` 会将位置参数 `@path` 解释为本地文件或图片附件。
   - XTwin **绝不**将不可信的用户文本作为 CLI 参数传递；经过围栏隔离的 `RenderedPrompt` 严格通过 `stdin` 管道传入，并在 `--` 之后配合固定的受信任指令。
   - `SOUL.md` / `MEMORY.md` / L1 `SKILL.md` 附加提示词会写入权限为 `0600` 的临时文件，通过 `--append-system-prompt` 传入，并在运行结束后立即删除。
4. **严格 LF 分帧与缓存感知成本核算**：
   - JSONL 解析器使用 `bufio.Reader.ReadBytes('\n')`，以支持大于 64KB 的工具载荷，并忽略 JSON 字符串内部包含的 Unicode 分隔符（`U+2028`/`U+2029`）。
   - Assistant 的 `message_end` 事件会聚合 `input`、`output`、`cacheRead`、`cacheWrite`、`totalTokens` 以及提供方上报的 `cost.total`（`UsageMetrics.CostUSD`），直接汇入 `usage_logs` 与 `BudgetConfig` 硬熔断检查。
5. **SQLite 会话持久化与 `/reset`**：
   - 增量表 `agent_sessions(session_key, executor, agent_name, session_id, cwd, turn_count, updated_at)` 将 `(channel, thread_id, agent_name)` 映射到 Pi/OMP 会话 ID，具备 TTL 过期、CWD 变更失效、按会话粒度的互斥锁串行化以及零 Token `/reset`（或 `/new`）清理能力。
6. **长时运行守护进程超时上限**：
   - `xtwin serve` 根据 `Config.EventTimeoutDuration()` 推导单事件超时时间（遵循 `executors.pi.timeout`，默认 `10m`），取代硬编码的 90 秒上限。

---

## 3. 配置示例

```yaml
executor:
  type: openai
  model: gpt-4o-mini

executors:
  pi:
    enabled: true
    cli_bin: omp            # pi | omp (or override with PI_CLI_COMMAND)
    dialect: auto           # auto | pi | omp
    mode: json
    session_ttl: 24h
    timeout: 10m
    approval_mode: yolo

agents:
  triage:
    route_prefix: /triage
    # 继承工作区默认值 (openai)
  backend-dev:
    executor: pi
    cwd: ./repos/backend
    tools: [read, grep, edit, write, bash] # 注：pi 还支持 find/ls；omp 使用 glob
    route_prefix: /api
```

---

## 4. Phase 2 路线图（`--mode rpc`）

适配器将子进程执行隔离在内部 `Runner` 接口之后。Phase 2 可新增 `rpcRunner`，管理受容量上限和 TTL 驱逐策略约束的 `--mode rpc` 子进程池，在不修改 `config.yaml` Schema 或 JSONL 事件解析器的前提下支持运行中 `steer` 追问与 `/abort` 取消。
