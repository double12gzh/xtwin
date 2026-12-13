# 运行时、渠道与 Web 控制台

> 返回 [CLI 命令总览](../CLI_REFERENCE.md)

用于执行单轮微内核对话、启动内置 Web 控制台的长驻守护进程、管理消息渠道以及签发单次使用 Web 登录 URL 的命令。

| 命令 | 摘要 |
| :--- | :--- |
| [`xtwin chat`](#xtwin-chat) | 通过完整微内核流水线执行单条消息 |
| [`xtwin serve`](#xtwin-serve) | 运行统一守护进程（渠道 + 0-Token 调度器 + Web UI） |
| [`xtwin channel`](#xtwin-channel) | 查看渠道状态、同步斜杠菜单或发送广播 |
| [`xtwin web`](#xtwin-web) | 签发 30 秒单次使用 Web 控制台登录 URL 并查看 Token |

> **远程控制转发**：许多只读与控制子命令支持全局 `--server-url http(s)://host:port` 参数，可将请求直接转发至运行中的 `xtwin serve --web` 实例，而无需直接打开本地 SQLite。

---

## `xtwin chat`

通过完整 XTwin 微内核流水线（`Hooks -> Router -> Gate -> Executor -> Audit`）发送一条消息。

```text
xtwin chat <message> [flags]
```

| 参数 | 类型 | 默认值 | 说明 |
| :--- | :--- | :--- | :--- |
| `--actor` | `string` | `"cli-user"` | 用于白名单校验与审计追踪的操作者 ID |
| `--channel` | `string` | `"cli"` | 来源渠道标签 |
| `--thread` | `string` | — | 可选会话线程 ID，用于保持有状态上下文连续性 |
| `--event-id` | `string` | — | 可选幂等事件 ID |

```bash
xtwin chat -w @solo "Summarize today's top 3 priorities"
xtwin chat -w @rd --thread pr-142 "/triage Check auth-service blocker"
```

---

## `xtwin serve`

运行 XTwin 长驻守护进程（`ServeableChannels` + 0-Token 后台调度器 + 可选单二进制 Web 控制台）。支持收到 `SIGTERM`/`SIGINT` 时优雅排空，以及收到 `SIGHUP` 时热重载。

```text
xtwin serve [flags]
```

| 参数 | 类型 | 默认值 | 说明 |
| :--- | :--- | :--- | :--- |
| `--web` | `bool` | `false` | 启用嵌入式 Web 控制台（默认 `127.0.0.1:8080`） |
| `--web-addr` | `string` | — | Web 控制台监听地址（指定后自动启用 `--web`） |
| `--drain-timeout` | `duration` | `20s` | 优雅排空超时时间（覆盖 `serve.drain_timeout`） |

```bash
xtwin serve -w @solo --web
xtwin serve -w @rd --web-addr 127.0.0.1:18082 --drain-timeout 30s
```

---

## `xtwin channel`

查看已挂载的消息渠道、同步原生斜杠菜单，以及预览或发送带签名的钉钉多群广播。

### `xtwin channel list`

列出已挂载的消息渠道及其实时健康状态。

```bash
xtwin channel list -w @rd
```

### `xtwin channel sync-commands`

将工作区 Agent 斜杠命令同步到目标渠道（例如飞书原生的 `/` 菜单）。

```text
xtwin channel sync-commands [flags]
```

| 参数 | 类型 | 默认值 | 说明 |
| :--- | :--- | :--- | :--- |
| `--channel` | `string` | `"feishu"` | 要同步斜杠命令的目标渠道名称 |
| `--dry-run` | `bool` | `false` | 预览斜杠命令，不修改远端应用菜单 |

```bash
xtwin channel sync-commands --dry-run -w @rd
xtwin channel sync-commands --channel feishu -w @rd
```

### `xtwin channel broadcast`

通过 `channels.dingtalk_broadcast` 预览或发送带签名的钉钉多群广播。注意 `--dry-run` 默认值为 `true`。

```text
xtwin channel broadcast [flags]
```

| 参数 | 类型 | 默认值 | 说明 |
| :--- | :--- | :--- | :--- |
| `--title` | `string` | — | 广播 Markdown 标题 |
| `--body` | `string` | — | 广播 Markdown 正文 |
| `--target` | `strings` | — | `channels.dingtalk_broadcast.targets` 下配置的目标 ID |
| `--dry-run` | `bool` | `true` | 预览带签名的广播卡片，不实际投递 Webhook |

```bash
xtwin channel broadcast -w @rd \
  --title "Release Window" \
  --body "Deploy starts at 18:00 UTC" \
  --target eng-release
```

---

## `xtwin web`

管理嵌入式单二进制 Web 控制台的认证与单次使用登录票据。

### `xtwin web login-url`

签发有效期 30 秒的单次使用 `/console/login?ticket=...` URL，避免在浏览器地址栏中暴露 `XTWIN_WEB_TOKEN`。

```text
xtwin web login-url [flags]
```

| 参数 | 类型 | 默认值 | 说明 |
| :--- | :--- | :--- | :--- |
| `--addr` | `string` | `config web.addr` / `127.0.0.1:8080` | 覆盖 Web 控制台监听地址 |
| `--base-url` | `string` | — | 显式覆盖 `http(s)://host:port` 基础 URL |
| `--ttl` | `duration` | `30s` | 单次使用登录票据的有效期 |

### `xtwin web token`

查看当前工作区 Web 控制台 Bearer Token（默认脱敏掩码显示）。

| 参数 | 类型 | 默认值 | 说明 |
| :--- | :--- | :--- | :--- |
| `--reveal` | `bool` | `false` | 在输出中显示原始 Bearer Token |

```bash
xtwin web login-url -w @rd
xtwin web token -w @rd
```
