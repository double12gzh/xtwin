# RFC-004: Production-Grade Reliability Kernel & General-Purpose Knowledge Flywheel

- **Status**: Implemented (Phase A–E Production Reliability & General Knowledge Engine Baseline)
- **Depends On**:
  - [RFC-001: Microkernel & Non-Invasive Plugin Architecture](RFC-001-microkernel-and-plugins.md)
  - [RFC-002: Runtime Control Loop, Channel-Agnostic Approvals & OS Supervision](RFC-002-runtime-control-loop.md)
  - [RFC-003: Pi Executor](RFC-003-pi-executor.md)
- **Scope**: Internalize **Layer 1 (Production Reliability & Defense-in-Depth Security Base)** and **Layer 2 (General Long-Term Knowledge Memory & Governance Flywheel)** as native, general-purpose capabilities of XTwin—without compromising the core principles of a pure-Go single binary (`CGO_ENABLED=0`), 5-minute zero-middleware `solo` setup, and 3-tier non-invasive plugins—enabling 24/7 unattended production reliability and long-term memory that grows smarter with use.

---

## 1. Background, Goals & Explicit Boundaries

XTwin already provides a microkernel event pipeline, atomic approval flows, a 0-Token background scheduler, hard budget circuit breakers, a 3-stage plugin security scanner, and an L1/L2/L3 + MCP plugin ecosystem. However, when moving toward high-frequency personal twins and 24/7 enterprise group chats, two core gaps remain:

1. **Insufficient Production Incident Prevention (Layer 1)**:
   - Event deduplication lives only in the in-memory `IdempotencyCache(2000)` and is lost upon process restart;
   - External write operations (sending group messages, creating PRs/MRs, syncing external Trackers, writing back to knowledge vaults) lack an Outbox side-effect ledger, making it hard to distinguish "deterministic failure" from "unknown state" across timeouts or transient disconnects—risking duplicate message floods or duplicate tickets;
   - Approval flows are not yet bound to a target fingerprint (`target_fingerprint`), creating a risk of target parameter drift after approval is granted;
   - There is no low-cost deterministic noise pre-filter or route-level `observe` shadow mode before invoking paid LLM Executors;
   - The Web control plane, GitLab Forge, reasoning-model `<think>` responses, and DingTalk `dws` adapter still require production hardening.
2. **Lack of a "Long-Term Brain for Digital Twins" (Layer 2)**:
   - Currently the system relies only on static `SOUL.md` / `SKILL.md` files and short-term session records, lacking incremental indexing, hybrid retrieval, automatic context injection, and an approval-gated knowledge crystallization loop for local Markdown / Obsidian Vaults / Git knowledge repositories.

### 1.1 Explicit Non-Goals & Architectural Red Lines

Strictly adhere to the core invariants in `.agents/rules/architecture-rules.md`:

| Explicitly Rejected | Rationale |
|---|---|
| Requiring PostgreSQL / Redis / Docker Compose as a runtime prerequisite | Must preserve the `solo` baseline: pure-Go single binary + embedded SQLite, 5-minute zero-middleware startup |
| Hardcoding domain-specific engineering workflows in the microkernel (multi-stage proprietary SDLC flows, specific CD release monitors, org-specific commands) | Vertical workflows must be externalized as L1/L2/L3 plugins or separate distributions, never polluting `internal/kernel` |
| Locking human knowledge documents inside a SQLite black box, or running `git push --force` on Git knowledge repos | Plain Markdown files are always the authoritative human source of truth; SQLite stores only rebuildable indexes and telemetry |
| Performing any external HTTP / CLI / SSH / Git / Embedding network I/O inside a database transaction | Prevents SQLite write-lock contention and half-committed phantom states; strictly follow "short TX reserve → external I/O outside TX → short TX finalize" |
| Automatically retrying `running` / `unknown` side effects, or allowing retention pruners to delete non-terminal records | Prevents group message floods, duplicate PRs, and duplicate writebacks; uncertain states must be reconciled manually with `evidence` |
| Bypassing human approval to overwrite canonical knowledge directories or active `SKILL.md` files with auto-captured drafts | All auto-captured knowledge lands in a staging draft area (`status: draft`) first and is promoted only after approval via XTwin's approval state machine |

---

## 2. Overall Architecture Blueprint

```mermaid
flowchart TD
    subgraph IN["Inbound Plane (IM / CLI / Tracker / Webhook)"]
        I1["ServeableChannel + EventEnricher"]
        I2["0-Token Scheduler Jobs"]
        I1 ~~~ I2
    end

    subgraph L1["Layer 1: Production Reliability & Security Kernel (Pure Go + SQLite)"]
        R1["Persistent Dedup (inbound_dedup)<br/>+ Stage-1 Deterministic Filter + observe Shadow Mode"]
        R2["Short-Circuitable Hooks + Routing + Fingerprint Approval Gate<br/>(approvals.target_fingerprint)"]
        R3["Outbox Side-Effect Ledger (effects)<br/>+ Deferred Replay Queue (deferred_events)"]
        R1 --> R2 --> R3
    end

    subgraph L2["Layer 2: General Knowledge & Memory Flywheel (internal/knowledge)"]
        K1["Dual-Mode VaultProvider Abstraction<br/>Mode A Local/Obsidian | Mode B Git Worktree"]
        K2["Pure-Go Hybrid Search Engine (Fail-Open)<br/>CJK+ASCII FTS5 + Exact Identifier + Optional Vector RRF"]
        K3["Three Consumption Exits: Pre-Dispatch Injection<br/>/ Built-in kb MCP Tools / Approval-Gated Draft Promotion"]
        K1 --> K2 --> K3
    end

    subgraph OUT["Hardened Peripherals & Control Plane"]
        O1["Executor (strip think) + Forge (GitHub/GitCode/GitLab Injection Guard)"]
        O2["DingTalk dws Hardening + Embedded Web (CSRF/Tickets/metrics)"]
        O1 ~~~ O2
    end

    IN --> L1
    L1 --> L2
    L2 --> OUT
```

