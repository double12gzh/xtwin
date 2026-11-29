# Contributing to XTwin

Thank you for your interest in contributing to **XTwin (`xtwin`)**!

## Core Design Principles

Before opening a pull request, please keep these architectural invariants in mind:

1. **Zero Tenant or Personal Hardcoding**: Never commit organization names, private IDs, chat/base tokens, workspace paths, or API secrets anywhere in the repository. All workspace identity and routing belongs in user-owned `config.yaml` and `.env`.
2. **Pure Go (`CGO_ENABLED=0`)**: XTwin compiles into a single portable binary with embedded pure-Go SQLite (`modernc.org/sqlite`). Do not add CGO dependencies.
3. **Non-Invasive Extensibility First**: Prefer adding capabilities via **L1 Declarative Packs**, **L2 MCP / Webhook / `stdio` JSON-RPC plugins**, or **L3 `pkg/sdk` adapters** rather than coupling vendor-specific logic into `internal/kernel`.
4. **Structured JSON CLI Contract**: CLI commands emit clean JSON to `stdout` via `pkg/response` with `code` and `request_id`; structured logs go to `stderr` / log files via `pkg/logger` (with lowercase English log messages and secret redaction).
5. **Clean-Room License Hygiene**: XTwin is licensed under **Apache-2.0**. Do not copy copyleft (GPL/AGPL) source code into this repository.

## Development Setup

Requirements:

- Go `1.26+`
- `git`
- Optional: `pre-commit`

Clone and verify your environment:

```bash
git clone https://github.com/double12gzh/xtwin.git
cd xtwin
make check
```

Optional: install local pre-commit hooks so formatting, linting, tests, and log conventions run automatically:

```bash
make pre-commit-install
```

## Quality Gate

Every pull request must pass:

```bash
make fmt
make check
```

`make check` runs:

1. `golangci-lint` (`v1.64.5` with `.golangci.yml`)
2. `go test -race -v ./...`
3. `CGO_ENABLED=0 go build` + binary smoke check (`./bin/xtwin version`)

## Commit Messages

Follow `<type>(<scope>): <subject>` with a **single** module scope (no omitted scope, no comma-separated scopes):

- Allowed types: `feat` / `fix` / `refactor` / `docs` / `test` / `chore` / `perf` (use `chore(ci):` for CI updates)
- Recommended scopes: `kernel`, `sdk`, `config`, `store`, `plugin`, `mcp`, `scheduler`, `service`, `security`, `budget`, `web`, `adapters`, `channels`, `feishu`, `telegram`, `dingtalk`, `forge`, `multica`, `orca`, `cli`, `docs`, `ci`, `release`
- Rules: concise Chinese `subject`, no trailing period, <= 50 characters; prefer single-line commits and add a body only for complex context or breaking changes.

Examples:

- `feat(security): 新增三阶段插件与技能安全审计管线`
- `fix(feishu): 修复扁平事件解析与群聊未提及误触发问题`
- `docs(readme): 补充预算护栏与多通道配置示例`
- `chore(ci): 修复 Go 1.26 下 golangci-lint 构建问题`

## Reporting Security Issues

If you discover a security vulnerability in XTwin's prompt fencing, plugin sandbox, or secret redaction, please report it privately to the repository maintainers via GitHub Security Advisories rather than opening a public issue.
