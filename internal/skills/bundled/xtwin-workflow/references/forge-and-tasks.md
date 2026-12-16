# Git Forge, Local Tasks, Independent Reviews & Approvals

## 1. Git Forge (`xtwin forge`)

Unified CLI across GitHub, GitCode, and GitLab repositories configured under `repos:` in `config.yaml`:

```bash
WS=~/.xtwin/xtwin-workspace-<name>

# Validate branch naming against repo prefix/issue rules
xtwin forge check-branch --workspace "$WS" --repo sample-service --branch feat/T-001-fix

# Inspect pull requests / merge requests
xtwin forge pr list --workspace "$WS" --repo sample-service --state open --limit 20
xtwin forge pr inspect --workspace "$WS" --repo sample-service --url https://git.example.com/acme/sample-service/pull/42

# Create PR/MR and optionally bind local task + sync external tracker
xtwin forge pr create --workspace "$WS" --repo sample-service \
  --head feat/T-001-fix --base main \
  --title "fix(sample-service): handle edge timeout" \
  --body "Summary and verification steps" \
  --task-id T-001 --sync-tracker

# Idempotent Forge issue lifecycle (recorded in forge_issue_links)
xtwin forge issue create --workspace "$WS" --repo sample-service \
  --title "Track T-001 follow-up" --body "Details..." \
  --labels bug,triage --idempotency-key issue-T-001 --task-id T-001 --dry-run
xtwin forge issue list --workspace "$WS" --repo sample-service --state open
xtwin forge issue get --workspace "$WS" --repo sample-service --number 42
xtwin forge issue comment --workspace "$WS" --repo sample-service --number 42 --body "Verified in staging"
xtwin forge issue link --workspace "$WS" --repo sample-service --number 42 --ref-project acme/worker-service --ref-number 19 --task-id T-001
xtwin forge issue close --workspace "$WS" --repo sample-service --number 42 --note "Resolved via PR #43"

# Bare-cache ref diff, commit classification & cross-forge compare URL
xtwin forge diff --workspace "$WS" --repo sample-service --from <old-sha> --to main --max-commits 50
# Resolve fallback timestamp without full diff (e.g. YYYYMMDDHHMMSS):
xtwin forge diff --workspace "$WS" --repo sample-service --to main --fallback-ts 20261201090000 --resolve-ts-only
```

---

## 2. Local Tasks, Resource Slots & Independent Reviews (`xtwin task`)

```bash
# List, create, and update local SQLite source-of-truth tasks
xtwin task list --workspace "$WS" --limit 50
xtwin task create --workspace "$WS" --title "Investigate latency spike" --agent coder --repo sample-service --status open
xtwin task update --workspace "$WS" T-001 --status in_progress --worktree /tmp/wt-T-001
xtwin task update --workspace "$WS" T-001 --status pr_open --pr-number 42 --pr-url https://git.example.com/acme/sample-service/pull/42 --sync-tracker
xtwin task update --workspace "$WS" T-001 --status cancelled   # Canonical statuses: open|pending_approval|in_progress|pr_open|merged|closed|cancelled

# Exclusive resource concurrency slots
xtwin task slot-acquire --workspace "$WS" --resource sample-service --holder T-001 --agent coder --stage work
xtwin task slot-release --workspace "$WS" --resource sample-service --holder T-001

# Inspect bare/normal Git diff without checkout and classify review risk tier
xtwin task review-inspect --workspace "$WS" --repo sample-service --base main --head feat/T-001-fix

# Record three-state independent review verdict via Outbox (APPROVE | REQUEST_CHANGES | BLOCKED)
xtwin task review --workspace "$WS" \
  --task-id T-001 --reviewer reviewer --to-agent coder \
  --commit-sha <head-sha> --verdict APPROVE --summary "Checks and tests verified"
```

---

## 3. Channel-Agnostic Approvals & Structured Decision Cards (`xtwin approval`)

```bash
# List approvals (pending | approved | deferred | rejected | uncertain | resolved_by_owner)
xtwin approval list --workspace "$WS" --status pending --limit 50

# Create a task dispatch, draft reply, or structured decision approval (optionally push card to channel)
xtwin approval create --workspace "$WS" \
  --kind task_dispatch --agent coder \
  --subject "Deploy sample-service patch" \
  --task-id T-001 --prompt "Apply verified fix" \
  --question "Approve production rollout?" --options "approve,defer" \
  --channel dingtalk --thread cid_1

# Create a draft-reply approval tied to an IM thread or doc comment
xtwin approval create --workspace "$WS" \
  --kind draft_reply --subject "Reply to customer thread" \
  --source-kind im_group --source-chat-id oc_demo --source-message-id msg_1 \
  --original-text "Status update?" --draft-reply "Patch verified and scheduled."

# Decide via verb shortcut or unified `decide` command
xtwin approval approve --workspace "$WS" APR-001
xtwin approval defer --workspace "$WS" APR-001
xtwin approval reject --workspace "$WS" APR-001
xtwin approval decide --workspace "$WS" APR-001 \
  --action send_draft_reply --edit-reply "Patch verified; rolling out now." \
  --expected-fingerprint <sha256-or-fp>
```
