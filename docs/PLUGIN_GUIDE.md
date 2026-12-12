# XTwin Non-Invasive Plugin Guide

XTwin is designed so power users and enterprise teams can extend every part of the platform **without modifying or forking XTwin core code**.

```mermaid
flowchart TD
    N["Choose Extension Tier"]
    L1["L1: Declarative Pack (Zero Code)"]
    L2["L2: MCP / Webhook / stdio RPC"]
    L3["L3: Go pkg/sdk Custom Binary"]
    N --> L1
    N --> L2
    N --> L3
```

---

## Tier L1 · Declarative Persona & Skill Packs (Zero Code)

Drop a folder under `<workspace>/plugins/<pack-name>/` containing `plugin.yaml`, optional `SOUL.md`, and one or more `SKILL.md` instruction files.

Example (`examples/plugins/daily-brief-pack/plugin.yaml`):

```yaml
api_version: xtwin.io/v1alpha1
name: daily-brief
version: 0.1.0
kind: pack
transport: declarative
description: "Structured morning standup and daily brief specialist"
agent_name: brief
route_prefix: /brief
route_label: "Daily Brief"
soul_file: SOUL.md
skill_files:
  - SKILL.md
attach_to:
  - assistant
```

How XTwin loads L1 packs automatically:

- **Path Traversal Guard**: `soul_file` and `skill_files` are strictly confined inside the pack directory.
- **Hot Route Registration**: If `agent_name` and `route_prefix` are set, XTwin registers `/brief` dynamically in the router without editing `config.yaml`.
- **Prompt Injection**: `SKILL.md` contents are appended to the target agent's system prompt (and to any agents listed in `attach_to`).

Verify loaded packs:

```bash
xtwin plugin list --workspace ./my-twin
```

---

## Tier L2 · Language-Agnostic Protocol Plugins & Native MCP

### Option 2A: Native MCP Servers (`stdio` & Streamable HTTP / SSE)

Declare any community or custom MCP server in `config.yaml`:

```yaml
mcp_servers:
  - name: notes
    transport: stdio
    command: ["python3", "./examples/plugins/mcp-notes-server/server.py"]
  - name: internal-search
    transport: http
    url: http://127.0.0.1:8090/mcp
```

XTwin automatically:

1. Probes MCP health during `xtwin doctor`.
2. Exposes `xtwin mcp list` and `xtwin mcp call --tool <server>__<tool> --args '{...}'`.
3. Injects discovered tools into `executor.type: openai` and runs bounded multi-turn Tool Calling (up to 8 rounds).

### Option 2B: HTTP Webhook Governance Hooks

Implement an HTTP server accepting `POST` requests with `sdk.HookPayload` JSON and returning `sdk.HookDecision` JSON:

```json
{
  "allow": false,
  "deny_reason": "blocked destructive shell command"
}
```

Supported lifecycle stages: `before_route`, `before_dispatch`, `after_result`, `on_audit`.

Manifest (`plugins/webhook-guard/plugin.yaml`):

```yaml
api_version: xtwin.io/v1alpha1
name: webhook-guard
version: 0.1.0
kind: hook
transport: webhook
endpoint: http://127.0.0.1:8787/hook
hooks:
  - before_dispatch
timeout: 3s
fail_open: false
```

See the complete runnable Python reference in [`examples/plugins/webhook-guard/`](../examples/plugins/webhook-guard/).

### Option 2C: `stdio` JSON-RPC 2.0 Plugins

For out-of-process Hooks, Executors, Channels, Trackers, Forges, or Jobs launched on demand without managing a port, set `transport: stdio` and `command: [...]` (relative commands/arguments resolve from the plugin directory):

```yaml
api_version: xtwin.io/v1alpha1
name: policy-check
version: 0.1.0
kind: hook
transport: stdio
command: ["python3", "main.py"]
hooks:
  - before_dispatch
timeout: 5s
```

XTwin writes one newline-delimited JSON-RPC 2.0 request to `stdin` and reads one JSON-RPC 2.0 response line from `stdout`.

### Option 2D: L2 `stdio` & `webhook` Schemas for `Channel`, `Tracker`, `Forge`, and `Job`

`kind: channel`, `kind: tracker`, `kind: forge`, and `kind: job` share a unified JSON-RPC 2.0 method schema across both `transport: stdio` (newline-delimited stdin/stdout) and `transport: webhook` (`POST <endpoint>` with `Content-Type: application/json` and `X-Request-Id`).

#### Common JSON-RPC 2.0 Envelope & Health Probe

Request:
```json
{"jsonrpc":"2.0","id":"req-42","method":"<method>","params":{...}}
```
Success / Error response:
```json
{"jsonrpc":"2.0","id":"req-42","result":{...}}
{"jsonrpc":"2.0","id":"req-42","error":{"code":-32000,"message":"detail"}}
```

