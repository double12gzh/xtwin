# XTwin Codebase Review — Design & Implementation

Date: 2026-12-04
Scope: whole repository (`cmd/`, `pkg/`, `internal/`), ~109k LOC Go.
Method: static read of core seams (`pkg/sdk`, kernel entry points, prompt fencing, config loader, store) plus four subsystem deep-dives (kernel, store/config, adapters, web/pluginhost/mcp/scheduler/security). No code was changed during the review.

## Verdict

Architecture direction is sound and the security-sensitive core mechanisms are genuinely strong. Defects concentrate at seams and reliability edges. Two stated invariants are violated in practice: untrusted-input isolation (#3) and non-invasive extensibility (#4).

## Strengths (keep these)

- Outbox 3-phase effect commit (`internal/kernel/outbox.go`): reserve → external IO outside TX → `context.WithoutCancel` finalize; `ErrEffectUncertain` classification, panic recovery, redaction on every path.
- Fence rendering (`internal/kernel/prompt.go`): fence length grows past the longest backtick run; compact mode escapes both markers; KB context double-fenced.
- Approval control-plane capability (`internal/kernel/approval.go`): unexported ctx key + stripped `trusted_control_plane` marker — unforgeable authority.
- Dedup protocol (`internal/kernel/engine.go`): claim `in_flight` → promote, `WithDeferredReplay` — real at-most-once.
- Web security middleware (`internal/web/server.go`): host allowlist, constant-time Bearer compare, SameSite=Strict session, hashed CSRF, HMAC `/act` links with domain separation and fingerprint binding.
- Filesystem hardening: `Lstat` + `EvalSymlinks` + `filepath.Rel` confinement; git env sanitization; atomic secret file creation.
- Store: two real backends share `storetest` conformance suite; PostgreSQL does locking correctly (advisory locks, `FOR UPDATE`, `SKIP LOCKED`); SQLite WAL/busy_timeout/single-conn posture sound for solo mode.
- Corruption handling: forensic snapshots, `PRAGMA integrity_check`, `VACUUM INTO` backup with verification.

## High-priority defects

### 1. Untrusted-input isolation is not end-to-end (invariant #3)
- `PromptPayload.Meta` is rendered outside the fence (`internal/kernel/prompt.go:55-74`) and is attacker-influenced (`thread_name` from external conversation titles). Backticks/newlines unescaped; only a 3-key denylist.
- Executors may ignore `RenderedPrompt` and read raw `UntrustedContent` (`internal/kernel/engine.go:1378-1379`). `RenderMode` silently falls back on unknown values.
- `internal/security/llm_review.go:123-130` embeds raw scanned file content in the LLM review prompt, unfenced.

### 2. Gate bypass: `ALL_MANUAL` with empty `owner_ids` is a no-op
`IsOwnerAllowed` returns true when no owners configured (`internal/kernel/router.go:499-506`); combined with `engine.go:1139`, any channel actor can approve while the gate looks enabled.

### 3. Reliability edges
- Scheduler jobs run without `recover()` in their goroutines (`internal/scheduler/runner.go:211-243`).
- Nil `e.plugins` panic on the main dispatch path (`internal/kernel/engine.go:1259`, `approval.go:708`) although `NewEngine(cfg, st, nil)` is supported.
- DingTalk attachment download follows attacker-controlled URLs with no host/scheme allowlist (`internal/adapters/dingtalk/dingtalk.go:1995-2010`) — SSRF.
- `/api/security/scan` accepts an arbitrary path and returns file snippets (`internal/web/server.go:756-790`) — filesystem read primitive.
- Stored approval payloads unmarshal with ignored errors (`internal/kernel/approval.go:302,322,381,946,976`; `internal/web/action_confirm.go:317`) — fail-open on integrity failure.
- Unredacted leader error text (`internal/kernel/engine.go:1152-1156`).

### 4. Security scanner blind spots
`internal/security/scanner.go` skips binaries, >512 KiB files, and `bin/dist/vendor/node_modules`; a malicious payload entirely in a compiled artifact yields `passed` with no finding. Line-oriented regexes bypass base64/concatenation/multiline.

### 5. Store concurrency defects (SQLite; PostgreSQL does these correctly)
- `AcquireSlot` check-then-act across implicit transactions (`internal/store/store.go:526-553`) → UNIQUE violation surfaces as `ErrInternal`.
- `AdvanceCursor` read-then-upsert without TX (`store.go:619-639`) → cursor regression, duplicate/lost incremental sync.
- ID allocation reads full ID lists and adds one, outside a transaction (`store.go:457-523`, `approvals.go:452-520`) → PK collisions under concurrency; also O(n) per create.
- Migrations re-run every file on every open; `schema_migrations` is never consulted (`migrations.go:64-89`) — any future non-idempotent statement bricks startup.
- `Restore` mutates `s.db`/`s.queries` without synchronization (`backup.go:239-270`).

### 6. Config precedence inconsistency
Env overrides are unconditional for some keys but gated on `cfg == ""` for secret-bearing keys (Feishu/DingTalk/tracker), so YAML silently wins over env (`internal/config/config.go:1082-1160`). `LoadDotEnv` swallows parse errors and writes to the process-global environment, leaking secrets into executor children (`config.go:1546-1580`).

### 7. Structural
- `kernel.Engine` god-object: 15 optional deps, duplicate accessors (`Outbox()`/`EffectRunner()`), KB interfaces inline (`engine.go:200-230,640-660`).
- Channel-vendor knowledge in core: `radar.go:100-130`, `cli/serve.go:263-285`.
- Three divergent approval-card renderers + untyped string meta-key contract between adapters and kernel (450 lines duplicated).
- `web/server.go` 2016-line god-file; `ServerStore` embeds 11 interfaces.
- `pluginhost`: one bad `plugin.yaml` aborts the whole host; silent builtin override.
- `pkg/logger` depends on a personal demo module (`github.com/double12gzh/zap-demo`).
- `AGENTS.md` drift: `internal/knowledge/`, `internal/node/`, `internal/gitutil/` undocumented.

## Remediation order applied on this branch

1. Meta fencing + `RenderMode` validation.
2. Gate `ALL_MANUAL` owner enforcement.
3. Nil-plugin guards + approval payload fail-closed + redacted errors.
4. Scheduler panic recovery.
5. DingTalk attachment URL allowlist.
6. `/api/security/scan` root confinement.
7. Scanner findings for unscanned artifacts.
8. SQLite transactional races + migration version gate.
9. Config env precedence + dotenv side effects.

Structural refactors (7) are tracked separately and not attempted here.
