// Package pi implements XTwin's optional Pi and Oh-My-Pi (omp) CLI sdk.Executor adapter.
// It runs headless JSONL invocations (--mode json), bridges thread sessions via SQLite,
// injects SOUL.md via --append-system-prompt, streams tool progress, and aggregates
// cache-aware token and USD usage back into XTwin's budget and audit pipeline.
package pi

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/double12gzh/xtwin/internal/adapters/executil"
	"github.com/double12gzh/xtwin/internal/config"
	"github.com/double12gzh/xtwin/internal/kernel/guard"
	"github.com/double12gzh/xtwin/internal/store"
	"github.com/double12gzh/xtwin/pkg/errcode"
	"github.com/double12gzh/xtwin/pkg/logger"
	"github.com/double12gzh/xtwin/pkg/sdk"
)

// Supported Pi family CLI dialects and execution modes.
const (
	DialectAuto = "auto"
	DialectPi   = "pi"
	DialectOMP  = "omp"

	ModeJSON = "json"
	ModeRPC  = "rpc"
)

const (
	defaultExecutorName     = "pi"
	defaultSegment          = "default"
	defaultStdinInstruction = "Follow the fenced XTwin request provided on stdin and respond concisely."

	envTaskID       = "XTWIN_TASK_ID"
	envCallerAgent  = "XTWIN_CALLER_AGENT"
	envCallerToken  = "XTWIN_CALLER_TOKEN" //nolint:gosec // G101: environment variable name, not a secret
	envMCPTools     = "XTWIN_MCP_TOOLS"
	envWorkspace    = "XTWIN_WORKSPACE"
	envMainCheckout = "XTWIN_MAIN_CHECKOUT"
	metaFlagTrue    = "true"
)

// CallerTokenMinter mints a short-lived HMAC-signed caller identity token for (agentName, taskID).
type CallerTokenMinter func(agentName, taskID string) (string, error)

// SessionStore persists conversation-thread to Pi/OMP session ID mappings.
type SessionStore interface {
	GetSession(ctx context.Context, sessionKey string) (store.AgentSession, bool, error)
	UpsertSession(ctx context.Context, sess store.AgentSession) error
	DeleteSession(ctx context.Context, sessionKey string) error
}

// RunSpec captures a fully resolved headless Pi/OMP subprocess invocation.
type RunSpec struct {
	Bin             string
	Args            []string
	CWD             string
	Env             []string
	Stdin           string
	SessionKey      string
	ResumeID        string
	ConfigHash      string
	HasSessionStore bool
}

// Runner executes a RunSpec and streams its stdout JSONL records into parse.
// jsonRunner handles single-shot `--mode json` runs, while rpcRunner manages a
// bounded pool of long-lived `--mode rpc` subprocesses.
type Runner interface {
	Run(ctx context.Context, spec RunSpec, consume func(stdout io.Reader) error) (stderr string, err error)
}

// Executor runs XTwin DispatchRequests against local `pi` or `omp` (oh-my-pi) CLI agents.
type Executor struct {
	cfg               config.PiExecutorConfig
	workspaceRoot     string
	sessions          SessionStore
	runner            Runner
	callerTokenMinter CallerTokenMinter

	mu             sync.Mutex
	keyLocks       *executil.KeyLocker
	lockdownPolicy guard.SubprocessLockdownPolicy
}

// New constructs a Pi/OMP Executor bound to workspace configuration and optional SQLite session storage.
func New(cfg config.PiExecutorConfig, workspaceRoot string, sessions SessionStore) *Executor {
	return NewWithRPCOptions(cfg, workspaceRoot, sessions, RPCRunnerOptions{})
}

// NewWithRPCOptions constructs a Pi/OMP Executor with explicit RPC process-pool tuning.
func NewWithRPCOptions(cfg config.PiExecutorConfig, workspaceRoot string, sessions SessionStore, opts RPCRunnerOptions) *Executor {
	if strings.TrimSpace(cfg.CLIBin) == "" {
		cfg.CLIBin = defaultExecutorName
	}
	mode := strings.ToLower(strings.TrimSpace(cfg.Mode))
	if mode == "" {
		mode = ModeJSON
	}
	cfg.Mode = mode
	if strings.TrimSpace(cfg.Dialect) == "" {
		cfg.Dialect = DialectAuto
	}
	var runner Runner = &jsonRunner{}
	if mode == ModeRPC {
		runner = newRPCRunner(opts)
	}
	return &Executor{
		cfg:           cfg,
		workspaceRoot: workspaceRoot,
		sessions:      sessions,
		runner:        runner,
		keyLocks:      executil.NewKeyLocker(),
	}
}

