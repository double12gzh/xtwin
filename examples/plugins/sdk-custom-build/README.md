# L3 Example: Custom Go Distribution via `pkg/sdk`

Power users and enterprise platform teams can compile a customized single-binary
distribution of XTwin (`xcaddy` style) **without forking or modifying upstream XTwin**.

Create a tiny external Go module that registers your private `Executor`, `Hook`,
`Channel`, or `Tracker` via `pkg/sdk`, then invokes XTwin's CLI entrypoint:

```go
package main

import (
	"context"
	"os"

	"github.com/double12gzh/xtwin/pkg/sdk"
)

type corporateAuditHook struct{}

func (corporateAuditHook) Name() string            { return "corp-audit" }
func (corporateAuditHook) Stages() []sdk.HookStage { return []sdk.HookStage{sdk.HookStageBeforeDispatch} }
func (corporateAuditHook) Evaluate(_ context.Context, _ sdk.HookStage, _ sdk.HookPayload) (sdk.HookDecision, error) {
	return sdk.HookDecision{
		Allow:     true,
		ExtraMeta: map[string]string{"compliance": "verified"},
	}, nil
}
func (corporateAuditHook) Health(_ context.Context) sdk.HealthReport {
	return sdk.HealthReport{Name: "corp-audit", Kind: "hook", State: sdk.HealthHealthy, Detail: "ready"}
}

func init() {
	sdk.MustRegisterHook(corporateAuditHook{})
}

func main() {
	os.Exit(0) // Wire your custom launcher or embed internal CLI runner in your distribution.
}
```
