---
name: xtwin-workflow
description: >-
  Workflow and automation execution guide for XTwin (`xtwin`): operate Git Forge
  PRs/issues/diffs (`forge`), manage SQLite tasks/reviews/resource slots
  (`task`), create/decide structured approvals (`approval`), drive mutable
  channel status cards and multi-group broadcasts (`channel`), schedule/execute
  frozen-payload one-shot actions (`job`), synchronize declarative manifests to
  external orchestrators (`sync`), run confined remote-node operations (`node`),
  and invoke/serve MCP tools (`mcp`).
---

# XTwin Workflow & Automation Execution Guide

Use this skill when an agent or operator is **executing or automating R&D, release, channel, or cross-node workflows** through XTwin's CLI (`forge`, `task`, `approval`, `channel`, `job`, `sync`, `node`, `mcp`). For initial workspace setup, load `xtwin-setup`; for Day-2 upgrades, daemon/Web/Hub management, KB governance, or SQLite backup/diagnostics, load `xtwin-ops`.

## Hard Guardrails

1. **Preview remote mutations first**: Use `--dry-run` (or `--dry-run=true`) before sending `channel broadcast`, `channel card`, `forge issue create`, `job run`, or `sync apply`. Note that `xtwin channel broadcast` and `xtwin sync apply` default to dry-run mode unless `--dry-run=false` or `--apply` is passed explicitly.
2. **Use strict JSON when scripting**: Pass `-o json` (`--format json`) inside TTYs/subshells when parsing IDs (`card_id`, `approval.id`, `task.id`, `SCH-*`) or checking status fields.
3. **Use idempotency & fingerprints on retries**: Pass `--idempotency-key` on `channel card create`, `channel broadcast`, `forge issue create`, `job schedule`, and `task review`; pass `--expected-fingerprint` on `approval decide` / `kb promote` and `--expected-sha256` on `job execute`.
4. **Never expose secrets or `--auth-url` tokens**: Keep Forge/channel/remote-node credentials in `.env` or secret stores; never echo `--auth-url` or raw tokens into logs, PRs, or issues.

---

## Workflow Router

Read **only** the reference file matching the workflow step:

| Workflow Domain | Primary Commands | Reference |
| :--- | :--- | :--- |
| Git Forge PRs, Issues & Ref Diffs; Local Tasks, Slots, Independent Reviews & Structured Approvals | `forge pr/issue/check-branch/diff`, `task list/create/update/review/review-inspect/slot-acquire/slot-release`, `approval create/decide/list/approve/defer/reject` | [`references/forge-and-tasks.md`](references/forge-and-tasks.md) |
| Broadcast Target Resolution, Multi-Group Broadcasts, Mutable Card Sessions, Native Slash Menus & Frozen Scheduled Actions | `channel target/broadcast/card/sync-commands`, `job list/run/schedule/scheduled/get/execute/record-result/cancel` | [`references/channels-and-scheduling.md`](references/channels-and-scheduling.md) |
| External Orchestrator SSOT Sync, Confined Remote Node Operations & Built-In/Configured MCP Tools | `sync plan/apply/verify-drift`, `node list/ping/ls/read/exec/--stdio/--unix-socket`, `mcp list/call/serve` | [`references/sync-node-and-mcp.md`](references/sync-node-and-mcp.md) |

---

## Global Targeting & Output Quick Reference

- Target any workspace via `-w <dir>` / `--workspace <dir>` or discovered alias `-w @<alias>`.
- Supported commands can also forward to a running Web Console API via `--server-url http://127.0.0.1:8080`.
- Pass `-o json` for deterministic JSON parsing or `--detail` in interactive terminals to expand full metadata.