var (
	_ sdk.Executor           = (*Executor)(nil)
	_ sdk.CapabilityExecutor = (*Executor)(nil)
	_ sdk.SteerableExecutor  = (*Executor)(nil)
	_ sdk.SessionKeyResolver = (*Executor)(nil)
)

// Name returns "pi".
func (e *Executor) Name() string { return defaultExecutorName }

func (e *Executor) isRPCMode() bool {
	return e != nil && strings.EqualFold(strings.TrimSpace(e.cfg.Mode), ModeRPC)
}

// Capabilities declares the runtime capabilities supported by the Pi/OMP Executor.
func (e *Executor) Capabilities() sdk.ExecutorCapabilities {
	isRPC := e.isRPCMode()
	return sdk.ExecutorCapabilities{
		SupportsSessions:       true,
		SupportsStreaming:      true,
		SupportsSteer:          isRPC,
		SupportsAbort:          isRPC,
		SupportsToolsAllowlist: true,
		SupportsCWD:            true,
		SupportsSystemPrompt:   true,
		SupportsUsageMetrics:   true,
		RequiresSubprocess:     true,
	}
}

// ResolveSessionKey derives the canonical Pi/OMP session key for req.
func (e *Executor) ResolveSessionKey(req sdk.DispatchRequest) string {
	return BuildSessionKey(req)
}

// Steer injects a mid-run steering follow-up into an active `--mode rpc` run for sessionKey.
func (e *Executor) Steer(ctx context.Context, sessionKey, text string) error {
	if e == nil {
		return errcode.ErrConfigInvalid.WithMsg("pi executor is nil")
	}
	if !e.isRPCMode() {
		return errcode.ErrParamInvalid.WithMsg("pi steer requires executors.pi.mode=rpc")
	}
	if strings.TrimSpace(sessionKey) == "" {
		return errcode.ErrParamInvalid.WithMsg("sessionKey is required for pi steer")
	}
	if strings.TrimSpace(text) == "" {
		return errcode.ErrParamInvalid.WithMsg("steer text must not be empty")
	}
	ctrl, ok := e.runner.(rpcController)
	if !ok || ctrl == nil {
		return errcode.ErrExecutorFailed.WithMsg("active pi runner does not support RPC steer")
	}
	if err := ctrl.Steer(ctx, sessionKey, text); err != nil {
		if errors.Is(err, sdk.ErrNoActiveRun) {
			return err
		}
		return errcode.ErrExecutorFailed.WithMsg(fmt.Sprintf("pi steer failed: %s", logger.RedactSecrets(err.Error()))).Wrap(err)
	}
	return nil
}

// Abort cancels an active `--mode rpc` run for sessionKey.
func (e *Executor) Abort(ctx context.Context, sessionKey string) error {
	if e == nil {
		return errcode.ErrConfigInvalid.WithMsg("pi executor is nil")
	}
	if !e.isRPCMode() {
		return errcode.ErrParamInvalid.WithMsg("pi abort requires executors.pi.mode=rpc")
	}
	if strings.TrimSpace(sessionKey) == "" {
		return errcode.ErrParamInvalid.WithMsg("sessionKey is required for pi abort")
	}
	ctrl, ok := e.runner.(rpcController)
	if !ok || ctrl == nil {
		return errcode.ErrExecutorFailed.WithMsg("active pi runner does not support RPC abort")
	}
	if err := ctrl.Abort(ctx, sessionKey); err != nil {
		if errors.Is(err, sdk.ErrNoActiveRun) {
			return err
		}
		return errcode.ErrExecutorFailed.WithMsg(fmt.Sprintf("pi abort failed: %s", logger.RedactSecrets(err.Error()))).Wrap(err)
	}
	return nil
}

// Close terminates any pooled `--mode rpc` subprocesses and stops background pool reapers.
func (e *Executor) Close() error {
	if e == nil || e.runner == nil {
		return nil
	}
	if closer, ok := e.runner.(io.Closer); ok {
		return closer.Close()
	}
	return nil
}