---

## 3. Layer 1 Design: Production Reliability & Security Base

### 3.1 Persistent Inbound Dedup, Outbox Side-Effect Ledger & Deferred Event Queue

#### 3.1.1 Side-Effect State Machine & Strict Transaction Boundaries

All actions that produce irreversible or externally observable effects (sending group/DM messages, creating PRs/MRs, writing to external Trackers, Git writebacks to knowledge vaults) execute through the unified `execrt.EffectRunner` (`internal/kernel/execrt`), strictly enforcing a three-phase boundary:

1. **Short-TX Reserve**: Insert or inspect the `effects` record keyed by `(effect_kind, idempotency_key)`, atomically transition it to `running`, and increment `attempt_count`:
   - If the record is already `succeeded`: idempotent short-circuit, returning the cached `result_json` directly;
   - If the record is already `running` or `unknown`: **immediately reject re-execution** and return `errcode.ErrEffectUncertain` (automatic replay is strictly forbidden);
   - If the record was previously `dropped`: re-reserve only when explicitly permitted and `attempt_count < max_attempts`, appending the prior failure summary to `prior_dropped_audit`.
2. **Execute Outside TX**: Invoke external HTTP/CLI/Git operations without holding any SQLite transaction lock.
3. **Short-TX Finalize**:
   - Success → `succeeded` + persist `result_json`;
   - Deterministic rejection (e.g., parameter validation failure, HTTP 400/403/422, explicit business non-acceptance wrapped as `errcode.ErrEffectRejected`) → `dropped`;
   - Network timeout, dropped connection, process crash, HTTP 5xx, or inability to prove whether the effect landed (conservative default, or explicit `errcode.ErrEffectUncertain`) → `unknown`.

#### 3.1.2 Non-Negotiable Rules for Manual Reconciliation & Retention Pruning

- **Manual Reconciliation**: Reconcile via `xtwin effect reconcile <effect-id> --to succeeded|dropped --evidence "<non-empty-evidence>"` or the Web Console, recording `reconcile_evidence`, `reconciled_by` (stable operator ID), and an audit log entry.
- **Retention Pruning (`data_retention_pruner` 0-Token Job)**: Prunes `inbound_dedup`, replayed/expired `deferred_events`, and terminal `effects` (`succeeded`/`dropped`) after configured retention days. **Immutable `audit_logs` are retained indefinitely by default**, and the `effects` pruning SQL `WHERE` clause **permanently hardcodes exclusion of `status IN ('running', 'unknown')`**.

#### 3.1.3 Deferred Failure Replay Queue (`deferred_events`)

When inbound processing needs to query external read-only state (e.g., checking whether a Tracker/Forge already has an active task to prevent duplicate ticket creation) and the remote endpoint is temporarily unreachable, **never blindly create a duplicate task**. Instead, serialize the normalized `sdk.Event` into `deferred_events` (default TTL 24h, queue cap 200 items). The built-in 0-Token job `deferred_replayer` probes for remote recovery, replays queued events in `created_at ASC` order, and marks `replayed_at`.

#### 3.1.4 New Error Codes (`pkg/errcode/errcode.go`)

Extending the existing `4xxx` state/lock error code range:

```go
var (
	ErrEffectRejected      = &ErrCode{Code: 4004, Category: "effect_rejected", Msg: "external side effect was deterministically rejected", ExitCode: 1}
	ErrEffectUncertain     = &ErrCode{Code: 4005, Category: "effect_uncertain", Msg: "external side effect outcome is uncertain; manual reconciliation required", ActionHint: "inspect via 'xtwin effect list --status uncertain' and reconcile with evidence", ExitCode: 2}
	ErrFingerprintMismatch = &ErrCode{Code: 4006, Category: "fingerprint_mismatch", Msg: "approval target fingerprint no longer matches current execution target", ActionHint: "request a fresh approval for the updated target", ExitCode: 2}
)
```

#### 3.1.5 Incremental SQLite DDL (`internal/store/effects.go`, Idempotent & Re-Entrant)

```sql
-- 1. Persistent inbound event deduplication (replaces in-memory-only LRU; survives restarts)
CREATE TABLE IF NOT EXISTS inbound_dedup (
	dedup_key TEXT PRIMARY KEY,          -- "<channel>:<event_id>"
	channel TEXT NOT NULL,
	event_id TEXT NOT NULL,
	decision TEXT NOT NULL DEFAULT '',
	expires_at TEXT NOT NULL,
	created_at TEXT NOT NULL
);
CREATE INDEX IF NOT EXISTS idx_inbound_dedup_exp ON inbound_dedup(expires_at);

-- 2. General-purpose side-effect Outbox ledger
CREATE TABLE IF NOT EXISTS effects (
	id TEXT PRIMARY KEY,                 -- EFF-<short-uuid>
	effect_kind TEXT NOT NULL,           -- 'channel.send' | 'forge.create_pr' | 'tracker.sync' | 'kb.git_publish' | ...
	idempotency_key TEXT NOT NULL,
	status TEXT NOT NULL CHECK (status IN ('pending', 'running', 'succeeded', 'unknown', 'dropped')),
	max_attempts INTEGER NOT NULL DEFAULT 1,
	attempt_count INTEGER NOT NULL DEFAULT 0,
	payload_json TEXT NOT NULL DEFAULT '{}',
	result_json TEXT NOT NULL DEFAULT '',
	prior_dropped_audit TEXT NOT NULL DEFAULT '[]',
	reconcile_evidence TEXT NOT NULL DEFAULT '',
	reconciled_by TEXT NOT NULL DEFAULT '',
	request_id TEXT NOT NULL DEFAULT '',
	created_at TEXT NOT NULL,
	updated_at TEXT NOT NULL,
	UNIQUE (effect_kind, idempotency_key)
);
CREATE INDEX IF NOT EXISTS idx_effects_uncertain ON effects(status, updated_at) WHERE status IN ('running', 'unknown');

-- 3. Deferred event queue to prevent duplicate reopening during brief read-only dependency outages
CREATE TABLE IF NOT EXISTS deferred_events (
	id TEXT PRIMARY KEY,
	source TEXT NOT NULL,
	external_event_id TEXT NOT NULL,
	event_json TEXT NOT NULL,
	defer_reason TEXT NOT NULL,
	attempts INTEGER NOT NULL DEFAULT 0,
	expires_at TEXT NOT NULL,
	replayed_at TEXT NOT NULL DEFAULT '',
	created_at TEXT NOT NULL,
	UNIQUE (source, external_event_id)
);
CREATE INDEX IF NOT EXISTS idx_deferred_pending ON deferred_events(created_at ASC) WHERE replayed_at = '';
```

