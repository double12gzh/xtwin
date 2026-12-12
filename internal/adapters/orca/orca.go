// Package orca implements XTwin's optional Orca CLI sdk.Executor adapter.
package orca

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"time"

	"github.com/double12gzh/xtwin/internal/config"
	"github.com/double12gzh/xtwin/pkg/errcode"
	"github.com/double12gzh/xtwin/pkg/logger"
	"github.com/double12gzh/xtwin/pkg/sdk"
)

const defaultOrcaName = "orca"

// ExecFunc allows unit tests to stub Orca CLI invocations.
type ExecFunc func(ctx context.Context, bin string, args []string) (stdout, stderr string, err error)

// Executor delivers compact fenced prompts to local Orca bots via `orca orchestration send`.
type Executor struct {
	cfg    config.OrcaExecutorConfig
	execFn ExecFunc
}

// New constructs an Orca Executor from workspace configuration.
func New(cfg config.OrcaExecutorConfig) *Executor {
	if strings.TrimSpace(cfg.CLIBin) == "" {
		cfg.CLIBin = defaultOrcaName
	}
	if strings.TrimSpace(cfg.Sender) == "" {
		cfg.Sender = "xtwin"
	}
	return &Executor{cfg: cfg}
}

var (
	_ sdk.Executor           = (*Executor)(nil)
	_ sdk.CapabilityExecutor = (*Executor)(nil)
)

// Name returns "orca".
func (e *Executor) Name() string { return defaultOrcaName }

// Capabilities declares the runtime capabilities supported by the Orca Executor.
func (e *Executor) Capabilities() sdk.ExecutorCapabilities {
	return sdk.ExecutorCapabilities{
		RequiresSubprocess: true,
		AsyncDispatch:      true,
	}
}

// Execute writes RenderedPrompt to a temporary file and sends it via `orca orchestration send`.
func (e *Executor) Execute(ctx context.Context, req sdk.DispatchRequest) (sdk.DispatchResult, error) {
	start := time.Now()
	tmpFile, err := os.CreateTemp("", "xtwin-orca-*.txt")
	if err != nil {
		return sdk.DispatchResult{}, errcode.ErrInternal.Wrap(err)
	}
	tmpPath := tmpFile.Name()
	defer os.Remove(tmpPath)

	if _, wErr := tmpFile.WriteString(req.RenderedPrompt); wErr != nil {
		_ = tmpFile.Close()
		return sdk.DispatchResult{}, errcode.ErrInternal.Wrap(wErr)
	}
	if cErr := tmpFile.Close(); cErr != nil {
		return sdk.DispatchResult{}, errcode.ErrInternal.Wrap(cErr)
	}

	subject := req.Metadata["title"]
	if strings.TrimSpace(subject) == "" {
		subject = fmt.Sprintf("[%s] %s", req.AgentName, req.RequestID)
	}
	args := []string{
		"orchestration", "send",
		"--to", "bot:" + req.AgentName,
		"--from", e.cfg.Sender,
		"--type", "handoff",
		"--subject", subject,
		"--body-file", tmpPath,
		"--chat", "new",
		"--json",
	}

	stdout, stderr, err := e.runCLI(ctx, args)
	if err != nil {
		detail := logger.RedactSecrets(strings.TrimSpace(stderr))
		if detail == "" {
			detail = logger.RedactSecrets(err.Error())
		}
		return sdk.DispatchResult{}, errcode.ErrExecutorFailed.
			WithMsg(fmt.Sprintf("orca orchestration send failed: %s", detail)).
			WithHint("verify orca CLI is installed and bot name exists in 'orca bot list'").
			Wrap(err)
	}
	trimmedOut := strings.TrimSpace(stdout)
	return sdk.DispatchResult{
		Executor:     e.Name(),
		AgentName:    req.AgentName,
		Output:       trimmedOut,
		ExternalID:   extractOrcaExternalID(trimmedOut),
		AsyncPending: true,
		DurationMS:   time.Since(start).Milliseconds(),
	}, nil
}

func extractOrcaExternalID(raw string) string {
	if raw == "" || !strings.HasPrefix(raw, "{") {
		return ""
	}
	var obj map[string]any
	if err := json.Unmarshal([]byte(raw), &obj); err != nil {
		return ""
	}
	for _, key := range []string{"external_id", "task_id", "message_id", "run_id", "id", "thread_id"} {
		if id := scalarID(obj[key]); id != "" {
			return id
		}
	}
	for _, nestedKey := range []string{"data", "message", "result", "task"} {
		if sub, ok := obj[nestedKey].(map[string]any); ok {
			for _, key := range []string{"external_id", "task_id", "message_id", "run_id", "id", "thread_id"} {
				if id := scalarID(sub[key]); id != "" {
					return id
				}
			}
		}
	}
	return ""
}

func scalarID(v any) string {
	switch val := v.(type) {
	case string:
		return strings.TrimSpace(val)
	case float64:
		if val == 0 {
			return ""
		}
		return strconv.FormatInt(int64(val), 10)
	case int64:
		if val == 0 {
			return ""
		}
		return strconv.FormatInt(val, 10)
	default:
		return ""
	}
}

// Health checks whether the Orca CLI binary exists in PATH.
func (e *Executor) Health(_ context.Context) sdk.HealthReport {
	if _, err := exec.LookPath(e.cfg.CLIBin); err != nil {
		return sdk.HealthReport{
			Name:       e.Name(),
			Kind:       string(sdk.PluginKindExecutor),
			State:      sdk.HealthDanger,
			Detail:     fmt.Sprintf("orca binary %q not found in PATH", e.cfg.CLIBin),
			ActionHint: "install Orca CLI or configure executors.orca.cli_bin",
		}
	}
	return sdk.HealthReport{
		Name:   e.Name(),
		Kind:   string(sdk.PluginKindExecutor),
		State:  sdk.HealthHealthy,
		Detail: fmt.Sprintf("orca CLI ready (%s)", e.cfg.CLIBin),
	}
}

func (e *Executor) runCLI(ctx context.Context, args []string) (string, string, error) {
	if _, hasDeadline := ctx.Deadline(); !hasDeadline {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, 30*time.Second)
		defer cancel()
	}
	release, acqErr := sdk.AcquireSubprocess(ctx)
	if acqErr != nil {
		return "", "", acqErr
	}
	defer release()

	if e.execFn != nil {
		return e.execFn(ctx, e.cfg.CLIBin, args)
	}
	cmd := exec.CommandContext(ctx, e.cfg.CLIBin, args...) // #nosec G204 -- user-configured orca CLI
	var outBuf, errBuf bytes.Buffer
	cmd.Stdout = &outBuf
	cmd.Stderr = &errBuf
	err := cmd.Run()
	return outBuf.String(), errBuf.String(), err
}