// SetRunner overrides the underlying subprocess stream Runner (primarily for testing or custom transports).
func (e *Executor) SetRunner(r Runner) {
	if e == nil || r == nil {
		return
	}
	e.runner = r
}

// SetCallerTokenMinter overrides the HMAC caller identity token signer injected into child subprocess env.
func (e *Executor) SetCallerTokenMinter(fn CallerTokenMinter) {
	if e == nil {
		return
	}
	e.mu.Lock()
	e.callerTokenMinter = fn
	e.mu.Unlock()
}

// SetEnvAllowlist configures environment variable names permitted to bypass dangerous-env stripping.
func (e *Executor) SetEnvAllowlist(keys []string) {
	if e == nil {
		return
	}
	e.mu.Lock()
	e.lockdownPolicy.EnvAllowlist = append([]string(nil), keys...)
	e.mu.Unlock()
}

// SetLockdownPolicy configures pre-launch sandbox constraints for the Pi/OMP Executor.
func (e *Executor) SetLockdownPolicy(policy guard.SubprocessLockdownPolicy) {
	if e == nil {
		return
	}
	e.mu.Lock()
	e.lockdownPolicy = policy.Clone()
	e.mu.Unlock()
}

func (e *Executor) getLockdownPolicy() guard.SubprocessLockdownPolicy {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.lockdownPolicy.Clone()
}

func (e *Executor) effectiveTools(req sdk.DispatchRequest) []string {
	if len(req.ToolsAllowlist) > 0 {
		return req.ToolsAllowlist
	}
	return e.cfg.Tools
}

// ResolvedDialect resolves "auto" into DialectPi or DialectOMP based on cli_bin.
func (e *Executor) ResolvedDialect() string {
	switch strings.ToLower(strings.TrimSpace(e.cfg.Dialect)) {
	case DialectPi:
		return DialectPi
	case DialectOMP:
		return DialectOMP
	default:
		base := strings.ToLower(strings.TrimSuffix(filepath.Base(strings.TrimSpace(e.cfg.CLIBin)), ".exe"))
		if base == "omp" || strings.Contains(base, "oh-my-pi") || strings.HasPrefix(base, "omp-") {
			return DialectOMP
		}
		return DialectPi
	}
}

