<div align="center">
  <picture>
    <source media="(prefers-color-scheme: dark)" srcset="docs/assets/logo-wordmark-dark.svg">
    <source media="(prefers-color-scheme: light)" srcset="docs/assets/logo-wordmark-light.svg">
    <img alt="XTwin (xtwin)" src="docs/assets/logo-wordmark-light.svg" height="64">
  </picture>

  <p>
    <strong>轻量级、纯 Go、可插拔的 AI 数字分身与 AI 员工中枢。</strong><br>
    一套微内核同时支撑个人 5 分钟开箱即用的 AI 分身（<code>solo</code>）与企业级可治理 AI 员工团队（<code>team</code> / <code>rd-team</code>）。
  </p>

  <p>
    <a href="README.md">English</a> · <a href="README.zh-CN.md">简体中文</a>
  </p>

  <p>
    <a href="https://github.com/double12gzh/xtwin/actions/workflows/ci.yml"><img alt="CI" src="https://github.com/double12gzh/xtwin/actions/workflows/ci.yml/badge.svg"></a>
    <a href="https://github.com/double12gzh/xtwin/releases"><img alt="Release" src="https://img.shields.io/github/v/release/double12gzh/xtwin"></a>
    <a href="LICENSE"><img alt="License" src="https://img.shields.io/badge/License-Apache--2.0-blue.svg"></a>
    <a href="https://go.dev/"><img alt="Go" src="https://img.shields.io/badge/Go-1.26+-00ADD8.svg"></a>
    <a href="Makefile"><img alt="Pure Go" src="https://img.shields.io/badge/CGO__ENABLED-0-brightgreen.svg"></a>
  </p>
</div>

---

## 快速演示

### 个人 AI 分身（`solo`）

工作区体检、全链路对话、缓存感知 Token 成本账本与多工作区总览（`doctor` → `chat` → `usage summary` → `workspace list`）：

<p align="center">
  <img alt="XTwin 个人 AI 分身演示" src="docs/assets/demo-solo.gif" width="100%">
</p>

### 企业可治理 AI 员工团队（`rd-team`）

团队体检、多角色 `/triage` 路由、`ALL_MANUAL` 确定性审批队列与完整因果链回溯（`doctor` → `chat` → `approval list` → `why`）：

<p align="center">
  <img alt="XTwin 团队审批治理演示" src="docs/assets/demo-team.gif" width="100%">
</p>

> 📚 **完整文档**
>
> - [快速入门指南](docs/QUICKSTART.md) — 个人（`solo`）与企业（`team` / `rd-team`）配置详解
> - [CLI 命令手册](docs/CLI_REFERENCE.md) — 全部 29 个命令与 6 份领域专题指南
> - [非侵入式插件指南](docs/PLUGIN_GUIDE.md) — L1 声明式包、L2 协议/MCP 与 L3 Go SDK

---

## 为什么选择 XTwin？

- **一套微内核，两类场景零负担**：
  - **个人用户（`solo` 预设）**：5 分钟初始化并启动 24/7 个人 AI 分身；单文件纯 Go 二进制（`CGO_ENABLED=0`），内置 SQLite 与零依赖 **Telegram Bot**（支持 Inline 审批按钮），无需部署外部数据库或消息队列。
  - **企业团队（`team` / `rd-team` 预设）**：多角色斜杠路由、内置**飞书（`lark-cli`）**与**钉钉（`dws`）**长连接通道、**GitHub / GitCode / GitLab** Forge 集成、确定性审批闸门（`ALL_MANUAL` / `AUTO_LOW_RISK` / `AUTO`）、并发槽位锁、0-Token 后台巡检以及系统级守护进程（`launchd` / `systemd`）。
- **多工作区舰队与单二进制 Web 控制台**：
  - 支持 `@alias` 发现与巡检本机全部工作区（`xtwin workspace list`），提供只读聚合控制台（`xtwin hub serve`）、嵌入式单二进制 Web UI（`xtwin serve --web`，30 秒一次性票据登录）以及 `config.local.yaml` 本机差异覆盖。
- **内建可靠性、安全与成本治理护栏**：
  - 持久化入站去重、三段式 SQLite Outbox 账本（`xtwin effect reconcile`）、远端故障暂存重放、Prompt 围栏隔离、三阶段插件/Skill 安全审计（`xtwin security scan`）以及缓存折算预算硬熔断（`xtwin usage summary`）。
- **通用长期知识与记忆飞轮**：
  - 以纯 Markdown 文件为唯一真源，同时支持本地/Obsidian Vault 与团队 Git 仓库（隔离 `git worktree` 开 PR/MR 回写），内置纯 Go CJK/ASCII FTS5 混合检索、Pre-Dispatch 注入、`kb__*` 工具、`xtwin kb lint` 与审批晋升。
