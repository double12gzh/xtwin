# RFC-004 实施任务拆解清单（Production Reliability & Knowledge Flywheel）

- **关联设计**：[RFC-004: 生产级可靠性内核与通用知识记忆飞轮](../architecture/RFC-004-reliability-and-knowledge-flywheel.md)
- **执行规范**：严格遵循 [architecture-rules.md](../../.agents/rules/architecture-rules.md) 与 [go-standards.md](../../.agents/rules/go-standards.md)
- **总计**：5 个 Phase，**21 个原子任务（T01–T21）**；每个任务均可独立提交、独立跑单测并保持 `make check` 全绿。

---

## 全局完成标准（Definition of Done）

每个任务标记完成前必须满足：
- [ ] 保持 `CGO_ENABLED=0` 纯 Go 构建，无新增重型外部中间件依赖；
- [ ] `solo` 预设默认行为 100% 向后兼容，零额外配置即可启动；
- [ ] 所有 CLI 子命令仅经 `pkg/response` 向 `os.Stdout` 输出纯净 JSON，禁止在 `internal/` 中调用 `os.Exit`；
- [ ] 所有 `logger.*` 日志消息以小写英文字母开头，外部错误经 `logger.RedactSecrets` 脱敏，全链路透传 `X-Request-Id`；
- [ ] 新增代码包含 `-race` 洁净单测，提交前运行 `make fmt && make check` 全绿；
- [ ] Commit 严格符合 `<type>(<scope>): <subject>`（单 scope、祈使句英文、无句号、<= 72 字符）。

---

## 依赖与并行拓扑

```mermaid
flowchart TD
    PA["Phase A: 可靠性存储与审批指纹<br/>T01 -> T02 -> T03 -> T04 -> T05"]
    PB["Phase B: 抗噪门禁与 SDK 短路<br/>T06 -> T07 -> T08"]
    PC["Phase C: 外设与 Web 安全加固<br/>T09 / T10 / T11 / T12 (可并行)"]
    PD["Phase D: 通用知识引擎 Mode A<br/>T13 -> T14 -> T15 -> T16"]
    PE["Phase E: 知识治理飞轮与 Mode B<br/>T17 -> T18 -> T19 -> T20 -> T21"]

    PA --> PB
    PA --> PC
    PA --> PD
    PB --> PE
    PC --> PE
    PD --> PE
```

> 说明：**Phase A** 完成后，**Phase B（门禁）**、**Phase C（外设/Web 加固，内部 T09–T12 互相完全独立可并行）**、**Phase D（知识检索核心）** 三条主线可并行推进；**Phase E** 依赖前序的 Outbox、审批指纹、GitLab Forge 与知识索引核心。

---

## Phase A：生产可靠性存储、Outbox 账本与审批指纹（5 个任务）

### T01：新增结构化错误码与配置项模型
- **依赖**：无
- **建议 Commit**：`feat(config): add outbox, admission, and knowledge config schemas`
- **涉及文件**：
  - 修改：`pkg/errcode/errcode.go`、`pkg/errcode/errcode_test.go`
  - 修改：`internal/config/config.go`、`internal/config/config_test.go`
- **具体内容**：
  - [ ] 在 `pkg/errcode` 新增 `ErrEffectRejected`（4004）、`ErrEffectUncertain`（4005）、`ErrFingerprintMismatch`（4006）；
  - [ ] 在 `internal/config` 增量定义 `OutboxConfig`、`AdmissionConfig`、`KnowledgeConfig`（含 `VaultConfig`、`KnowledgeInjectConfig`、`EmbeddingConfig`），并在 `AgentConfig` 增加 `AdmissionMode`（默认 `auto`）、`RepoConfig` 增加 `BlockQuickActions`（默认 `true`）、`ExecutorConfig` 增加 `StripThinkTags`（默认 `true`）；
  - [ ] 在配置校验与默认值填充中确保老 `config.yaml` 零改动通过加载，`solo` 下所有重型新特性默认关闭；
  - [ ] 补齐 `config_test.go` 和 `errcode_test.go` 单测。
