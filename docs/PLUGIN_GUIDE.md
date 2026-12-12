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

For out-of-process Hooks or Executors launched on demand without managing a port, set `transport: stdio` and `command: [...]`:

```yaml
api_version: xtwin.io/v1alpha1
name: policy-check
version: 0.1.0
kind: hook
transport: stdio
command: ["python3", "plugins/policy-check/main.py"]
hooks:
  - before_dispatch
timeout: 5s
```

XTwin writes one newline-delimited JSON-RPC 2.0 request to `stdin` (`method: "hook.evaluate"` or `"executor.execute"`) and reads one JSON-RPC 2.0 response line from `stdout`.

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