// Execute dispatches req to Pi or OMP in headless JSONL mode, persisting per-thread sessions
// and returning normalized output and cache-aware UsageMetrics.
func (e *Executor) Execute(ctx context.Context, req sdk.DispatchRequest) (sdk.DispatchResult, error) {
	start := time.Now()
	mode := strings.ToLower(strings.TrimSpace(e.cfg.Mode))
	if mode != "" && mode != ModeJSON && mode != ModeRPC {
		return sdk.DispatchResult{}, errcode.ErrConfigInvalid.WithMsg(fmt.Sprintf("unsupported executors.pi.mode %q (expected json or rpc)", e.cfg.Mode))
	}
	dialect := e.ResolvedDialect()
	cwd := e.resolveCWD(req.CWD)
	policy := e.getLockdownPolicy()
	lockdownRes, err := guard.PrepareSubprocessLockdown(guard.SubprocessLockdownSpec{
		ExecutorName:   dialect,
		CWD:            cwd,
		AllowedRoots:   policy.AllowedRoots,
		ReadOnlyRoots:  policy.ReadOnlyRoots,
		ReadOnly:       guard.IsReadOnlyDispatch(req.Metadata),
		ApprovalMode:   e.cfg.ApprovalMode,
		ToolsAllowlist: e.effectiveTools(req),
		ExcludeTools:   e.cfg.ExcludeTools,
		ToolBoundary:   policy.ToolBoundary,
		BaseEnv:        os.Environ(),
		ExplicitEnv:    e.cfg.Env,
		EnvAllowlist:   policy.EnvAllowlist,
		StripKeys:      piStrippedEnvKeys(),
	})
	if err != nil {
		return sdk.DispatchResult{}, err
	}
	if lockdownRes.CWD != "" {
		cwd = lockdownRes.CWD
	}
	mainCheckout := resolveMainCheckout(ctx, cwd, req.Metadata)
	sessionCWD := executil.FirstNonEmpty(mainCheckout, cwd)
	sessionKey := BuildSessionKey(req)
	isGroupTopic := strings.EqualFold(strings.TrimSpace(req.Metadata[sdk.MetaKeyChatType]), sdk.ChatTypeGroup)
	legacyKey := ""
	if !isGroupTopic {
		legacyKey = buildLegacySessionKey(req.Channel, req.ThreadID, req.AgentName)
	}

	if sessionKey != "" {
		unlock := e.lockSession(sessionKey)
		defer unlock()
	}

	instructionsHash := resolveInstructionsHash(ctx, req)
	prep, err := e.prepareSession(ctx, sessionKey, legacyKey, req.AgentName, sessionCWD, instructionsHash, req.RequestID)
	if err != nil {
		return sdk.DispatchResult{}, err
	}

	taskID, boundReq, bindErr := e.ensureBoundTask(ctx, req)
	if bindErr != nil {
		return sdk.DispatchResult{}, bindErr
	}
	req = boundReq

	var sysPromptPath string
	if sp := strings.TrimSpace(req.SystemPrompt); sp != "" {
		tmpFile, tmpErr := os.CreateTemp("", "xtwin-pi-soul-*.md")
		if tmpErr != nil {
			return sdk.DispatchResult{}, errcode.ErrInternal.WithMsg("failed creating pi system prompt file").Wrap(tmpErr)
		}
		sysPromptPath = tmpFile.Name()
		defer func() { _ = os.Remove(sysPromptPath) }()
		if _, wErr := tmpFile.WriteString(sp); wErr != nil {
			_ = tmpFile.Close()
			return sdk.DispatchResult{}, errcode.ErrInternal.WithMsg("failed writing pi system prompt file").Wrap(wErr)
		}
		if cErr := tmpFile.Close(); cErr != nil {
			return sdk.DispatchResult{}, errcode.ErrInternal.WithMsg("failed closing pi system prompt file").Wrap(cErr)
		}
	}

	args := e.buildArgs(dialect, req, cwd, prep.sessionDir, prep.resumeID, sysPromptPath)
	runCtx, cancel := e.withTimeout(ctx)
	defer cancel()

	spec := RunSpec{
		Bin:             e.cfg.CLIBin,
		Args:            args,
		CWD:             cwd,
		Env:             e.buildEnvWithMainCheckout(req, mainCheckout),
		Stdin:           req.RenderedPrompt,
		SessionKey:      sessionKey,
		ResumeID:        prep.resumeID,
		ConfigHash:      e.computeRunConfigHash(dialect, req, cwd, prep.sessionDir, instructionsHash),
		HasSessionStore: e.sessions != nil,
	}

	var (
		parsed   parsedStream
		parseErr error
	)
	release, acqErr := config.AcquireAgentConcurrency(runCtx, req.AgentName)
	if acqErr != nil {
		return sdk.DispatchResult{}, acqErr
	}
	defer release()
	stderr, runErr := e.runner.Run(runCtx, spec, func(stdout io.Reader) error {
		parsed, parseErr = parseJSONLStream(stdout, func(status string) {
			sdk.ReportProgress(runCtx, status)
		})
		return parseErr
	})
	release()
	if parseErr != nil {
		return sdk.DispatchResult{}, errcode.ErrExecutorFailed.
			WithMsg(fmt.Sprintf("failed reading %s JSONL stream: %s", dialect, logger.RedactSecrets(parseErr.Error()))).
			Wrap(parseErr)
	}
	if runErr != nil {
		if parsed.Aborted || errors.Is(runErr, context.Canceled) {
			return sdk.DispatchResult{}, errcode.ErrExecutorFailed.
				WithMsg(fmt.Sprintf("%s run was aborted before completion", dialect)).
				Wrap(runErr)
		}
		detail := logger.RedactSecrets(strings.TrimSpace(parsed.ErrorMessage))
		if detail == "" {
			detail = logger.RedactSecrets(strings.TrimSpace(stderr))
		}
		if detail == "" {
			detail = logger.RedactSecrets(runErr.Error())
		}
		hint := fmt.Sprintf("verify %q is installed, authenticated, and runnable in %q", e.cfg.CLIBin, cwd)
		if isExitCode(runErr, 3) && dialect == DialectOMP {
			hint = "omp stopped after reaching executors.pi.max_cost_usd; review cost or raise max_cost_usd"
		}
		return sdk.DispatchResult{}, errcode.ErrExecutorFailed.
			WithMsg(fmt.Sprintf("%s executor failed: %s", dialect, detail)).
			WithHint(hint).
			Wrap(runErr)
	}
	if parsed.EventsParsed == 0 {
		return sdk.DispatchResult{}, errcode.ErrExecutorFailed.
			WithMsg(fmt.Sprintf("%s produced no parseable JSONL events (%d malformed lines)", dialect, parsed.MalformedLines)).
			WithHint(fmt.Sprintf("verify %q emits the expected JSON event stream", e.cfg.CLIBin))
	}
	if parsed.Aborted {
		return sdk.DispatchResult{}, errcode.ErrExecutorFailed.
			WithMsg(fmt.Sprintf("%s run was aborted before completion", dialect))
	}
	if parsed.ErrorMessage != "" && strings.TrimSpace(parsed.Output) == "" {
		return sdk.DispatchResult{}, errcode.ErrExecutorFailed.
			WithMsg(fmt.Sprintf("%s assistant error: %s", dialect, logger.RedactSecrets(parsed.ErrorMessage)))
	}
	if !parsed.Settled {
		msg := fmt.Sprintf("%s stream ended before agent_settled; response may be truncated", dialect)
		if parsed.ErrorMessage != "" {
			msg = fmt.Sprintf("%s (%s)", msg, logger.RedactSecrets(parsed.ErrorMessage))
		}
		return sdk.DispatchResult{}, errcode.ErrExecutorFailed.WithMsg(msg)
	}

	activeSessionID := parsed.SessionID
	if activeSessionID == "" {
		activeSessionID = prep.resumeID
	}
	if sessionKey != "" && activeSessionID != "" && e.sessions != nil {
		if upErr := e.sessions.UpsertSession(ctx, store.AgentSession{
			SessionKey:       sessionKey,
			Executor:         e.Name(),
			AgentName:        req.AgentName,
			SessionID:        activeSessionID,
			CWD:              sessionCWD,
			InstructionsHash: instructionsHash,
		}); upErr == nil && prep.migratedLegacyKey != "" && prep.migratedLegacyKey != sessionKey {
			_ = e.sessions.DeleteSession(ctx, prep.migratedLegacyKey)
		}
	}

	meta := map[string]string{
		"dialect": dialect,
		"cwd":     cwd,
	}
	if mainCheckout != "" {
		meta[sdk.MetaKeyMainCheckout] = mainCheckout
	}
	if taskID != "" {
		meta[sdk.MetaKeyTaskID] = taskID
	}
	if model := executil.FirstNonEmpty(parsed.Model, req.Model, e.cfg.Model); model != "" {
		meta["model"] = model
	}
	if activeSessionID != "" {
		meta["session_id"] = activeSessionID
	}
	if instructionsHash != "" {
		meta[sdk.MetaKeyInstructionsHash] = instructionsHash
	}
	if prep.rotatedFromID != "" {
		meta[sdk.MetaKeySessionRotated] = metaFlagTrue
		meta["previous_session_id"] = prep.rotatedFromID
	}
	if parsed.ToolCount > 0 {
		meta[sdk.MetaKeyToolCallsCount] = strconv.Itoa(parsed.ToolCount)
		meta[sdk.MetaKeyToolsUsed] = strings.Join(executil.UniqueStrings(parsed.ToolsUsed), ",")
	}

	var usage *sdk.UsageMetrics
	if parsed.HasUsage {
		u := parsed.Usage
		usage = &u
	}

	return sdk.DispatchResult{
		Executor:   e.Name(),
		AgentName:  req.AgentName,
		Output:     strings.TrimSpace(parsed.Output),
		ExternalID: activeSessionID,
		Metadata:   meta,
		Usage:      usage,
		DurationMS: time.Since(start).Milliseconds(),
	}, nil
}

