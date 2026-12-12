package acp

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	"go.uber.org/zap"

	"github.com/double12gzh/xtwin/internal/adapters/executil"
	"github.com/double12gzh/xtwin/internal/config"
	"github.com/double12gzh/xtwin/internal/gitutil"
	"github.com/double12gzh/xtwin/internal/kernel/guard"
	"github.com/double12gzh/xtwin/internal/store"
	"github.com/double12gzh/xtwin/pkg/errcode"
	"github.com/double12gzh/xtwin/pkg/logger"
	"github.com/double12gzh/xtwin/pkg/sdk"
	"github.com/double12gzh/xtwin/pkg/version"
)

const (
	defaultExecutorName = "acp"
	defaultSegment      = "default"
	envTaskID           = "XTWIN_TASK_ID"
	envCallerAgent      = "XTWIN_CALLER_AGENT"
	envCallerToken      = "XTWIN_CALLER_TOKEN" //nolint:gosec // G101: environment variable name, not a secret
	envMCPTools         = "XTWIN_MCP_TOOLS"
	envWorkspace        = "XTWIN_WORKSPACE"
	envMainCheckout     = "XTWIN_MAIN_CHECKOUT"
	metaFlagTrue        = "true"
)

// CallerTokenMinter mints a short-lived HMAC-signed caller identity token for (agentName, taskID).
type CallerTokenMinter func(agentName, taskID string) (string, error)

// SessionStore persists conversation-thread to ACP session ID mappings.
type SessionStore interface {
	GetSession(ctx context.Context, sessionKey string) (store.AgentSession, bool, error)
	UpsertSession(ctx context.Context, sess store.AgentSession) error
	DeleteSession(ctx context.Context, sessionKey string) error
}

// Executor runs XTwin DispatchRequests against any Agent Client Protocol (ACP) stdio CLI agent.
type Executor struct {
	cfg               config.ACPExecutorConfig
	workspaceRoot     string
	sessions          SessionStore
	transport         Transport
	callerTokenMinter CallerTokenMinter
	permissionDecider PermissionDecider

	mu             sync.Mutex
	keyLocks       *executil.KeyLocker
	lockdownPolicy guard.SubprocessLockdownPolicy
}

// New constructs an ACP Executor bound to workspace configuration and optional session storage.
func New(cfg config.ACPExecutorConfig, workspaceRoot string, sessions SessionStore) *Executor {
	if strings.TrimSpace(cfg.Dialect) == "" {
		cfg.Dialect = DialectAuto
	}
	return &Executor{
		cfg:           cfg,
		workspaceRoot: workspaceRoot,
		sessions:      sessions,
		transport:     &stdioTransport{},
		keyLocks:      executil.NewKeyLocker(),
	}
}

var (
	_ sdk.Executor           = (*Executor)(nil)
	_ sdk.CapabilityExecutor = (*Executor)(nil)
)

// Name returns "acp".
func (e *Executor) Name() string { return defaultExecutorName }

// Capabilities declares the runtime capabilities supported by the ACP Executor.
func (e *Executor) Capabilities() sdk.ExecutorCapabilities {
	return sdk.ExecutorCapabilities{
		SupportsSessions:       true,
		SupportsStreaming:      true,
		SupportsAbort:          true,
		SupportsToolsAllowlist: true,
		SupportsCWD:            true,
		SupportsSystemPrompt:   true,
		SupportsUsageMetrics:   true,
		RequiresSubprocess:     true,
	}
}

// SetTransport overrides the underlying bidirectional NDJSON stream Transport (primarily for tests).
func (e *Executor) SetTransport(t Transport) {
	if e == nil || t == nil {
		return
	}
	e.mu.Lock()
	e.transport = t
	e.mu.Unlock()
}