---

### 3.2 Approval Target Fingerprint & Stable Identity Enforcement

Minimal incremental upgrades on [internal/store/approvals.go](../../internal/store/approvals.go) and [internal/kernel/approval.go](../../internal/kernel/approval.go):

1. **Incremental Column**: Add `target_fingerprint TEXT NOT NULL DEFAULT ''` to the `approvals` table via the existing `ensureColumn` helper.
2. **Fingerprint Calculation (Deterministic SHA-256)**:
   - `ComputeTargetFingerprint(kind, targetAgent string, payload ApprovalPayload) string`
   - Normalized concatenation: `kind | target_agent | task_id | source_chat_id | file_token | comment_id | repo | branch | sha256(prompt/draft_reply)`, producing a 16-byte hex digest.
3. **Strict Verification on Resolution**:
   - `HandleAction` accepts an optional `act.Metadata["expected_fingerprint"]` (when the caller or a re-queried target state provides the current fingerprint) and compares it in constant time against `apr.TargetFingerprint` in the database; on mismatch, it rejects the transition, returns `ErrFingerprintMismatch`, and records an audit entry.
   - When executing `task_dispatch` / `send_draft_reply` / `kb_promote`, the execution action itself is bound to `idempotency_key = "approval:" + apr.ID + ":" + apr.TargetFingerprint` through the Outbox ledger, eliminating double-sends after approval.
4. **Identity Authorization Invariant**: Write-operation authorization (`IsOwnerAllowed`, approver `decided_by`, Outbox reconciler `reconciled_by`) **strictly trusts only `ActorID` (stable platform ID)** and never relies on mutable display names (`ActorName`).

---

### 3.3 Stage-1 Deterministic Anti-Noise Gate, Route `observe` Shadow Mode & Hook Short-Circuiting

#### 3.3.1 Stage-1 Deterministic Zero-Cost Pre-Filter (`internal/kernel/intake/admission.go`)

Before `Engine.HandleEvent` enters routing and the LLM Executor, insert a pure-Go (RE2-safe, no negative lookaheads) zero-Token gate:

- **Default Policy**:
  - Disabled by default in `solo` mode (preserving direct DM passthrough);
  - Enabled per configuration via `admission.enabled: true` for `team` / group-chat scenarios.
- **Four Built-In Deterministic Rules (all toggleable with customizable wordlists)**:
  1. **Pure Courtesy Acknowledgment Filtering (`pure_ack`)**: Short texts such as `"got it"`, `"ok"`, `"thanks"`, `"+1"`, `"👍"`, `"收到"`, `"好的"` return `Status: "ignored"` (Reason `pure_ack`) directly without triggering an Agent or consuming Tokens.
  2. **Ultra-Short / Low-Information Noise Filtering (`min_length`)**: Messages below the length threshold that are not explicit commands or slash prefixes are silently ignored.
  3. **Non-Technical Broadcast Notice Filtering (`broadcast_notice`)**: Ignored when matching configured broadcast patterns without explicitly addressing an Agent.
  4. **Long-Message Archival Truncation**: Oversized inbound text (default > 16 KiB) is truncated with a summary passed into the Prompt while optionally archiving the original text to `data/resources/<req_id>.txt`, preventing Token explosions.

#### 3.3.2 Route-Level `observe` Shadow Mode

Add optional field `admission_mode: auto | observe` (default `auto`) to `config.AgentConfig`:
- When the matched Agent is in `observe` mode: the microkernel runs `dedup → Stage-1 admission → before_route hooks → router`, writes the would-be `agent_name`, `reason`, and `matched_rule` to `audit_logs` (`action = "event.observe_shadow"`), and returns `HandleResult{Status: "observe_shadow"}`—**never invoking an Executor and never sending messages to external channels**.
- Ideal for 3–7 days of non-intrusive shadow observation when onboarding new group chats or launching new Agents.

#### 3.3.3 Backward-Compatible `pkg/sdk` Extension (Clean Seam for L2/L3 Semantic Gates)

Extend `HookDecision` in [pkg/sdk/types.go](../../pkg/sdk/types.go) without breaking any existing plugins:

```go
type HookDecision struct {
	Allow       bool              `json:"allow"`
	DenyReason  string            `json:"deny_reason,omitempty"`
	MutatedText string            `json:"mutated_text,omitempty"`
	ExtraMeta   map[string]string `json:"extra_meta,omitempty"`

	// RFC-004: Allows a Hook to legitimately short-circuit (e.g. 0-Card fast reply,
	// observe interception, follow-up coalescing) or override the target route
	// without returning an ErrHookDenied error.
	ShortCircuit       bool   `json:"short_circuit,omitempty"`
	ShortCircuitStatus string `json:"short_circuit_status,omitempty"` // e.g. "ignored" | "fast_reply" | "observe_shadow"
	ShortCircuitReply  string `json:"short_circuit_reply,omitempty"`
	OverrideAgent      string `json:"override_agent,omitempty"`
}
```

---

### 3.4 Peripherals & Control Plane Security Hardening Package