- **验收**：`go test -race ./pkg/errcode/... ./internal/config/...`

---

### T02：SQLite 增量存储层（`inbound_dedup`、`effects`、`deferred_events`）
- **依赖**：T01
- **建议 Commit**：`feat(store): add persistent dedup, outbox effects, and deferred event tables`
- **涉及文件**：
  - 新增：`internal/store/effects.go`、`internal/store/effects_test.go`
  - 修改：`internal/store/store.go`（在 `migrate` 中调用 `migrateReliability`）
- **具体内容**：
  - [ ] 编写幂等 DDL：`inbound_dedup`、`effects`（含 `UNIQUE(effect_kind, idempotency_key)` 与未决部分索引）、`deferred_events`；
  - [ ] 实现去重 API：`RecordInboundDedup(ctx, channel, eventID, decision, ttl)`（原子 `INSERT OR IGNORE` 返回 `isDuplicate`）与 `PruneExpiredDedup`；
  - [ ] 实现 Outbox API：`ReserveEffect`（区分已 `succeeded` 返回缓存、`running`/`unknown` 返回 `ErrEffectUncertain`、`dropped` 且未超 `max_attempts` 允许重试并写 `prior_dropped_audit`）、`FinalizeEffect`、`ListEffects`、`GetEffect`、`ReconcileEffect`（强校验非空 `evidence` 与 `reconciledBy`）；
  - [ ] 实现清理 API：`PruneTerminalEffects(ctx, olderThan)`，SQL 严格硬排除 `status IN ('running', 'unknown')`；
  - [ ] 实现暂存队列 API：`EnqueueDeferredEvent`（受 `maxItems` 上限保护）、`ListPendingDeferredEvents`、`MarkDeferredReplayed`、`PruneExpiredDeferredEvents`；
  - [ ] 编写 `-race` 单测覆盖并发预留、幂等命中、`unknown` 阻断、人工核销及剪枝豁免红线。
- **验收**：`go test -race ./internal/store/...`

---

### T03：Outbox 三段式执行器（`EffectRunner`）与持久化去重接入微内核
- **依赖**：T02
- **建议 Commit**：`feat(kernel): add outbox EffectRunner and persistent inbound dedup`
- **涉及文件**：
  - 新增：`internal/kernel/outbox.go`、`internal/kernel/outbox_test.go`
  - 新增：`conformance/outbox_lifecycle.json`
  - 修改：`internal/kernel/engine.go`、`internal/kernel/kernel_test.go`
- **具体内容**：
  - [ ] 实现 `EffectRunner.Run(ctx, kind, idempotencyKey, payload, fn)`：短事务预留 → 事务外执行 `fn` → 短事务核销（`errors.Is(err, errcode.ErrEffectRejected)` 落 `dropped`，其余未知异常默认落 `unknown` 并返回 `ErrEffectUncertain`）；
  - [ ] 将 `Engine.HandleEvent` 入口的纯内存 `dedup` 升级为先查 `store.RecordInboundDedup`（保留内存快速层或直接走 SQLite WAL 持久化去重，重启不重放）；
  - [ ] 在 `internal/kernel/engine.go` 与外部渠道回复/审批执行点接入 `EffectRunner`；
  - [ ] 编写 `conformance/outbox_lifecycle.json` 黄金契约夹具与 Go 对拍测试。
- **验收**：`go test -race ./internal/kernel/...`

---

### T04：审批目标指纹（`target_fingerprint`）防漂移与稳定身份校验
- **依赖**：T01、T03
- **建议 Commit**：`feat(kernel): enforce approval target fingerprints and stable actor identity`
- **涉及文件**：
  - 修改：`internal/store/approvals.go`
  - 修改：`internal/kernel/approval.go`
  - 新增：`conformance/approval_fingerprint_cases.json`
  - 修改：`internal/kernel/kernel_test.go`
