# Governance, Approvals & Cost Control

> Back to [CLI Reference Index](../CLI_REFERENCE.md)

Commands for controlling approval gates and emergency pauses, deciding human-in-the-loop approvals, auditing token spend and model probes, and scanning third-party plugins/skills.

| Command | Summary |
| :--- | :--- |
| [`xtwin gate`](#xtwin-gate) | Inspect or switch gate modes (`AUTO \| AUTO_LOW_RISK \| ALL_MANUAL`) and pause |
| [`xtwin approval`](#xtwin-approval) | List, create, approve, defer, reject, or decide approval cards |
| [`xtwin usage`](#xtwin-usage) | Inspect spend, simulate cheaper models, reconcile `/v1/models`, and probe models |
| [`xtwin security`](#xtwin-security) | Run the 3-stage security audit pipeline on plugins, skills, or repos |

---

## `xtwin gate`

Inspect or control the workspace approval gate and emergency pause switches. Accepts persistent `--actor string` (default `"cli-operator"`) for audit logs.

### Subcommands

- `xtwin gate status`: Show persisted gate mode and pause state.
- `xtwin gate set <AUTO|AUTO_LOW_RISK|ALL_MANUAL>`: Update the workspace approval gate mode.
- `xtwin gate pause`: Pause all dispatches in this workspace immediately.
- `xtwin gate resume`: Resume dispatches in this workspace.

```bash
xtwin gate status -w @rd
xtwin gate set AUTO_LOW_RISK --actor lead-alice -w @rd
xtwin gate pause -w @rd
xtwin gate resume -w @rd
```

---

## `xtwin approval`

Inspect, request, and decide channel-agnostic human-in-the-loop approvals (`APR-NNN`).

### `xtwin approval list`

```text
xtwin approval list [flags]
```

| Flag | Type | Default | Description |
| :--- | :--- | :--- | :--- |
| `--status` | `string` | — | Filter: `pending \| approved \| deferred \| rejected \| uncertain \| resolved_by_owner` |
| `--limit` | `int` | `50` | Maximum approvals to return |

### `xtwin approval create`

Create a pending approval or `draft_reply` request and optionally push an interactive card to a channel.

| Flag | Type | Default | Description |
| :--- | :--- | :--- | :--- |
| `--subject` | `string` | **required** | Human-readable approval subject |
| `--kind` | `string` | `"task_dispatch"` | `task_dispatch \| draft_reply \| tool_approval \| kb_promote` |
| `--agent` | `string` | `roles.coordinator` | Target agent or coordinator |
| `--prompt` | `string` | — | Work prompt or draft body executed upon approval |
| `--task-id` | `string` | — | Optional linked task ID |
| `--channel` | `string` | — | Interactive channel to push an approval card (`feishu`, `telegram`) |
| `--thread` | `string` | — | Target `chat_id` or `open_id` when pushing a card |
| `--question` | `string` | — | Optional structured decision question |
| `--options` | `strings` | — | Optional structured decision options |
| `--draft-reply` | `string` | — | Proposed reply body for `draft_reply` cards |
| `--source-kind` | `string` | — | Draft origin: `im_group \| doc_comment \| comment_mention` |
| `--source-chat-id` | `string` | — | Origin IM chat ID for draft replies |
| `--source-message-id` | `string` | — | Origin IM message ID to quote-reply |
| `--source-url` | `string` | — | Clickable link to origin document or thread |
| `--original-text` | `string` | — | Original question or mention excerpt |
| `--file-token` | `string` | — | Origin Feishu Drive/Doc/Bitable file token |
| `--file-type` | `string` | — | Origin Feishu file type (`docx \| bitable \| sheet`) |
| `--comment-id` | `string` | — | Origin Feishu comment ID to reply to |

### `xtwin approval approve | defer | reject`

```text
xtwin approval approve <APR-NNN> [flags]
xtwin approval defer <APR-NNN> [flags]
xtwin approval reject <APR-NNN> [flags]
```

| Flag | Type | Default | Description |
| :--- | :--- | :--- | :--- |
| `--actor` | `string` | `"cli-operator"` | Operator ID checked against `gate.owner_ids` |
| `--expected-fingerprint` | `string` | — | Optional `target_fingerprint` guard against target drift (exit code `2` on mismatch) |

### `xtwin approval decide`

Apply any approval or draft action (`approve | defer | reject | send_draft_reply | convert_draft_to_task | ignore_draft`).

| Flag | Type | Default | Description |
| :--- | :--- | :--- | :--- |
| `--action` | `string` | `"approve"` | Decision action to apply |
| `--actor` | `string` | `"cli-operator"` | Operator ID checked against `gate.owner_ids` |
| `--edit-reply` | `string` | — | Inline edited reply text (honored only for `draft_reply`) |
| `--selected-option` | `string` | — | Selected option when the approval defines `--options` |
| `--expected-fingerprint` | `string` | — | Optional `target_fingerprint` drift guard |

```bash
xtwin approval list --status pending -w @rd
xtwin approval approve APR-2041 --actor lead-alice -w @rd
xtwin approval decide APR-2045 --action send_draft_reply \
  --edit-reply "Confirmed, rolling out in v1.4." -w @rd
```

---

## `xtwin usage`

Inspect token consumption, cache-aware USD cost attribution, model pricing catalog reconciliation, and T0–T4 capability probes.

### `xtwin usage summary` & `recommend`

- `xtwin usage summary [--month YYYY-MM]`: Monthly token spend, cache savings, per-agent attribution, and linear month-end forecast.
- `xtwin usage recommend [--month YYYY-MM]`: Simulate cache-aware per-agent costs across `budget.pricing` and recommend cheaper models.

### `xtwin usage catalog` (alias `reconcile`)

Reconcile online `/v1/models` catalog and pricing against local `budget.pricing`.

| Flag | Type | Default | Description |
| :--- | :--- | :--- | :--- |
| `--offline` | `bool` | `false` | Skip online `/v1/models` fetch and inspect local `budget.pricing` only |
| `--base-url` | `string` | `executor.base_url` | OpenAI-compatible base URL override |
| `--api-key-env` | `string` | `executor.api_key_env` | Env var name holding API key |
| `--api-key` | `string` | — | Explicit API key override (prefer `.env` or `--api-key-env`) |
| `--timeout` | `duration` | `15s` | HTTP request timeout for `/v1/models` |

### `xtwin usage probe`

Execute lightweight T0–T4 model capability probes with `--dry-run` budget preview.

| Flag | Type | Default | Description |
| :--- | :--- | :--- | :--- |
| `--models` | `string` | configured models | Comma-separated model IDs to probe |
| `--tiers` | `string` | `"T0,T1,T2,T3,T4"` | Comma-separated capability tiers (`T0..T4`) |
| `--cases` | `string` | — | Optional comma-separated probe case IDs overriding tier defaults |
| `--dry-run` | `bool` | `false` | Estimate probe count and USD cost without network calls |
| `--max-usd-budget` | `float` | `1` | Hard USD ceiling before running live probes (`0` disables cap) |
| `--concurrency` | `int` | `3` | Maximum concurrent live probe requests |
| `--timeout` | `duration` | `30s` | Per-probe HTTP request timeout |
| `--base-url` / `--api-key-env` / `--api-key` | `string` | — | Endpoint and credential overrides |

```bash
xtwin usage summary -w @solo
xtwin usage recommend -w @solo
xtwin usage catalog --offline -w @solo
xtwin usage probe --dry-run -w @solo
```

---

## `xtwin security`

Audit plugins, skill packs, and repositories with XTwin's 3-stage security pipeline. Exits with status code **`2`** (`ErrSecurityHighRisk`) when high-risk findings are detected.

### `xtwin security scan <path>`

```text
xtwin security scan <path> [flags]
```

| Flag | Type | Default | Description |
| :--- | :--- | :--- | :--- |
| `--with-llm` | `bool` | `false` | Enable Stage 3 budget-capped LLM intent review (max 6 files / 10k chars) |
| `--model` | `string` | — | Override model name for Stage 3 review |
| `--base-url` | `string` | — | Override OpenAI-compatible base URL for Stage 3 review |

```bash
xtwin security scan ./examples/plugins/daily-brief-pack
xtwin security scan ./third-party-pack --with-llm -w @solo
```
