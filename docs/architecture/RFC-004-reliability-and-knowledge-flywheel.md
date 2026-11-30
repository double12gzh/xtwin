# RFC-004: 生产级可靠性内核与通用知识记忆飞轮

- **Status**: Implemented（Phase A–E 生产可靠性与通用知识引擎基线）
- **Depends On**:
  - [RFC-001: Microkernel & Non-Invasive Plugin Architecture](RFC-001-microkernel-and-plugins.md)
  - [RFC-002: Runtime Control Loop, Channel-Agnostic Approvals & OS Supervision](RFC-002-runtime-control-loop.md)
  - [RFC-003: Pi Executor](RFC-003-pi-executor.md)
- **Scope**: 将**第 1 层（生产可靠性与纵深安全底座）**与**第 2 层（通用长期知识记忆与治理飞轮）**内化为 XTwin 的原生通用能力，在不破坏「纯 Go 单二进制（`CGO_ENABLED=0`）+ 5 分钟 `solo` 零中间件体验 + 3 层非侵入插件」原则的前提下，让 XTwin 具备 7×24 生产无人值守可靠性与“越用越懂你”的长期记忆能力。

---

## 1. 背景、目标与明确边界

XTwin 当前已经具备微内核事件管线、原子审批流、0-Token 后台调度器、预算硬熔断、3 阶段插件安全扫描以及 L1/L2/L3 + MCP 插件体系。但在走向真实高频个人分身和企业 7×24 生产群聊时，还存在两类核心短板：

1. **生产级防事故能力不足（第 1 层）**：
   - 事件去重仅停留在内存 `IdempotencyCache(2000)`，进程重启即丢失；
   - 外部写操作（发群消息、建 PR/MR、同步外部 Tracker、写回知识库）缺乏 Outbox 副作用账本，超时闪断时难以区分“确定失败”与“状态未知”，容易重复刷屏或重复建单；
   - 审批流尚未绑定目标指纹（`target_fingerprint`），存在审批通过后目标参数漂移风险；
   - 进入付费 LLM Executor 前缺少低成本确定性噪声快筛与路由级 `observe` 影子模式；
   - Web 控制面、GitLab Forge、推理模型 `<think>` 响应与钉钉 `dws` 适配器仍需补齐实战加固。
2. **缺少“数字分身长期大脑”（第 2 层）**：
   - 目前仅依赖静态 `SOUL.md` / `SKILL.md` 与短期会话记录，缺乏面向本地 Markdown / Obsidian Vault / Git 知识库的增量索引、混合检索、自动上下文注入以及“带人工审批闸门”的知识沉淀闭环。

### 1.1 明确不做的事（Non-Goals & 架构红线）

严格遵守 `.agents/rules/architecture-rules.md` 的核心不变量：

| 明确拒绝 | 原因 |
|---|---|
| 强制引入 PostgreSQL / Redis / Docker Compose 作为运行前提 | 必须守住 `solo` 模式纯 Go 单二进制 + 内嵌 SQLite、5 分钟零中间件启动底线 |
| 在微内核硬编码特定研发业务流（13 态排障流、Zadig/Prometheus 发版观察、公司专有命令） | 垂直业务流应作为 L1/L2/L3 插件或独立发行版外置，绝不污染 `internal/kernel` |
| 将人类知识文档锁进 SQLite 黑盒，或对 Git 知识库使用 `git push --force` | 纯 Markdown 文件永远是人类权威真源；SQLite 仅存可重建索引与遥测 |
| 在数据库事务内执行任何外部 HTTP / CLI / SSH / Git / Embedding 网络 I/O | 防止 SQLite 写锁阻塞与半提交幽灵状态；严格执行“短事务预留 → 事务外 I/O → 短事务核销” |
| 对 `running` / `unknown` 副作用执行自动重试，或由清理任务自动删除非终态记录 | 防止群刷屏、重复建 PR、重复写回；不确定态必须带 `evidence` 人工核销 |
| 绕过人工审批将自动沉淀的知识草稿直接覆盖正式知识目录或活跃 `SKILL.md` | 所有自动沉淀先落草稿区（`status: draft`），复用 XTwin 审批状态机核准后晋升 |

---

## 2. 总体架构蓝图

```mermaid
flowchart TD
    subgraph IN["入站平面 (IM / CLI / Tracker / Webhook)"]
        I1["ServeableChannel + EventEnricher"]
        I2["0-Token Scheduler Jobs"]
        I1 ~~~ I2
    end

    subgraph L1["第 1 层: 生产可靠性与安全内核 (Pure Go + SQLite)"]
        R1["持久化去重 (inbound_dedup)<br/>+ Stage-1 确定性快筛 + observe 影子模式"]
        R2["可短路 Hook + 路由 + 指纹审批闸门<br/>(approvals.target_fingerprint)"]
        R3["Outbox 副作用账本 (effects)<br/>+ 故障暂存重放 (deferred_events)"]
        R1 --> R2 --> R3
    end

    subgraph L2["第 2 层: 通用知识与记忆飞轮 (internal/knowledge)"]
        K1["VaultProvider 双模抽象<br/>Mode A 本地/Obsidian | Mode B Git Worktree"]
        K2["纯 Go 混合检索引擎 (Fail-Open)<br/>CJK+ASCII FTS5 + 精确标识 + 可选向量 RRF"]
        K3["三大消费出口: Pre-Dispatch 注入<br/>/ 内置 kb MCP 工具 / 审批制草稿沉淀"]
        K1 --> K2 --> K3
    end

    subgraph OUT["加固外设与控制面"]
        O1["Executor (strip think) + Forge (GitHub/GitCode/GitLab 防注入)"]
        O2["DingTalk dws 加固 + Embedded Web (CSRF/票据/metrics)"]
        O1 ~~~ O2
    end

    IN --> L1
    L1 --> L2
    L2 --> OUT
```