- **Health (`xtwin doctor` & `xtwin plugin check`)**:
  - `stdio`: invokes `plugin.health` (`params: {}`). Return `{"state":"healthy|warning|danger|unknown","detail":"...","action_hint":"..."}`. Returning `-32601` (method not found) falls back to `healthy` when the executable exists.
  - `webhook`: issues `GET <origin>/health` (derived from `endpoint`). Returning HTTP 2xx with optional `sdk.HealthReport` JSON reports fine-grained `state`/`detail`/`action_hint`.

#### 1. `kind: channel` (`sdk.Channel`, `sdk.CapabilityChannel`, optional `ServeableChannel` / `InteractiveChannel`)

Manifest options (`plugin.yaml` or `env` equivalents `XTWIN_CHANNEL_*`):

```yaml
api_version: xtwin.io/v1alpha1
name: custom-im
version: 0.1.0
kind: channel
transport: webhook # or stdio
endpoint: http://127.0.0.1:8788/channel
capabilities:
  - inbound_listen
  - interactive_cards
listen_mode: poll # poll (default) | webhook | sse | stream (stdio)
poll_interval: 2s
# For listen_mode: webhook push bridge:
# listen_addr: 127.0.0.1:9091
# inbound_path: /events
# webhook_secret: shared-token
# For listen_mode: sse:
# stream_url: http://127.0.0.1:8788/events
```

`capabilities` accepts either a list of capability names (`inbound_listen`, `owner_dm`, `stream_status`, `interactive_cards`, `menu_card_context`, `card_ref`, `progress_cards`, `event_enrichment`, `attachments`, `comment_replies`, `thread_activity`) or a boolean map matching `sdk.ChannelCapabilities` (`supports_inbound_listen: true`, etc.).

| Method / Endpoint | Params / Payload | Result |
|---|---|---|
| `channel.send` | `{"thread_id":"...","text":"...","meta":{...}}` | `{"ok":true}` |
| `channel.poll` (`listen_mode: poll`) | `{"cursor":"...","limit":50}` | `{"events":[<sdk.Event>...],"next_cursor":"..."}` |
| `channel.listen` (`stdio`, `listen_mode: stream`) | `{}` written once to `stdin` | Stream NDJSON `<sdk.Event>` or `{"jsonrpc":"2.0","method":"channel.event","params":<sdk.Event>}` lines on `stdout` |
| `POST <inbound_path>` (`webhook`, `listen_mode: webhook`) | `<sdk.Event>` or `{"events":[<sdk.Event>...]}` (optional `X-XTwin-Token`) | HTTP `202` `{"ok":true,"accepted":N}` |
| `GET <stream_url>` (`webhook`, `listen_mode: sse`) | `Accept: text/event-stream` | `data: <sdk.Event>` SSE frames |
| `channel.send_approval_card` (if `interactive_cards`) | `{"thread_id":"...","card":<sdk.ApprovalCard>}` | `{"external_ref":"..."}` |
| `channel.update_callback_card` (if `interactive_cards`) | `{"callback_token":"...","outcome":<sdk.ActionOutcome>,"operator_id":"..."}` | `{"ok":true}` |

#### 2. `kind: tracker` (`sdk.Tracker`, optional `sdk.WatchableTracker`)

Set `watchable: true` (or `capabilities: [watchable]` / `XTWIN_TRACKER_WATCHABLE=true`) to participate in `TrackerWatcherJob`:

| Method | Params | Result |
|---|---|---|
| `tracker.sync_task` | `{"task_id":"T-1","status":"in_progress","fields":{...}}` | `{"ok":true}` |
| `tracker.poll_records` (when `watchable: true`) | `{"limit":50}` | `{"records":[<sdk.TrackerRecord>...]}` |

See the complete runnable Python reference in [`examples/plugins/stdio-tracker/`](../examples/plugins/stdio-tracker/).

#### 3. `kind: forge` (`sdk.Forge`, optional `sdk.IssueForge`)

Set `issue_forge: true` (or `XTWIN_FORGE_ISSUES=true`) to also expose `sdk.IssueForge` operations:

| Method | Params | Result |
|---|---|---|
| `forge.list_prs` | `{"owner":"...","repo":"...","state":"open","limit":20}` | `{"prs":[<sdk.PRSummary>...]}` |
| `forge.get_pr` | `{"owner":"...","repo":"...","number":42}` | `<sdk.PRSummary>` |
| `forge.create_pr` | `<sdk.CreatePRRequest>` | `<sdk.PRSummary>` |
| `forge.list_comments` | `{"owner":"...","repo":"...","number":42}` | `{"comments":[<sdk.PRComment>...]}` |
| `forge.get_issue` (if `issue_forge`) | `{"owner":"...","repo":"...","number":10}` | `<sdk.IssueSummary>` |
| `forge.link_issue` (if `issue_forge`) | `<sdk.LinkIssueRequest>` | `{"ok":true}` |
| `forge.close_issue` (if `issue_forge`) | `<sdk.CloseIssueRequest>` | `<sdk.IssueSummary>` |

#### 4. `kind: job` (`sdk.Job`)

Declare `interval: 5m` in `plugin.yaml` (or `XTWIN_JOB_INTERVAL=5m`; defaults to `5m`, use `0s` for manual-only `xtwin job run <name>`). Mounted L2 jobs are registered automatically in `scheduler.Runner` and probed by `xtwin doctor`:

| Method | Params | Result |
|---|---|---|
| `job.run` | `{"dry_run":false}` | `<sdk.JobResult>` (`checked`, `changed`, `summary`, optional `next_cursor_time`, `next_cursor_id`, `alerts`) |

---

## Tier L3 · Compile-Time Go SDK Composition (`xcaddy` Style)

For zero-overhead in-process integrations (custom enterprise IM channels, proprietary trackers, internal executors, or compliance hooks), create your own small Go module that imports `github.com/double12gzh/xtwin/pkg/sdk` and `github.com/double12gzh/xtwin/pkg/app`:

```go
package main

import (
	"os"

	"github.com/double12gzh/xtwin/pkg/app"
	"github.com/double12gzh/xtwin/pkg/sdk"
)

func main() {
	sdk.MustRegisterHook(myComplianceHook{})
	sdk.MustRegisterExecutor(myInternalExecutor{})
	sdk.MustRegisterChannel(myOpsChannel{})
	os.Exit(app.Run())
}
```

Compile your distribution cleanly with `CGO_ENABLED=0 go build`. See the full runnable module in [`examples/plugins/sdk-custom-build/`](../examples/plugins/sdk-custom-build/).

### Channel Capability Families (`pkg/sdk`)

Every L3 channel only needs to implement the 3-method `sdk.Channel` base interface (`Name`, `Send`, `Health`). Richer capabilities are declared via `sdk.CapabilityChannel` (`ChannelCapabilities() sdk.ChannelCapabilities`) and grouped into four orthogonal capability families (while preserving full backward compatibility with all legacy optional seams):

- **Messaging & Delivery (`sdk.MessagingChannel`)**: composes `ServeableChannel` (`Listen`) and `OwnerDMChannel` (`OwnerDMThreadID`, `DefaultThreadID`), alongside optional `StreamStatusChannel` (`IsStreamConnected`).
- **Interactive Card & Action Lifecycle (`sdk.InteractiveCardChannel`)**: composes `InteractiveChannel` (`SendApprovalCard`, `UpdateCallbackCard`), `MenuCardContextChannel` (`MenuCardContext`), and `CardRefChannel` (`ResolveCallbackRef`), alongside optional `ProgressChannel` (`StartProgress`, `FinishProgress`) and `sdk.BuildApprovalCardView`.
- **Media & Context Enrichment (`sdk.MediaEnrichmentChannel`)**: composes `EventEnricher` (`EnrichEvent`) and `AttachmentDownloader` (`DownloadAttachment`).
- **Thread Context & Comments (`sdk.ThreadContextChannel`)**: composes `ThreadActivityReader` (`HasActorActivitySince`) and `CommentReplyChannel` (`ReplyComment`).

The kernel and `xtwin doctor` inspect `sdk.ResolveChannelCapabilities(ch)`, which reads `CapabilityChannel.ChannelCapabilities()` directly when implemented or infers capabilities conservatively from optional interfaces on legacy L2/L3 channels.

---

## Pre-Install Security Verification

Always audit third-party plugins or skill packs before enabling them:

```bash
xtwin security scan ./plugins/some-community-pack
xtwin security scan ./plugins/some-community-pack --with-llm --workspace ./my-twin
```

Stage 1 checks supply-chain & uninspected artifact guards (`SC01`/`SC02` supply-chain, `SC03` oversized or unreadable files, `SC04` uninspected binary artifacts, `SC05` excluded payload dirs such as `bin`/`dist`/`vendor`/`node_modules`/`.venv`), privilege escalation (`PE01`), credential exfiltration (`EX01`), prompt injection (`PI01`), and reverse shell / dynamic exec (`CM01`). Stage 2 denoises non-redline mentions in documentation or tests while strictly preserving all redline alerts and uninspected artifact findings (`SC03`–`SC05`).