- **三层非侵入式插件体系**：
  - **L1 · 声明式技能包**：向 `plugins/` 放入 `plugin.yaml`、`SOUL.md`、`SKILL.md` 即可热注入路由与指令，零代码。
  - **L2 · 跨语言协议插件与原生 MCP**：用任意语言通过 HTTP Webhook 或 `stdio` JSON-RPC 2.0 扩展组件，并原生对接 **MCP** Server 进行多轮 Tool Calling。
  - **L3 · Go SDK 编译期组合（`xcaddy` 模式）**：通过 `pkg/sdk` 与 `pkg/app.Run()` 编译专属单二进制发行版，不修改上游源码。

## 系统架构

<p align="center">
  <picture>
    <source media="(prefers-color-scheme: dark)" srcset="docs/assets/architecture-zh-dark.png">
    <source media="(prefers-color-scheme: light)" srcset="docs/assets/architecture-zh-light.png">
    <img alt="XTwin 系统架构" src="docs/assets/architecture-zh-light.png" width="100%">
  </picture>
</p>

<!-- 架构图源码：docs/assets/architecture.html（执行 ./docs/assets/render.sh 可一键重新生成） -->

## 单二进制内嵌 Web 控制台

通过 `xtwin serve --web` 启动单二进制 Web UI，并使用 30 秒一次性票据（`xtwin web login-url`）安全登录，一站式处理待办收件箱、审批队列、实时微内核对话、Token 预算与因果链追踪；多工作区场景还可配合只读 `xtwin hub serve` 全局聚合查看：

<p align="center">
  <img alt="XTwin 单二进制内嵌 Web 控制台演示" src="docs/assets/demo-web-zh.gif" width="100%">
</p>

## 5 分钟快速上手

以下**方式 A**（AI 助手端到端引导）与**方式 B**（手动 CLI / Docker）为**二选一**路径，按需任选其一即可。

### 方式 A · AI Agent 一键引导配置（推荐）

克隆仓库后，直接复制下面这段提示词发给你的 AI 编程助手（Antigravity、Claude Code、Codex、Cursor 等）。它会一次性完成环境探测、构建、配置与验证，无需再手动执行方式 B：

```text
请阅读本仓库的 .agents/skills/xtwin-setup/SKILL.md：
1. 先只读探测我本机已安装的 CLI、环境变量名以及现有 XTwin 工作区/端口占用；
2. 分步引导我选择 solo 或 team/rd-team 模式、执行器与接入渠道
   （未安装的 multica/dws/lark-cli 等可选外设默认保持关闭或提供替代方案）；
3. 完成 xtwin 构建及目标工作区配置，最后执行 xtwin doctor 与对话冒烟测试。
```

### 方式 B · 手动搭建（CLI / Docker）

#### 1. 构建单二进制（或使用 Docker）

```bash
make build

# 可选：将内置 xtwin-setup / xtwin-ops / xtwin-workflow skills 安装到 ~/.agents/skills
./bin/xtwin skill install
```

也可直接拉取官方预构建的多架构容器镜像运行（`ghcr.io/double12gzh/xtwin:latest`，支持 `linux/amd64` + `linux/arm64`，固定非 root `1000:1000`，默认 `XTWIN_WORKSPACE=/workspace`，暴露 `8080` 端口）：

```bash
# 直接拉取预构建镜像运行（也可以固定版本标签，如 :0.6.1）
docker pull ghcr.io/double12gzh/xtwin:latest
docker run --rm ghcr.io/double12gzh/xtwin:latest version
# 可选：如需基于源码本地构建 -> docker build -t xtwin:local .

# 使用 Compose 快速启动（支持 Solo SQLite 与 `--profile postgres` HA 模式，详见 docs/zh/QUICKSTART.md）
docker compose run --rm xtwin init --preset solo
XTWIN_WEB_TOKEN="$(openssl rand -hex 32)" XTWIN_EXECUTOR_TYPE=openai OPENAI_API_KEY="sk-..." docker compose up -d
```

#### 2. 初始化工作区

按需选择 `solo`（个人分身）、`team`（通用多角色团队）或 `rd-team`（研发团队，含 Forge/飞书/调度模板）：

```bash
./bin/xtwin init --preset solo --dir ~/my-twin
```

#### 3. 运行可行动健康体检

```bash
./bin/xtwin doctor --workspace ~/my-twin
```

#### 4. 对话测试、安全扫描与 Web 控制台

```bash
# 全链路微内核冒烟测试
./bin/xtwin chat -w ~/my-twin "帮我总结今天最重要的 3 件事"

# 安装第三方 Skill / 插件前先执行三阶段安全审计
./bin/xtwin security scan ./examples/plugins/daily-brief-pack

# 查看当月 Token 消耗、缓存节省与月底线性预测
./bin/xtwin usage summary -w ~/my-twin

# 启动统一常驻进程并打开单二进制内嵌 Web 控制台（http://127.0.0.1:8080）
./bin/xtwin serve -w ~/my-twin --web
```