// Health verifies the Pi/OMP binary, optional working directory, and session storage path.
func (e *Executor) Health(_ context.Context) sdk.HealthReport {
	dialect := e.ResolvedDialect()
	if _, err := exec.LookPath(e.cfg.CLIBin); err != nil {
		return sdk.HealthReport{
			Name:       e.Name(),
			Kind:       string(sdk.PluginKindExecutor),
			State:      sdk.HealthDanger,
			Detail:     fmt.Sprintf("%s binary %q not found in PATH", dialect, e.cfg.CLIBin),
			ActionHint: fmt.Sprintf("install %s or set executors.pi.cli_bin / PI_CLI_COMMAND", dialect),
		}
	}
	if cwd := strings.TrimSpace(e.cfg.CWD); cwd != "" {
		info, statErr := os.Stat(cwd)
		if statErr != nil || !info.IsDir() {
			return sdk.HealthReport{
				Name:       e.Name(),
				Kind:       string(sdk.PluginKindExecutor),
				State:      sdk.HealthDanger,
				Detail:     fmt.Sprintf("executors.pi.cwd %q does not exist or is not a directory", cwd),
				ActionHint: "set executors.pi.cwd to an existing directory",
			}
		}
	}
	if sd := strings.TrimSpace(e.cfg.SessionDir); sd != "" {
		if err := os.MkdirAll(sd, 0o750); err != nil {
			return sdk.HealthReport{
				Name:       e.Name(),
				Kind:       string(sdk.PluginKindExecutor),
				State:      sdk.HealthWarning,
				Detail:     fmt.Sprintf("session_dir %q is not writable: %v", sd, err),
				ActionHint: "verify write permissions for executors.pi.session_dir",
			}
		}
	}
	return sdk.HealthReport{
		Name:   e.Name(),
		Kind:   string(sdk.PluginKindExecutor),
		State:  sdk.HealthHealthy,
		Detail: fmt.Sprintf("%s CLI ready (bin=%s, mode=%s)", dialect, e.cfg.CLIBin, e.cfg.Mode),
	}
}