#### 3.4.1 Embedded Web Control Plane Security & Observability (`internal/web/server.go`)
1. **Strict Security Response Headers**: Uniformly emit `Content-Security-Policy: default-src 'self'; script-src 'self'; style-src 'self' 'unsafe-inline'; frame-ancestors 'none'`, `X-Frame-Options: DENY`, `X-Content-Type-Options: nosniff`, and `Cache-Control: no-store`.
2. **Host / Origin / CSRF Protection**:
   - Validate the `Host` header (when listening on loopback without `web.expected_hosts`, permit only `localhost` / `127.0.0.1` / `[::1]` to block DNS Rebinding);
   - All state-changing requests (`POST`/`PUT`/`DELETE`) in Cookie session mode enforce same-origin `Origin`/`Referer` checks plus a double-submit `X-XTwin-CSRF` Token (Bearer Token CLI calls remain compatible).
3. **30-Second One-Time Login Tickets (Tokens Never in URLs)**:
   - Added `xtwin web login-url` to mint a high-entropy one-time `ticket`, storing only its SHA-256 hash in SQLite `web_login_tickets` (30s TTL, single consumption);
   - Browser navigation to `/console/login?ticket=...` atomically consumes the ticket, issues an `HttpOnly; SameSite=Strict` session Cookie, and issues a 302 redirect to `/` (stripping URL query parameters).
4. **Zero-Privacy Prometheus `/metrics` Endpoint**:
   - Exposes total request counts, breakdowns by `status`/`channel`, Stage-1 block counts, Outbox `unknown` pending count and oldest age, `deferred_events` backlog, KB note totals, and search query/hit counts (`xtwin_kb_notes_total` / `xtwin_kb_search_queries_total` / `xtwin_kb_search_hits_total`); **labels must never contain message bodies, user PII, chat IDs, or Tokens**.

#### 3.4.2 Forge Adapter Enhancements: Native GitLab + Quick Actions Injection Guard (`internal/adapters/forge/`)
- Added `KindGitLab = "gitlab"` in `internal/adapters/forge/forge.go` (supporting self-hosted `api_base`, default `https://gitlab.com/api/v4`, `PRIVATE-TOKEN` authentication, full implementation of `ListPRs` / `GetPR` / `CreatePR` / `ListComments` / `Health`, Draft MR support, and `merge_commit_sha`/`squash_commit_sha` detection for Squash/Rebase merges).
- **Pre-Write Quick Actions Injection Guard (`SanitizeForgeMarkdown`)**:
  - Before sending `CreatePR` (and future comment-writing capabilities), scan the start of every line and block or escape dangerous GitLab/GitHub slash commands (`/merge`, `/approve`, `/close`, `/reopen`, `/assign`, `/unassign`, `/target_branch`, `/wip`, `/draft`, `/label`, etc.), preventing untrusted inputs from tricking a bot via Prompt Injection into auto-merging or closing MRs/PRs.

#### 3.4.3 LLM Reasoning Model `<think>` Stripping (`internal/builtin/executors.go`)
- Added general-purpose helper `StripThinkBlocks(raw string) string`: cleanly strips `<think>...</think>` blocks emitted by reasoning models (DeepSeek-R1, QwQ, Claude/Gemini chain-of-thought compatible gateways, etc.), including truncation protection for unclosed trailing tags, ensuring clean structured JSON parsing and leak-free user replies. Controlled via `executor.strip_think_tags` (default `true`).

#### 3.4.4 DingTalk `dws` Adapter Production Hardening (`internal/adapters/dingtalk/dingtalk.go`)
- Inject `DWS_DISABLE_KEYCHAIN=1` and `Stdin = nil` on all `dws` subprocess invocations (preventing macOS Keychain GUI prompts from blocking background daemons);
- Explicitly raise the `bufio.Scanner` frame buffer limit to `2 MiB` so oversized message JSON payloads do not abort the scanner;
- Added `max_command_age` (default `90s`): discards expired or timestamp-skewed historical DM control commands with audit logging, preventing stale hours-old commands from executing during reconnect or catch-up replays;
- Cursor progression follows the **"advance `sync_cursors` only when the entire round succeeds"** rule, preserving the old watermark on partial pagination failures;
- Strengthened echo/self-loop filtering (ignoring messages emitted by the bot itself and echoes carrying `reply_prefix`).

---

## 4. Layer 2 Design: General Long-Term Knowledge & Memory Flywheel (`internal/knowledge`)

### 4.1 Design Principles: Markdown as Source of Truth, Pure-Go Zero Dependencies, Progressive Enhancement