---

## 3. 第 1 层设计：生产可靠性与安全底座

### 3.1 持久化入站去重、Outbox 副作用账本与故障暂存队列

#### 3.1.1 副作用状态机与事务边界铁律

所有对外部世界产生不可逆或可观测影响的动作（发送群/私聊消息、创建 PR/MR、写外部 Tracker、Git 写回知识库），均通过统一封装 `kernel.EffectRunner` 执行，严格遵守三段式边界：

1. **短事务预留（Reserve）**：按 `(effect_kind, idempotency_key)` 插入或校验 `effects` 记录，原子置为 `running` 并递增 `attempt_count`；
   - 若记录已是 `succeeded`：幂等短路，直接返回缓存 `result_json`；
   - 若记录已是 `running` 或 `unknown`：**立即拒绝再次执行**，返回 `errcode.ErrEffectUncertain`（严禁自动重放）；
   - 若记录曾是 `dropped`：仅在显式允许且 `attempt_count < max_attempts` 时重新预留，并将旧失败摘要追加到 `prior_dropped_audit`。
2. **事务外执行（Execute Outside TX）**：在不持有任何 SQLite 事务锁的情况下调用外部 HTTP/CLI/Git。
3. **短事务核销（Finalize）**：
   - 成功 → `succeeded` + 写入 `result_json`；
   - 明确确定性拒绝（如参数校验失败、HTTP 400/403/422、业务明确未生效，包装为 `errcode.ErrEffectRejected`）→ `dropped`；
   - 网络超时、连接断开、进程崩溃、HTTP 5xx 或无法证明是否已落地（默认保守策略，或显式 `errcode.ErrEffectUncertain`）→ `unknown`。

#### 3.1.2 人工核销与清理不可妥协规则

- **人工核销**：通过 `xtwin effect reconcile <effect-id> --to succeeded|dropped --evidence "<非空证据>"` 或 Web Console 核销，写入 `reconcile_evidence`、`reconciled_by`（稳定操作人 ID）及审计日志。
- **数据保留剪枝（`data_retention_pruner` 0-Token Job）**：按配置天数清理 `inbound_dedup`、已重放/过期的 `deferred_events` 与终态 `effects`（`succeeded`/`dropped`），**不可变 `audit_logs` 默认永久保留**，且 `effects` 清理 SQL `WHERE` 条件**硬编码永久排除 `status IN ('running', 'unknown')`**。

#### 3.1.3 故障暂存重放队列（`deferred_events`）

当入站阶段需要查询外部只读状态（如检查某 Tracker/Forge 是否已有活跃任务防重复建单）但远端短暂不可达时，**绝不盲目创建重复任务**，而是将标准化 `sdk.Event` 序列化写入 `deferred_events`（默认 TTL 24h，队列上限 200 条）。内置 0-Token Job `deferred_replayer` 探测远端恢复后按 `created_at ASC` 顺序重放并标记 `replayed_at`。

#### 3.1.4 新增 Error Codes（`pkg/errcode/errcode.go`）

延续现有 `4xxx` 状态/锁错误码段：

```go
var (
	ErrEffectRejected      = &ErrCode{Code: 4004, Category: "effect_rejected", Msg: "external side effect was deterministically rejected", ExitCode: 1}
	ErrEffectUncertain     = &ErrCode{Code: 4005, Category: "effect_uncertain", Msg: "external side effect outcome is uncertain; manual reconciliation required", ActionHint: "inspect via 'xtwin effect list --status uncertain' and reconcile with evidence", ExitCode: 2}
	ErrFingerprintMismatch = &ErrCode{Code: 4006, Category: "fingerprint_mismatch", Msg: "approval target fingerprint no longer matches current execution target", ActionHint: "request a fresh approval for the updated target", ExitCode: 2}
)
```

#### 3.1.5 增量 SQLite DDL（`internal/store/effects.go`，幂等可重入）

```sql
-- 1. 持久化入站事件去重（替代纯内存 LRU，重启不丢）
CREATE TABLE IF NOT EXISTS inbound_dedup (
	dedup_key TEXT PRIMARY KEY,          -- "<channel>:<event_id>"
	channel TEXT NOT NULL,
	event_id TEXT NOT NULL,
	decision TEXT NOT NULL DEFAULT '',
	expires_at TEXT NOT NULL,
	created_at TEXT NOT NULL
);
CREATE INDEX IF NOT EXISTS idx_inbound_dedup_exp ON inbound_dedup(expires_at);

-- 2. 通用副作用 Outbox 账本
CREATE TABLE IF NOT EXISTS effects (
	id TEXT PRIMARY KEY,                 -- EFF-<short-uuid>
	effect_kind TEXT NOT NULL,           -- 'channel.send' | 'forge.create_pr' | 'tracker.sync' | 'kb.git_publish' | ...
	idempotency_key TEXT NOT NULL,
	status TEXT NOT NULL CHECK (status IN ('pending', 'running', 'succeeded', 'unknown', 'dropped')),
	max_attempts INTEGER NOT NULL DEFAULT 1,
	attempt_count INTEGER NOT NULL DEFAULT 0,
	payload_json TEXT NOT NULL DEFAULT '{}',
	result_json TEXT NOT NULL DEFAULT '',
	prior_dropped_audit TEXT NOT NULL DEFAULT '[]',
	reconcile_evidence TEXT NOT NULL DEFAULT '',
	reconciled_by TEXT NOT NULL DEFAULT '',
	request_id TEXT NOT NULL DEFAULT '',
	created_at TEXT NOT NULL,
	updated_at TEXT NOT NULL,
	UNIQUE (effect_kind, idempotency_key)
);
CREATE INDEX IF NOT EXISTS idx_effects_uncertain ON effects(status, updated_at) WHERE status IN ('running', 'unknown');

-- 3. 远端只读依赖短暂不可达时的防重开暂存队列
CREATE TABLE IF NOT EXISTS deferred_events (
	id TEXT PRIMARY KEY,
	source TEXT NOT NULL,
	external_event_id TEXT NOT NULL,
	event_json TEXT NOT NULL,
	defer_reason TEXT NOT NULL,
	attempts INTEGER NOT NULL DEFAULT 0,
	expires_at TEXT NOT NULL,
	replayed_at TEXT NOT NULL DEFAULT '',
	created_at TEXT NOT NULL,
	UNIQUE (source, external_event_id)
);
CREATE INDEX IF NOT EXISTS idx_deferred_pending ON deferred_events(created_at ASC) WHERE replayed_at = '';
```

