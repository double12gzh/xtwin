# XTwin 快速入门指南

本指南将带你从全新编译的二进制文件出发，快速搭建可运行的**个人 AI 分身（`solo`）**或**企业级 AI 员工团队（`team` / `rd-team`）**，并启用预算护栏、安全扫描与操作系统守护进程托管。全部 29 个命令与参数详情请参阅 [CLI 命令参考](CLI_REFERENCE.md)。

---

## Option A：通过 AI 编程助手自动配置（推荐）

希望获得端到端的引导式配置？克隆仓库后，将以下提示词粘贴给你的 AI 编程助手（Antigravity、Claude Code、Codex、Cursor 等）。它会自动探测本机已安装的 CLI（`ollama`、`claude`、`codex`、`gemini`、`omp`、`dws`、`lark-cli` 等），规避多工作区端口或标签冲突，配置 `.env` + `config.yaml`，并验证 `xtwin doctor` 与 `xtwin chat`——若采用此路径，可跳过下方的 Option B：

```text
阅读本仓库中的 .agents/skills/xtwin-setup/SKILL.md。
1. 先探测我的本地环境以及已有的 XTwin 工作区。
2. 引导我选择 solo 还是 team/rd-team、执行器以及渠道
   （除非我主动要求配置，否则保持缺失的可选 CLI 如 multica/dws/lark-cli 处于禁用状态）。
3. 构建 xtwin，初始化或增量更新我的工作区，并通过
   xtwin doctor 和一次实时 chat 冒烟测试验证就绪状态。
```

---

## Option B：手动配置（CLI / Docker）

### 1. 安装或构建 `xtwin`

#### 从源码构建（Go 1.26+）

```bash
git clone https://github.com/double12gzh/xtwin.git
cd xtwin
make build
./bin/xtwin version
```

#### 或通过 Docker / Compose 容器运行

官方多架构镜像（`ghcr.io/double12gzh/xtwin:latest`，支持 `linux/amd64` 与 `linux/arm64`）固定以非 root 用户 `1000:1000` 运行，内置 `tini`、`git`、`openssh-client`，默认设置 `XTWIN_WORKSPACE=/workspace` 并声明 `EXPOSE 8080`：

```bash
# 直接使用官方预构建镜像 + 命名卷初始化与体检（Linux 推荐命名卷以避免宿主机目录 UID 权限冲突；
# 若使用 bind mount，请确保宿主机目录对 UID/GID 1000:1000 可写）。
# 可选：如需基于源码本地构建，可执行 docker build -t xtwin:local .
docker run --rm -v xtwin-ws:/workspace ghcr.io/double12gzh/xtwin:latest init --preset solo
docker run --rm -v xtwin-ws:/workspace ghcr.io/double12gzh/xtwin:latest doctor

# 启动守护进程与内嵌 Web 控制台（非回环地址监听必须显式设置 XTWIN_WEB_TOKEN）
docker run -d --name xtwin \
  -p 127.0.0.1:8080:8080 \
  -v xtwin-ws:/workspace \
  -e XTWIN_EXECUTOR_TYPE=openai \
  -e OPENAI_API_KEY="sk-..." \
  -e XTWIN_WEB_TOKEN="$(openssl rand -hex 32)" \
  ghcr.io/double12gzh/xtwin:latest serve --web-addr 0.0.0.0:8080

docker exec xtwin xtwin web login-url --base-url http://127.0.0.1:8080
```

也可以直接使用仓库根目录的 [`docker-compose.yml`](../../docker-compose.yml)：

```bash
# Solo SQLite 模式（默认）
docker compose run --rm xtwin init --preset solo
XTWIN_WEB_TOKEN="$(openssl rand -hex 32)" XTWIN_EXECUTOR_TYPE=openai OPENAI_API_KEY="sk-..." docker compose up -d
docker compose exec xtwin xtwin web login-url --base-url http://127.0.0.1:8080

# Team / 多副本 PostgreSQL HA 模式（通过共享会话密钥支持跨副本登录与审批确认链接）
docker compose --profile postgres run --rm xtwin init --preset team
XTWIN_STORE_DRIVER=postgres \
XTWIN_POSTGRES_DSN="postgres://xtwin:xtwin@postgres:5432/xtwin?sslmode=disable" \
XTWIN_WEB_TOKEN="$(openssl rand -hex 32)" \
XTWIN_WEB_SESSION_KEY="$(openssl rand -hex 32)" \
  docker compose --profile postgres up -d
```

