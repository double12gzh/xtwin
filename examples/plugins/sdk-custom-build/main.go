// Command xtwin-custom demonstrates an L3 Go SDK custom distribution (`xcaddy` style):
// register private Hooks and Executors via pkg/sdk and compile a customized single binary
// without forking or modifying upstream XTwin source code.
package main

import (
	"context"
	"fmt"
	"os"
	"strings"
	"time"

	"github.com/double12gzh/xtwin/pkg/app"
	"github.com/double12gzh/xtwin/pkg/sdk"
)

type corpComplianceHook struct{}

func (corpComplianceHook) Name() string { return "corp-compliance" }
func (corpComplianceHook) Stages() []sdk.HookStage {
	return []sdk.HookStage{sdk.HookStageBeforeDispatch}
}
func (corpComplianceHook) Evaluate(_ context.Context, _ sdk.HookStage, p sdk.HookPayload) (sdk.HookDecision, error) {
	if strings.Contains(strings.ToLower(p.Text), "secret-project-x") {
		return sdk.HookDecision{Allow: false, DenyReason: "blocked by L3 corp-compliance hook"}, nil
	}
	return sdk.HookDecision{
		Allow:     true,
		ExtraMeta: map[string]string{"compliance_hook": "passed"},
	}, nil
}
func (corpComplianceHook) Health(_ context.Context) sdk.HealthReport {
	return sdk.HealthReport{Name: "corp-compliance", Kind: string(sdk.PluginKindHook), State: sdk.HealthHealthy, Detail: "L3 compiled hook active"}
}

type upperExecutor struct{}

func (upperExecutor) Name() string { return "upper" }
func (upperExecutor) Execute(_ context.Context, req sdk.DispatchRequest) (sdk.DispatchResult, error) {
	start := time.Now()
	return sdk.DispatchResult{
		Executor:   "upper",
		AgentName:  req.AgentName,
		Output:     fmt.Sprintf("[L3-UPPER:%s] %s", req.AgentName, strings.ToUpper(strings.TrimSpace(req.UntrustedContent))),
		DurationMS: time.Since(start).Milliseconds(),
	}, nil
}
func (upperExecutor) Health(_ context.Context) sdk.HealthReport {
	return sdk.HealthReport{Name: "upper", Kind: string(sdk.PluginKindExecutor), State: sdk.HealthHealthy, Detail: "L3 compiled executor active"}
}

func init() {
	sdk.MustRegisterHook(corpComplianceHook{})
	sdk.MustRegisterExecutor(upperExecutor{})
}

func main() {
	os.Exit(app.Run())
}
