# Knowledge Vaults, Approvals, Gates & Governance

## 1. Knowledge Vault & Skill Graduation (`xtwin kb`)

```bash
WS=~/.xtwin/xtwin-workspace-<name>

# Incremental sync after editing notes in vault
xtwin kb sync --workspace "$WS"

# Full re-index (use after moving/renaming a vault directory or mass edits)
xtwin kb sync --workspace "$WS" --rebuild

# Check broken [[wikilinks]], invalid frontmatter, expired notes, or zero-hit zombies
xtwin kb lint --workspace "$WS"

# Hybrid search (FTS5 + exact + optional embedding)
xtwin kb search --workspace "$WS" "<query>"

# Govern agent-proposed drafts (only promote after human review)
xtwin kb drafts --workspace "$WS"
xtwin kb promote --workspace "$WS" <draft-id-or-rel-path>

# Curate a secret-redacted draft from a resolved task without auto-publishing
xtwin kb draft-from-task --workspace "$WS" <task_id> --summary "<resolution summary>"

# Queue Rule-of-Three published notes for human-approved graduation to L1 SKILL.md packs
xtwin kb graduate --workspace "$WS" --min-hits 3

# Direct L1 skill-draft proposal and human approval workflow
xtwin kb skill-drafts list --workspace "$WS" --status pending
xtwin kb skill-drafts propose --workspace "$WS" --skill <slug> --title "<title>" --file <draft.md>
xtwin kb skill-drafts approve --workspace "$WS" <APR-NNN>
xtwin kb skill-drafts reject --workspace "$WS" <APR-NNN> --reason "<reason>"

# Compact _index.md catalog / archive / supersede
xtwin kb index --workspace "$WS"
xtwin kb archive --workspace "$WS" <rel-path>
xtwin kb supersede --workspace "$WS" <old-rel-path> --by <new-rel-path>
```

---

## 2. Safety Gate, Approvals & Tasks

```bash
# Inspect or update gate mode (AUTO | AUTO_LOW_RISK | ALL_MANUAL) and pause switch
xtwin gate status --workspace "$WS"
xtwin gate set --workspace "$WS" ALL_MANUAL
xtwin gate pause --workspace "$WS"    # Emergency pause
xtwin gate resume --workspace "$WS"

# List, create, and decide human-in-the-loop approvals
xtwin approval list --workspace "$WS" --status pending
xtwin approval create --workspace "$WS" --subject "<subject>" --kind task_dispatch --prompt "<prompt>"
xtwin approval approve --workspace "$WS" <APR-NNN>
xtwin approval defer --workspace "$WS" <APR-NNN>
xtwin approval reject --workspace "$WS" <APR-NNN>
xtwin approval decide --workspace "$WS" <APR-NNN> --action send_draft_reply --edit-reply "<edited>"

# List local tasks (use `xtwin why <task_id>` for causal trace; see `xtwin-workflow` for task create/update/review/slots)
xtwin task list --workspace "$WS"
```

---

## 3. Background Jobs, Channels, Plugins, Skills, Usage & Security

```bash
# 0-Token scheduler jobs (reconciler, watcher, watchdog, SDK jobs; see `xtwin-workflow` for `job schedule`)
xtwin job list --workspace "$WS"
xtwin job run --workspace "$WS" <job_name> --dry-run

# Mounted channels & native slash-command sync
xtwin channel list --workspace "$WS"
xtwin channel sync-commands --workspace "$WS" --channel feishu --dry-run

# Plugins, health checks, digest lockfiles & atomic rollback
xtwin plugin list --workspace "$WS"
xtwin plugin check --workspace "$WS"
xtwin plugin lock --workspace "$WS"
xtwin plugin verify --workspace "$WS"
xtwin plugin rollback --workspace "$WS" --previous

# Built-in agent skills & workspace L1 skill packs
xtwin skill list
xtwin skill status --target agents
xtwin skill install --target agents,claude   # supports agents, claude, pi, codex, cursor, or all
xtwin skill uninstall --target agents --skill <name>
xtwin skill sync --workspace "$WS" --verify

# MCP tool catalog (see `xtwin-workflow` for `mcp call` and `mcp serve`)
xtwin mcp list --workspace "$WS"

# Token / USD spend, pricing catalog sync, T0-T4 probes & Pareto recommendations
xtwin usage summary --workspace "$WS"
xtwin usage catalog --workspace "$WS"
xtwin usage probe --workspace "$WS" --dry-run
xtwin usage recommend --workspace "$WS" --probe-report <probe.json>
xtwin doctor models --workspace "$WS"

# 3-stage plugin / skill / repo security audit
xtwin security scan --workspace "$WS" <path>
```
