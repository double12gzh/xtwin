## Summary
- Briefly describe what this PR changes and why.

## Architectural Checklist
- [ ] Zero hardcoded organization, personal ID, or secret values.
- [ ] Pure Go (`CGO_ENABLED=0`) preserved.
- [ ] Non-invasive extension boundaries (`pkg/sdk`, L1/L2/L3 plugins) respected.
- [ ] Clean-room Apache-2.0 code (no copyleft code copied).

## Verification
- [ ] `make fmt && make check` passes locally (`golangci-lint`, `go test -race ./...`, `CGO_ENABLED=0` build).
- [ ] New behavior covered by unit tests or E2E verification notes.
