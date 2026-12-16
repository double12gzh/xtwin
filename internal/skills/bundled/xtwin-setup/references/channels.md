# Channel Selection & Integration Reference

XTwin supports zero-dependency channels (CLI, Web Console, Telegram) alongside CLI-backed enterprise IM channels (`lark-cli` for Feishu, `dws` for DingTalk). Never enable a CLI-backed channel unless its CLI is installed and authenticated.

## Selection Matrix

| Channel | External CLI Needed | Best For | Key Prerequisite |
| :--- | :--- | :--- | :--- |
| **CLI + Embedded Web Console** | None | Universal baseline for `solo` and Phase-1 `team` / `rd-team` | Free local port (`web.addr`, default `127.0.0.1:8080`) |
| **Telegram (`channels.telegram`)** | None (pure Go Bot API) | Personal mobile chat + inline approval buttons | `TELEGRAM_BOT_TOKEN` in `.env` from `@BotFather` |
| **Feishu (`channels.feishu`)** | `lark-cli` | Enterprise Feishu / Lark group routing & interactive cards | `lark-cli` installed & logged in; bot added to target chats |
| **DingTalk (`channels.dingtalk`)** | `dws` | Enterprise DingTalk Stream / AI card workflows | `dws` installed & logged in; optional `robot_code` for `send_as: bot` |

---

## Verified YAML Templates

### 1. Embedded Web Console (Recommended Universal Baseline)

```yaml
web:
  enabled: true
  addr: 127.0.0.1:8080
  auth_token_env: XTWIN_WEB_TOKEN
  allow_unauthenticated_loopback: true
```

For non-loopback `addr` (e.g. `0.0.0.0:8080`), `XTWIN_WEB_TOKEN` in `<workspace>/.env` is mandatory, and `public_url` / `expected_hosts` should be set appropriately. After starting `xtwin serve --web`, generate a 30s single-use login URL via `xtwin web login-url --workspace <dir>`.

### 2. Telegram Bot (Zero External CLI)

```yaml
channels:
  telegram:
    enabled: true
    token_env: TELEGRAM_BOT_TOKEN
    poll_timeout_sec: 30
    # allowed_chat_ids: ["123456789"] # Strongly recommended to restrict allowed chats
```

Put `TELEGRAM_BOT_TOKEN=<token>` in `<workspace>/.env` (`chmod 600`).

### 3. Feishu (`lark-cli` Backed)

```yaml
channels:
  feishu:
    enabled: true
    cli_bin: lark-cli
    events:
      - im.message.receive_v1
      - card.action.trigger
    context_window_messages: 5
    # app_id: "cli_..."        # Optional if bound via lark-cli profile
    # default_chat_id: "oc_..."
```

When `lark-cli` is missing or unauthenticated:
1. Ask whether the user wants to install/login `lark-cli` (pause while the user completes OAuth/QR login in their terminal), OR
2. Start with Web Console / Telegram first (`channels.feishu.enabled: false`) and enable Feishu later.

### 4. DingTalk (`dws` Backed)

```yaml
channels:
  dingtalk:
    enabled: true
    cli_bin: dws
    listen_kind: at-me        # at-me | sender | group | all-direct | all-group
    send_as: bot              # user | bot (robot_code required when send_as=bot)
    robot_code: ""            # Required when send_as=bot
    reply_mode: quote         # quote | send
    max_command_age: 90s
    context_window_messages: 5
```

When `dws` is missing or unauthenticated, offer the same two-path choice: install + pause for human authentication, or defer DingTalk and boot the workspace on Web Console / Telegram first.

Optional DingTalk multi-group broadcast & mutable status cards:
```yaml
channels:
  dingtalk_broadcast:
    enabled: true
    targets:
      grp_ops:
        group_name: "Ops Room"
        conversation_id: cid_1
        services: [sample-service]
        tags: [release]
        delivery_mode: card # webhook | card
```

To sync workspace slash commands to Feishu's native `/` menu after setup:
```bash
xtwin channel sync-commands --workspace <dir> --channel feishu --dry-run
xtwin channel sync-commands --workspace <dir> --channel feishu
```

---

## Enterprise Gate & DM Routing Reminders (`team` / `rd-team`)

- With `gate.mode: ALL_MANUAL`, leaving `gate.owner_ids: []` blocks channel card approvals by design and restricts approvals to Web Console / CLI. If the user connects Feishu, DingTalk, or Telegram and wants card buttons to approve tasks, populate `gate.owner_ids` with the operator's channel actor IDs.
- For DingTalk owner DM notifications, set `gate.owner_dm_thread_id` to `dm:<openDingTalkId>` (not a group `cid_*`; `xtwin doctor` warns on mismatches).
- Set `router.drop_unmatched_dm_events: true` when you want unaddressed DMs that do not match an agent route or owner workflow command to be ignored cleanly.
