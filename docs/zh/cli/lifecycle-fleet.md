# 工作区生命周期与多工作区舰队

> 返回 [CLI 命令总览](../CLI_REFERENCE.md)

用于初始化工作区、发现与升级多工作区舰队、运行只读 Hub 控制台、管理单工作区操作系统守护进程以及安装内置技能的命令。

| 命令 | 摘要 |
| :--- | :--- |
| [`xtwin init`](#xtwin-init) | 初始化 `solo`、`team` 或 `rd-team` 工作区脚手架 |
| [`xtwin workspace`](#xtwin-workspace) | 列出、校验、原子发布及升级工作区 |
| [`xtwin hub`](#xtwin-hub) | 启动或认证只读多工作区 Hub 控制台 |
| [`xtwin service`](#xtwin-service) | 安装、查看、启动、停止、重启或卸载操作系统守护进程 |
| [`xtwin skill`](#xtwin-skill) | 列出、检查、安装或卸载内置 Agent 技能 |
| [`xtwin version`](#xtwin-version) | 打印二进制版本号、Commit、Go 工具链及构建元数据 |

---

## `xtwin init`

初始化可直接运行的 XTwin 工作区脚手架（`config.yaml`、`.env.example`、`SOUL.md`、`data/`、`logs/`、`plugins/`）。

```text
xtwin init [flags]
```

| 参数 | 类型 | 默认值 | 说明 |
| :--- | :--- | :--- | :--- |
| `--preset` | `string` | `"solo"` | 工作区预设模板：`solo \| team \| rd-team` |
| `--dir` | `string` | `./my-xtwin` | 新工作区的目标目录 |
| `--force` | `bool` | `false` | 若已存在 `config.yaml` 则覆盖 |

```bash
xtwin init --preset solo --dir ~/my-twin
xtwin init --preset rd-team --dir ~/acme-rd
```

---

## `xtwin workspace`

发现宿主机工作区、离线校验 Prompt 与技能契约、原子发布非 TCC 运行时快照并编排升级流程。

### `xtwin workspace list`

从操作系统守护进程清单、`~/.xtwin/*/` 以及 `~/.xtwin/workspaces.yaml` 发现所有 XTwin 工作区。

```text
xtwin workspace list [flags]
```

| 参数 | 类型 | 默认值 | 说明 |
| :--- | :--- | :--- | :--- |
| `--deep` | `bool` | `false` | 深入检查隔离的 SQLite 闸门、审批、Outbox、暂存队列、知识库及开销 |
| `--probe-web` | `bool` | `true` | 探测本地回环 Web `/healthz` 端点 |

```bash
xtwin workspace list
xtwin workspace list --deep
```

### `xtwin workspace verify`

离线校验 Prompt 字符预算、片段引用、文件引用、只读边界以及 PII 合规性。

```text
xtwin workspace verify [flags]
```

| 参数 | 类型 | 默认值 | 说明 |
| :--- | :--- | :--- | :--- |
| `--max-prompt-chars` | `int` | `22000` | 单个 Agent 展开后 `SOUL`/Prompt 的最大字符预算 |

```bash
xtwin workspace verify -w @rd
```

### `xtwin workspace publish`

校验工作区契约并将运行时快照原子发布到 macOS TCC 受保护目录之外的路径。

```text
xtwin workspace publish [flags]
```

| 参数 | 类型 | 默认值 | 说明 |
| :--- | :--- | :--- | :--- |
| `--target` | `string` | `~/.xtwin/<workspace>` | 位于 macOS TCC 路径之外的目标运行时目录 |
| `--max-prompt-chars` | `int` | `22000` | 单个 Agent 展开后 `SOUL`/Prompt 的最大字符预算 |

```bash
xtwin workspace publish -w ~/src/acme-rd --target ~/.xtwin/acme-rd
```

### `xtwin workspace upgrade`

校验 SSOT 源工作区、发布运行时快照、同步知识库 Vault、重启操作系统守护进程并运行 `doctor`。

```text
xtwin workspace upgrade [@alias|runtime-dir] [flags]
```

| 参数 | 类型 | 默认值 | 说明 |
| :--- | :--- | :--- | :--- |
| `--all` | `bool` | `false` | 升级所有已知 SSOT 源目录的已发现工作区 |
| `--dry-run` | `bool` | `false` | 预览升级步骤，不修改运行时文件也不重启服务 |
| `--source` | `string` | — | 显式覆盖 SSOT 源目录（仅限单个目标） |
| `--max-prompt-chars` | `int` | `22000` | 单个 Agent 展开后 `SOUL`/Prompt 的最大字符预算 |
| `--rebuild-kb` | `bool` | `false` | 同步期间强制全量重建知识库索引 |
| `--skip-restart` | `bool` | `false` | 发布后不重启操作系统守护进程 |

```bash
xtwin workspace upgrade @rd --dry-run
xtwin workspace upgrade --all
```

---

## `xtwin hub`

为宿主机上所有已发现的工作区提供只读多工作区 Hub 控制台服务与登录认证。

### `xtwin hub serve`

```text
xtwin hub serve [flags]
```

| 参数 | 类型 | 默认值 | 说明 |
| :--- | :--- | :--- | :--- |
| `--addr` | `string` | `"127.0.0.1:8070"` | Hub 控制台监听地址 |
| `--allow-non-loopback` | `bool` | `false` | 允许 Hub 监听器绑定非回环地址 |

### `xtwin hub login-url`

签发有效期 30 秒的单次使用 Hub 控制台登录 URL，避免暴露 `XTWIN_HUB_TOKEN`。

```text
xtwin hub login-url [flags]
```

| 参数 | 类型 | 默认值 | 说明 |
| :--- | :--- | :--- | :--- |
| `--addr` | `string` | `"127.0.0.1:8070"` | 覆盖 Hub 监听地址 |
| `--base-url` | `string` | — | 显式覆盖 `http(s)://host:port` 基础 URL |
| `--ttl` | `duration` | `30s` | 单次使用登录票据的有效期 |

### `xtwin hub token`

查看 Hub 控制台 Bearer Token（默认脱敏掩码显示）。

```text
xtwin hub token [flags]
```

| 参数 | 类型 | 默认值 | 说明 |
| :--- | :--- | :--- | :--- |
| `--reveal` | `bool` | `false` | 在输出中显示原始 Hub Bearer Token |

### `xtwin hub service`

使用标签 `io.xtwin.hub` 管理 Hub 控制台的后台操作系统守护进程托管（macOS 上为 `launchd`，Linux 上为 `systemd --user`）。

- `xtwin hub service install`：生成（并可选加载）`io.xtwin.hub` 服务文件（`--addr`、`--allow-non-loopback`、`--dry-run`、`--load`、`--os`）。
- `xtwin hub service start`：清除维护哨兵文件并启动 `io.xtwin.hub`。
- `xtwin hub service stop`：停止 `io.xtwin.hub` 但不卸载服务。
- `xtwin hub service restart`：优雅停止并重启 `io.xtwin.hub`。
- `xtwin hub service status`：查看 `io.xtwin.hub` 守护进程状态及 PID。
- `xtwin hub service uninstall`：卸载并删除 `io.xtwin.hub` 服务文件。

```bash
xtwin hub serve
xtwin hub login-url
xtwin hub service install --load
xtwin hub service status
```

---

## `xtwin service`

使用隔离标签（`io.xtwin.<workspace>`）管理单工作区的操作系统守护进程托管（macOS 上为 `launchd`，Linux 上为 `systemd --user`）。

### 子命令

- `xtwin service install`：生成（并可选加载）`launchd` plist 或 `systemd` user unit。
  - `--os string`（`"darwin"`）：目标操作系统格式（`darwin \| linux`）
  - `--dry-run`：预览生成的服务文件，不写入系统目录
  - `--load`：通过 `launchctl`/`systemctl` 立即注册并启动守护进程
- `xtwin service ps`：列出当前宿主机上所有 XTwin 工作区守护进程及 Web 健康状态。
- `xtwin service status`：检查当前工作区的操作系统守护进程是否已安装并正在运行。
- `xtwin service start [--all]`：清除 `.manually-stopped` 哨兵文件并启动已安装的守护进程。
- `xtwin service stop [--all]`：干净停止守护进程（不卸载）并创建 `.manually-stopped` 文件。
- `xtwin service restart [--all]`：干净停止并重启已安装的工作区守护进程。
- `xtwin service uninstall`：卸载并删除当前工作区的操作系统守护进程服务文件。

```bash
xtwin service install --dry-run -w @solo
xtwin service install --load -w @solo
xtwin service ps
xtwin service restart -w @rd
```

> **Linux `systemd --user` 说明：** 在无头 Linux 服务器上请执行 `sudo loginctl enable-linger "$USER"`，以确保登出 SSH 后服务继续保活并随系统启动。生成的 unit 使用 `StandardOutput=append:`（要求 `systemd >= 240`）。在无 systemd PID 1 的容器环境中，请直接前台运行 `xtwin serve`，不要使用 `xtwin service`。

---

## `xtwin skill`

检查、安装与同步内嵌于 `xtwin` 二进制文件中的内置 XTwin Agent 技能（`xtwin-setup`、`xtwin-ops`、`xtwin-workflow`），以及工作区本地 L1 技能包。

### 子命令与参数

- `xtwin skill list`：列出当前二进制文件中内嵌的内置技能。
- `xtwin skill status [--target <t>] [--dir <d>] [--skill <names>]`：检查已安装的技能是否与当前二进制版本一致。
- `xtwin skill install`：安装或更新内置技能。
  - `--target strings`（`"agents"`）：预设目录或逗号分隔列表（`agents` `~/.agents/skills`、`claude` `~/.claude/skills`、`pi` `~/.pi/agent/skills`、`codex` `~/.codex/skills`、`cursor` `~/.cursor/skills`，或 `all`）
  - `--dir string`：显式覆盖目标目录（优先级高于 `--target`）
  - `--skill strings`：指定要安装的技能名称（默认安装所有内置技能）
  - `--dry-run`：预览变更但不写入文件
  - `--force`：覆盖内容一致或符号链接形式的目标目录
- `xtwin skill uninstall [--target <t>] [--dir <d>] [--skill <names>] [--dry-run]`：移除已安装的内置技能。
- `xtwin skill sync`：校验并原子同步工作区 L1 技能包（`plugins/*/SKILL.md`）到本机 Agent 技能目录。
  - `--target strings`（`"agents"`）：预设目录列表（`agents`、`claude`、`pi`、`codex`、`cursor` 或 `all`）
  - `--dir string`：显式覆盖目标目录（优先级高于 `--target`）
  - `--dry-run`：预览文件同步而不写入
  - `--verify`：只校验目标技能目录是否与工作区技能包一致，不写入文件

```bash
xtwin skill list
xtwin skill install --target agents,claude
xtwin skill status --target pi
xtwin skill sync -w @rd --verify
```

---

## `xtwin version`

打印 XTwin 二进制版本号、Git Commit/Tag、Go 运行时及构建元数据。

```bash
xtwin version
xtwin version --detail
```