---

### 3.2 审批目标指纹（Target Fingerprint）与稳定身份约束

在 [internal/store/approvals.go](file:///Users/jeffreyguan/Documents/code/xtwin/internal/store/approvals.go) 与 [internal/kernel/approval.go](file:///Users/jeffreyguan/Documents/code/xtwin/internal/kernel/approval.go) 上做最小增量升级：

1. **增量字段**：通过现有 `ensureColumn` 为 `approvals` 表新增 `target_fingerprint TEXT NOT NULL DEFAULT ''`。
2. **指纹计算（确定性 SHA-256）**：
   - `ComputeTargetFingerprint(kind, targetAgent string, payload ApprovalPayload) string`
   - 归一化串联：`kind | target_agent | task_id | source_chat_id | file_token | comment_id | repo | branch | sha256(prompt/draft_reply)`，输出 16 字节 hex 摘要。
3. **核销强校验**：
   - `HandleAction` 接受可选的 `act.Metadata["expected_fingerprint"]`（若调用方或重新查询目标状态提供了当前指纹），与数据库内 `apr.TargetFingerprint` 恒定时间比对；不一致时拒绝流转并返回 `ErrFingerprintMismatch`，记录审计。
   - 当执行 `task_dispatch` / `send_draft_reply` / `kb_promote` 时，执行动作本身绑定 `idempotency_key = "approval:" + apr.ID + ":" + apr.TargetFingerprint` 走 Outbox 账本，杜绝审批后双发。
4. **身份授权铁律**：写操作鉴权（`IsOwnerAllowed`、审批人记录 `decided_by`、Outbox 核销人 `reconciled_by`）**严格只采信 `ActorID`（稳定平台 ID）**，严禁使用可变显示名 `ActorName`。

---

### 3.3 Stage-1 确定性抗噪门禁、路由 `observe` 影子模式与 Hook 短路能力

#### 3.3.1 Stage-1 确定性零成本快筛（`internal/kernel/admission.go`）

在 `Engine.HandleEvent` 进入路由与 LLM Executor 之前，插入纯 Go（RE2 安全，无负向断言）零 Token 门禁：

- **默认策略**：
  - `solo` 模式默认关闭（保持私聊直通体验）；
  - `team` / 群聊场景可按配置开启 `admission.enabled: true`。
- **内置 4 类确定性规则（全部可配置开关与自定义词表）**：
  1. **纯礼貌确认过滤（`pure_ack`）**：如“收到”“好的”“谢谢”“ok”“+1”“👍”等短文本，直接返回 `Status: "ignored"`（Reason `pure_ack`），不触发 Agent 也不消耗 Token。
  2. **极短/无信息量噪声过滤（`min_length`）**：低于阈值且非显式命令/斜杠前缀的消息静默忽略。
  3. **非技术全员广播过滤（`broadcast_notice`）**：命中配置的广播模式且未显式点名 Agent 时忽略。
  4. **单条消息长文本归档截断**：超长入站文本（默认 > 16 KiB）截断后摘要进入 Prompt，原文落本地 `data/resources/<req_id>.txt`（可选），防 Token 爆炸。

#### 3.3.2 路由级 `observe` 影子模式

在 `config.AgentConfig` 新增可选字段 `admission_mode: auto | observe`（默认 `auto`）：
- 当命中的 Agent 处于 `observe` 模式时：微内核完整执行 `dedup → Stage-1 admission → before_route hooks → router`，将原本将要派发的 `agent_name`、`reason`、`matched_rule` 写入 `audit_logs`（`action = "event.observe_shadow"`），返回 `HandleResult{Status: "observe_shadow"}`，**绝不调用 Executor，绝不向外部渠道发消息**。
- 适合新群接入、新 Agent 上线前做 3–7 天无打扰影子观察。

#### 3.3.3 `pkg/sdk` 向后兼容扩展（为 L2/L3 语义门禁留出干净扩展口）

在不破坏任何现有插件的前提下，扩展 [pkg/sdk/types.go](file:///Users/jeffreyguan/Documents/code/xtwin/pkg/sdk/types.go) 的 `HookDecision`：

```go
type HookDecision struct {
	Allow       bool              `json:"allow"`
	DenyReason  string            `json:"deny_reason,omitempty"`
	MutatedText string            `json:"mutated_text,omitempty"`
	ExtraMeta   map[string]string `json:"extra_meta,omitempty"`

	// RFC-004: 允许 Hook 合法短路（如 0-Card 直答、观察拦截、追问合并）或覆盖路由目标，
	// 而不必返回 ErrHookDenied 错误。
	ShortCircuit       bool   `json:"short_circuit,omitempty"`
	ShortCircuitStatus string `json:"short_circuit_status,omitempty"` // e.g. "ignored" | "fast_reply" | "observe_shadow"
	ShortCircuitReply  string `json:"short_circuit_reply,omitempty"`
	OverrideAgent      string `json:"override_agent,omitempty"`
}
```

---

### 3.4 外设与控制面安全加固包

#### 3.4.1 嵌入式 Web 控制面安全与观测（`internal/web/server.go`）
1. **严格安全响应头**：全量下发 `Content-Security-Policy: default-src 'self'; script-src 'self'; style-src 'self' 'unsafe-inline'; frame-ancestors 'none'`、`X-Frame-Options: DENY`、`X-Content-Type-Options: nosniff`、`Cache-Control: no-store`。
2. **Host / Origin / CSRF 防护**：
   - 校验请求 `Host` 头（当监听回环地址且未配置 `web.expected_hosts` 时，仅允许 `localhost` / `127.0.0.1` / `[::1]`，防 DNS Rebinding）；
   - 所有状态变更请求（`POST`/`PUT`/`DELETE`）在 Cookie 会话模式下强制校验同源 `Origin`/`Referer` + 双提交 `X-XTwin-CSRF` Token（Bearer Token CLI 调用保持兼容）。
3. **30 秒一次性登录票据（Token 永不入 URL）**：
   - 新增 `xtwin web login-url` 生成高熵一次性 `ticket`，仅在 SQLite `web_login_tickets` 存 SHA-256 哈希（30s TTL、单次消费）；
   - 浏览器访问 `/console/login?ticket=...` 后原子消费票据并签发 `HttpOnly; SameSite=Strict` 会话 Cookie，302 跳转至 `/`（清除 URL 参数）。
4. **零隐私 Prometheus `/metrics` 端点**：
   - 暴露请求总数、按 `status`/`channel` 分类计数、Stage-1 拦截计数、Outbox `unknown` 未决数量与最老年龄、`deferred_events` 积压数、KB 笔记总数、检索请求数与命中计数（`xtwin_kb_notes_total` / `xtwin_kb_search_queries_total` / `xtwin_kb_search_hits_total`）；**严禁任何 Label 含消息正文、用户 PII、群 ID 或 Token**。

#### 3.4.2 Forge 适配器增强：原生 GitLab + Quick Actions 防注入（`internal/adapters/forge/`）
- 在 `internal/adapters/forge/forge.go` 新增 `KindGitLab = "gitlab"`（支持自托管 `api_base`，默认 `https://gitlab.com/api/v4`，`PRIVATE-TOKEN` 鉴权，完整实现 `ListPRs` / `GetPR` / `CreatePR` / `ListComments` / `Health`，兼容 Draft MR 与 Squash/Rebase `merge_commit_sha`/`squash_commit_sha` 识别）。
- **写前 Quick Actions 防注入门禁（`SanitizeForgeMarkdown`）**：
  - 在 `CreatePR`（及后续写评论能力）发送前，扫描每行行首，拦截或转义 GitLab/GitHub 危险斜杠指令（`/merge`、`/approve`、`/close`、`/reopen`、`/assign`、`/unassign`、`/target_branch`、`/wip`、`/draft`、`/label` 等），防止不可信输入经由 Prompt Injection 诱使 Bot 自动合并或关闭 MR/PR。

#### 3.4.3 LLM 推理模型 `<think>` 剥离（`internal/builtin/executors.go`）
- 新增通用函数 `StripThinkBlocks(raw string) string`：完整剥离推理模型（DeepSeek-R1、QwQ、Claude/Gemini 思维链兼容网关等）输出的 `<think>...</think>`（含未闭合尾部截断保护），确保结构化 JSON 解析与面向终端用户的回复干净无泄漏。通过 `executor.strip_think_tags` 控制（默认 `true`）。

#### 3.4.4 DingTalk `dws` 适配器实战加固（`internal/adapters/dingtalk/dingtalk.go`）
- 执行所有 `dws` 子进程时统一注入 `DWS_DISABLE_KEYCHAIN=1` 且 `Stdin = nil`（防 macOS 后台守护进程弹出钥匙串阻塞）；
- `bufio.Scanner` 显式设置 `2 MiB` 单帧缓冲上限，避免超长消息 JSON 导致扫描器中断；
- 新增配置项 `max_command_age`（默认 `90s`）：丢弃超期或时间戳异常的历史私聊控制指令并记录审计，防重连/补偿回放时误执行几小时前的旧指令；
- 游标推进遵循“**本轮完整成功才推进 `sync_cursors`**”原则，部分分页失败时保留旧水位线；
- 强化回执自激过滤（忽略机器人自身发出消息及带 `reply_prefix` 的回声）。

---

## 4. 第 2 层设计：通用长期知识与记忆飞轮（`internal/knowledge`）

### 4.1 设计原则：Markdown 为真源、纯 Go 零依赖、渐进增强

1. **人类权威源在文件系统**：无论是个人用户的 Obsidian Vault、普通本地 `notes/` 文件夹，还是团队共享的 Git 知识库，纯 Markdown 文件永远是唯一权威真源；XTwin SQLite 仅作为**可随时全量重建的检索索引 + 遥测账本**。
2. **`solo` 模式零外部服务**：基于现有 `modernc.org/sqlite` 内置的 **FTS5** + 纯 Go CJK/ASCII 分词器实现开箱即用的高精度检索，无需 PostgreSQL、无需 Qdrant、无需 Python 侧车。
3. **语义向量严格 Fail-Open**：配置了 OpenAI/Ollama Embedding 端点时，自动开启 Dense 向量路做混合 RRF 融合；未配置、超预算或端点超时时静默回退到纯词法检索，**绝不阻塞主对话流程**。
4. **通用轻量 Frontmatter 契约（非研发硬编码）**：只定义 8 个通用字段，解析与写回时**完整保留用户原有未知字段**（如 Obsidian 的 `aliases`、`cssclasses`、`created` 等）：

```yaml
---
title: "如何排查 SQLite WAL 锁竞争"
status: published          # draft | published | archived | superseded
curation_tier: published   # raw_candidate | curated | published
tags: [sqlite, ops]
summary: "单写者与 busy_timeout 配置要点"
valid_until: 2027-01-01    # 可选，过期后自动排除检索
superseded_by: ""          # 可选，被替代笔记相对路径
source_refs: []            # 可选，关联任务 ID 或外部链接
---
```

---

### 4.2 双模 `VaultProvider` 抽象（Mode A 本地 + Mode B Git）

在 `internal/knowledge/vault.go` 定义统一端口，屏蔽底层存储差异：

```go
type VaultFile struct {
	RelPath       string
	Content       []byte
	ContentSHA256 string
	ModTimeNS     int64
}

type VaultMutation struct {
	Kind       string // write | rename | delete
	RelPath    string
	NewRelPath string // for rename
	Content    []byte
	Reason     string
	Author     string
}

type WritebackResult struct {
	Ref    string // local file path or git commit/MR URL
	Mode   string // local | pr_branch | direct_push
	Branch string
}

type VaultProvider interface {
	ID() string
	Mode() string // local | git
	ListFiles(ctx context.Context) ([]VaultFile, error)
	ReadFile(ctx context.Context, relPath string) (VaultFile, error)
	ApplyMutations(ctx context.Context, muts []VaultMutation) (WritebackResult, error)
	DeepLink(relPath string) string // obsidian://open?vault=...&file=... 或 Git Web URL
	Health(ctx context.Context) sdk.HealthReport
}
```

- **Mode A：`local`（本地目录 / Obsidian Vault，Phase D 落地，默认）**
  - 启动增量扫描（按 `file_mtime_ns` + `content_sha256` 跳过未变文件）+ 周期 0-Token Job 兜底扫描（可选轻量文件监听，500ms 防抖）；
  - 严格路径沙箱（拒绝 `..`、绝对路径、符号链接逃逸出 `root_path`）；
  - 原子写回：同目录写临时文件 → `fsync` → `os.Rename`，Obsidian 桌面端秒级可见。
- **Mode B：`git`（团队协同知识库，Phase E 落地，按需开启）**
  - **入向**：0-Token 周期 `git fetch` + `git diff --name-status <last_commit>..origin/<branch>` 增量更新索引；
  - **出向**：**全部走第 1 层 Outbox（`effect_kind = "kb.git_publish"`）**，在基于最新 `origin/<default_branch>` 的隔离临时 `git worktree` 中执行写入（强制 `GIT_TERMINAL_PROMPT=0`、`core.hooksPath=/dev/null`）；
  - **写策略**：
    - `pr_branch`（默认安全）：推送 `xtwin/kb-<slug>` 分支并调用 `sdk.Forge.CreatePR` 自动开/复用 PR/MR；
    - `direct_push`（快捷模式）：遇 non-fast-forward 最多 3 次 fetch + 重放重试，语义冲突自动降级转 `pr_branch` 开 PR/MR，**物理禁止 `--force`**。

---

### 4.3 纯 Go 三路混合 RRF 检索引擎（`internal/knowledge/search.go`）

针对中英文混合技术与日常笔记痛点（SQLite 默认 `unicode61` 分词器对中文无切词能力），内置纯 Go 分词与查询规划：

1. **纯 Go CJK + ASCII 混合分词器（`internal/knowledge/tokenizer.go`）**：
   - 中文连续串切 **CJK 2-gram + 3-gram**，并过滤高频中文停用词；
   - ASCII / 数字串保留完整标识符（如 `HTTP-502`、`ErrBudgetExceeded`、`busy_timeout`），并自动展开 `-` ↔ `_` 双向变体；
   - 将预分词后的词元串分别写入 SQLite `FTS5` 表的 `title_tok`、`tags_tok`、`summary_tok`、`body_tok` 列。
2. **三路召回 + RRF 融合（`k = 60`）**：
   - **路 1：FTS5 分权 BM25**（权重：`title 8.0` / `tags 5.0` / `summary 4.0` / `body 1.0`）；
   - **路 2：精确标识/路径子串加权**（匹配错误码、命令、文件名叶子、Tag 精确命中）；
   - **路 3（可选，Fail-Open）：Dense Embedding 余弦相似度**：
     - 索引端按 `content_sha256` 增量调用 OpenAI/Ollama `/v1/embeddings`，float32 little-endian BLOB 存于 `kb_embeddings`；
     - 检索端纯 Go 内存余弦计算（实测 10,000 篇 1536 维笔记扫描 < 15ms，完全满足个人与中小团队单库体量；超大库未来可平滑切外部向量插件）。
3. **硬过滤与治理调权**：
   - 硬过滤：默认排除 `status IN ('archived', 'superseded')`、`valid_until != '' AND valid_until < CURRENT_DATE`、`curation_tier = 'raw_candidate'`（除非显式 `--include-drafts`）；
   - 治理调权：
     $$\text{Score}(d) = \sum_{i} \frac{w_i}{60 + r_i(d)} + b_{\text{published}}(d) + b_{\text{exact}}(d)$$
   - `published` 笔记优先加权；命中 `draft`（`curated`）笔记时自动附带 `[Draft - 待人工核验]` 提示横幅；
   - 每次注入同步记录 `kb_telemetry`（用于后续统计高频知识与僵尸笔记）。

---

### 4.4 知识引擎接入 XTwin 的三大出口

1. **自动 Pre-Dispatch 上下文注入（零代码配置即用）**：
   - 在 `Engine.HandleEvent` 构造 `PromptPayload` 前，若 `knowledge.inject.enabled = true`，用当前入站问题检索 Top-K（默认 `3` 条，总字符预算默认 `2400` 字符）；
   - 命中结果写入 `PromptPayload` 的独立受控区块（标注路径与状态，并做不可信文本转义，防止知识库中的恶意笔记注入指令）。
2. **内置 `kb` 工具提供者（与 MCP 无缝统一）**：
   - 实现 `sdk.ToolProvider` 并聚合进 `mcp.Manager`（工具名前缀 `kb__`）：
     - `kb__search(query, top_k, tags)` — 执行混合检索返回摘要与相对路径；
     - `kb__read(rel_path, offset_line, limit_lines)` — 沙箱内分页读取全文；
     - `kb__propose_draft(title, tags, summary, markdown_body)` — 生成待审核草稿（自动查重，不直接改正式区）。
   - 任意支持 Tool Calling 的 Executor（`openai`、`pi` 等）立即获得自主查库和写草稿能力。
3. **受控知识沉淀飞轮（复用 XTwin 审批状态机）**：
   - 任务完成或用户显式触发 `/remember` / `kb__propose_draft` 时：
     1. 经敏感密钥脱敏器（复用 `logger.RedactSecrets` + `internal/security` 规则）清洗；
     2. 计算与现有知识的词法重叠度（`overlap_candidates`），提示是“新建笔记”还是“更新已有笔记”；
     3. 写入 `drafts/` 目录（`status: draft`, `curation_tier: raw_candidate`）并落盘 `kb_drafts`；
     4. 自动创建一条 XTwin 标准审批单（`approvals.kind = "kb_promote"`，带 `target_fingerprint`）；
     5. 审批通过后（CLI / Web / IM 交互卡片），通过 `VaultProvider.ApplyMutations`（Mode B 经 Outbox 走 PR/MR）原子移动至正式目录、保序更新 Frontmatter 为 `published`、全局重写全库受影响的 `[[wikilink]]` 防断链。
   - 配套 **`xtwin kb lint`**：扫描全库断链 `[[wikilink]]`、无效 Frontmatter、过期笔记（`valid_until` 已过）及长期零引用僵尸笔记。

---

### 4.5 增量 SQLite DDL（`internal/store/knowledge.go`）

```sql
-- 1. 知识库笔记元数据索引（可随时由 Markdown 文件全量重建）
CREATE TABLE IF NOT EXISTS kb_notes (
	id TEXT PRIMARY KEY,                 -- sha256(vault_id + ":" + rel_path)[:16]
	vault_id TEXT NOT NULL,
	rel_path TEXT NOT NULL,
	content_sha256 TEXT NOT NULL,
	file_mtime_ns INTEGER NOT NULL DEFAULT 0,
	title TEXT NOT NULL,
	folder TEXT NOT NULL DEFAULT '',
	status TEXT NOT NULL DEFAULT 'published' CHECK (status IN ('draft', 'published', 'archived', 'superseded')),
	curation_tier TEXT NOT NULL DEFAULT 'published' CHECK (curation_tier IN ('raw_candidate', 'curated', 'published', 'superseded')),
	tags_json TEXT NOT NULL DEFAULT '[]',
	summary TEXT NOT NULL DEFAULT '',
	valid_until TEXT NOT NULL DEFAULT '',
	superseded_by TEXT NOT NULL DEFAULT '',
	wikilinks_json TEXT NOT NULL DEFAULT '[]',
	body_preview TEXT NOT NULL DEFAULT '',
	updated_at TEXT NOT NULL,
	UNIQUE (vault_id, rel_path)
);
CREATE INDEX IF NOT EXISTS idx_kb_notes_scope ON kb_notes(vault_id, status, curation_tier);

-- 2. SQLite 内置 FTS5 预分词索引（CGO_ENABLED=0 原生支持）
CREATE VIRTUAL TABLE IF NOT EXISTS kb_notes_fts USING fts5(
	note_id UNINDEXED,
	vault_id UNINDEXED,
	title_tok,
	tags_tok,
	summary_tok,
	body_tok,
	tokenize = 'unicode61'
);

-- 3. 可选 Dense Embedding 增量缓存（按 content_sha256 复用，Fail-Open）
CREATE TABLE IF NOT EXISTS kb_embeddings (
	note_id TEXT NOT NULL,
	model TEXT NOT NULL,
	content_sha256 TEXT NOT NULL,
	dim INTEGER NOT NULL,
	vector_blob BLOB NOT NULL,
	indexed_at TEXT NOT NULL,
	PRIMARY KEY (note_id, model)
);

-- 4. 知识检索与引用遥测（支撑热门/僵尸治理）
CREATE TABLE IF NOT EXISTS kb_telemetry (
	id INTEGER PRIMARY KEY AUTOINCREMENT,
	request_id TEXT NOT NULL,
	vault_id TEXT NOT NULL,
	rel_path TEXT NOT NULL,
	score REAL NOT NULL DEFAULT 0,
	source TEXT NOT NULL DEFAULT 'inject', -- inject | tool
	created_at TEXT NOT NULL
);
CREATE INDEX IF NOT EXISTS idx_kb_telemetry_path ON kb_telemetry(vault_id, rel_path, created_at DESC);

-- 5. 受控知识沉淀草稿台账（与 approvals.id 关联）
CREATE TABLE IF NOT EXISTS kb_drafts (
	id TEXT PRIMARY KEY,                   -- KBD-<short-uuid>
	vault_id TEXT NOT NULL,
	approval_id TEXT NOT NULL DEFAULT '',
	draft_rel_path TEXT NOT NULL,
	target_rel_path TEXT NOT NULL DEFAULT '',
	status TEXT NOT NULL DEFAULT 'pending_review' CHECK (status IN ('pending_review', 'promoted', 'rejected', 'superseded')),
	overlap_json TEXT NOT NULL DEFAULT '[]',
	created_by TEXT NOT NULL DEFAULT '',
	reviewed_by TEXT NOT NULL DEFAULT '',
	created_at TEXT NOT NULL,
	updated_at TEXT NOT NULL
);
```

---

## 5. 配置、CLI、Web API 与 Doctor 集成设计

### 5.1 `config.yaml` 增量配置（100% 向后兼容）

所有新块均可选；未配置时维持现有默认行为，零破坏已有工作区。

```yaml
# 第 1 层：入站门禁与副作用保留
admission:
  enabled: false                    # solo 默认 false，team 群聊建议 true
  filter_pure_ack: true
  min_length: 2
  max_inline_chars: 16384
  ignore_patterns: []               # 额外 RE2 忽略模式

outbox:
  dedup_ttl: "24h"
  deferred_ttl: "24h"
  deferred_max_items: 200
  retention_days: 30                # 仅清理终态，永不清理 running/unknown

# Agent 路由可选灰度模式（默认 auto）
agents:
  assistant:
    admission_mode: auto            # auto | observe

# Forge 新增 gitlab 支持
repos:
  my-service:
    forge: gitlab                   # github | gitcode | gitlab
    api_base: "https://gitlab.example.com/api/v4"
    token_env: "GITLAB_TOKEN"
    block_quick_actions: true       # 默认 true

# 第 2 层：通用知识与记忆引擎
knowledge:
  enabled: false                    # 开启后零中间件启用 SQLite FTS5
  vaults:
    - id: default
      mode: local                   # local | git
      root_path: "./vault"          # Mode A 本地目录或 Obsidian Vault 路径
      obsidian_vault_name: ""       # 非空时渲染 obsidian:// 深链
      drafts_dir: "00-Drafts"
      published_dir: "01-Notes"
      # Mode B（mode: git 时生效）
      git_remote_url: ""
      git_default_branch: "main"
      git_write_strategy: "pr_branch" # pr_branch | direct_push | readonly
  inject:
    enabled: true
    top_k: 3
    max_chars: 2400
    include_curated_drafts: false
  embedding:                        # 可选；不填即纯词法检索，故障自动 Fail-Open
    enabled: false
    base_url: ""
    api_key_env: "OPENAI_API_KEY"
    model: "text-embedding-3-small"
    timeout: "5s"
```

### 5.2 新增 CLI 子命令

| 命令 | 用途 |
|---|---|
| `xtwin effect list [--status uncertain\|all]` | 查看 Outbox 副作用账本（支持 `all`/`uncertain`/`pending`/`running`/`succeeded`/`unknown`/`dropped` 及 `--limit`） |
| `xtwin effect reconcile <effect-id> --to succeeded\|dropped --evidence "..." [--actor cli-operator]` | 人工带证据核销 `running`/`unknown` 副作用 |
| `xtwin deferred list [--limit 50]` / `xtwin deferred replay [--dry-run]` | 查看与手动重放故障暂存事件 |
| `xtwin admission test "<text>" [--channel cli] [--actor cli-user]` | 离线零 Token 测试 Stage-1 门禁、路由与 `observe` 模式 |
| `xtwin web login-url [--ttl 30s] [--addr ...] [--base-url ...]` | 签发 30s 一次性控制台登录链接（Token 不入 URL） |
| `xtwin kb sync [--vault <id>] [--rebuild]` | 增量同步或全量重建 Markdown/Obsidian/Git 索引与向量 |
| `xtwin kb search "<query>" [--vault <id>] [--top-k 5] [--include-drafts] [--tags t1,t2]` | 命令行执行三路混合检索，展示分路得分与深链 |
| `xtwin kb lint [--vault <id>] [--stale-days 90]` | 巡检 `[[wikilink]]` 断链、过期笔记、非法 Frontmatter 与僵尸笔记 |
| `xtwin kb drafts [--vault <id>] [--status ...]` / `xtwin kb promote <draft-id> [--target ...] [--expected-fingerprint ...] [--overwrite]` | 列出待审核知识草稿，或经审批状态机晋升至 `published_dir` 并自动重写全库 `[[wikilink]]` |
| `xtwin kb archive <rel-path> [--vault <id>] [--actor cli-operator]` | 将指定笔记 Frontmatter 标记为 `archived` 并刷新检索索引（Mode B 走 Outbox 写回） |

### 5.3 Web 控制面新增端点与 `xtwin doctor` 探针

- **Web 控制面（`internal/web`）**：
  - `GET /metrics`（零隐私 Prometheus 指标）
  - `GET /console/login?ticket=...`（一次性票据兑换 `HttpOnly` Cookie）
  - `GET /api/v1/effects`、`POST /api/v1/effects/{id}/reconcile`
  - `GET /api/v1/deferred`、`POST /api/v1/deferred/replay`
  - `POST /api/v1/kb/search`、`POST /api/v1/kb/sync`、`GET /api/v1/kb/lint`、`GET /api/v1/kb/drafts`
- **`xtwin doctor` 新增 4 张可操作健康卡**：
  1. `outbox_uncertain`：存在滞留超过 5 分钟的 `running`/`unknown` 副作用时告警，并提示 `xtwin effect reconcile` 命令；
  2. `deferred_queue`：展示当前待重放暂存事件数与最老等待时间；
  3. `kb_index_freshness`：检测 Vault 索引新鲜度与 Embedding 同步状态；
  4. `kb_health`：汇报 `kb lint` 发现的断链或过期笔记数。

---

## 6. 语言无关黄金契约测试集（`conformance/`）

在仓库根目录新增 `conformance/`，用纯 JSON 夹具锁死核心不变量（由 `go test` 直接加载校验）：

1. `conformance/admission_cases.json`：Stage-1 `PURE_ACK`、空消息、广播过滤、长文本截断、`observe` 影子模式、边界字符（纯 RE2 安全）。
2. `conformance/outbox_lifecycle.json`：预留幂等、重复键返回缓存结果、`ErrEffectRejected -> dropped`、`ErrEffectUncertain -> unknown` 阻断自动重试、人工核销带非空证据、保留剪枝永不删非终态。
3. `conformance/approval_fingerprint_cases.json`：指纹计算一致性、目标变更触发 `ErrFingerprintMismatch`、重复点击幂等跳过。
4. `conformance/kb_retrieval_cases.json`：CJK 2/3-gram + ASCII `-`/`_` 变体分词、过期与 `superseded` 硬过滤、草稿横幅、`[[wikilink]]` 重写与 Frontmatter 未知字段无损保留。

---

## 7. 分阶段实施路线图（增量交付、每阶段独立可发版）

| 阶段 | 交付范围 | 核心验收门禁 | 预计工作量 |
|---|---|---|---|
| **Phase A：可靠性存储与审批指纹** | `inbound_dedup`、`effects` Outbox 账本、`deferred_events`、`approvals.target_fingerprint`、`EffectRunner`、`deferred_replayer` / `data_retention_pruner` Jobs、`xtwin effect` / `xtwin deferred` CLI | `conformance/outbox_lifecycle.json` 与 `approval_fingerprint_cases.json` 100% 通过；`make check` 全绿；`solo` 启动时间无退化 | 4–5 天 |
| **Phase B：抗噪门禁与 SDK 短路扩展** | `internal/kernel/admission.go`、路由级 `observe` 影子模式、`sdk.HookDecision` 短路与路由覆盖、`xtwin admission test` | `conformance/admission_cases.json` 100% 通过；现有 L1/L2/L3 插件零破坏兼容 | 3 天 |
| **Phase C：外设与 Web 安全加固包** | GitLab Forge + Quick Actions 防注入、LLM `<think>` 剥离、Web CSP/CSRF/Host/30s 票据/`/metrics`、DingTalk `dws` 实战加固 | Web 安全单测覆盖 DNS Rebinding/CSRF/票据单次消费；GitLab Quick Actions 注入测试全拦截；`golangci-lint` 零告警 | 4–5 天 |
| **Phase D：通用知识引擎核心（Mode A）** | `internal/knowledge`（`local` VaultProvider、保序 Frontmatter、CJK+ASCII FTS5、可选 Embedding Fail-Open RRF）、Pre-Dispatch 注入、内置 `kb__*` ToolProvider、`xtwin kb sync/search/lint` | `conformance/kb_retrieval_cases.json` 100% 通过；零外部中间件下完成 5,000 篇中英混合笔记毫秒级检索；Embedding 断网严格 Fail-Open | 5–6 天 |
| **Phase E：知识治理飞轮与 Git 模式（Mode B）** | 脱敏草稿捕获 + 重叠检测 + 复用 `approvals` 审批晋升 + 全库 `[[wikilink]]` 重写；Mode B `git` VaultProvider（隔离 worktree + 走 Outbox `kb.git_publish` + 冲突退避开 PR/MR）；Web 控制台面板与 `doctor` 探针 | Mode A 热编辑与 Mode B 分支/MR 写回与冲突退避全绿；绝不出现 `git push --force`；全链路 `go test -race ./...` 通过 | 5–6 天 |

---

## 8. 目录变更总览（新增 / 扩展模块）

```text
xtwin/
├── conformance/                          # [新增] 4 组语言无关黄金契约夹具
├── pkg/
│   ├── errcode/errcode.go                # [扩展] ErrEffectRejected / ErrEffectUncertain / ErrFingerprintMismatch
│   └── sdk/types.go                      # [扩展] HookDecision 短路与路由覆盖字段
├── internal/
│   ├── store/
│   │   ├── approvals.go                  # [扩展] target_fingerprint 增量列与核销校验
│   │   ├── effects.go                    # [新增] inbound_dedup / effects / deferred_events
│   │   └── knowledge.go                  # [新增] kb_notes / kb_notes_fts / kb_embeddings / kb_telemetry / kb_drafts
│   ├── kernel/
│   │   ├── admission.go                  # [新增] Stage-1 确定性快筛 + observe 影子模式
│   │   ├── outbox.go                     # [新增] EffectRunner 三段式事务边界执行器
│   │   ├── approval.go                   # [扩展] ComputeTargetFingerprint + kb_promote 执行分支
│   │   └── engine.go                     # [扩展] 持久化去重、门禁、Hook 短路、Pre-Dispatch 知识注入
│   ├── knowledge/                        # [新增] 通用知识与记忆引擎
│   │   ├── vault.go                      # VaultProvider 接口与路径沙箱校验
│   │   ├── frontmatter.go                # 保序无损 YAML Frontmatter 与 WikiLink 解析/重写
│   │   ├── vault_local.go                # Mode A 本地目录 / Obsidian 沙箱原子读写
│   │   ├── vault_git.go                  # Mode B Git Worktree + Outbox PR/MR 写回
│   │   ├── sync.go                       # (mtime, sha256) 增量同步与重建
│   │   ├── tokenizer.go                  # 纯 Go CJK 2/3-gram + ASCII 变体分词器
│   │   ├── embedder.go                   # 可选增量向量客户端（严格 Fail-Open）
│   │   ├── search.go                     # 三路混合 RRF 检索（FTS5 + 精确标识 + Fail-Open 向量）
│   │   ├── tools.go                      # 内置 kb__search / kb__read / kb__propose_draft ToolProvider
│   │   ├── lint.go                       # 断链 / 过期 / 僵尸笔记巡检
│   │   └── govern.go                     # 脱敏草稿捕获、查重、审批晋升与归档
│   ├── adapters/
│   │   ├── forge/forge.go                # [扩展] 原生 GitLab 支持 + Quick Actions 防注入门禁
│   │   └── dingtalk/dingtalk.go          # [扩展] DWS_DISABLE_KEYCHAIN=1 / 2MiB 帧上限 / 90s 时效窗
│   ├── builtin/executors.go              # [扩展] StripThinkBlocks 推理标签剥离
│   ├── scheduler/jobs.go                 # [扩展] deferred_replayer / data_retention_pruner / kb_vault_sync
│   ├── web/server.go                     # [扩展] 安全头 / CSRF / Host 防护 / 30s 票据 / metrics / 新控制面 API
│   ├── doctor/doctor.go                  # [扩展] outbox / deferred / kb 健康卡
│   └── cli/                              # [扩展] effect / deferred / admission / kb / web login-url 子命令
```