- **具体内容**：
  - [ ] 通过 `ensureColumn` 为 `approvals` 表增量添加 `target_fingerprint TEXT NOT NULL DEFAULT ''`；
  - [ ] 实现确定性 `ComputeTargetFingerprint(kind, targetAgent string, payload ApprovalPayload) string`（SHA-256 归一化摘要）；
  - [ ] `RequestApproval` 自动计算并落盘 `target_fingerprint`；
  - [ ] `HandleAction` 支持比对 `act.Metadata["expected_fingerprint"]`，不匹配直接返回 `ErrFingerprintMismatch` 并记审计；审批执行动作绑定 `idempotency_key = "approval:<id>:<fingerprint>"` 经 `EffectRunner` 执行；
  - [ ] 编写 `conformance/approval_fingerprint_cases.json` 夹具与单测（涵盖指纹一致、参数篡改拒绝、重复点击幂等）。
- **验收**：`go test -race ./internal/store/... ./internal/kernel/...`

---

### T05：Reliability 0-Token 后台 Jobs + `effect` / `deferred` CLI 子命令
- **依赖**：T03、T04
- **建议 Commit**：`feat(cli): add effect/deferred management commands and retention scheduler jobs`
- **涉及文件**：
  - 新增：`internal/cli/effect.go`、`internal/cli/effect_test.go`
  - 修改：`internal/cli/root.go`、`internal/scheduler/jobs.go`、`internal/doctor/doctor.go`
- **具体内容**：
  - [ ] 在 `internal/scheduler/jobs.go` 新增 2 个内置 0-Token Job：`deferred_replayer`（探测依赖健康后按序重放 `deferred_events`）与 `data_retention_pruner`（定时清理过期 `inbound_dedup` 与终态 `effects`，严禁删除 `running`/`unknown`）；
  - [ ] 新增 CLI 命令：`xtwin effect list [--status uncertain|all]`、`xtwin effect reconcile <id> --to succeeded|dropped --evidence "..."`、`xtwin deferred list`、`xtwin deferred replay [--dry-run]`（纯 JSON 输出）；
  - [ ] 在 `internal/doctor/doctor.go` 新增 `outbox_uncertain` 与 `deferred_queue` 两张可操作健康检查卡；
  - [ ] 补齐 CLI、Scheduler 与 Doctor 单测。
- **验收**：`make check`

---

## Phase B：Stage-1 抗噪门禁、`observe` 影子模式与 SDK 短路能力（3 个任务）

### T06：向后兼容扩展 `pkg/sdk` Hook 短路与路由覆盖契约
- **依赖**：T01
- **建议 Commit**：`feat(sdk): support hook short-circuit responses and route agent overrides`
- **涉及文件**：
  - 修改：`pkg/sdk/types.go`、`pkg/sdk/sdk_test.go`
  - 修改：`internal/kernel/engine.go`、`internal/kernel/kernel_test.go`
- **具体内容**：
  - [ ] 在 `sdk.HookDecision` 增量新增 `ShortCircuit`、`ShortCircuitStatus`、`ShortCircuitReply`、`OverrideAgent`（保持旧字段 JSON 100% 兼容）；
  - [ ] 在 `Engine.HandleEvent` 的 `before_route` 与 `before_dispatch` 阶段处理 `ShortCircuit == true`（合法返回 `HandleResult{Status: nonEmpty(dec.ShortCircuitStatus, "fast_reply"), Reply: dec.ShortCircuitReply}` 而不触发 `ErrHookDenied` 错误）；
  - [ ] 当 `before_route` Hook 返回非空 `OverrideAgent` 时，覆盖路由器解析出的目标 Agent 并记审计；
  - [ ] 补齐 L2 Webhook / L3 Go Hook 的短路与改派单测。
- **验收**：`go test -race ./pkg/sdk/... ./internal/kernel/... ./internal/pluginhost/...`

---

### T07：实现 Stage-1 纯 Go 确定性快筛与路由级 `observe` 影子模式
- **依赖**：T01、T06
- **建议 Commit**：`feat(kernel): add deterministic stage-1 admission filter and observe shadow mode`
- **涉及文件**：
  - 新增：`internal/kernel/admission.go`、`internal/kernel/admission_test.go`
  - 新增：`conformance/admission_cases.json`
  - 修改：`internal/kernel/engine.go`
