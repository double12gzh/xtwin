# XTwin (`xtwin`)

[English](README.md) | [简体中文](README.zh-CN.md)

> **轻量级、纯 Go、可插拔的 AI 数字分身与 AI 员工中枢。**
> 一套微内核同时支撑个人 5 分钟开箱即用的 AI 分身（`solo`）与企业级可治理 AI 员工团队（`team` / `rd-team`）。

[![CI](https://github.com/double12gzh/xtwin/actions/workflows/ci.yml/badge.svg)](https://github.com/double12gzh/xtwin/actions/workflows/ci.yml)
[![Release](https://img.shields.io/github/v/release/double12gzh/xtwin)](https://github.com/double12gzh/xtwin/releases)
[![License](https://img.shields.io/badge/License-Apache--2.0-blue.svg)](LICENSE)
[![Go](https://img.shields.io/badge/Go-1.26+-00ADD8.svg)](https://go.dev/)
[![Pure Go](https://img.shields.io/badge/CGO__ENABLED-0-brightgreen.svg)](Makefile)

---

## 为什么选择 XTwin？

- **一套微内核，两类场景零负担**：
  - **个人浅度用户（`solo` 预设）**：一份 `config.yaml` + `.env`，5 分钟启动 24/7 个人 AI 分身；单文件纯 Go 二进制（`CGO_ENABLED=0`），内置 SQLite 与零依赖 **Telegram Bot**（长轮询 + Inline 审批按钮），无需部署 Postgres/Redis/消息队列。
  - **企业 AI 员工团队（`team` / `rd-team` 预设）**：开箱启用多角色路由、内置**飞书（`lark-cli`）**与**钉钉（`dws`）**长连接通道（默认 `max_command_age: 90s`）、**GitHub / GitCode / GitLab** Forge 集成（含 Quick Actions 斜杠指令防注入清洗）、推理模型 `<think>` 标签剥离（`strip_think_tags`）、确定性人工审批闸门（`ALL_MANUAL` / `AUTO_LOW_RISK` / `AUTO`）、原子幂等审批流、仓库并发槽位锁、0-Token 后台巡检器与跨平台系统守护进程（`launchd` / `systemd`）。
- **内建可靠性、安全与成本治理护栏**：
  - **生产级可靠性底座**：持久化入站去重（`inbound_dedup`）、三段式 SQLite Outbox 副作用账本（`effects` 与人工 `xtwin effect reconcile` 核销）、远端故障暂存重放队列（`deferred_events`）、审批目标指纹防漂移（`target_fingerprint`，严格仅采信 `ActorID`）、Stage-1 确定性噪声快筛与路由级 `observe` 影子模式（`xtwin admission test`）。
  - **安全加固的嵌入式 Web 控制台**：单二进制 Web UI（`xtwin serve --web`），内建 CSP / Host 白名单 / CSRF 双提交校验、30 秒一次性登录票据（`xtwin web login-url`）以及零隐私 Prometheus `/metrics` 端点。
  - **防 Prompt 注入隔离**：所有外部不可信文本均经由 `PromptPayload` 动态反引号 / 紧凑围栏隔离。
  - **三阶段插件/Skill 安全审计（`xtwin security scan`）**：受限路径静态规则扫描（`SC01`–`SC05`/`PE01`/`EX01`/`PI01`/`CM01`）+ 按文件角色上下文降噪（红线与未检二进制/超大构件永不降级）+ 可选限额 LLM 意图一致性复核（`--with-llm`）。
  - **Token 成本账本与预算硬熔断（`xtwin usage summary`）**：支持缓存命中折算计费（`cache_read_per_1m` / `cache_write_per_1m`）、按月进度线性预测月底账单、`doctor` 预算健康卡片以及超额硬熔断（`ErrBudgetExceeded`）。
- **通用长期知识与记忆飞轮（`internal/knowledge`）**：
  - 以纯 Markdown 文件为唯一权威真源，支持 Mode A 本地目录 / Obsidian Vault（`obsidian://` 深链）与 Mode B 团队 Git 仓库（隔离 `git worktree` + Outbox `kb.git_publish` 开 PR/MR，物理禁止 `--force`）。
  - 零中间件内置 SQLite FTS5 + 纯 Go CJK 2/3-gram 与 ASCII 混合三路 RRF 检索（支持可选 Fail-Open 向量）、Pre-Dispatch 安全围栏注入、`kb__*` 内置工具（`kb__search`、`kb__read`、`kb__propose_draft`）、`xtwin kb lint` 巡检以及复用审批流的安全晋升（`xtwin kb promote` 自动重写全库 `[[wikilink]]`）。
- **三层非侵入式插件体系（深度用户零侵入扩展）**：
  - **L1 · 声明式技能包**：向 `plugins/` 目录放入 `plugin.yaml`、`SOUL.md`、`SKILL.md` 即可热注入路由与指令，零代码。
  - **L2 · 跨语言协议插件与原生 MCP**：使用任意语言通过 HTTP Webhook 或 `stdio` JSON-RPC 2.0 编写 Hook/Executor/Channel/Tracker，并原生接入社区 **MCP** Server（`stdio` 与 Streamable HTTP/SSE）进行多轮 Tool Calling。
  - **L3 · Go SDK 编译期组合（`xcaddy` 模式）**：通过 `pkg/sdk` 注册表与 `pkg/app.Run()` 编译企业专属单二进制发行版，完全不改动 XTwin 上游源码。

## 系统架构

<p align="center">
  <picture>
    <source media="(prefers-color-scheme: dark)" srcset="docs/assets/architecture-zh-dark.png">
    <source media="(prefers-color-scheme: light)" srcset="docs/assets/architecture-zh-light.png">
    <img alt="XTwin 系统架构" src="docs/assets/architecture-zh-light.png" width="100%">
  </picture>
</p>

<!-- 架构图源码：docs/assets/architecture.html（执行 ./docs/assets/render.sh 可一键重新生成） -->

## 5 分钟快速上手

### 0. AI Agent 一键引导配置（推荐）

克隆仓库后，直接复制下面这段提示词发给你的 AI 编程助手（Antigravity、Claude Code、Codex、Cursor 等）：

```text
请阅读本仓库的 .agents/skills/xtwin-setup/SKILL.md。先只读探测我本机已安装的 CLI、环境变量名以及现有 XTwin 工作区/端口占用情况，再分步引导我选择 solo 或 team/rd-team 模式、执行器与接入渠道（本机未安装的 multica/dws/lark-cli 等可选外设默认保持关闭或提供替代方案），完成 xtwin 构建及新建或增量更新指定 workspace 的配置，最后执行 xtwin doctor 与对话冒烟测试直到完全可用。
```

### 1. 构建单二进制（或使用 Docker）

```bash
make build
./bin/xtwin skill install   # 可选：将内置 xtwin-setup / xtwin-ops skills 同步安装到 ~/.agents/skills
```

也可直接构建多阶段精简容器镜像：

```bash
docker build -t xtwin:local .
docker run --rm xtwin:local version
```

### 2. 初始化工作区

按需选择 `solo`（个人分身）、`team`（通用多角色团队）或 `rd-team`（研发团队，含 Forge/飞书/后台调度模板）：

```bash
./bin/xtwin init --preset solo --dir ./my-twin
```

### 3. 运行可行动健康体检

```bash
./bin/xtwin doctor --workspace ./my-twin
```

### 4. 对话测试、安全扫描与成本查看

```bash
# 全链路冒烟测试（Event -> Hooks -> Router -> Gate -> Executor -> Audit）
./bin/xtwin chat --workspace ./my-twin "帮我总结今天最重要的 3 件事"

# 安装第三方 Skill / 插件前先执行三阶段安全审计
./bin/xtwin security scan ./examples/plugins/daily-brief-pack

# 查看当月 Token 消耗、缓存节省、各 Agent 成本分布与月底线性预测
./bin/xtwin usage summary --workspace ./my-twin

# 启动统一常驻进程并打开单二进制内嵌 Web 控制台（http://127.0.0.1:8080）
./bin/xtwin serve --workspace ./my-twin --web
```

接入真实大模型（OpenAI、DeepSeek、Ollama、vLLM、LiteLLM 或任意 OpenAI 兼容网关）时，只需在 `my-twin/config.yaml` 中将 `executor.type` 改为 `openai`，配置 `model` 与 `base_url`，并在 `my-twin/.env` 中填入对应 API Key。

更多配置（预算硬熔断、飞书/GitHub/GitCode 接入与 `launchd`/`systemd` 守护服务安装）请阅读 [docs/QUICKSTART.md](docs/QUICKSTART.md)。

## 常用 CLI 命令一览

| 命令 | 说明 |
| :--- | :--- |
| `xtwin init` | 按 `solo` / `team` / `rd-team` 预设生成工作区（`config.yaml`、`.env.example`、`SOUL.md`） |
| `xtwin doctor` | 聚合诊断配置、SQLite、预算、Outbox、暂存队列、知识库健康度、插件与 MCP 探活 |
| `xtwin chat` | 通过微内核全链路执行一次对话并输出结构化 JSON |
| `xtwin serve` | 启动统一守护进程（飞书等交互式 IM 通道 + 0-Token 后台任务） |
| `xtwin approval` | 发起、查询、批准、延后或拒绝人工审批记录 |
| `xtwin effect` | 查看 Outbox 副作用账本并带证据核销 `running`/`unknown` 记录（`list`、`reconcile`） |
| `xtwin deferred` | 查看与演练/重放远端不可达时暂存的入站事件（`list`、`replay`） |
| `xtwin admission` | 离线零 Token 预演 Stage-1 噪声门禁、路由与 `observe` 影子模式（`test`） |
| `xtwin web` | 签发 30 秒一次性 Web 控制台登录票据（`login-url`）及查看脱敏 Bearer Token（`token`） |
| `xtwin kb` | 同步、混合检索、巡检、管理草稿、审批晋升与归档 Markdown/Obsidian/Git 知识库 |
| `xtwin job` | 列出、演练（`--dry-run`）或执行 0-Token 后台巡检任务（含 `deferred_replayer`、`data_retention_pruner`、`kb_vault_sync`） |
| `xtwin service` | 生成、安装（`--load`）、查看状态或卸载系统级守护进程（`launchd` / `systemd`：`io.xtwin.<workspace>`） |
| `xtwin security scan` | 对插件、技能包或代码目录执行三阶段安全审计（支持 `--with-llm` 复核） |
| `xtwin usage` | 查询月度 Token 成本与月底预测（`summary`），以及逐 Agent 低成本模型推荐模拟（`recommend`） |
| `xtwin why` | 按 `request_id`、任务、审批、Outbox 副作用等关联回溯完整因果时间线（`why <ref>`） |
| `xtwin store` | 在线校验并备份 SQLite 状态库（`backup`），或原子校验恢复指定备份文件（`restore`） |
| `xtwin route` | 离线零副作用运行路由与准入基准评测集并输出 Precision/Recall/F1（`eval`） |
| `xtwin channel` / `xtwin node` | 查看通道健康并同步原生 `/` 菜单（`list`、`sync-commands`），或以受限 `stdio` 启动远程节点服务（`--stdio`） |
| `xtwin plugin` / `xtwin mcp` | 查看已加载的 L1/L2/L3 插件，或列出/调用 MCP Server 工具 |
| `xtwin gate` / `xtwin audit` | 切换审批模式、一键暂停/恢复工作区并检索审计日志 |
| `xtwin task` / `xtwin forge` | 管理本地任务/并发槽位以及 GitHub / GitCode / GitLab PR/MR |

## 非侵入式插件示例

- **L1 · 声明式技能包**：[`examples/plugins/daily-brief-pack/`](examples/plugins/daily-brief-pack/) —— 零代码热注入 `/brief` 路由与 `SOUL.md`/`SKILL.md`。
- **L2 · 原生 MCP 工具服务**：[`examples/plugins/mcp-notes-server/`](examples/plugins/mcp-notes-server/) —— 本地 MCP 服务直连 `openai` 多轮 Tool Calling。
- **L2 · HTTP Webhook 治理钩子**：[`examples/plugins/webhook-guard/`](examples/plugins/webhook-guard/) —— 零依赖 Python 插件，在 `before_dispatch` 阶段拦截高危指令。
- **L3 · Go SDK 定制发行版**：[`examples/plugins/sdk-custom-build/`](examples/plugins/sdk-custom-build/) —— 独立可编译 Go 模块，通过 `pkg/app.Run()` 零侵入集成自有插件。

完整插件开发指南请参阅 [docs/PLUGIN_GUIDE.md](docs/PLUGIN_GUIDE.md)。

## 相关文档

- [快速入门指南（QUICKSTART）](docs/QUICKSTART.md)
- [非侵入式插件开发指南（L1 / L2 / L3）](docs/PLUGIN_GUIDE.md)
- [RFC-001：微内核与三层非侵入式插件架构](docs/architecture/RFC-001-microkernel-and-plugins.md)
- [RFC-002：运行时控制闭环、渠道无关审批与 OS 守护](docs/architecture/RFC-002-runtime-control-loop.md)
- [RFC-003：Pi / Oh-My-Pi（`omp`）直连执行器与逐 Agent 混合路由](docs/architecture/RFC-003-pi-executor.md)
- [RFC-004：生产级可靠性内核与通用知识记忆飞轮](docs/architecture/RFC-004-reliability-and-knowledge-flywheel.md)
- [贡献指南（CONTRIBUTING）](CONTRIBUTING.md)
- [AGENTS.md](AGENTS.md)

## 开源协议

基于 [Apache License 2.0](LICENSE) 开源。