func (e *Executor) buildArgs(dialect string, req sdk.DispatchRequest, cwd, sessionDir, resumeID, sysPromptPath string) []string {
	mode := ModeJSON
	if e.isRPCMode() {
		mode = ModeRPC
	}
	args := []string{"--mode", mode}

	if model := executil.FirstNonEmpty(req.Model, e.cfg.Model); model != "" {
		args = append(args, "--model", model)
	}
	if thinking := strings.TrimSpace(e.cfg.Thinking); thinking != "" {
		args = append(args, "--thinking", thinking)
	}
	if sysPromptPath != "" {
		args = append(args, "--append-system-prompt", sysPromptPath)
	}

	if sessionDir == "" {
		args = append(args, "--no-session")
	} else {
		args = append(args, "--session-dir", sessionDir)
		if resumeID != "" {
			if dialect == DialectOMP {
				args = append(args, "--resume", resumeID)
			} else {
				args = append(args, "--session-id", resumeID)
			}
		}
	}

	tools := req.ToolsAllowlist
	if len(tools) == 0 {
		tools = e.cfg.Tools
	}
	nativeTools, _ := splitToolsAllowlist(tools)
	if len(nativeTools) > 0 {
		args = append(args, "--tools", strings.Join(nativeTools, ","))
	}
	if e.cfg.NoExtensions {
		args = append(args, "--no-extensions")
	}

	if dialect == DialectOMP {
		if cwd != "" {
			args = append(args, "--cwd", cwd)
		}
		args = append(args, "--no-title")
		approvalMode := strings.TrimSpace(e.cfg.ApprovalMode)
		if approvalMode == "" {
			approvalMode = "yolo"
		}
		args = append(args, "--approval-mode", approvalMode)
		if e.cfg.MaxCostUSD > 0 {
			args = append(args, "--max-cost", strconv.FormatFloat(e.cfg.MaxCostUSD, 'f', 4, 64))
		}
	} else if len(e.cfg.ExcludeTools) > 0 {
		nativeExclude, _ := splitToolsAllowlist(e.cfg.ExcludeTools)
		if len(nativeExclude) > 0 {
			args = append(args, "--exclude-tools", strings.Join(nativeExclude, ","))
		}
	}

	for _, extra := range e.cfg.ExtraArgs {
		if s := strings.TrimSpace(extra); s != "" {
			args = append(args, s)
		}
	}

	if !e.isRPCMode() {
		// Never pass untrusted user input as a positional argument so `@path` file
		// attachment and `-flag` injection are impossible; the fenced prompt arrives on stdin.
		args = append(args, "--", defaultStdinInstruction)
	}
	return args
}

