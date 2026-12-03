// Package multica implements XTwin's optional Multica CLI sdk.Executor adapter.
package multica

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"strings"
	"time"
	"unicode"

	"github.com/double12gzh/xtwin/internal/config"
	"github.com/double12gzh/xtwin/pkg/errcode"
	"github.com/double12gzh/xtwin/pkg/logger"
	"github.com/double12gzh/xtwin/pkg/sdk"
)

// ExecFunc allows unit tests to stub Multica CLI invocations cleanly.
type ExecFunc func(ctx context.Context, bin string, args []string) (stdout, stderr string, err error)

// Executor dispatches XTwin requests as structured Multica Issues.
type Executor struct {
	cfg    config.MulticaExecutorConfig
	execFn ExecFunc
}

// New constructs a Multica Executor from workspace configuration.
func New(cfg config.MulticaExecutorConfig) *Executor {
	if strings.TrimSpace(cfg.CLIBin) == "" {
		cfg.CLIBin = "multica"
	}
	if strings.TrimSpace(cfg.DefaultStatus) == "" {
		cfg.DefaultStatus = "todo"
	}
	return &Executor{cfg: cfg}
}

// Name returns "multica".
func (e *Executor) Name() string { return "multica" }

// Execute creates a Multica Issue carrying the fenced Markdown prompt and returns its identifier & URL.
func (e *Executor) Execute(ctx context.Context, req sdk.DispatchRequest) (sdk.DispatchResult, error) {
	start := time.Now()
	title := req.Metadata["title"]
	if strings.TrimSpace(title) == "" {
		title = fmt.Sprintf("[%s] %s", req.AgentName, TruncateTitle(req.UntrustedContent, 72))
	}
	status := req.Metadata["status"]
	if strings.TrimSpace(status) == "" {
		status = e.cfg.DefaultStatus
	}

	tmpFile, tmpErr := os.CreateTemp("", "xtwin-multica-*.md")
	if tmpErr != nil {
		return sdk.DispatchResult{}, errcode.ErrInternal.WithMsg("failed creating multica description file").Wrap(tmpErr)
	}
	tmpPath := tmpFile.Name()
	defer func() { _ = os.Remove(tmpPath) }()
	if _, wErr := tmpFile.WriteString(req.RenderedPrompt); wErr != nil {
		_ = tmpFile.Close()
		return sdk.DispatchResult{}, errcode.ErrInternal.WithMsg("failed writing multica description file").Wrap(wErr)
	}
	_ = tmpFile.Close()

	args := []string{
		"issue", "create",
		"--title", title,
		"--description-file", tmpPath,
		"--allow-external-file",
		"--status", status,
		"--assignee", req.AgentName,
	}
	if e.cfg.ProjectID != "" {
		args = append(args, "--project", e.cfg.ProjectID)
	}
	if e.cfg.Profile != "" {
		args = append(args, "--profile", e.cfg.Profile)
	}
	if e.cfg.WorkspaceID != "" {
		args = append(args, "--workspace-id", e.cfg.WorkspaceID)
	}
	args = append(args, "--output", "json")

	stdout, stderr, err := e.runCLI(ctx, args)
	if err != nil {
		detail := logger.RedactSecrets(strings.TrimSpace(stderr))
		if detail == "" {
			detail = logger.RedactSecrets(strings.TrimSpace(stdout))
		}
		if detail == "" {
			detail = logger.RedactSecrets(err.Error())
		}
		return sdk.DispatchResult{}, errcode.ErrExecutorFailed.
			WithMsg(fmt.Sprintf("multica issue create failed: %s", detail)).
			WithHint("verify multica daemon is running and executors.multica workspace_id/profile are valid").
			Wrap(err)
	}

	var parsed map[string]any
	if jErr := json.Unmarshal([]byte(strings.TrimSpace(stdout)), &parsed); jErr != nil {
		return sdk.DispatchResult{}, errcode.ErrExecutorFailed.WithMsg("failed parsing multica JSON output").Wrap(jErr)
	}
	if inner, ok := parsed["issue"].(map[string]any); ok {
		parsed = inner
	}
	issueID, _ := parsed["id"].(string)
	identifier, _ := parsed["identifier"].(string)
	if identifier == "" {
		identifier = issueID
	}
	issueURL := ""
	if e.cfg.WorkspaceSlug != "" && issueID != "" {
		issueURL = fmt.Sprintf("https://multica.ai/%s/issues/%s", e.cfg.WorkspaceSlug, issueID)
	}

	meta := map[string]string{"issue_id": issueID, "identifier": identifier}
	if issueURL != "" {
		meta["issue_url"] = issueURL
	}

	return sdk.DispatchResult{
		Executor:   e.Name(),
		AgentName:  req.AgentName,
		Output:     fmt.Sprintf("dispatched Multica issue %s (%s)", identifier, title),
		ExternalID: identifier,
		Metadata:   meta,
		DurationMS: time.Since(start).Milliseconds(),
	}, nil
}

// Health verifies Multica CLI availability and workspace configuration.
func (e *Executor) Health(_ context.Context) sdk.HealthReport {
	if _, err := exec.LookPath(e.cfg.CLIBin); err != nil {
		return sdk.HealthReport{
			Name:       e.Name(),
			Kind:       string(sdk.PluginKindExecutor),
			State:      sdk.HealthDanger,
			Detail:     fmt.Sprintf("multica binary %q not found", e.cfg.CLIBin),
			ActionHint: "install Multica or set executors.multica.cli_bin in config.yaml",
		}
	}
	if strings.TrimSpace(e.cfg.WorkspaceID) == "" {
		return sdk.HealthReport{
			Name:       e.Name(),
			Kind:       string(sdk.PluginKindExecutor),
			State:      sdk.HealthWarning,
			Detail:     "executors.multica.workspace_id is empty",
			ActionHint: "set executors.multica.workspace_id or MULTICA_WORKSPACE_ID in .env",
		}
	}
	return sdk.HealthReport{
		Name:   e.Name(),
		Kind:   string(sdk.PluginKindExecutor),
		State:  sdk.HealthHealthy,
		Detail: fmt.Sprintf("multica CLI ready (slug=%s)", e.cfg.WorkspaceSlug),
	}
}

func (e *Executor) runCLI(ctx context.Context, args []string) (string, string, error) {
	if _, hasDeadline := ctx.Deadline(); !hasDeadline {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, 60*time.Second)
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
	cmd := exec.CommandContext(ctx, e.cfg.CLIBin, args...) // #nosec G204 -- user-configured multica CLI
	var outBuf, errBuf bytes.Buffer
	cmd.Stdout = &outBuf
	cmd.Stderr = &errBuf
	err := cmd.Run()
	return outBuf.String(), errBuf.String(), err
}

// TruncateTitle trims a single-line title to maxRunes without splitting ASCII identifiers mid-word.
func TruncateTitle(s string, maxRunes int) string {
	clean := strings.Join(strings.Fields(strings.TrimSpace(s)), " ")
	runes := []rune(clean)
	if maxRunes <= 0 || len(runes) <= maxRunes {
		return clean
	}
	cut := maxRunes
	if isASCIIIdent(runes[cut-1]) && isASCIIIdent(runes[cut]) {
		back := cut - 1
		for back > 0 && isASCIIIdent(runes[back-1]) {
			back--
		}
		if back >= maxRunes/2 {
			cut = back
		}
	}
	return strings.TrimSpace(string(runes[:cut])) + "…"
}

func isASCIIIdent(r rune) bool {
	return r < unicode.MaxASCII && (unicode.IsLetter(r) || unicode.IsDigit(r) || r == '_' || r == '-')
}