- **具体内容**：
  - [ ] 实现纯 Go（RE2 安全）`AdmissionFilter`：支持 `pure_ack`（中英文礼貌确认词表）、`min_length`、自定义 `ignore_patterns`、以及 `max_inline_chars` 超长文本安全截断与本地归档摘要；
  - [ ] 确保控制命令（`/status` `/help` `/gate` 等）和显式 Agent 路由前缀不被 `min_length` 误伤；
  - [ ] 在 `Engine.HandleEvent` 路由后检查目标 Agent 的 `admission_mode`：若为 `observe`，写入 `audit_logs`（`action = "event.observe_shadow"`）并返回 `HandleResult{Status: "observe_shadow"}`，零 LLM 消耗、零外部回复；
  - [ ] 编写 `conformance/admission_cases.json` 黄金契约集与对拍测试。
- **验收**：`go test -race ./internal/kernel/...`

---

### T08：新增 `xtwin admission test` 离线零 Token 回归调试命令
- **依赖**：T07
- **建议 Commit**：`feat(cli): add offline admission test command for deterministic filter preview`
- **涉及文件**：
  - 新增：`internal/cli/admission.go`
  - 修改：`internal/cli/root.go`、`internal/cli/cli_test.go`
- **具体内容**：
  - [ ] 实现 `xtwin admission test "<text>" [--channel ...] [--actor ...]`，纯离线执行 Stage-1 门禁 + 路由预览 + `admission_mode` 判定，输出结构化 JSON（决策、命中规则、目标 Agent、是否影子模式），严格零副作用；
  - [ ] 补充 CLI 单测验证输出契约。
- **验收**：`make check`

---

## Phase C：外设与嵌入式 Web 安全加固包（4 个独立任务，可完全并行）

### T09：Forge 适配器新增原生 GitLab 支持与 Quick Actions 防注入门禁
- **依赖**：T01
- **建议 Commit**：`feat(forge): add GitLab adapter and pre-write quick-actions sanitizer`
- **涉及文件**：
  - 修改：`internal/adapters/forge/forge.go`、`internal/adapters/forge/forge_test.go`
  - 新增：`internal/adapters/forge/sanitize.go`
- **具体内容**：
  - [ ] 在 `forge.go` 新增 `KindGitLab = "gitlab"` 及 `NewGitLab`（`PRIVATE-TOKEN` 认证、URL 编码 `owner/repo` project path、支持自托管 `api_base`）；
  - [ ] 完整实现 GitLab 的 `ListPRs`、`GetPR`（识别 `merged` + `squash_commit_sha`/`merge_commit_sha`）、`CreatePR`（支持 `Draft:` / `draft` 标记）、`ListComments`、`Health`；
  - [ ] 实现 `SanitizeForgeMarkdown(text string) (string, []string)`：扫描每一行行首，拦截/转义危险斜杠 Quick Actions（`/merge`、`/approve`、`/close`、`/reopen`、`/assign`、`/unassign`、`/target_branch`、`/label` 等），在 `CreatePR` 写前强制执行（`block_quick_actions` 默认开启）；
  - [ ] 使用 `httptest.NewServer` 编写 GitLab API 与 Quick Actions 注入防护单测。
- **验收**：`go test -race ./internal/adapters/forge/...`

---

### T10：OpenAI Executor 推理模型 `<think>` 标签剥离
- **依赖**：T01
- **建议 Commit**：`feat(builtin): strip reasoning model think tags in OpenAI executor`
- **涉及文件**：
  - 修改：`internal/builtin/executors.go`、`internal/builtin/builtin_test.go`
- **具体内容**：
  - [ ] 实现 `StripThinkBlocks(raw string) string`：准确移除成对 `<think>...</think>`（含跨行、大小写不敏感）以及未闭合尾段截断情况，保留纯净最终回复；
  - [ ] 在 `OpenAIExecutor` 解析最终输出（及工具调用参数回退解析）前按 `StripThinkTags` 开关应用；
  - [ ] 补齐多组边界用例单测（无标签、多段 `<think>`、嵌套空白、未闭合标签、纯思考无正文）。
