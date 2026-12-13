# Reliability, Diagnostics & Routing

> Back to [CLI Reference Index](../CLI_REFERENCE.md)

Commands for workspace health checks, chronological causal tracing, audit queries, Outbox effect reconciliation, deferred event replay, offline admission/routing evaluation, and SQLite backup/restore.

| Command | Summary |
| :--- | :--- |
| [`xtwin doctor`](#xtwin-doctor) | Run actionable health, budget, outbox, and freshness diagnostics |
| [`xtwin why`](#xtwin-why) | Trace causal timeline across `request_id`, tasks, approvals, and effects |
| [`xtwin audit`](#xtwin-audit) | Query immutable local write and execution audit logs |
| [`xtwin effect`](#xtwin-effect) | List Outbox effects and reconcile `running`/`unknown` records |
| [`xtwin deferred`](#xtwin-deferred) | Inspect and replay deferred inbound events |
| [`xtwin admission`](#xtwin-admission) | Preview Stage-1 noise filtering and routing offline (zero tokens) |
| [`xtwin route`](#xtwin-route) | Evaluate routing accuracy (`eval`) and export golden fixtures (`capture`) |
| [`xtwin store`](#xtwin-store) | Create online SQLite backups (`backup`) and restore snapshots (`restore`) |

---

## `xtwin doctor`

Run actionable health and freshness diagnostics across config, `SOUL.md` prompt budgets, SQLite integrity, sync cursors, Outbox uncertain effects, deferred queue, monthly budget, executors, Forge tokens, and MCP servers. Exits with code `1` (`ErrDoctorFailed`) if any check reports `danger`.

```bash
xtwin doctor -w @solo
xtwin doctor --detail -w @rd
```

---

## `xtwin why`

Trace the chronological causal chain for any `request_id`, `task_id`, `approval_id`, `effect_id`, or `deferred_id`, correlating tasks, approvals, Outbox effects, KB hits, token usage, and audit entries.

```text
xtwin why <ref> [flags]
```

```bash
xtwin why req-demo-42 -w @rd
xtwin why APR-2041 --detail -w @rd
```

---

## `xtwin audit`

Query immutable local write and execution audit records.

### `xtwin audit list`

```text
xtwin audit list [flags]
```

| Flag | Type | Default | Description |
| :--- | :--- | :--- | :--- |
| `--limit` | `int` | `20` | Maximum number of audit records to return |
| `--actor` | `string` | — | Filter audits by exact actor |
| `--action` | `string` | — | Filter audits by exact action |
| `--target` | `string` | — | Filter audits by exact target ID |
| `--filter-request-id` | `string` | — | Filter audits by exact `request_id` |
| `--query` | `string` | — | Case-insensitive substring search across summary, target, action, actor, and `request_id` |

```bash
xtwin audit list --limit 30 -w @rd
xtwin audit list --query "PR #142" -w @rd
```

---

## `xtwin effect`

Inspect and manually reconcile 3-phase SQLite Outbox side-effect ledger entries.

### `xtwin effect list`

```text
xtwin effect list [flags]
```

| Flag | Type | Default | Description |
| :--- | :--- | :--- | :--- |
| `--status` | `string` | `"all"` | Filter: `all \| uncertain \| pending \| running \| succeeded \| unknown \| dropped` |
| `--limit` | `int` | `50` | Maximum Outbox effects to return |

### `xtwin effect reconcile`

Manually resolve a `running` or `unknown` Outbox effect after verifying the external system, recording non-empty evidence.

```text
xtwin effect reconcile <effect-id> [flags]
```

| Flag | Type | Default | Description |
| :--- | :--- | :--- | :--- |
| `--to` | `string` | — | Target terminal status: `succeeded \| dropped` |
| `--evidence` | `string` | — | Non-empty reconciliation evidence |
| `--actor` | `string` | `"cli-operator"` | Operator `ActorID` recorded on effect and audit log |

```bash
xtwin effect list --status uncertain -w @rd
xtwin effect reconcile EFF-9012 --to succeeded \
  --evidence "PR #142 comment verified on GitHub" -w @rd
```

---

## `xtwin deferred`

Inspect and replay inbound events deferred while remote dependencies were unreachable.

### `xtwin deferred list`

| Flag | Type | Default | Description |
| :--- | :--- | :--- | :--- |
| `--status` | `string` | `"pending"` | Filter by status: `pending \| dead_letter` |
| `--limit` | `int` | `50` | Maximum deferred events to return |

### `xtwin deferred replay`

Probe dependency health and replay pending deferred events in FIFO order.

| Flag | Type | Default | Description |
| :--- | :--- | :--- | :--- |
| `--dry-run` | `bool` | `false` | Preview pending deferred events without replaying or mutating state |

```bash
xtwin deferred list -w @rd
xtwin deferred replay --dry-run -w @rd
xtwin deferred replay -w @rd
```

---

## `xtwin admission`

Inspect and test Stage-1 admission filtering and deterministic routing offline with zero tokens and zero DB writes.

### `xtwin admission test`

```text
xtwin admission test <text> [flags]
```

| Flag | Type | Default | Description |
| :--- | :--- | :--- | :--- |
| `--channel` | `string` | `"cli"` | Source channel label for offline routing/admission preview |
| `--actor` | `string` | `"cli-user"` | Actor ID checked against `gate.owner_ids` |

```bash
xtwin admission test "/triage check build status" \
  --channel dingtalk --actor user-123 -w @rd
```

---

## `xtwin route`

Evaluate layered routing and admission rules offline with zero side effects, and capture golden fixtures from real logs.

### `xtwin route eval`

Run a JSON routing & admission evaluation suite and report Precision, Recall, F1, and p50/p95 latency.

```text
xtwin route eval [flags]
```

| Flag | Type | Default | Description |
| :--- | :--- | :--- | :--- |
| `--cases` | `string` | — | Path to JSON fixture file containing routing evaluation cases |
| `--live-classifier` | `bool` | `false` | Invoke configured Stage-2 `IntentClassifier` for ambiguous group messages |

### `xtwin route eval capture`

Export redacted `observe_shadow`, approval-override, and causal-trace samples as golden fixtures for `route eval`.

```text
xtwin route eval capture [flags]
```

| Flag | Type | Default | Description |
| :--- | :--- | :--- | :--- |
| `--source` | `string` | `"all"` | Source: `all \| observe_shadow \| approvals \| overrides \| trace` |
| `--ref` | `string` | — | Optional causal trace reference ID |
| `--limit` | `int` | `50` | Maximum records to inspect per source |
| `--out` | `string` | — | Optional path to write the redacted golden JSON fixture |

```bash
xtwin route eval --cases ./eval-cases.json -w @rd
xtwin route eval capture --source observe_shadow --out ./golden.json -w @rd
```

---

## `xtwin store`

Create online SQLite backups and integrity-checked atomic restores. Accepts persistent `--actor string` (default `"cli-operator"`).

### `xtwin store backup`

Create an online `VACUUM INTO` SQLite backup (`0600`, integrity-verified) and prune old snapshots.

| Flag | Type | Default | Description |
| :--- | :--- | :--- | :--- |
| `--dir` | `string` | `<data_dir>/backups` | Destination directory for backup files |
| `--keep` | `int` | `14` | Maximum number of `xtwin-backup-*.db` files to retain |

### `xtwin store restore <backup-file>`

Validate and atomically restore a SQLite backup file into the workspace store. Exits with status code **`3`** (`ErrStoreCorrupt`) if integrity validation fails.

```bash
xtwin store backup -w @solo
xtwin store restore ~/my-twin/data/backups/xtwin-backup-20261213.db -w @solo
```
