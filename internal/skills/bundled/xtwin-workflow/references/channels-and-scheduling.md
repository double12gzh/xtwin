# Channel Broadcasts, Mutable Status Cards & One-Shot Scheduling

## 1. Broadcast Targets & Signed Multi-Group Broadcasts (`xtwin channel`)

```bash
WS=~/.xtwin/xtwin-workspace-<name>

# Inspect configured broadcast targets (secrets redacted) and resolve routing matches
xtwin channel target list --workspace "$WS"
xtwin channel target resolve --workspace "$WS" --service sample-service --tag release

# Preview multi-group broadcast (defaults to --dry-run=true; pass --dry-run=false to send)
xtwin channel broadcast --workspace "$WS" \
  --service sample-service --tag release \
  --title "Release Notice" --body "Deployment verification complete." \
  --delivery-mode card --idempotency-key rel-20261216 --dry-run=true

xtwin channel broadcast --workspace "$WS" \
  --target grp_ops --title "Release Notice" --body "All checks green." \
  --delivery-mode webhook --dry-run=false

# Read Markdown body from file (or '-' for stdin) and @mention all / specific users
xtwin channel broadcast --workspace "$WS" \
  --target grp_ops --title "Release Notice" \
  --body-file ./notice.md --at-all --at-user u_oncall \
  --delivery-mode webhook --dry-run=true

# Sync workspace slash commands to native channel menu (e.g. Feishu '/')
xtwin channel sync-commands --workspace "$WS" --channel feishu --dry-run
xtwin channel sync-commands --workspace "$WS" --channel feishu
```

---

## 2. Mutable In-Place Status Cards & Session Ledger (`xtwin channel card`)

Track and update mutable status cards across steps via `card_id` (`biz_id`) or a stable `--correlation-key`:

```bash
# Create card (or --state-only ledger record; use --reuse-existing to look up existing correlation-key)
xtwin channel card create --workspace "$WS" \
  --channel dingtalk --target cid_1 \
  --title "Task T-001" --body "Running verification..." \
  --status processing --correlation-key task:T-001 --idempotency-key card-T-001 --dry-run

# Update existing card in place (statuses: processing | inputting | finish | error)
xtwin channel card update --workspace "$WS" \
  --channel dingtalk --correlation-key task:T-001 \
  --title "Task T-001" --body "Verification passed." --status finish

# Inspect or list persisted card sessions
xtwin channel card get --workspace "$WS" --channel dingtalk --correlation-key task:T-001
xtwin channel card list --workspace "$WS" --channel dingtalk --prefix task: --limit 50

# Close tracked card session (terminal status: finish | error | cancelled)
xtwin channel card close --workspace "$WS" \
  --channel dingtalk --correlation-key task:T-001 \
  --status finish --body "Completed and closed."
```

---

## 3. Background Jobs & Frozen One-Shot Scheduled Actions (`xtwin job`)

```bash
# Inspect and trigger registered 0-Token background jobs
xtwin job list --workspace "$WS"
xtwin job run --workspace "$WS" outbox_reconciler --dry-run

# Schedule a one-shot future action with optional expiration, frozen payload, card link & delayed post-check
xtwin job schedule --workspace "$WS" \
  --at +15m --expires-at +2h \
  --agent ops-bot --prompt "Verify sample-service rollout health" \
  --channel dingtalk --thread cid_1 --card-ref biz_123 \
  --post-check-after 5m \
  --payload-json '{"service":"sample-service","action":"verify"}' \
  --idempotency-key sched-T-001

# List or inspect one-shot scheduled actions
xtwin job scheduled --workspace "$WS" --status pending --limit 50
xtwin job get --workspace "$WS" SCH-001

# Atomically claim (with optional SHA-256 verification) or dispatch a pending scheduled action at-most-once
xtwin job execute --workspace "$WS" SCH-001 --expected-sha256 <payload_sha256> --claim-only
# If woken by scheduler timer and result_json is still empty, add --allow-timer-claimed when claiming

# Persist execution receipt on a consumed scheduled action (status: consumed | ok | failed)
xtwin job record-result --workspace "$WS" SCH-001 \
  --status ok --result-json '{"verified":true}'

# Cancel a pending scheduled action (automatically flips linked card_ref to error unless --flip-card=false)
xtwin job cancel --workspace "$WS" SCH-001 --reason "Superseded by newer plan"
```