> **容器与 Kubernetes 部署说明**：
> - **反向代理与探针**：可通过 `XTWIN_WEB_PUBLIC_URL`（如 `https://xtwin.example.com`）和可选的 `XTWIN_WEB_EXPECTED_HOSTS`（逗号分隔）配置公网域名。非回环监听（`0.0.0.0:8080`）下，`GET`/`HEAD /healthz` 会自动放行 loopback、RFC1918 私网、RFC 6598 CGNAT（`100.64.0.0/10`）及链路本地 IP 的 `Host` 请求头，确保 K8s kubelet 探针正常通过，同时继续拦截未配置的公网域名。
> - **多副本共享会话**：多副本部署时请设置 `XTWIN_WEB_SESSION_KEY`（至少 16 个字符，建议用 `openssl rand -hex 32` 生成 64 位十六进制密钥），以保证浏览器 Session Cookie 与 `/act/{token}` 确认链接在多 Pod 间无需 RWX 共享卷即可验签通过。
> - **能力边界**：纯 Go 执行器（`echo`、`openai`）、Telegram 长轮询、HTTP Webhook、HTTP/SSE MCP、SQLite/PostgreSQL 存储、本地/Git 知识库以及 `git`/`ssh` 开箱即用；依赖外部二进制的适配器（飞书 `lark-cli`、钉钉 `dws`、`omp`/`pi`、`multica`、`orca`）未内置在基础镜像中，需基于 `FROM ghcr.io/double12gzh/xtwin:latest` 构建衍生镜像。

---

### 2. 个人 AI 分身（`solo` 预设）

在仓库外部初始化一个个人工作区：

```bash
./bin/xtwin init --preset solo --dir ~/my-twin
./bin/xtwin doctor --workspace ~/my-twin
./bin/xtwin chat --workspace ~/my-twin "Draft a focused agenda for my afternoon"
```

#### 连接你的 LLM 提供商

编辑 `~/my-twin/config.yaml`：

```yaml
executor:
  type: openai
  model: gpt-4o-mini
  base_url: https://api.openai.com/v1 # 适用于 DeepSeek、Ollama、vLLM、LiteLLM 等
  api_key_env: OPENAI_API_KEY
  timeout: 60s
```

将你的 API 密钥写入 `~/my-twin/.env`（切勿提交 `.env`）：

```dotenv
OPENAI_API_KEY=sk-...
```

重新运行诊断与对话：

```bash
./bin/xtwin doctor --workspace ~/my-twin
./bin/xtwin chat --workspace ~/my-twin "Summarize what tools you have available"
# 启动单二进制内嵌 Web 控制台（对话、审批、预算、安全扫描、doctor 诊断）
./bin/xtwin serve --workspace ~/my-twin --web
# 在浏览器打开 http://127.0.0.1:8080（远程访问请使用 --web-addr 0.0.0.0:8080 + XTWIN_WEB_TOKEN）
# 签发 30 秒一次性 Web 控制台登录 URL（/console/login?ticket=...，绝不在 URL 中暴露 XTWIN_WEB_TOKEN）
./bin/xtwin web login-url --workspace ~/my-twin
```

`GET /metrics` 随 Web 控制台 API 一并提供经鉴权的零 PII Prometheus 指标。

---

### 3. 启用 Token 成本账本与预算硬熔断

在 `config.yaml` 中添加 `budget:` 配置段，即可追踪缓存感知的美元开销、在 `xtwin doctor` 中展示预算健康卡片，并可在达到月度上限时自动熔断请求：

```yaml
budget:
  monthly_limit_usd: 20.0
  warn_percent: 80
  hard_stop: true
  pricing:
    gpt-4o-mini:
      input_per_1m: 0.15
      output_per_1m: 0.60
      cache_read_per_1m: 0.075
      cache_write_per_1m: 0.15
    default:
      input_per_1m: 1.00
      output_per_1m: 3.00
      cache_read_per_1m: 0.25
```

随时查看花费、月末线性预测以及各 Agent 的低成本模型替换建议：

