# Runtime, Channels & Web Console

> Back to [CLI Reference Index](../CLI_REFERENCE.md)

Commands for running single-turn microkernel chats, launching the long-lived daemon with the embedded Web Console, managing messaging channels, and minting single-use Web login URLs.

| Command | Summary |
| :--- | :--- |
| [`xtwin chat`](#xtwin-chat) | Run one message through the full microkernel pipeline |
| [`xtwin serve`](#xtwin-serve) | Run the unified daemon (channels + 0-Token scheduler + Web UI) |
| [`xtwin channel`](#xtwin-channel) | Inspect channels, sync slash menus, or send broadcasts |
| [`xtwin web`](#xtwin-web) | Mint 30s single-use Web Console login URLs and inspect tokens |

> **Remote Control Forwarding**: Many read and control subcommands accept global `--server-url http(s)://host:port` to forward requests to a running `xtwin serve --web` instance instead of opening local SQLite directly.

---

## `xtwin chat`

Send a message through the full XTwin microkernel pipeline (`Hooks -> Router -> Gate -> Executor -> Audit`).

```text
xtwin chat <message> [flags]
```

| Flag | Type | Default | Description |
| :--- | :--- | :--- | :--- |
| `--actor` | `string` | `"cli-user"` | Actor ID for whitelist and audit tracking |
| `--channel` | `string` | `"cli"` | Source channel label |
| `--thread` | `string` | — | Optional conversation thread ID for stateful session continuity |
| `--event-id` | `string` | — | Optional idempotency event ID |

```bash
xtwin chat -w @solo "Summarize today's top 3 priorities"
xtwin chat -w @rd --thread pr-142 "/triage Check auth-service blocker"
```

---

## `xtwin serve`

Run XTwin's long-lived daemon (`ServeableChannels` + 0-Token background scheduler + optional single-binary Web Console). Supports graceful drain on `SIGTERM`/`SIGINT` and hot reload on `SIGHUP`.

```text
xtwin serve [flags]
```

| Flag | Type | Default | Description |
| :--- | :--- | :--- | :--- |
| `--web` | `bool` | `false` | Enable the embedded Web Console (default `127.0.0.1:8080`) |
| `--web-addr` | `string` | — | Listen address for Web Console (implies `--web`) |
| `--drain-timeout` | `duration` | `20s` | Graceful drain timeout (overrides `serve.drain_timeout`) |

```bash
xtwin serve -w @solo --web
xtwin serve -w @rd --web-addr 127.0.0.1:18082 --drain-timeout 30s
```

---

## `xtwin channel`

Inspect mounted messaging channels, synchronize native slash menus, and preview or send signed DingTalk multi-group broadcasts.

### `xtwin channel list`

List mounted messaging channels and their live health status.

```bash
xtwin channel list -w @rd
```

### `xtwin channel sync-commands`

Synchronize workspace agent slash commands to a target channel (such as Feishu's native `/` menu).

```text
xtwin channel sync-commands [flags]
```

| Flag | Type | Default | Description |
| :--- | :--- | :--- | :--- |
| `--channel` | `string` | `"feishu"` | Target channel name to sync slash commands to |
| `--dry-run` | `bool` | `false` | Preview slash commands without mutating the remote app menu |

```bash
xtwin channel sync-commands --dry-run -w @rd
xtwin channel sync-commands --channel feishu -w @rd
```

### `xtwin channel broadcast`

Preview or send a signed DingTalk multi-group broadcast via `channels.dingtalk_broadcast`. Note `--dry-run` defaults to `true`.

```text
xtwin channel broadcast [flags]
```

| Flag | Type | Default | Description |
| :--- | :--- | :--- | :--- |
| `--title` | `string` | — | Broadcast Markdown title |
| `--body` | `string` | — | Broadcast Markdown body |
| `--target` | `strings` | — | Target ID(s) configured under `channels.dingtalk_broadcast.targets` |
| `--dry-run` | `bool` | `true` | Preview signed broadcast card without delivering webhooks |

```bash
xtwin channel broadcast -w @rd \
  --title "Release Window" \
  --body "Deploy starts at 18:00 UTC" \
  --target eng-release
```

---

## `xtwin web`

Manage embedded single-binary Web Console authentication and single-use login tickets.

### `xtwin web login-url`

Mint a 30s single-use `/console/login?ticket=...` URL without exposing `XTWIN_WEB_TOKEN` in the browser address bar.

```text
xtwin web login-url [flags]
```

| Flag | Type | Default | Description |
| :--- | :--- | :--- | :--- |
| `--addr` | `string` | `config web.addr` / `127.0.0.1:8080` | Web Console listen address override |
| `--base-url` | `string` | — | Explicit `http(s)://host:port` base URL override |
| `--ttl` | `duration` | `30s` | Single-use login ticket time-to-live |

### `xtwin web token`

Inspect the active workspace Web Console Bearer token (masked by default).

| Flag | Type | Default | Description |
| :--- | :--- | :--- | :--- |
| `--reveal` | `bool` | `false` | Include the raw Bearer token in output |

```bash
xtwin web login-url -w @rd
xtwin web token -w @rd
```
