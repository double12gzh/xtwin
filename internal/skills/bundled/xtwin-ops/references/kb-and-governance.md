# Knowledge Vaults, Approvals, Gates & Governance

## 1. Knowledge Vault (`xtwin kb`)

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

# Compact _index.md catalog / archive / supersede
xtwin kb index --workspace "$WS"
xtwin kb archive --workspace "$WS" <rel-path>
xtwin kb supersede --workspace "$WS" <old-rel-path> --by <new-rel-path>
```

---

## 2. Safety Gate, Approvals & Tasks

```bash
# Inspect gate mode (AUTO | AUTO_LOW_RISK | ALL_MANUAL) and pause switch
xtwin gate status --workspace "$WS"
xtwin gate pause --workspace "$WS"    # Emergency pause
xtwin gate resume --workspace "$WS"

# List and decide pending human-in-the-loop approvals
xtwin approval list --workspace "$WS" --status pending
xtwin approval approve --workspace "$WS" <approval_id>
xtwin approval reject --workspace "$WS" <approval_id>

# Inspect tasks & resource slots
xtwin task list --workspace "$WS"
xtwin task show --workspace "$WS" <task_id>
```

---

## 3. Background Jobs, Channels, Plugins, Usage & Security

```bash
# 0-Token scheduler jobs (reconciler, watcher, watchdog, SDK jobs)
xtwin job list --workspace "$WS"
xtwin job run --workspace "$WS" <job_name>

# Mounted channels, plugins, and MCP servers
xtwin channel list --workspace "$WS"
xtwin plugin list --workspace "$WS"
xtwin mcp list --workspace "$WS"

# Token / USD spend & T0-T4 runtime model probe
xtwin usage summary --workspace "$WS"
xtwin usage probe --workspace "$WS"

# 3-stage plugin / skill / repo security audit
xtwin security scan --workspace "$WS" <path>
```