```bash
./bin/xtwin usage summary --workspace ~/my-twin
./bin/xtwin usage summary --workspace ~/my-twin --month 2026-11
./bin/xtwin usage recommend --workspace ~/my-twin
```

---

### 4. 企业级 AI 员工团队（`team` / `rd-team` 预设）

```bash
./bin/xtwin init --preset rd-team --dir ~/team-workspace
```

`rd-team` 工作区开箱即包含：

- 多角色 Agent（`triage`、`pm`、`backend-dev`、`qa`）及斜杠路由前缀（`/triage`、`/pm`、`/api`、`/qa`）。
- 确定性人工介入（Human-in-the-Loop）闸门（默认 `ALL_MANUAL`）+ 原子化 `xtwin approval` CLI 与交互式飞书卡片。
- GitHub、GitCode 与 GitLab Forge 集成（`xtwin forge pr list|create` 与 `xtwin forge check-branch`；设置 `repos.<name>.forge: gitlab` 及可选 `api_base`，默认开启 `block_quick_actions: true` 以净化危险的句首 `/merge`、`/approve` 等快捷指令）。
- 0-Token 后台任务（`forge_pr_reconciler`、`tracker_watcher`、`health_watchdog`、`deferred_replayer`、`data_retention_pruner`、`kb_vault_sync`），支持 `--dry-run` 预演：

```bash
./bin/xtwin job list --workspace ~/team-workspace
./bin/xtwin job run health_watchdog --dry-run --workspace ~/team-workspace
```

---

### 5. 接入 IM 渠道（Telegram、通过 `dws` 接入钉钉，或飞书）

XTwin 内置三个零硬编码的 `ServeableChannel` 适配器，可直接在 `config.yaml` 中启用：

#### Telegram Bot（纯 Go 实现，零外部依赖）

1. 从 `@BotFather` 获取 Token，并将 `TELEGRAM_BOT_TOKEN=...` 写入 `<workspace>/.env`。
2. 在 `config.yaml` 中启用 `channels.telegram`：

```yaml
channels:
  telegram:
    enabled: true
    token_env: TELEGRAM_BOT_TOKEN
    default_chat_id: "123456789" # 可选：主动告警 / 审批通知群或私聊 ID
```

支持长轮询、群组 `@bot` 提及过滤、`/cmd@BotName` 规范化，以及原生 Inline Keyboard 审批按钮（`Approve` / `Defer` / `Reject`）。

#### 钉钉（严格通过 `dws` CLI 接入）

1. 安装并登录官方钉钉 CLI：`dws auth login`。
2. 在 `config.yaml` 中启用 `channels.dingtalk`：

```yaml
channels:
  dingtalk:
    enabled: true
    listen_kind: at-me # at-me | sender | group | all-direct | all-group
    send_as: user      # user | bot（bot 模式需要配置 robot_code）
    reply_mode: quote  # quote (+messages-reply) | send (+messages-send)
    max_command_age: 90s # 默认 90s；丢弃过期的重放控制命令
    # profile: "corpId:userId" # 可选：多组织 dws profile
```

`xtwin doctor` 会执行只读的 `dws auth status --readonly --format json`，`xtwin serve` 则通过 `dws event +listen-im`（或显式 `dws event consume` keys）流式接收扁平化的 NDJSON 事件（2 MiB 帧缓冲、`DWS_DISABLE_KEYCHAIN=1`、`Stdin=nil`），并在退出时通过 `SIGTERM` 优雅清理。

---

### 6. 安装前审计第三方插件与技能包

在将任何第三方技能包或插件复制到 `<workspace>/plugins/` 之前，先运行 XTwin 的三阶段安全审计：

```bash
# 阶段 1（受限静态扫描）+ 阶段 2（基于文件角色的降噪器）
./bin/xtwin security scan /path/to/plugin-or-skill

# 可选阶段 3：预算封顶的 LLM 意图一致性审查（最多 6 个文件 / 10,000 字符）
./bin/xtwin security scan /path/to/plugin-or-skill --with-llm --workspace ~/my-twin
```

发现 `high_risk` 风险项时将以退出码 `2`（`ErrSecurityHighRisk`）退出，因此你可以将 `xtwin security scan` 直接接入 CI/CD 流水线。

---

### 7. 作为受托管的后台守护进程运行