1. **Filesystem as Human Source of Truth**: Whether for an individual's Obsidian Vault, a plain local `notes/` directory, or a team's shared Git knowledge repository, plain Markdown files are always the sole authoritative source of truth; XTwin's SQLite serves strictly as a **fully rebuildable search index + telemetry ledger**.
2. **Zero External Services in `solo` Mode**: Built on `modernc.org/sqlite`'s embedded **FTS5** + a pure-Go CJK/ASCII tokenizer for out-of-the-box high-precision retrieval without PostgreSQL, Qdrant, or Python sidecars.
3. **Strict Fail-Open Semantic Vectors**: When an OpenAI/Ollama Embedding endpoint is configured, dense vector retrieval automatically joins hybrid RRF fusion; when unconfigured, over budget, or timed out, the engine silently falls back to pure lexical search—**never blocking the primary conversation path**.
4. **General Lightweight Frontmatter Contract (No Domain Hardcoding)**: Defines only 8 universal fields and **preserves all existing unknown user fields verbatim** during parsing and writeback (e.g., Obsidian's `aliases`, `cssclasses`, `created`):

```yaml
---
title: "Troubleshooting SQLite WAL Lock Contention"
status: published          # draft | published | archived | superseded
curation_tier: published   # raw_candidate | curated | published
tags: [sqlite, ops]
summary: "Single-writer and busy_timeout configuration essentials"
valid_until: 2027-01-01    # optional; automatically excluded from search once expired
superseded_by: ""          # optional; relative path of the superseding note
source_refs: []            # optional; linked task IDs or external URLs
---
```

---

### 4.2 Dual-Mode `VaultProvider` Abstraction (Mode A Local + Mode B Git)

Defined as a unified port in `internal/knowledge/vault.go` to abstract away underlying storage differences:

```go
type VaultFile struct {
	RelPath       string
	Content       []byte
	ContentSHA256 string
	ModTimeNS     int64
}

type VaultMutation struct {
	Kind       string // write | rename | delete
	RelPath    string
	NewRelPath string // for rename
	Content    []byte
	Reason     string
	Author     string
}

type WritebackResult struct {
	Ref    string // local file path or git commit/MR URL
	Mode   string // local | pr_branch | direct_push
	Branch string
}

type VaultProvider interface {
	ID() string
	Mode() string // local | git
	ListFiles(ctx context.Context) ([]VaultFile, error)
	ReadFile(ctx context.Context, relPath string) (VaultFile, error)
	ApplyMutations(ctx context.Context, muts []VaultMutation) (WritebackResult, error)
	DeepLink(relPath string) string // obsidian://open?vault=...&file=... or Git Web URL
	Health(ctx context.Context) sdk.HealthReport
}
```

- **Mode A: `local` (Local Directory / Obsidian Vault, Delivered in Phase D, Default)**
  - Startup incremental scan (skipping unchanged files via `file_mtime_ns` + `content_sha256`) + periodic 0-Token fallback scan (with optional lightweight file watcher and 500ms debounce);
  - Strict path sandbox (rejects `..`, absolute paths, and symlink escapes outside `root_path`);
  - Atomic writeback: temp file in the same directory → `fsync` → `os.Rename`, visible immediately in Obsidian Desktop.
- **Mode B: `git` (Team Collaborative Knowledge Repo, Delivered in Phase E, Opt-In)**
  - **Inbound**: 0-Token periodic `git fetch` + `git diff --name-status <last_commit>..origin/<branch>` for incremental index updates;
  - **Outbound**: **All writes go through Layer 1 Outbox (`effect_kind = "kb.git_publish"`)**, executing inside an isolated temporary `git worktree` based on the latest `origin/<default_branch>` (enforcing `GIT_TERMINAL_PROMPT=0` and `core.hooksPath=/dev/null`);
  - **Write Strategies**:
    - `pr_branch` (safe default): pushes branch `xtwin/kb-<slug>` and invokes `sdk.Forge.CreatePR` to open/reuse a PR/MR automatically;
    - `direct_push` (fast-path mode): retries fetch + replay up to 3 times on non-fast-forward conflicts, automatically falling back to `pr_branch` to open a PR/MR on semantic conflicts; **`--force` is physically prohibited**.

---

### 4.3 Pure-Go Three-Way Hybrid RRF Search Engine (`internal/knowledge/search.go`)

Designed for mixed Chinese/English technical and everyday notes (where SQLite's default `unicode61` tokenizer lacks CJK segmentation), with built-in pure-Go tokenization and query planning:

1. **Pure-Go CJK + ASCII Hybrid Tokenizer (`internal/knowledge/tokenizer.go`)**:
   - Segments contiguous CJK runs into **CJK 2-gram + 3-gram** tokens while filtering high-frequency Chinese stop words;
   - Preserves full ASCII/numeric identifiers (e.g., `HTTP-502`, `ErrBudgetExceeded`, `busy_timeout`) and automatically expands bidirectional `-` ↔ `_` variants;
   - Writes pre-tokenized strings into the `title_tok`, `tags_tok`, `summary_tok`, and `body_tok` columns of the SQLite `FTS5` table.
2. **Three-Way Recall + RRF Fusion (`k = 60`)**:
   - **Signal 1: Field-Weighted FTS5 BM25** (weights: `title 8.0` / `tags 5.0` / `summary 4.0` / `body 1.0`);
   - **Signal 2: Exact Identifier / Path Substring Boost** (matching error codes, commands, leaf filenames, and exact tags);
   - **Signal 3 (Optional, Fail-Open): Dense Embedding Cosine Similarity**:
     - Indexing incrementally calls OpenAI/Ollama `/v1/embeddings` keyed by `content_sha256` and stores float32 little-endian BLOBs in `kb_embeddings`;
     - Querying computes in-memory cosine similarity in pure Go (scanning 10,000 1536-dim notes takes < 15ms in practice, comfortably covering single-vault scale for individuals and small/mid-sized teams; ultra-large vaults can swap in an external vector plugin later).
3. **Hard Filtering & Governance Re-Ranking**:
   - Hard filters: excludes `status IN ('archived', 'superseded')`, `valid_until != '' AND valid_until < CURRENT_DATE`, and `curation_tier = 'raw_candidate'` by default (unless `--include-drafts` is passed);
   - Governance boost:
     $$\text{Score}(d) = \sum_{i} \frac{w_i}{60 + r_i(d)} + b_{\text{published}}(d) + b_{\text{exact}}(d)$$
   - `published` notes receive priority weighting; matching `draft` (`curated`) notes automatically carry a `[Draft - Pending Human Verification]` banner;
   - Every injection records `kb_telemetry` (powering future hot-knowledge and stale-note governance).

---

### 4.4 Three Exits Integrating the Knowledge Engine into XTwin

1. **Automatic Pre-Dispatch Context Injection (Zero-Code Out of the Box)**:
   - Before `Engine.HandleEvent` constructs `PromptPayload`, if `knowledge.inject.enabled = true`, query the Top-K notes (default `3`, total character budget default `2400` chars) against the inbound question;
   - Matched results are placed into an isolated controlled section of `PromptPayload` (annotated with path and status, and fenced/escaped as untrusted text to prevent prompt injection from malicious notes).
2. **Built-In `kb` Tool Provider (Seamlessly Unified with MCP)**:
   - Implements `sdk.ToolProvider` and registers into `mcp.Manager` (tool prefix `kb__`):
     - `kb__search(query, top_k, tags)` — runs hybrid search and returns summaries with relative paths;
     - `kb__read(rel_path, offset_line, limit_lines)` — sandboxed paginated file reader;
     - `kb__propose_draft(title, tags, summary, markdown_body)` — creates a reviewable draft (with automatic duplicate check, never modifying canonical notes directly).
   - Any Executor supporting Tool Calling (`openai`, `pi`, etc.) immediately gains autonomous vault search and draft proposal capabilities.
3. **Controlled Knowledge Crystallization Flywheel (Reusing XTwin's Approval State Machine)**:
   - Triggered on task completion or explicitly via `/remember` / `kb__propose_draft`:
     1. Scrubbed through the secret redactor (reusing `logger.RedactSecrets` + `internal/security` rules);
     2. Computes lexical overlap against existing knowledge (`overlap_candidates`), indicating whether to create a new note or update an existing one;
     3. Written to `drafts/` (`status: draft`, `curation_tier: raw_candidate`) and persisted to `kb_drafts`;
     4. Automatically creates a standard XTwin approval request (`approvals.kind = "kb_promote"` with `target_fingerprint`);
     5. Once approved (via CLI / Web / IM interactive card), `VaultProvider.ApplyMutations` (via Outbox PR/MR in Mode B) atomically moves the note to the published directory, updates Frontmatter to `published` while preserving key order, and rewrites affected `[[wikilink]]` references across the entire vault to prevent broken links.
   - Paired with **`xtwin kb lint`**: scans the entire vault for broken `[[wikilink]]` targets, invalid Frontmatter, expired notes (past `valid_until`), and long-unreferenced stale notes.

---

### 4.5 Incremental SQLite DDL (`internal/store/knowledge.go`)

```sql
-- 1. Knowledge vault note metadata index (fully rebuildable from Markdown files at any time)
CREATE TABLE IF NOT EXISTS kb_notes (
	id TEXT PRIMARY KEY,                 -- sha256(vault_id + ":" + rel_path)[:16]
	vault_id TEXT NOT NULL,
	rel_path TEXT NOT NULL,
	content_sha256 TEXT NOT NULL,
	file_mtime_ns INTEGER NOT NULL DEFAULT 0,
	title TEXT NOT NULL,
	folder TEXT NOT NULL DEFAULT '',
	status TEXT NOT NULL DEFAULT 'published' CHECK (status IN ('draft', 'published', 'archived', 'superseded')),
	curation_tier TEXT NOT NULL DEFAULT 'published' CHECK (curation_tier IN ('raw_candidate', 'curated', 'published', 'superseded')),
	tags_json TEXT NOT NULL DEFAULT '[]',
	summary TEXT NOT NULL DEFAULT '',
	valid_until TEXT NOT NULL DEFAULT '',
	superseded_by TEXT NOT NULL DEFAULT '',
	wikilinks_json TEXT NOT NULL DEFAULT '[]',
	body_preview TEXT NOT NULL DEFAULT '',
	updated_at TEXT NOT NULL,
	UNIQUE (vault_id, rel_path)
);
CREATE INDEX IF NOT EXISTS idx_kb_notes_scope ON kb_notes(vault_id, status, curation_tier);

-- 2. SQLite built-in FTS5 pre-tokenized index (natively supported with CGO_ENABLED=0)
CREATE VIRTUAL TABLE IF NOT EXISTS kb_notes_fts USING fts5(
	note_id UNINDEXED,
	vault_id UNINDEXED,
	title_tok,
	tags_tok,
	summary_tok,
	body_tok,
	tokenize = 'unicode61'
);

-- 3. Optional Dense Embedding incremental cache (reused by content_sha256, Fail-Open)
CREATE TABLE IF NOT EXISTS kb_embeddings (
	note_id TEXT NOT NULL,
	model TEXT NOT NULL,
	content_sha256 TEXT NOT NULL,
	dim INTEGER NOT NULL,
	vector_blob BLOB NOT NULL,
	indexed_at TEXT NOT NULL,
	PRIMARY KEY (note_id, model)
);

-- 4. Knowledge retrieval & citation telemetry (supports hot/stale governance)
CREATE TABLE IF NOT EXISTS kb_telemetry (
	id INTEGER PRIMARY KEY AUTOINCREMENT,
	request_id TEXT NOT NULL,
	vault_id TEXT NOT NULL,
	rel_path TEXT NOT NULL,
	score REAL NOT NULL DEFAULT 0,
	source TEXT NOT NULL DEFAULT 'inject', -- inject | tool
	created_at TEXT NOT NULL
);
CREATE INDEX IF NOT EXISTS idx_kb_telemetry_path ON kb_telemetry(vault_id, rel_path, created_at DESC);

-- 5. Controlled knowledge crystallization draft ledger (linked to approvals.id)
CREATE TABLE IF NOT EXISTS kb_drafts (
	id TEXT PRIMARY KEY,                   -- KBD-<short-uuid>
	vault_id TEXT NOT NULL,
	approval_id TEXT NOT NULL DEFAULT '',
	draft_rel_path TEXT NOT NULL,
	target_rel_path TEXT NOT NULL DEFAULT '',
	status TEXT NOT NULL DEFAULT 'pending_review' CHECK (status IN ('pending_review', 'promoted', 'rejected', 'superseded')),
	overlap_json TEXT NOT NULL DEFAULT '[]',
	created_by TEXT NOT NULL DEFAULT '',
	reviewed_by TEXT NOT NULL DEFAULT '',
	created_at TEXT NOT NULL,
	updated_at TEXT NOT NULL
);
```

---

## 5. Configuration, CLI, Web API & Doctor Integration

### 5.1 `config.yaml` Incremental Configuration (100% Backward Compatible)

All new blocks are optional; omitting them preserves existing default behavior with zero breakage to existing workspaces.

```yaml
# Layer 1: Inbound admission gate & side-effect retention
admission:
  enabled: false                    # default false in solo; recommended true in team group chats
  filter_pure_ack: true
  min_length: 2
  max_inline_chars: 16384
  ignore_patterns: []               # additional RE2 ignore patterns

outbox:
  dedup_ttl: "24h"
  deferred_ttl: "24h"
  deferred_max_items: 200
  retention_days: 30                # prunes only terminal states; never prunes running/unknown

# Optional per-agent canary mode (default auto)
agents:
  assistant:
    admission_mode: auto            # auto | observe

# Forge adds gitlab support
repos:
  my-service:
    forge: gitlab                   # github | gitcode | gitlab
    api_base: "https://gitlab.example.com/api/v4"
    token_env: "GITLAB_TOKEN"
    block_quick_actions: true       # default true

# Layer 2: General knowledge & memory engine
knowledge:
  enabled: false                    # enables SQLite FTS5 with zero middleware
  vaults:
    - id: default
      mode: local                   # local | git
      root_path: "./vault"          # Mode A local folder or Obsidian Vault path
      obsidian_vault_name: ""       # renders obsidian:// deep links when non-empty
      drafts_dir: "00-Drafts"
      published_dir: "01-Notes"
      # Mode B (active when mode: git)
      git_remote_url: ""
      git_default_branch: "main"
      git_write_strategy: "pr_branch" # pr_branch | direct_push | readonly
  inject:
    enabled: true
    top_k: 3
    max_chars: 2400
    include_curated_drafts: false
  embedding:                        # optional; pure lexical search when omitted, Fail-Open on failure
    enabled: false
    base_url: ""
    api_key_env: "OPENAI_API_KEY"
    model: "text-embedding-3-small"
    timeout: "5s"
```

### 5.2 New CLI Subcommands

| Command | Purpose |
|---|---|
| `xtwin effect list [--status uncertain\|all]` | Inspect the Outbox side-effect ledger (supports `all`/`uncertain`/`pending`/`running`/`succeeded`/`unknown`/`dropped` and `--limit`) |
| `xtwin effect reconcile <effect-id> --to succeeded\|dropped --evidence "..." [--actor cli-operator]` | Manually reconcile `running`/`unknown` side effects with evidence |
| `xtwin deferred list [--limit 50]` / `xtwin deferred replay [--dry-run]` | Inspect and manually replay deferred events |
| `xtwin admission test "<text>" [--channel cli] [--actor cli-user]` | Offline zero-Token test for Stage-1 gate, routing, and `observe` mode |
| `xtwin web login-url [--ttl 30s] [--addr ...] [--base-url ...]` | Mint a 30s one-time console login URL (Token never appears in URL) |
| `xtwin kb sync [--vault <id>] [--rebuild]` | Incrementally sync or fully rebuild Markdown/Obsidian/Git indexes and embeddings |
| `xtwin kb search "<query>" [--vault <id>] [--top-k 5] [--include-drafts] [--tags t1,t2]` | Run three-way hybrid search from CLI, displaying per-signal scores and deep links |
| `xtwin kb lint [--vault <id>] [--stale-days 90]` | Audit broken `[[wikilink]]` references, expired notes, invalid Frontmatter, and stale notes |
| `xtwin kb drafts [--vault <id>] [--status ...]` / `xtwin kb promote <draft-id> [--target ...] [--expected-fingerprint ...] [--overwrite]` | List pending knowledge drafts, or promote to `published_dir` via the approval state machine with automatic vault-wide `[[wikilink]]` rewriting |
| `xtwin kb archive <rel-path> [--vault <id>] [--actor cli-operator]` | Mark a note's Frontmatter as `archived` and refresh the search index (writes back via Outbox in Mode B) |

### 5.3 New Web Control Plane Endpoints & `xtwin doctor` Probes

- **Web Control Plane (`internal/web`)**:
  - `GET /metrics` (zero-privacy Prometheus metrics)
  - `GET /console/login?ticket=...` (redeems one-time ticket for an `HttpOnly` Cookie)
  - `GET /api/v1/effects`, `POST /api/v1/effects/{id}/reconcile`
  - `GET /api/v1/deferred`, `POST /api/v1/deferred/replay`
  - `POST /api/v1/kb/search`, `POST /api/v1/kb/sync`, `GET /api/v1/kb/lint`, `GET /api/v1/kb/drafts`
- **4 New Actionable Health Cards in `xtwin doctor`**:
  1. `outbox_uncertain`: warns when `running`/`unknown` side effects remain stalled for > 5 minutes and suggests `xtwin effect reconcile`;
  2. `deferred_queue`: reports the count of pending deferred events and oldest wait time;
  3. `kb_index_freshness`: checks Vault index freshness and Embedding sync state;
  4. `kb_health`: reports broken links or expired notes detected by `kb lint`.

---

## 6. Language-Agnostic Golden Conformance Suite (`conformance/`)

Add `conformance/` at the repository root to lock core invariants using pure JSON fixtures (loaded and verified directly by `go test`):

1. `conformance/admission_cases.json`: Stage-1 `PURE_ACK`, empty messages, broadcast filtering, long-text truncation, `observe` shadow mode, and boundary characters (pure RE2-safe).
2. `conformance/outbox_lifecycle.json`: Idempotent reservation, cached result on duplicate keys, `ErrEffectRejected -> dropped`, `ErrEffectUncertain -> unknown` blocking auto-retry, manual reconciliation requiring non-empty evidence, and retention pruning never deleting non-terminal records.
3. `conformance/approval_fingerprint_cases.json`: Fingerprint consistency, `ErrFingerprintMismatch` triggered on target mutation, and idempotent skip on duplicate clicks.
4. `conformance/kb_retrieval_cases.json`: CJK 2/3-gram + ASCII `-`/`_` variant tokenization, hard filtering of expired and `superseded` notes, draft banner injection, `[[wikilink]]` rewriting, and lossless preservation of unknown Frontmatter fields.

---

## 7. Phased Implementation Roadmap (Incremental, Independently Releasable Phases)

| Phase | Scope of Delivery | Core Acceptance Gate | Estimated Effort |
|---|---|---|---|
| **Phase A: Reliability Store & Approval Fingerprints** | `inbound_dedup`, `effects` Outbox ledger, `deferred_events`, `approvals.target_fingerprint`, `EffectRunner`, `deferred_replayer` / `data_retention_pruner` Jobs, `xtwin effect` / `xtwin deferred` CLI | 100% pass on `conformance/outbox_lifecycle.json` and `approval_fingerprint_cases.json`; `make check` all green; zero regression in `solo` startup time | 4–5 days |
| **Phase B: Anti-Noise Gate & SDK Short-Circuiting** | `internal/kernel/intake/admission.go`, route-level `observe` shadow mode, `sdk.HookDecision` short-circuiting & route override, `xtwin admission test` | 100% pass on `conformance/admission_cases.json`; zero breaking changes for existing L1/L2/L3 plugins | 3 days |
| **Phase C: Peripherals & Web Security Hardening** | GitLab Forge + Quick Actions injection guard, LLM `<think>` stripping, Web CSP/CSRF/Host/30s tickets/`/metrics`, DingTalk `dws` production hardening | Web security unit tests covering DNS Rebinding/CSRF/single-use tickets; all GitLab Quick Actions injection cases blocked; zero `golangci-lint` warnings | 4–5 days |
| **Phase D: General Knowledge Engine Core (Mode A)** | `internal/knowledge` (`local` VaultProvider, order-preserving Frontmatter, CJK+ASCII FTS5, optional Fail-Open Embedding RRF), Pre-Dispatch injection, built-in `kb__*` ToolProvider, `xtwin kb sync/search/lint` | 100% pass on `conformance/kb_retrieval_cases.json`; millisecond-level retrieval across 5,000 mixed CJK/English notes with zero external middleware; strict Fail-Open when Embedding is offline | 5–6 days |
| **Phase E: Knowledge Governance Flywheel & Git Mode (Mode B)** | Redacted draft capture + overlap detection + `approvals`-backed promotion + vault-wide `[[wikilink]]` rewriting; Mode B `git` VaultProvider (isolated worktree + Outbox `kb.git_publish` + conflict backoff to PR/MR); Web Console panels & `doctor` probes | Mode A hot-editing and Mode B branch/MR writeback with conflict backoff all green; zero `git push --force`; full `go test -race ./...` pass | 5–6 days |

---

## 8. Directory Changes Overview (New / Extended Modules)

```text
xtwin/
├── conformance/                          # [New] 4 language-agnostic golden conformance fixture suites
├── pkg/
│   ├── errcode/errcode.go                # [Extended] ErrEffectRejected / ErrEffectUncertain / ErrFingerprintMismatch
│   └── sdk/types.go                      # [Extended] HookDecision short-circuit & route override fields
├── internal/
│   ├── store/
│   │   ├── approvals.go                  # [Extended] target_fingerprint column & verification
│   │   ├── effects.go                    # [New] inbound_dedup / effects / deferred_events
│   │   └── knowledge.go                  # [New] kb_notes / kb_notes_fts / kb_embeddings / kb_telemetry / kb_drafts
│   ├── kernel/
│   │   ├── intake/admission.go           # [New] Stage-1 deterministic filter + observe shadow mode
│   │   ├── execrt/outbox.go              # [New] EffectRunner 3-phase TX boundary executor
│   │   ├── approval.go                   # [Extended] ComputeTargetFingerprint + kb_promote execution branch
│   │   └── engine.go                     # [Extended] persistent dedup, admission gate, Hook short-circuit, Pre-Dispatch KB injection
│   ├── knowledge/                        # [New] General knowledge & memory engine
│   │   ├── vault.go                      # VaultProvider interface & path sandbox validation
│   │   ├── frontmatter.go                # Order-preserving lossless YAML Frontmatter & WikiLink parse/rewrite
│   │   ├── vault_local.go                # Mode A local folder / Obsidian sandboxed atomic R/W
│   │   ├── vault_git.go                  # Mode B Git Worktree + Outbox PR/MR writeback
│   │   ├── sync.go                       # (mtime, sha256) incremental sync & rebuild
│   │   ├── tokenizer.go                  # Pure-Go CJK 2/3-gram + ASCII variant tokenizer
│   │   ├── embedder.go                   # Optional incremental vector client (strict Fail-Open)
│   │   ├── search.go                     # Three-way hybrid RRF search (FTS5 + exact identifier + Fail-Open vector)
│   │   ├── tools.go                      # Built-in kb__search / kb__read / kb__propose_draft ToolProvider
│   │   ├── lint.go                       # Broken links / expired / stale note audit
│   │   └── govern.go                     # Redacted draft capture, overlap check, approval promotion & archival
│   ├── adapters/
│   │   ├── forge/forge.go                # [Extended] Native GitLab support + Quick Actions injection guard
│   │   └── dingtalk/dingtalk.go          # [Extended] DWS_DISABLE_KEYCHAIN=1 / 2MiB frame cap / 90s age window
│   ├── builtin/executors.go              # [Extended] StripThinkBlocks reasoning tag stripping
│   ├── scheduler/job_*.go                # [Extended] deferred_replayer / data_retention_pruner / kb_vault_sync
│   ├── web/server.go                     # [Extended] Security headers / CSRF / Host guard / 30s tickets / metrics / new control-plane APIs
│   ├── doctor/doctor.go                  # [Extended] outbox / deferred / kb health cards
│   └── cli/                              # [Extended] effect / deferred / admission / kb / web login-url subcommands
```