func (e *Executor) computeRunConfigHash(dialect string, req sdk.DispatchRequest, cwd, sessionDir, instructionsHash string) string {
	h := sha256.New()
	writePart := func(part string) {
		_, _ = h.Write([]byte(part))
		_, _ = h.Write([]byte{0})
	}
	writePart(dialect)
	writePart(e.cfg.CLIBin)
	writePart(cwd)
	writePart(sessionDir)
	writePart(instructionsHash)
	writePart(executil.FirstNonEmpty(req.Model, e.cfg.Model))
	writePart(strings.TrimSpace(e.cfg.Thinking))
	writePart(strings.Join(executil.CleanNonEmpty(e.effectiveTools(req)), ","))
	writePart(strings.Join(executil.CleanNonEmpty(e.cfg.ExcludeTools), ","))
	writePart(strconv.FormatBool(e.cfg.NoExtensions))
	writePart(strings.TrimSpace(e.cfg.ApprovalMode))
	writePart(strconv.FormatFloat(e.cfg.MaxCostUSD, 'f', 4, 64))
	writePart(strings.Join(executil.CleanNonEmpty(e.cfg.ExtraArgs), "\x1f"))
	writePart(strconv.FormatBool(guard.IsReadOnlyDispatch(req.Metadata)))
	return hex.EncodeToString(h.Sum(nil))
}

func (e *Executor) buildEnv(req sdk.DispatchRequest) []string {
	mc := ""
	if req.Metadata != nil {
		mc = strings.TrimSpace(req.Metadata[sdk.MetaKeyMainCheckout])
	}
	return e.buildEnvWithMainCheckout(req, mc)
}

func piStrippedEnvKeys() []string {
	return []string{
		config.EnvOutboxAuthToken,
		envCallerToken,
		envCallerAgent,
		envTaskID,
		envMCPTools,
		envMainCheckout,
	}
}

func (e *Executor) buildEnvWithMainCheckout(req sdk.DispatchRequest, mainCheckout string) []string {
	agentName := strings.TrimSpace(req.AgentName)
	extra := []string{
		"XTWIN_AGENT=" + agentName,
		"XTWIN_REQUEST_ID=" + req.RequestID,
		"PI_NO_TITLE=1",
	}
	if agentName != "" {
		extra = append(extra, envCallerAgent+"="+agentName)
	}
	taskID := ""
	if req.Metadata != nil {
		taskID = strings.TrimSpace(req.Metadata[sdk.MetaKeyTaskID])
	}
	if taskID != "" {
		extra = append(extra, envTaskID+"="+taskID)
	}
	if ws := strings.TrimSpace(e.workspaceRoot); ws != "" {
		extra = append(extra, envWorkspace+"="+ws)
	}
	if mc := strings.TrimSpace(mainCheckout); mc != "" {
		extra = append(extra, envMainCheckout+"="+mc)
	}

	_, mcpTools := splitToolsAllowlist(e.effectiveTools(req))
	if len(mcpTools) > 0 {
		extra = append(extra, envMCPTools+"="+strings.Join(mcpTools, ","))
	}

	if agentName != "" {
		if tok, tokErr := e.mintCallerToken(agentName, taskID); tokErr == nil && tok != "" {
			extra = append(extra, envCallerToken+"="+tok)
		}
	}

	policy := e.getLockdownPolicy()
	workerBinDir := executil.FirstNonEmpty(req.Metadata[config.MetaKeyWorkerBinDir], e.cfg.Env[config.EnvWorkerBinDir])
	outboxToken := strings.TrimSpace(req.Metadata[config.MetaKeyOutboxAuthToken])
	sanitized, _ := guard.SanitizeSubprocessEnv(guard.SubprocessEnvSpec{
		BaseEnv:      os.Environ(),
		ExplicitEnv:  e.cfg.Env,
		ExtraEnv:     extra,
		EnvAllowlist: policy.EnvAllowlist,
		StripKeys:    piStrippedEnvKeys(),
		WorkerBinDir: workerBinDir,
		OutboxToken:  outboxToken,
	})
	return sanitized
}

func splitToolsAllowlist(raw []string) (nativeTools, mcpTools []string) {
	for _, item := range executil.CleanNonEmpty(raw) {
		switch {
		case item == "*":
			nativeTools = append(nativeTools, item)
			mcpTools = append(mcpTools, item)
		case strings.Contains(item, "__"):
			mcpTools = append(mcpTools, item)
		default:
			nativeTools = append(nativeTools, item)
		}
	}
	return nativeTools, mcpTools
}

func (e *Executor) lockSession(sessionKey string) func() {
	if e.keyLocks == nil {
		e.mu.Lock()
		if e.keyLocks == nil {
			e.keyLocks = executil.NewKeyLocker()
		}
		e.mu.Unlock()
	}
	return e.keyLocks.Lock(sessionKey)
}