接入真实大模型（OpenAI、DeepSeek、Ollama、vLLM、LiteLLM 或任意 OpenAI 兼容网关）时，只需在 `~/my-twin/config.yaml` 中将 `executor.type` 改为 `openai`，配置 `model` 与 `base_url`，并在 `~/my-twin/.env` 中填入对应 API Key。

更多配置（预算硬熔断、Telegram/飞书/钉钉接入、Forge 配置与 `launchd`/`systemd` 守护服务安装）请阅读 [docs/QUICKSTART.md](docs/QUICKSTART.md)。

## 核心 CLI 命令

所有子命令均支持全局 TTY 自适应输出（`-o auto|pretty|json`、`--detail`、`--no-color`，以及环境变量 `XTWIN_FORMAT` / `NO_COLOR`）：交互式终端默认展示彩色 Pretty 表格与摘要卡片（加 `--detail` 展开完整路径与元数据），管道与脚本环境自动输出结构化 JSON。

| 命令 | 说明 |
| :--- | :--- |
| `xtwin init` | 按 `solo` / `team` / `rd-team` 预设生成工作区（`config.yaml`、`.env.example`、`SOUL.md`） |
| `xtwin doctor` | 聚合诊断配置、SQLite、预算、Outbox、暂存队列、知识库健康度、插件与 MCP 探活 |
| `xtwin chat` | 通过微内核全链路（`Hooks -> Router -> Gate -> Executor -> Audit`）执行一次对话 |
| `xtwin serve` | 启动统一守护进程（交互式 IM 通道、0-Token 后台任务与可选 `--web` 控制台） |
| `xtwin approval` | 发起、查询、批准、延后或拒绝人工审批记录 |
| `xtwin usage` | 查询月度 Token 成本与预测（`summary`），或模拟低成本模型推荐（`recommend`） |
| `xtwin security scan` | 对插件、技能包或代码目录执行三阶段安全审计（支持 `--with-llm` 复核） |
| `xtwin workspace` / `hub` | 发现本机全部工作区（`list`）、校验/发布快照，或启动只读聚合控制台（`hub serve`） |

完整 **30** 个顶层命令、子命令与参数说明请参阅 [CLI 完整命令手册](docs/CLI_REFERENCE.md)（含 `why`、`kb`、`effect`、`deferred`、`admission`、`route`、`service`、`skill`、`forge`、`task`、`mcp`、`node`、`store` 等）。

## 非侵入式插件示例

- **L1 · 声明式技能包**：[`examples/plugins/daily-brief-pack/`](examples/plugins/daily-brief-pack/) —— 零代码热注入 `/brief` 路由与 `SOUL.md`/`SKILL.md`。
- **L2 · 原生 MCP 工具服务**：[`examples/plugins/mcp-notes-server/`](examples/plugins/mcp-notes-server/) —— 本地 MCP 服务直连 `openai` 多轮 Tool Calling。
- **L2 · HTTP Webhook 治理钩子**：[`examples/plugins/webhook-guard/`](examples/plugins/webhook-guard/) —— 零依赖 Python 插件，在 `before_dispatch` 阶段拦截高危指令。
- **L3 · Go SDK 定制发行版**：[`examples/plugins/sdk-custom-build/`](examples/plugins/sdk-custom-build/) —— 独立可编译 Go 模块，通过 `pkg/app.Run()` 零侵入集成自有插件。

完整插件开发指南请参阅 [docs/PLUGIN_GUIDE.md](docs/PLUGIN_GUIDE.md)。

## 相关文档

- [快速入门指南（QUICKSTART）](docs/QUICKSTART.md)
- [CLI 完整命令手册（全部 30 个命令）](docs/CLI_REFERENCE.md)
- [非侵入式插件开发指南（L1 / L2 / L3）](docs/PLUGIN_GUIDE.md)
- 内置 Agent 技能：[`xtwin-setup`](.agents/skills/xtwin-setup/SKILL.md) · [`xtwin-ops`](.agents/skills/xtwin-ops/SKILL.md) · [`xtwin-workflow`](.agents/skills/xtwin-workflow/SKILL.md)
- [RFC-001：微内核与三层非侵入式插件架构](docs/architecture/RFC-001-microkernel-and-plugins.md)
- [RFC-002：运行时控制闭环、渠道无关审批与 OS 守护](docs/architecture/RFC-002-runtime-control-loop.md)
- [RFC-003：Pi / Oh-My-Pi（`omp`）直连执行器与逐 Agent 混合路由](docs/architecture/RFC-003-pi-executor.md)
- [RFC-004：生产级可靠性内核与通用知识记忆飞轮](docs/architecture/RFC-004-reliability-and-knowledge-flywheel.md)
- [贡献指南（CONTRIBUTING）](CONTRIBUTING.md)
- [AGENTS.md](AGENTS.md)

## 开源协议

基于 [Apache License 2.0](LICENSE) 开源。