- **验收**：`go test -race ./internal/builtin/...`

---

### T11：嵌入式 Web 控制面安全加固（安全头 / Host & CSRF / 30s 票据 / `/metrics`）
- **依赖**：T02（如需持久化票据表，可同 PR 增量加 `web_login_tickets`）
- **建议 Commit**：`feat(web): harden console with CSP, CSRF, host guard, login tickets, and metrics`
- **涉及文件**：
  - 修改：`internal/store/effects.go`（增量 `web_login_tickets` 表）
  - 修改：`internal/web/server.go`、`internal/web/server_test.go`
  - 修改：`internal/cli/serve.go` 或新增 `internal/cli/web.go`（`xtwin web login-url`）
- **具体内容**：
  - [ ] 为全量响应注入安全头：`Content-Security-Policy`、`X-Frame-Options: DENY`、`X-Content-Type-Options: nosniff`、`Cache-Control: no-store`；
  - [ ] 实现 `Host` 白名单校验中间件（回环监听默认仅放行 `localhost`/`127.0.0.1`/`[::1]`，防 DNS Rebinding）；
  - [ ] 实现 `POST/PUT/DELETE` 写请求的同源 `Origin/Referer` + `X-XTwin-CSRF` 校验（对 Bearer Token API 客户端保持兼容）；
  - [ ] 实现 30s 单次消费登录票据（数据库仅存 SHA-256 哈希）：`GET /console/login?ticket=...` 消费后种下 `HttpOnly; SameSite=Strict` 会话 Cookie 并 302 跳转至 `/`；新增 `xtwin web login-url` CLI；
  - [ ] 新增 `GET /metrics` 零隐私 Prometheus 文本端点（请求/拦截/Outbox 未决/暂存队列指标，绝不含 PII）；
  - [ ] 在 `internal/web/server.go` 暴露 `GET /api/v1/effects`、`POST /api/v1/effects/{id}/reconcile`、`GET /api/v1/deferred`、`POST /api/v1/deferred/replay`；
  - [ ] 补齐 DNS Rebinding、CSRF 拦截、票据重放拒绝、`/metrics` 零 PII 断言单测。
- **验收**：`go test -race ./internal/web/... ./internal/cli/...`

---

### T12：DingTalk `dws` 适配器实战加固
- **依赖**：无
- **建议 Commit**：`fix(dingtalk): harden dws execution env, frame limits, and command freshness`
- **涉及文件**：
  - 修改：`internal/config/config.go`（`DingTalkChannelConfig` 增 `MaxCommandAge`）
  - 修改：`internal/adapters/dingtalk/dingtalk.go`、`internal/adapters/dingtalk/dingtalk_test.go`
- **具体内容**：
  - [ ] 所有 `dws` 子进程强制注入 `DWS_DISABLE_KEYCHAIN=1` 且 `Stdin = nil`；
  - [ ] 事件流 `bufio.Scanner` 设置 `2 MiB` 单帧上限，避免长消息触发 `bufio.ErrTooLong` 断流；
  - [ ] 校验入站命令/消息时间戳，超过 `max_command_age`（默认 `90s`）或未来漂移超阈值时拒绝执行控制命令并记录审计；
  - [ ] 强化自身回执与 `reply_prefix` 自激过滤，完善单测覆盖。
- **验收**：`go test -race ./internal/adapters/dingtalk/...`

---

## Phase D：通用知识与记忆引擎核心 — Mode A 本地/Obsidian（4 个任务）

### T13：知识库 SQLite 索引表（含 FTS5）与 Frontmatter / WikiLink 解析器
- **依赖**：T01
- **建议 Commit**：`feat(knowledge): add SQLite FTS5 knowledge schema and lossless frontmatter parser`
- **涉及文件**：
  - 新增：`internal/store/knowledge.go`、`internal/store/knowledge_test.go`
  - 修改：`internal/store/store.go`（在 `migrate` 调用 `migrateKnowledge`）
  - 新增：`internal/knowledge/frontmatter.go`、`internal/knowledge/frontmatter_test.go`