在安装系统服务之前，先生成并检查服务清单（macOS 为 `launchd`，Linux 为 `systemd --user`）：

```bash
./bin/xtwin service install --dry-run --workspace ~/team-workspace
./bin/xtwin service install --load --workspace ~/team-workspace
./bin/xtwin service status --workspace ~/team-workspace
```

每个工作区都会获得独立的服务标签（`io.xtwin.<workspace>`），因此多个工作区可以干净地并行运行而互不冲突。

> **Linux `systemd --user` 说明：**
> - 在无头 Linux 服务器上，请开启用户级 linger 以保证退出 SSH 后守护进程继续运行并支持开机自启：`sudo loginctl enable-linger "$USER"`。
> - 生成的 unit 文件使用 `StandardOutput=append:`（要求 `systemd >= 240`，适用于 Ubuntu 20.04+、Debian 10+、RHEL 8+ 等）；CentOS 7 等旧版发行版需手动调整日志配置或改用 Docker 运行。

---

### 8. 生产级可靠性：Outbox、延迟队列、`target_fingerprint` 与 `observe` 模式

XTwin 将入站去重（`inbound_dedup`）、外部写副作用（`effects` Outbox 账本）以及延迟入站事件（`deferred_events`）持久化在嵌入式 SQLite 中。

#### Outbox 副作用（`xtwin effect list|reconcile`）

外部写操作（IM 回复、Forge PR/MR 创建、Git 知识库回写）均通过 XTwin 的三阶段 `EffectRunner`（`Reserve` 事务 → 事务外执行外部 I/O → `Finalize` 事务）运行。若外部调用超时或中途崩溃，该副作用会转换至 `unknown` 状态并阻止盲目自动重试（`ErrEffectUncertain` / doctor 诊断卡片 `outbox_uncertain`）。请先核实外部系统状态，随后附带非空证据手动对账：

```bash
./bin/xtwin effect list --status uncertain --workspace ~/team-workspace
./bin/xtwin effect reconcile EFF-... --to succeeded --evidence "MR #42 confirmed on GitLab" --workspace ~/team-workspace
```

`data_retention_pruner` 仅在超过 `outbox.retention_days`（默认 `30` 天）后清理终态副作用（`succeeded`/`dropped`），绝不会删除 `running` 或 `unknown` 记录。

#### 延迟事件队列（`xtwin deferred list|replay`）

当远端只读依赖暂时不可达时，XTwin 会将入站事件暂存入 `deferred_events`（`outbox.deferred_ttl: 24h`、`outbox.deferred_max_items: 200`），而不会创建重复任务（由 doctor 诊断卡片 `deferred_queue` 监控）：

```bash
./bin/xtwin deferred list --workspace ~/team-workspace
./bin/xtwin deferred replay --dry-run --workspace ~/team-workspace
./bin/xtwin deferred replay --workspace ~/team-workspace
```

#### 阶段 1 噪声过滤与按 Agent 配置的 `observe` 影子模式

启用零 Token 确定性噪声过滤（`filter_pure_ack`、`min_length`、`ignore_patterns`、`max_inline_chars`），并通过 `admission_mode: observe` 安全地演练 Agent 路由（仅在 `audit_logs` 中记录 `event.observe_shadow`，不消耗 LLM Token，也不发出任何出站回复）：

```yaml
admission:
  enabled: true
  filter_pure_ack: true
  min_length: 2
  max_inline_chars: 16384
  ignore_patterns:
    - "(?i)^FYI:"

agents:
  triage:
    admission_mode: observe # auto | observe
```

离线零 Token、零数据库写入地预览过滤判定与路由结果：

```bash
./bin/xtwin admission test "/triage check build status" --channel dingtalk --actor user-123 --workspace ~/team-workspace
```

#### 审批 `target_fingerprint` 守卫

审批会对获批的操作目标计算确定性 SHA-256 `target_fingerprint`（仅限 `ActorID` 鉴权），并将执行绑定至 Outbox 幂等键 `approval:<approval_id>:<target_fingerprint>`，从而拒绝目标漂移（`ErrFingerprintMismatch`）。

---

### 9. 知识与记忆飞轮（本地 / Obsidian 与模式 B Git）

