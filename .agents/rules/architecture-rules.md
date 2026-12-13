# Architecture Rules

## Core Invariants (Mandatory)

1. **Zero Tenant Hardcoding**: Never hardcode company names, personal directories, private IDs, repo names, or proprietary SaaS URLs into `cmd/`, `pkg/`, or `internal/`. All workspace-specific data lives in user-supplied `config.yaml`, `.env`, `agents/`, and `plugins/`.
   - Domain-specific fault/entity ID patterns must extend `AdmissionConfig.ExtraFaultIDKeys` via `internal/kernel/intake/fault_signals.go` rather than scattering hardcoded regexes across intake modules.
2. **Platform Store Is Source of Truth**: Tasks, gate policies, resource slots, audit logs, and composite sync cursors are written to the local XTwin store first; external channels/trackers are downstream projections. Never silently hide sync drift or dirty data.
3. **Untrusted Input Isolation**: All external event payloads must be carried in `PromptPayload.UntrustedContent` and rendered inside dynamically escaped fences, strictly separated from trusted system instructions.
4. **Non-Invasive Extensibility**:
   - Never use Go native `plugin` (`.so`).
   - Support 3 extension tiers without modifying core code:
     - **L1**: Declarative `plugins/<name>/plugin.yaml` + `SOUL.md` / `SKILL.md`
     - **L2**: Out-of-process protocol plugins (MCP for tools; HTTP Webhook or `stdio` JSON-RPC 2.0 for Channels/Executors/Hooks/Trackers)
     - **L3**: Go compile-time composition via `pkg/sdk` registries
5. **Progressive Disclosure**: Every new feature must keep `solo` mode runnable in under 5 minutes with zero heavy middleware (no mandatory PostgreSQL/Redis/Celery/Desktop App).
6. **Ambiguity Escalation**: When facing unresolved product or cross-system attribution ambiguities, do not invent silent assumptions — document open design questions explicitly for human review.
7. **Schema Discipline**: SQLite migrations must be idempotent (`CREATE TABLE IF NOT EXISTS`) and additive-only.