- **具体内容**：
  - [ ] 编写幂等 DDL：`kb_notes`、`kb_notes_fts`（FTS5 虚拟表）、`kb_embeddings`、`kb_telemetry`、`kb_drafts`；
  - [ ] 实现 `store` 层 CRUD：增量 Upsert 笔记与 FTS5 同步、删除缺失路径、保存/读取 `kb_embeddings` BLOB、记录 `kb_telemetry`；
  - [ ] 实现保序无损 YAML Frontmatter 解析与写回器（支持 8 个标准字段，**完整保留未知字段**如 Obsidian `aliases`/`cssclasses`）；
  - [ ] 实现 `ExtractWikiLinks(md)` 与 `RewriteWikiLinks(md, oldTarget, newTarget)`（跳过 fenced code blocks 内的伪链接）；
  - [ ] 编写全面单测验证 FTS5 在 `CGO_ENABLED=0` 下的可用性及 Frontmatter 无损往返。
- **验收**：`CGO_ENABLED=0 go test -race ./internal/store/... ./internal/knowledge/...`

---

### T14：Mode A 本地/Obsidian `VaultProvider` 与增量同步器
- **依赖**：T13
- **建议 Commit**：`feat(knowledge): add sandboxed local/Obsidian VaultProvider and incremental sync`
- **涉及文件**：
  - 新增：`internal/knowledge/vault.go`
  - 新增：`internal/knowledge/vault_local.go`、`internal/knowledge/vault_local_test.go`
  - 新增：`internal/knowledge/sync.go`、`internal/knowledge/sync_test.go`
- **具体内容**：
  - [ ] 定义 `VaultProvider` 接口（`ID`、`Mode`、`ListFiles`、`ReadFile`、`ApplyMutations`、`DeepLink`、`Health`）；
  - [ ] 实现 `LocalVault`：严格路径沙箱（`filepath.EvalSymlinks` 校验，拒绝 `..` 与符号链接逃逸）、按 `obsidian_vault_name` 生成 `obsidian://open?vault=...&file=...` 深链、原子写回（临时文件 + `fsync` + `os.Rename`）；
  - [ ] 实现 `Syncer.SyncVault(ctx, vault, rebuild)`：按 `(file_mtime_ns, content_sha256)` 跳过未变文件、增量更新修改文件、清理已删除文件，支持全量 `--rebuild`；
  - [ ] 编写路径逃逸安全测试与增量同步单测。
- **验收**：`go test -race ./internal/knowledge/...`

---

### T15：纯 Go CJK+ASCII 分词器与三路混合 RRF 检索引擎（Fail-Open）
- **依赖**：T13、T14
- **建议 Commit**：`feat(knowledge): add pure-Go CJK/ASCII hybrid RRF search engine`
- **涉及文件**：
  - 新增：`internal/knowledge/tokenizer.go`、`internal/knowledge/tokenizer_test.go`
  - 新增：`internal/knowledge/embedder.go`、`internal/knowledge/embedder_test.go`
  - 新增：`internal/knowledge/search.go`、`internal/knowledge/search_test.go`
  - 新增：`conformance/kb_retrieval_cases.json`
- **具体内容**：
  - [ ] 实现纯 Go `Tokenize(text string) string`：中文连续段切 CJK 2-gram + 3-gram 并去高频停用词；ASCII/数字保留完整标识并展开 `-` ↔ `_` 变体；
  - [ ] 实现增量 `Embedder`（兼容 OpenAI / Ollama `/v1/embeddings`，按 `content_sha256` 增量复用 `kb_embeddings`，带独立超时与严格 Fail-Open）；
  - [ ] 实现 `Searcher.Search(ctx, req)` 三路 RRF（`k = 60`）：FTS5 分权 BM25 + 精确标识加权 + 可选内存余弦向量路；
  - [ ] 实现硬过滤（排除 `archived` / `superseded` / 过期 `valid_until` / 默认排除 `raw_candidate`）与治理调权（`published` 优先、`curated` 草稿附提示横幅），并写入 `kb_telemetry`；
  - [ ] 编写 `conformance/kb_retrieval_cases.json` 黄金契约集与检索基准/精度测试（含 Embedding 断网 Fail-Open 测试）。