func (e *Executor) getTransport() Transport {
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.transport == nil {
		return &stdioTransport{}
	}
	return e.transport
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

// SetPermissionDecider configures an optional custom callback for ACP session/request_permission requests.
func (e *Executor) SetPermissionDecider(fn PermissionDecider) {
	if e == nil {
		return
	}
	e.mu.Lock()
	e.permissionDecider = fn
	e.mu.Unlock()
}

func (e *Executor) getPermissionDecider() PermissionDecider {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.permissionDecider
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

// SetLockdownPolicy configures pre-launch sandbox constraints for the ACP Executor.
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

// ResolvedDialect resolves "auto" into a concrete ACP dialect label based on cli_bin.
func (e *Executor) ResolvedDialect() string {
	switch strings.ToLower(strings.TrimSpace(e.cfg.Dialect)) {
	case DialectClaude, DialectCodex, DialectGemini, DialectGeneric:
		return strings.ToLower(strings.TrimSpace(e.cfg.Dialect))
	default:
		base := strings.ToLower(strings.TrimSuffix(filepath.Base(strings.TrimSpace(e.cfg.CLIBin)), ".exe"))
		switch {
		case strings.Contains(base, "claude"):
			return DialectClaude
		case strings.Contains(base, "codex"):
			return DialectCodex
		case strings.Contains(base, "gemini"):
			return DialectGemini
		default:
			return DialectGeneric
		}
	}
}

func (e *Executor) effectiveTools(req sdk.DispatchRequest) []string {
	if len(req.ToolsAllowlist) > 0 {
		return req.ToolsAllowlist
	}
	return e.cfg.Tools
}

// Health verifies the configured ACP binary and optional working directory.
func (e *Executor) Health(_ context.Context) sdk.HealthReport {
	bin := strings.TrimSpace(e.cfg.CLIBin)
	if bin == "" {
		return sdk.HealthReport{
			Name:       e.Name(),
			Kind:       string(sdk.PluginKindExecutor),
			State:      sdk.HealthDanger,
			Detail:     "executors.acp.cli_bin is not configured",
			ActionHint: "set executors.acp.cli_bin or ACP_CLI_COMMAND",
		}
	}
	if _, err := exec.LookPath(bin); err != nil {
		return sdk.HealthReport{
			Name:       e.Name(),
			Kind:       string(sdk.PluginKindExecutor),
			State:      sdk.HealthDanger,
			Detail:     fmt.Sprintf("acp binary %q not found in PATH", bin),
			ActionHint: "install the ACP CLI binary or set executors.acp.cli_bin / ACP_CLI_COMMAND",
		}
	}
	if cwd := strings.TrimSpace(e.cfg.CWD); cwd != "" {
		info, statErr := os.Stat(cwd)
		if statErr != nil || !info.IsDir() {
			return sdk.HealthReport{
				Name:       e.Name(),
				Kind:       string(sdk.PluginKindExecutor),
				State:      sdk.HealthDanger,
				Detail:     fmt.Sprintf("executors.acp.cwd %q does not exist or is not a directory", cwd),
				ActionHint: "set executors.acp.cwd to an existing directory",
			}
		}
	}
	return sdk.HealthReport{
		Name:   e.Name(),
		Kind:   string(sdk.PluginKindExecutor),
		State:  sdk.HealthHealthy,
		Detail: fmt.Sprintf("acp CLI ready (bin=%s, dialect=%s)", bin, e.ResolvedDialect()),
	}
}

// Execute dispatches req to an ACP agent over stdio JSON-RPC NDJSON, enforcing pre-launch
// lockdown, permission policies, instructions_hash session rotation, and usage normalization.
func (e *Executor) Execute(ctx context.Context, req sdk.DispatchRequest) (sdk.DispatchResult, error) {
	start := time.Now()
	dialect := e.ResolvedDialect()
	cwd := e.resolveCWD(req.CWD)
	policy := e.getLockdownPolicy()
	readOnly := guard.IsReadOnlyDispatch(req.Metadata)
	effectiveTools := e.effectiveTools(req)

	lockdownRes, err := guard.PrepareSubprocessLockdown(guard.SubprocessLockdownSpec{
		ExecutorName:   dialect,
		CWD:            cwd,
		AllowedRoots:   policy.AllowedRoots,
		ReadOnlyRoots:  policy.ReadOnlyRoots,
		ReadOnly:       readOnly,
		ApprovalMode:   e.cfg.ApprovalMode,
		ToolsAllowlist: effectiveTools,
		ExcludeTools:   e.cfg.ExcludeTools,
		ToolBoundary:   policy.ToolBoundary,
		BaseEnv:        os.Environ(),
		ExplicitEnv:    e.cfg.Env,
		EnvAllowlist:   policy.EnvAllowlist,
		StripKeys:      acpStrippedEnvKeys(),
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
	if sessionKey != "" {
		unlock := e.lockSession(sessionKey)
		defer unlock()
	}

	instructionsHash := resolveInstructionsHash(ctx, req)
	prep, err := e.prepareSession(ctx, sessionKey, req.AgentName, sessionCWD, instructionsHash, req.RequestID)
	if err != nil {
		return sdk.DispatchResult{}, err
	}

	taskID, boundReq, bindErr := e.ensureBoundTask(ctx, req)
	if bindErr != nil {
		return sdk.DispatchResult{}, bindErr
	}
	req = boundReq

	bin := strings.TrimSpace(e.cfg.CLIBin)
	if bin == "" {
		bin = defaultExecutorName
	}

	runCtx, cancel := e.withTimeout(ctx)
	defer cancel()

	release, acqErr := config.AcquireAgentConcurrency(runCtx, req.AgentName)
	if acqErr != nil {
		return sdk.DispatchResult{}, acqErr
	}
	defer release()

	spec := RunSpec{
		Bin:  bin,
		Args: executil.CleanNonEmpty(e.cfg.Args),
		CWD:  cwd,
		Env:  e.buildEnvWithMainCheckout(req, mainCheckout),
	}

	permPol := permissionPolicy{
		readOnly:       readOnly,
		approvalMode:   e.cfg.ApprovalMode,
		toolsAllowlist: effectiveTools,
		excludeTools:   e.cfg.ExcludeTools,
		toolBoundary:   policy.ToolBoundary,
		decider:        e.getPermissionDecider(),
	}

	outcome, execErr := e.runACPSession(runCtx, spec, req, cwd, prep.resumeID, permPol, dialect)
	release()
	if execErr != nil {
		return sdk.DispatchResult{}, execErr
	}

	activeSessionID := executil.FirstNonEmpty(outcome.SessionID, prep.resumeID)
	if sessionKey != "" && activeSessionID != "" && e.sessions != nil {
		if upErr := e.sessions.UpsertSession(ctx, store.AgentSession{
			SessionKey:       sessionKey,
			Executor:         e.Name(),
			AgentName:        req.AgentName,
			SessionID:        activeSessionID,
			CWD:              sessionCWD,
			InstructionsHash: instructionsHash,
		}); upErr != nil {
			logger.Warn(ctx, "failed persisting acp session mapping", zap.Error(upErr))
		}
	}

	meta := map[string]string{
		"dialect": dialect,
		"cwd":     cwd,
	}
	if outcome.AgentName != "" {
		meta["acp_agent"] = outcome.AgentName
	}
	if mainCheckout != "" {
		meta[sdk.MetaKeyMainCheckout] = mainCheckout
	}
	if taskID != "" {
		meta[sdk.MetaKeyTaskID] = taskID
	}
	if model := executil.FirstNonEmpty(outcome.Model, req.Model, e.cfg.Model); model != "" {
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
	if outcome.StopReason != "" {
		meta["stop_reason"] = outcome.StopReason
	}
	if outcome.State.ToolCount > 0 {
		meta[sdk.MetaKeyToolCallsCount] = strconv.Itoa(outcome.State.ToolCount)
		meta[sdk.MetaKeyToolsUsed] = strings.Join(executil.UniqueStrings(outcome.State.ToolsUsed), ",")
	}
	if len(outcome.State.PermissionDenials) > 0 {
		meta["permission_denials"] = strconv.Itoa(len(outcome.State.PermissionDenials))
		deniedNames := make([]string, 0, len(outcome.State.PermissionDenials))
		for _, d := range outcome.State.PermissionDenials {
			deniedNames = append(deniedNames, d.ToolName)
		}
		meta["denied_tools"] = strings.Join(executil.UniqueStrings(deniedNames), ",")
	}

	return sdk.DispatchResult{
		Executor:   e.Name(),
		AgentName:  req.AgentName,
		Output:     strings.TrimSpace(outcome.State.Output.String()),
		ExternalID: activeSessionID,
		Metadata:   meta,
		Usage:      outcome.Usage,
		DurationMS: time.Since(start).Milliseconds(),
	}, nil
}

type sessionOutcome struct {
	SessionID  string
	AgentName  string
	Model      string
	StopReason string
	State      *streamState
	Usage      *sdk.UsageMetrics
}

func (e *Executor) runACPSession(
	ctx context.Context,
	spec RunSpec,
	req sdk.DispatchRequest,
	cwd string,
	resumeID string,
	permPol permissionPolicy,
	dialect string,
) (sessionOutcome, error) {
	streamCtx, cancelStream := context.WithCancel(ctx)
	defer cancelStream()

	stream, err := e.getTransport().Start(streamCtx, spec)
	if err != nil {
		return sessionOutcome{}, errcode.ErrExecutorFailed.
			WithMsg(fmt.Sprintf("failed starting %s ACP process: %s", dialect, logger.RedactSecrets(err.Error()))).
			Wrap(err)
	}

	state := &streamState{}
	client := newRPCClient(streamCtx, stream, state, permPol, func(msg string) {
		sdk.ReportProgress(ctx, msg)
	})
	client.startReader()

	finalize := func(opErr error, hint string) (sessionOutcome, error) {
		_ = stream.CloseStdin()
		cancelStream()
		client.waitReader()
		stderr, waitErr := stream.Wait()

		if opErr != nil {
			var coded *errcode.ErrCode
			if errors.As(opErr, &coded) {
				return sessionOutcome{}, opErr
			}
			detail := logger.RedactSecrets(opErr.Error())
			if trimmedStderr := logger.RedactSecrets(strings.TrimSpace(stderr)); trimmedStderr != "" && !strings.Contains(detail, trimmedStderr) {
				detail = fmt.Sprintf("%s (stderr: %s)", detail, trimmedStderr)
			}
			errOut := errcode.ErrExecutorFailed.
				WithMsg(fmt.Sprintf("%s ACP executor failed: %s", dialect, detail)).
				Wrap(opErr)
			if hint != "" {
				errOut = errOut.WithHint(hint)
			}
			return sessionOutcome{}, errOut
		}
		if waitErr != nil && ctx.Err() != nil {
			return sessionOutcome{}, errcode.ErrExecutorFailed.
				WithMsg(fmt.Sprintf("%s ACP run aborted: %s", dialect, logger.RedactSecrets(ctx.Err().Error()))).
				Wrap(waitErr)
		}
		if waitErr != nil {
			detail := logger.RedactSecrets(strings.TrimSpace(stderr))
			if detail == "" {
				detail = logger.RedactSecrets(waitErr.Error())
			}
			return sessionOutcome{}, errcode.ErrExecutorFailed.
				WithMsg(fmt.Sprintf("%s ACP process exited with error: %s", dialect, detail)).
				WithHint(hint).
				Wrap(waitErr)
		}
		return sessionOutcome{}, nil
	}

	initRaw, initErr := client.call(ctx, methodInitialize, initializeParams{
		ProtocolVersion: ACPProtocolVersion,
		ClientInfo: clientInfo{
			Name:    "xtwin",
			Version: executil.FirstNonEmpty(version.Version, "dev"),
		},
		ClientCapabilities: clientCapabilities{
			FS:       fsCapabilities{ReadTextFile: false, WriteTextFile: false},
			Terminal: false,
		},
	})
	if initErr != nil {
		return finalize(initErr, fmt.Sprintf("verify %q supports ACP initialize over stdio", spec.Bin))
	}

	var initRes initializeResult
	if len(initRaw) > 0 {
		if uErr := json.Unmarshal(initRaw, &initRes); uErr != nil {
			return finalize(fmt.Errorf("invalid ACP initialize result: %w", uErr), "")
		}
	}

	if authMethodID := strings.TrimSpace(e.cfg.AuthMethod); authMethodID != "" {
		if _, authErr := client.call(ctx, methodAuthenticate, authenticateParams{MethodID: authMethodID}); authErr != nil {
			return finalize(authErr, "verify ACP authentication configuration")
		}
	}

	var (
		sessionID string
		resumed   bool
		sessRes   sessionResult
	)
	metaMap := buildSessionMeta(req)
	if resumeID != "" && initRes.AgentCapabilities.LoadSession {
		loadRaw, loadErr := client.call(ctx, methodSessionLoad, sessionLoadParams{
			SessionID:  resumeID,
			CWD:        cwd,
			MCPServers: []any{},
			Meta:       metaMap,
		})
		if loadErr == nil {
			if len(loadRaw) > 0 {
				_ = json.Unmarshal(loadRaw, &sessRes)
			}
			sessionID = executil.FirstNonEmpty(sessRes.resolvedSessionID(), resumeID)
			resumed = true
		} else {
			logger.Warn(ctx, "acp session/load failed; creating new session",
				zap.String("session_id", resumeID),
				zap.String("error", logger.RedactSecrets(loadErr.Error())),
			)
		}
	}

	if sessionID == "" {
		newRaw, newErr := client.call(ctx, methodSessionNew, sessionNewParams{
			CWD:        cwd,
			MCPServers: []any{},
			Meta:       metaMap,
		})
		if newErr != nil {
			return finalize(newErr, fmt.Sprintf("verify %q supports ACP session/new", spec.Bin))
		}
		if err := json.Unmarshal(newRaw, &sessRes); err != nil {
			return finalize(fmt.Errorf("invalid ACP session/new result: %w", err), "")
		}
		sessionID = executil.FirstNonEmpty(sessRes.resolvedSessionID(), state.sessionID())
		if sessionID == "" {
			return finalize(errors.New("ACP session/new returned empty sessionId"), "")
		}
	}

	targetModel := executil.FirstNonEmpty(req.Model, e.cfg.Model)
	currentModel := ""
	if sessRes.Models != nil {
		currentModel = strings.TrimSpace(sessRes.Models.CurrentModelID)
		if targetModel != "" && targetModel != currentModel {
			if _, modelErr := client.call(ctx, methodSessionSetModel, sessionSetModelParams{
				SessionID: sessionID,
				ModelID:   targetModel,
			}); modelErr != nil {
				var rpcErr *rpcError
				if !errors.As(modelErr, &rpcErr) || rpcErr.Code != jsonRPCMethodNotFound {
					logger.Warn(ctx, "acp session/set_model failed; continuing with session default model",
						zap.String("model", targetModel),
						zap.String("error", logger.RedactSecrets(modelErr.Error())),
					)
				}
			} else {
				currentModel = targetModel
			}
		}
	}

	blocks := buildPromptBlocks(req, resumed)
	promptRaw, promptErr := client.callPrompt(ctx, sessionID, sessionPromptParams{
		SessionID: sessionID,
		Prompt:    blocks,
	})
	if promptErr != nil {
		return finalize(promptErr, "")
	}

	var promptRes sessionPromptResult
	if len(promptRaw) > 0 {
		if err := json.Unmarshal(promptRaw, &promptRes); err != nil {
			return finalize(fmt.Errorf("invalid ACP session/prompt result: %w", err), "")
		}
	}

	_ = stream.CloseStdin()
	client.waitReader()
	stderr, waitErr := stream.Wait()

	stopReason := strings.ToLower(promptRes.resolvedStopReason())
	if len(state.PermissionDenials) > 0 && (stopReason == "cancelled" || stopReason == "refusal" || strings.TrimSpace(state.Output.String()) == "") {
		lastDenial := state.PermissionDenials[len(state.PermissionDenials)-1]
		return sessionOutcome{}, errcode.ErrGateBlocked.
			WithMsg(fmt.Sprintf("%s ACP tool permission denied: %s", dialect, lastDenial.Reason)).
			WithHint("switch to a writable dispatch or update tools_allowlist / approval_mode")
	}
	if stopReason == "cancelled" {
		return sessionOutcome{}, errcode.ErrExecutorFailed.
			WithMsg(fmt.Sprintf("%s ACP run was cancelled before completion", dialect))
	}
	if stopReason == "refusal" {
		return sessionOutcome{}, errcode.ErrExecutorFailed.
			WithMsg(fmt.Sprintf("%s ACP agent refused the request", dialect))
	}
	if waitErr != nil {
		detail := logger.RedactSecrets(strings.TrimSpace(stderr))
		if detail == "" {
			detail = logger.RedactSecrets(waitErr.Error())
		}
		return sessionOutcome{}, errcode.ErrExecutorFailed.
			WithMsg(fmt.Sprintf("%s ACP process exited with error: %s", dialect, detail)).
			Wrap(waitErr)
	}

	usage, _ := state.finalizeUsage(promptRes)
	agentName := ""
	if initRes.AgentInfo != nil {
		agentName = executil.FirstNonEmpty(initRes.AgentInfo.Name, initRes.AgentInfo.Title)
	}

	return sessionOutcome{
		SessionID:  executil.FirstNonEmpty(state.SessionID, sessionID),
		AgentName:  agentName,
		Model:      executil.FirstNonEmpty(promptRes.Model, state.Model, currentModel),
		StopReason: stopReason,
		State:      state,
		Usage:      usage,
	}, nil
}

func buildSessionMeta(req sdk.DispatchRequest) map[string]any {
	xtwinMeta := map[string]any{
		"requestId": req.RequestID,
		"agentName": req.AgentName,
	}
	if sp := strings.TrimSpace(req.SystemPrompt); sp != "" {
		xtwinMeta["systemPrompt"] = sp
	}
	return map[string]any{
		"xtwin": xtwinMeta,
	}
}

func buildPromptBlocks(req sdk.DispatchRequest, resumed bool) []contentBlock {
	var blocks []contentBlock
	if !resumed {
		if sp := strings.TrimSpace(req.SystemPrompt); sp != "" {
			blocks = append(blocks, contentBlock{
				Type: "text",
				Text: "[XTwin System Instructions — Authoritative]\n" + sp + "\n[End XTwin System Instructions]",
			})
		}
	}
	userPrompt := strings.TrimSpace(req.RenderedPrompt)
	if userPrompt == "" {
		userPrompt = guard.PromptPayload{
			SourceLabel:      guard.NonEmpty(req.Channel, "cli"),
			UntrustedContent: req.UntrustedContent,
			Instruction:      req.Instruction,
			Meta:             req.Metadata,
		}.Render(req.RenderMode)
	}
	blocks = append(blocks, contentBlock{
		Type: "text",
		Text: userPrompt,
	})
	return blocks
}

// BuildSessionKey derives a deterministic ACP session key scoped under `<channel>:<threadID>:acp:...`
// so thread-level /reset operations clear ACP sessions cleanly alongside other thread sessions.
func BuildSessionKey(req sdk.DispatchRequest) string {
	th := strings.TrimSpace(req.ThreadID)
	if th == "" {
		return ""
	}
	ch := executil.FirstNonEmpty(req.Channel, defaultSegment)
	ag := executil.FirstNonEmpty(req.AgentName, defaultSegment)
	if strings.EqualFold(strings.TrimSpace(req.Metadata[sdk.MetaKeyChatType]), sdk.ChatTypeGroup) {
		topicRoot := executil.FirstNonEmpty(
			req.Metadata[sdk.MetaKeyRootMessageID],
			req.Metadata[sdk.MetaKeyReplyTo],
			req.Metadata[sdk.MetaKeyMessageID],
			req.RequestID,
		)
		if topicRoot != "" {
			return ch + ":" + th + ":acp:topic:" + topicRoot + ":" + ag
		}
	}
	return ch + ":" + th + ":acp:" + ag
}

type preparedSession struct {
	resumeID      string
	rotatedFromID string
}

func resolveInstructionsHash(ctx context.Context, req sdk.DispatchRequest) string {
	if strings.TrimSpace(req.SystemPrompt) != "" {
		return sdk.ComputeInstructionsHash(req.SystemPrompt)
	}
	if req.Metadata != nil {
		if h := strings.TrimSpace(req.Metadata[sdk.MetaKeyInstructionsHash]); h != "" {
			return h
		}
	}
	if h := sdk.InstructionsHashFromContext(ctx); h != "" {
		return h
	}
	return sdk.ComputeInstructionsHash("")
}

func shortHash(h string) string {
	if len(h) <= 12 {
		return h
	}
	return h[:12]
}

func (e *Executor) recordSessionRotation(ctx context.Context, sessionKey, agentName, requestID, oldSessionID, oldHash, newHash string) {
	logger.Info(ctx, "invalidating stale acp session after instructions hash change",
		zap.String("session_key", sessionKey),
		zap.String("agent", agentName),
		zap.String("old_session_id", oldSessionID),
		zap.String("old_instructions_hash", shortHash(oldHash)),
		zap.String("new_instructions_hash", shortHash(newHash)),
	)
	if as, ok := e.sessions.(store.AuditStore); ok && !store.IsNil(as) {
		reqID := executil.FirstNonEmpty(logger.RequestIDFromContext(ctx), requestID)
		if err := as.RecordAudit(ctx, store.AuditEntry{
			RequestID: reqID,
			Actor:     executil.FirstNonEmpty(agentName, "system"),
			Action:    "session.rotate",
			Target:    sessionKey,
			Status:    "rotated",
			Summary: fmt.Sprintf("rotated session_id=%s on instructions_hash change (%s -> %s)",
				oldSessionID, shortHash(oldHash), shortHash(newHash)),
		}); err != nil {
			logger.Warn(ctx, "failed recording acp session rotation audit entry", zap.Error(err))
		}
	}
}

func (e *Executor) prepareSession(ctx context.Context, sessionKey, agentName, cwd, instructionsHash, requestID string) (preparedSession, error) {
	if sessionKey == "" || e.sessions == nil {
		return preparedSession{}, nil
	}
	existing, found, getErr := e.sessions.GetSession(ctx, sessionKey)
	if getErr != nil {
		return preparedSession{}, getErr
	}
	if !found {
		return preparedSession{}, nil
	}
	ttl := e.cfg.SessionTTLDuration()
	expired := false
	if ts, parseErr := time.Parse(time.RFC3339, existing.UpdatedAt); parseErr == nil {
		if ttl > 0 && time.Since(ts) > ttl {
			expired = true
		}
	}
	cwdChanged := !sessionMatchesRepo(ctx, existing.CWD, cwd)
	instructionsChanged := existing.InstructionsHash != "" && instructionsHash != "" && existing.InstructionsHash != instructionsHash
	if expired || cwdChanged || instructionsChanged {
		_ = e.sessions.DeleteSession(ctx, sessionKey)
		var rotatedFromID string
		if !expired && !cwdChanged && instructionsChanged {
			rotatedFromID = existing.SessionID
			e.recordSessionRotation(ctx, sessionKey, agentName, requestID, existing.SessionID, existing.InstructionsHash, instructionsHash)
		}
		return preparedSession{rotatedFromID: rotatedFromID}, nil
	}
	return preparedSession{resumeID: existing.SessionID}, nil
}

func resolveMainCheckout(ctx context.Context, cwd string, meta map[string]string) string {
	if meta != nil {
		if mc := strings.TrimSpace(meta[sdk.MetaKeyMainCheckout]); mc != "" {
			if strings.TrimSpace(meta[sdk.MetaKeyRemoteNode]) != "" {
				return mc
			}
			if resolved := gitutil.ResolveMainCheckout(ctx, mc); resolved != "" {
				return resolved
			}
			return mc
		}
	}
	return gitutil.ResolveMainCheckout(ctx, cwd)
}

func sessionMatchesRepo(ctx context.Context, existingCWD, currentRepo string) bool {
	prev := strings.TrimSpace(existingCWD)
	curr := strings.TrimSpace(currentRepo)
	if prev == "" || curr == "" {
		return true
	}
	if prev == curr {
		return true
	}
	resolvedPrev := gitutil.ResolveMainCheckout(ctx, prev)
	return resolvedPrev != "" && resolvedPrev == curr
}

func (e *Executor) resolveCWD(reqCWD string) string {
	if s := strings.TrimSpace(reqCWD); s != "" {
		return s
	}
	if s := strings.TrimSpace(e.cfg.CWD); s != "" {
		return s
	}
	if s := strings.TrimSpace(e.workspaceRoot); s != "" {
		return s
	}
	if wd, err := os.Getwd(); err == nil {
		return wd
	}
	return "."
}

func (e *Executor) withTimeout(ctx context.Context) (context.Context, context.CancelFunc) {
	timeout := e.cfg.TimeoutDuration()
	if deadline, ok := ctx.Deadline(); ok && time.Until(deadline) <= timeout {
		return ctx, func() {}
	}
	return context.WithTimeout(ctx, timeout)
}

func (e *Executor) ensureBoundTask(ctx context.Context, req sdk.DispatchRequest) (string, sdk.DispatchRequest, error) {
	taskID := ""
	if req.Metadata != nil {
		taskID = strings.TrimSpace(req.Metadata[sdk.MetaKeyTaskID])
	}
	if taskID == "" && e.sessions != nil {
		if ts, ok := e.sessions.(store.TaskStore); ok && !store.IsNil(ts) {
			title := deriveTaskTitle(req)
			created, err := ts.CreateTask(
				ctx,
				title,
				executil.FirstNonEmpty(req.AgentName, defaultSegment),
				store.TaskStatusInProgress,
				executil.FirstNonEmpty(req.Channel, "cli"),
				"",
				strings.TrimSpace(req.RequestID),
			)
			if err != nil {
				return "", req, err
			}
			taskID = created.ID
			cloned := make(map[string]string, len(req.Metadata)+1)
			for k, v := range req.Metadata {
				cloned[k] = v
			}
			cloned[sdk.MetaKeyTaskID] = taskID
			req.Metadata = cloned
		}
	}
	return taskID, req, nil
}

func deriveTaskTitle(req sdk.DispatchRequest) string {
	raw := executil.FirstNonEmpty(req.UntrustedContent, req.RenderedPrompt)
	for _, line := range strings.Split(strings.ReplaceAll(raw, "\r\n", "\n"), "\n") {
		trimmed := strings.TrimSpace(line)
		if trimmed == "" || strings.HasPrefix(trimmed, "```") {
			continue
		}
		runes := []rune(trimmed)
		if len(runes) > 96 {
			return string(runes[:96])
		}
		return trimmed
	}
	return "Agent dispatch: " + executil.FirstNonEmpty(req.AgentName, defaultSegment)
}

func acpStrippedEnvKeys() []string {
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
		StripKeys:    acpStrippedEnvKeys(),
		WorkerBinDir: workerBinDir,
		OutboxToken:  outboxToken,
	})
	return sanitized
}

func (e *Executor) mintCallerToken(agentName, taskID string) (string, error) {
	e.mu.Lock()
	minter := e.callerTokenMinter
	e.mu.Unlock()
	if minter != nil {
		return minter(agentName, taskID)
	}
	return "", nil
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
