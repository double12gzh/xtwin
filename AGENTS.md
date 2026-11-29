# AGENTS.md

<!-- Keep concise. Detailed rules live in .agents/rules/ -->

## Project Overview

**XTwin (`xtwin`)** is a lightweight, pure-Go (`CGO_ENABLED=0`), pluggable AI Twin & Digital Workforce Hub that serves both individual users (`solo` preset) and enterprise AI agent teams (`team` preset).

## Directory Layout

- `cmd/xtwin/` — Minimal binary entrypoint (~15 lines)
- `pkg/sdk/` — Public, stable, non-invasive plugin SDK interfaces & Go compile-time registry
- `pkg/{errcode,logger,response,version}/` — Shared error codes, structured `X-Request-Id` logging, JSON response contract, build metadata
- `internal/config/` — Layered `config.yaml` + `.env` loader (zero company/personal hardcoding)
- `internal/kernel/` — Microkernel: dynamic router, policy gate, secure `PromptPayload` fencing, execution pipeline
- `internal/store/` — Pure-Go SQLite state store (tasks, slots, gate, `audit_logs`, `sync_cursors`)
- `internal/pluginhost/` — L1 declarative manifest discovery, L2 `stdio` JSON-RPC / HTTP Webhook / MCP host, L3 `pkg/sdk` bridge
- `internal/doctor/` — Actionable health & freshness diagnostics with secret redaction
- `internal/builtin/` — Zero-dependency built-in executors (`echo`, `openai`, `cli`)
- `internal/adapters/` — Optional zero-hardcoding `pkg/sdk` adapters (`feishu`, `multica`, `orca`, `forge` for GitHub & GitCode)
- `internal/cli/` — Cobra CLI subcommands (`init`, `doctor`, `chat`, `serve`, `plugin`, `gate`, `audit`, `task`, `forge`, `version`)
- `presets/` — Out-of-the-box workspace templates (`solo`, `team`, `rd-team`)
- `examples/plugins/` — Non-invasive plugin examples (HTTP Webhook Hook + Go SDK custom build)

## Common Commands

```bash
make fmt        # gofmt -w -s . && goimports -w .
make lint       # golangci-lint v1.64.5
make test       # go test -race -v ./...
make build      # CGO_ENABLED=0 go build -> bin/xtwin
make check      # lint + test + build + smoke check
```

## Detailed Rules

- Architecture invariants & plugin boundaries → `.agents/rules/architecture-rules.md`
- Go coding, logging & testing standards → `.agents/rules/go-standards.md`