- **验收**：`go test -race ./internal/knowledge/...`

---

### T16：知识引擎接入微内核（Pre-Dispatch 注入 + 内置 `kb__*` ToolProvider + 基础 CLI）
- **依赖**：T15
- **建议 Commit**：`feat(knowledge): wire pre-dispatch injection, built-in kb tools, and kb CLI`
- **涉及文件**：
  - 新增：`internal/knowledge/tools.go`、`internal/knowledge/tools_test.go`
  - 修改：`internal/kernel/engine.go`、`internal/kernel/prompt.go`
  - 修改：`internal/mcp/manager.go`（或统一组合 `ToolProvider`）
  - 新增：`internal/cli/kb.go`、`internal/cli/kb_test.go`
  - 修改：`internal/cli/root.go`、`internal/scheduler/jobs.go`（新增 `kb_vault_sync` 0-Token Job）
- **具体内容**：
  - [ ] 实现 `knowledge.ToolProvider`（满足 `sdk.ToolProvider`）：暴露 `kb__search`、`kb__read`（分页安全读取）、`kb__propose_draft`；
  - [ ] 在 `Engine.HandleEvent` 的 Prompt 构造阶段支持可选 Pre-Dispatch 检索注入（受 `top_k` 与 `max_chars` 预算约束，注入内容做围栏隔离防知识库投毒）；
  - [ ] 新增 CLI 命令：`xtwin kb sync [--vault ...] [--rebuild]`、`xtwin kb search "<query>" [--top-k 5] [--include-drafts]`；
  - [ ] 在调度器注册 `kb_vault_sync` 周期增量同步 Job。
- **验收**：`make check`

---

## Phase E：知识治理飞轮、Mode B Git 协同与控制面收口（5 个任务）

### T17：知识巡检（`kb lint`）与断链/过期/僵尸治理
- **依赖**：T14、T15
- **建议 Commit**：`feat(knowledge): add kb lint for broken wikilinks, expired notes, and stale items`
- **涉及文件**：
  - 新增：`internal/knowledge/lint.go`、`internal/knowledge/lint_test.go`
  - 修改：`internal/cli/kb.go`
- **具体内容**：
  - [ ] 实现 `Linter.Run(ctx, vaultID)`：检查 `[[wikilink]]` 断链、非法 Frontmatter、已过期 `valid_until`、以及超过阈值（如 90 天）零检索引用的僵尸笔记；
  - [ ] 接入 `xtwin kb lint [--vault ...]`（输出结构化 JSON 报告与可操作修复建议）；
  - [ ] 编写完整单测。
- **验收**：`go test -race ./internal/knowledge/...`

---

### T18：受控知识草稿捕获与审批晋升闭环（复用 `approvals` 状态机）
- **依赖**：T04、T14、T16
- **建议 Commit**：`feat(knowledge): add governed draft capture and approval-gated note promotion`
- **涉及文件**：
  - 新增：`internal/knowledge/govern.go`、`internal/knowledge/govern_test.go`
  - 修改：`internal/kernel/approval.go`（支持 `kind = "kb_promote"` 审批通过后触发晋升）
  - 修改：`internal/cli/kb.go`
- **具体内容**：
  - [ ] 实现 `ProposeDraft`：执行密钥脱敏（`logger.RedactSecrets`）+ 词法重叠查重（记录 `overlap_json`）→ 写入 `drafts_dir`（`status: draft`, `curation_tier: raw_candidate`）→ 落盘 `kb_drafts` → 自动创建带 `target_fingerprint` 的 `approvals` 审批单（`kind = "kb_promote"`）；
  - [ ] 实现 `PromoteDraft`：审批通过后，将草稿原子移动至 `published_dir`、保序更新 Frontmatter 为 `status: published, curation_tier: published`、全局重写全库受影响的 `[[wikilink]]` 并增量刷新索引；
  - [ ] 实现 `xtwin kb drafts`、`xtwin kb promote <draft-id>` 与 `xtwin kb archive <rel-path>`；
  - [ ] 编写端到端测试：草稿创建 → 拒绝直接覆盖正式区 → 审批通过 → 移动并重写全库双链。