磁盘或 Git 中的 Markdown 文件始终是唯一的权威真源；SQLite FTS5（`kb_notes`、`kb_notes_fts`）作为可重建、零中间件的检索索引，采用纯 Go CJK 2/3-gram + ASCII 标识符分词、三路 RRF（`k=60`）排序以及可选的 Fail-Open 向量嵌入。

#### 模式 A：本地目录或 Obsidian Vault

> **注意**：`root_path` 必须是绝对路径（例如 `/Users/you/Documents/MyObsidianVault`）或工作区相对路径（例如 `./vault`）；`config.yaml` 不会对开头的 `~` 做 Shell 展开。

```yaml
knowledge:
  enabled: true
  vaults:
    - id: default
      mode: local
      root_path: /path/to/MyObsidianVault # 绝对路径或工作区相对路径（如 ./vault）；不会展开 ~
      obsidian_vault_name: "MyObsidianVault" # 生成 obsidian://open?vault=...&file=... 链接
      drafts_dir: "00-Drafts"
      published_dir: "01-Notes"
  inject:
    enabled: true
    top_k: 3
    max_chars: 2400
    include_curated_drafts: false
```

#### 模式 B：团队 Git 知识库

切换为 `mode: git` 即可通过 `git fetch` / `git diff`（`sync_cursors`）同步，并在隔离的 `git worktree` 中通过 Outbox `kb.git_publish` 回写（支持 `pr_branch`、带 3 次重试 PR 降级的 `direct_push` 或 `readonly`；绝不使用 `git push --force`）：

```yaml
knowledge:
  enabled: true
  vaults:
    - id: team-kb
      mode: git
      git_remote_url: "https://gitlab.example.com/org/team-kb.git"
      git_default_branch: "main"
      git_write_strategy: "pr_branch" # pr_branch | direct_push | readonly
      drafts_dir: "00-Drafts"
      published_dir: "01-Notes"
```

#### 派发前注入、`kb__*` 工具、CLI 与 Doctor 卡片

启用后，XTwin 会在派发前注入带围栏的知识命中片段，通过 `sdk.ToolProvider` 与 MCP 工具一同暴露 `kb__search`、`kb__read` 和 `kb__propose_draft`，在后台运行 `kb_vault_sync`，并在 `xtwin doctor` 中启用 `kb_index_freshness` 与 `kb_health` 检查：

```bash
./bin/xtwin kb sync --workspace ~/my-twin                 # 增量同步（--rebuild 执行全量重建索引）
./bin/xtwin kb search "SQLite WAL" --top-k 5 --workspace ~/my-twin
./bin/xtwin kb lint --stale-days 90 --workspace ~/my-twin # 检查失效 [[wikilink]]、非法 frontmatter、过期或僵尸笔记
./bin/xtwin kb drafts --status pending_review --workspace ~/my-twin
./bin/xtwin kb promote KBD-... --workspace ~/my-twin      # 审批门控移动 + 全局 [[wikilink]] 重写
./bin/xtwin kb archive 01-Notes/old.md --workspace ~/my-twin
```

---

### 10. 控制面 API 与运行时安全加固概览

- **Web 控制台安全与登录票据**：强制启用 CSP（`frame-ancestors 'none'`）、`X-Frame-Options: DENY`、`X-Content-Type-Options: nosniff`、`Cache-Control: no-store`、`web.expected_hosts` Host 校验（默认仅限 loopback）、`HttpOnly; SameSite=Strict` 会话 Cookie + `X-XTwin-CSRF` 双提交（`GET /console/login?ticket=...`），并兼容 Bearer 鉴权。
- **可观测性与运维 API**：
  - `GET /metrics` —— 经鉴权的零 PII Prometheus 指标。
  - `GET /api/v1/effects` 与 `POST /api/v1/effects/{id}/reconcile` —— 查看与对账 Outbox 副作用。
  - `GET /api/v1/deferred` 与 `POST /api/v1/deferred/replay` —— 查看与重放延迟入站事件。
  - `POST /api/v1/kb/search`、`POST /api/v1/kb/sync`、`GET /api/v1/kb/lint`、`GET /api/v1/kb/drafts` —— 检索与治理知识库。
- **推理输出清洗**：`executor.strip_think_tags` 默认为 `true`，用于在 `OpenAIExecutor` 中剥离 `<think>...</think>` 推理块。