- **验收**：`go test -race ./internal/knowledge/... ./internal/kernel/...`

---

### T19：Mode B Git `VaultProvider`（隔离 Worktree + Outbox PR/MR 写回）
- **依赖**：T03、T09、T14、T18
- **建议 Commit**：`feat(knowledge): add Git-native Mode B VaultProvider with outbox PR writeback`
- **涉及文件**：
  - 新增：`internal/knowledge/vault_git.go`、`internal/knowledge/vault_git_test.go`
- **具体内容**：
  - [ ] 实现入向同步：`git fetch` + `git diff --name-status` 增量拉取变更并记录 `last_synced_commit`（存入 `sync_cursors`）；
  - [ ] 实现出向写回：所有写操作强制经第 1 层 `EffectRunner`（`effect_kind = "kb.git_publish"`）；在基于最新 `origin/<default_branch>` 的隔离临时 `git worktree` 中执行提交（强制 `GIT_TERMINAL_PROMPT=0`、`core.hooksPath=/dev/null`）；
  - [ ] 实现双写策略：`pr_branch`（推送 `xtwin/kb-*` 分支并调用 `sdk.Forge.CreatePR` 自动建/复用 PR/MR）与 `direct_push`（non-fast-forward 最多 3 次 fetch 重试，冲突自动降级转 `pr_branch`，**物理禁止 `--force`**）；
  - [ ] 使用本地 bare git 仓库编写完整集成测试（含并发冲突降级为分支提交验证）。
- **验收**：`go test -race ./internal/knowledge/...`

---

### T20：Web 控制面知识库端点 + `xtwin doctor` 知识健康探针
- **依赖**：T11、T16、T17、T18
- **建议 Commit**：`feat(web): expose knowledge search/lint/drafts endpoints and doctor probes`
- **涉及文件**：
  - 修改：`internal/web/server.go`、`internal/web/server_test.go`
  - 修改：`internal/doctor/doctor.go`、`internal/doctor/doctor_test.go`
- **具体内容**：
  - [ ] 在 `internal/web/server.go` 暴露 `POST /api/v1/kb/search`、`POST /api/v1/kb/sync`、`GET /api/v1/kb/lint`、`GET /api/v1/kb/drafts`；
  - [ ] 在 `internal/doctor/doctor.go` 新增 `kb_index_freshness` 与 `kb_health` 健康卡（当 `knowledge.enabled == false` 时跳过不干扰 `solo` 用户）；
  - [ ] 补齐 Web API 与 Doctor 单测。
- **验收**：`go test -race ./internal/web/... ./internal/doctor/...`

---

### T21：文档更新、Preset 示例与全量端到端回归验收
- **依赖**：T01–T20
- **建议 Commit**：`docs(docs): document RFC-004 reliability and knowledge features in quickstart`
- **涉及文件**：
  - 修改：`docs/QUICKSTART.md`、`README.md`、`README.zh-CN.md`
  - 修改：`presets/team/config.yaml`、`presets/rd-team/config.yaml`（添加注释态 `admission`/`outbox`/`knowledge` 配置示例，保持 `solo` 极简）
  - 修改：`docs/architecture/RFC-004-reliability-and-knowledge-flywheel.md`（状态更新为 Implemented）
- **具体内容**：
  - [ ] 更新 Quickstart 与 README 命令索引，补充 Outbox 核销、Obsidian/Markdown 知识库接入与 `observe` 影子模式使用示例；
  - [ ] 全量运行 `make fmt && make check`（含 `golangci-lint`、`go test -race ./...`、`CGO_ENABLED=0` 构建与冒烟测试）；
  - [ ] 验证 4 组 `conformance/*.json` 契约集 100% 通过，验证 `xtwin init --preset solo` 零配置 5 分钟冒烟无任何退化。
- **验收**：`make fmt && make check` 全绿。
