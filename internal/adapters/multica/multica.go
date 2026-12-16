// Package multica implements XTwin's optional Multica CLI sdk.Executor,
// sdk.SessionOrchestrator, and sdk.WatchableTracker adapter.
package multica

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"strings"
	"sync"
	"time"
	"unicode"

	"github.com/double12gzh/xtwin/internal/config"
	"github.com/double12gzh/xtwin/internal/store"
	"github.com/double12gzh/xtwin/pkg/errcode"
	"github.com/double12gzh/xtwin/pkg/logger"
	"github.com/double12gzh/xtwin/pkg/sdk"
)

const (
	adapterName           = "multica"
	flagOutput            = "--output"
	outputJSON            = "json"
	flagProfile           = "--profile"
	flagWorkspaceID       = "--workspace-id"
	flagAllowExternalFile = "--allow-external-file"
	cmdAgent              = "agent"
	cmdProject            = "project"
	cmdIssue              = "issue"
	cmdComment            = "comment"
	cmdStatus             = "status"
	statusTodo            = "todo"
	statusBacklog         = "backlog"
	statusInReview        = "in_review"
	statusDone            = "done"
	statusCompleted       = "completed"
	statusCancelled       = store.ScheduledActionStatusCancelled
	defaultCLITimeout     = 60 * time.Second
)

// ExecFunc allows unit tests to stub Multica CLI invocations cleanly.
type ExecFunc func(ctx context.Context, bin string, args []string) (stdout, stderr string, err error)

// Executor dispatches XTwin requests as structured Multica Issues and implements
// sdk.Executor, sdk.SessionOrchestrator, sdk.WatchableTracker, and sdk.TargetedWatchableTracker.
type Executor struct {
	cfg                config.MulticaExecutorConfig
	execFn             ExecFunc
	dirOnce            sync.Once
	dir                *agentDirectory
	projDirOnce        sync.Once
	projDir            *projectDirectory
	limiterMu          sync.RWMutex
	limiter            sdk.SubprocessAcquireFunc
	closedMu           sync.RWMutex
	closedIDs          map[string]struct{}
	pollCacheMu        sync.Mutex
	polledFingerprints map[string]string
}

var (
	_ sdk.Executor                 = (*Executor)(nil)
	_ sdk.CapabilityExecutor       = (*Executor)(nil)
	_ sdk.SessionOrchestrator      = (*Executor)(nil)
	_ sdk.DraftTicketOrchestrator  = (*Executor)(nil)
	_ sdk.WatchableTracker         = (*Executor)(nil)
	_ sdk.TargetedWatchableTracker = (*Executor)(nil)
)

// New constructs a Multica Executor from workspace configuration.
func New(cfg config.MulticaExecutorConfig) *Executor {
	if strings.TrimSpace(cfg.CLIBin) == "" {
		cfg.CLIBin = adapterName
	}
	if strings.TrimSpace(cfg.DefaultStatus) == "" {
		cfg.DefaultStatus = statusTodo
	}
	return &Executor{
		cfg:                cfg,
		dir:                newAgentDirectory(defaultDirectoryTTL),
		projDir:            newProjectDirectory(defaultDirectoryTTL),
		closedIDs:          make(map[string]struct{}),
		polledFingerprints: make(map[string]string),
	}
}

// SetSubprocessLimiter configures a fallback OS subprocess slot limiter used when ctx carries none.
func (e *Executor) SetSubprocessLimiter(fn sdk.SubprocessAcquireFunc) {
	if e == nil {
		return
	}
	e.limiterMu.Lock()
	e.limiter = fn
	e.limiterMu.Unlock()
}

// SetDirectoryTTL configures the in-memory agent and project directory cache TTL.
func (e *Executor) SetDirectoryTTL(ttl time.Duration) {
	if e == nil {
		return
	}
	e.ensureDirectory().setTTL(ttl)
	e.ensureProjectDirectory().setTTL(ttl)
}

func (e *Executor) withFallbackLimiter(ctx context.Context) context.Context {
	if e == nil || sdk.SubprocessLimiterFromContext(ctx) != nil {
		return ctx
	}
	e.limiterMu.RLock()
	fn := e.limiter
	e.limiterMu.RUnlock()
	if fn != nil {
		return sdk.WithSubprocessLimiter(ctx, fn)
	}
	return ctx
}

// Name returns "multica".
func (e *Executor) Name() string { return adapterName }

// Capabilities declares the runtime capabilities supported by the Multica Executor.
func (e *Executor) Capabilities() sdk.ExecutorCapabilities {
	return sdk.ExecutorCapabilities{
		RequiresSubprocess: true,
		AsyncDispatch:      true,
	}
}

// Execute resolves the target agent UUID before any write, creates a Multica Issue carrying
// the fenced Markdown prompt, and returns an AsyncPending dispatch result with ExternalID.
func (e *Executor) Execute(ctx context.Context, req sdk.DispatchRequest) (sdk.DispatchResult, error) {
	start := time.Now()
	projectRef, targetAgentRef, handoffTarget := resolveOrchestratorTarget(req, e.cfg.ProjectID)

	assigneeUUID, dirErr := e.ResolveAgentID(ctx, targetAgentRef)
	if dirErr != nil {
		return sdk.DispatchResult{}, dirErr
	}
	projectID := ""
	if projectRef != "" {
		resolvedProj, projErr := e.ResolveProjectID(ctx, projectRef)
		if projErr != nil {
			return sdk.DispatchResult{}, projErr
		}
		projectID = resolvedProj
	}

	title := strings.TrimSpace(req.Metadata["title"])
	if title == "" {
		title = fmt.Sprintf("[%s] %s", req.AgentName, TruncateTitle(req.UntrustedContent, 72))
	}
	status := strings.TrimSpace(req.Metadata["status"])
	if !isValidMulticaStatus(status) {
		status = e.cfg.DefaultStatus
	}

	tmpPath, tmpErr := writeTempMarkdown("xtwin-multica-*.md", req.RenderedPrompt)
	if tmpErr != nil {
		return sdk.DispatchResult{}, tmpErr
	}
	defer func() { _ = os.Remove(tmpPath) }()

	args := []string{
		cmdIssue, "create",
		"--title", title,
		"--description-file", tmpPath,
		flagAllowExternalFile,
		"--status", status,
		"--assignee-id", assigneeUUID,
	}
	if projectID != "" {
		args = append(args, "--project", projectID)
	}
	args = e.appendScopeFlags(args)
	args = append(args, flagOutput, outputJSON)

	stdout, stderr, err := e.runCLI(ctx, args)
	if err != nil {
		detail := cliErrorDetail(stdout, stderr, err)
		return sdk.DispatchResult{}, errcode.ErrExecutorFailed.
			WithMsg(fmt.Sprintf("multica issue create failed: %s", detail)).
			WithHint("verify multica daemon is running and executors.multica workspace_id/profile are valid").
			Wrap(err)
	}

	issueID, identifier, issueURL, parseErr := e.parseCreatedIssueOutput(stdout)
	if parseErr != nil {
		return sdk.DispatchResult{}, parseErr
	}

	meta := map[string]string{
		"issue_id":    issueID,
		"identifier":  identifier,
		"assignee_id": assigneeUUID,
	}
	if projectID != "" {
		meta["project_id"] = projectID
	}
	if issueURL != "" {
		meta["issue_url"] = issueURL
	}
	if handoffTarget != "" {
		meta[sdk.MetaKeyHandoffTarget] = handoffTarget
	}

	return sdk.DispatchResult{
		Executor:     e.Name(),
		AgentName:    req.AgentName,
		Output:       fmt.Sprintf("dispatched Multica issue %s (%s)", identifier, title),
		ExternalID:   identifier,
		AsyncPending: true,
		Metadata:     meta,
		DurationMS:   time.Since(start).Milliseconds(),
	}, nil
}

// CreateDraftTicket creates an unassigned Multica issue (default status `backlog`) without
// waking an agent yet, returning the created issue identifier and URL for later handoff.
func (e *Executor) CreateDraftTicket(ctx context.Context, req sdk.DraftTicketRequest) (sdk.DraftTicketResult, error) {
	start := time.Now()
	projectRef, _, _ := resolveOrchestratorTarget(sdk.DispatchRequest{
		AgentName: req.AgentName,
		Metadata:  req.Metadata,
	}, e.cfg.ProjectID)
	projectID := ""
	if projectRef != "" {
		resolvedProj, projErr := e.ResolveProjectID(ctx, projectRef)
		if projErr != nil {
			return sdk.DraftTicketResult{}, projErr
		}
		projectID = resolvedProj
	}

	title := strings.TrimSpace(firstNonEmpty(req.Title, req.Metadata["title"]))
	if title == "" {
		title = fmt.Sprintf("[%s] %s", firstNonEmpty(req.AgentName, "draft"), TruncateTitle(req.UntrustedContent, 72))
	}
	status := strings.TrimSpace(req.Status)
	if !isValidMulticaStatus(status) {
		status = statusBacklog
	}
	body := req.RenderedPrompt
	if strings.TrimSpace(body) == "" {
		body = req.UntrustedContent
	}

	tmpPath, tmpErr := writeTempMarkdown("xtwin-multica-draft-*.md", body)
	if tmpErr != nil {
		return sdk.DraftTicketResult{}, tmpErr
	}
	defer func() { _ = os.Remove(tmpPath) }()

	args := []string{
		cmdIssue, "create",
		"--title", title,
		"--description-file", tmpPath,
		flagAllowExternalFile,
		"--status", status,
	}
	if projectID != "" {
		args = append(args, "--project", projectID)
	}
	args = e.appendScopeFlags(args)
	args = append(args, flagOutput, outputJSON)

	stdout, stderr, err := e.runCLI(ctx, args)
	if err != nil {
		detail := cliErrorDetail(stdout, stderr, err)
		return sdk.DraftTicketResult{}, errcode.ErrExecutorFailed.
			WithMsg(fmt.Sprintf("multica draft issue create failed: %s", detail)).
			WithHint("verify multica daemon is running and executors.multica workspace_id/profile are valid").
			Wrap(err)
	}

	issueID, identifier, issueURL, parseErr := e.parseCreatedIssueOutput(stdout)
	if parseErr != nil {
		return sdk.DraftTicketResult{}, parseErr
	}

	meta := map[string]string{
		"issue_id":   issueID,
		"identifier": identifier,
	}
	if projectID != "" {
		meta["project_id"] = projectID
	}
	if issueURL != "" {
		meta["issue_url"] = issueURL
	}

	return sdk.DraftTicketResult{
		Executor:   e.Name(),
		ExternalID: identifier,
		URL:        issueURL,
		Status:     status,
		Metadata:   meta,
		DurationMS: time.Since(start).Milliseconds(),
	}, nil
}

func (e *Executor) parseCreatedIssueOutput(stdout string) (issueID, identifier, issueURL string, err error) {
	var parsed map[string]any
	if jErr := json.Unmarshal([]byte(strings.TrimSpace(stdout)), &parsed); jErr != nil {
		return "", "", "", errcode.ErrExecutorFailed.WithMsg("failed parsing multica JSON output").Wrap(jErr)
	}
	if inner, ok := parsed["issue"].(map[string]any); ok {
		parsed = inner
	}
	issueID = mapString(parsed, "id")
	identifier = mapString(parsed, "identifier")
	if identifier == "" {
		identifier = issueID
	}
	issueURL = mapString(parsed, "url", "issue_url")
	if issueURL == "" && e.cfg.WorkspaceSlug != "" && issueID != "" {
		issueURL = fmt.Sprintf("https://multica.ai/%s/issues/%s", e.cfg.WorkspaceSlug, issueID)
	}
	return issueID, identifier, issueURL, nil
}

// AppendFollowup posts fenced follow-up context as a Multica issue comment via
// `multica issue comment add --allow-external-file` and sets status `todo` when req.Wake is true.
func (e *Executor) AppendFollowup(ctx context.Context, req sdk.FollowupRequest) (sdk.FollowupResult, error) {
	start := time.Now()
	extID := strings.TrimSpace(req.ExternalID)
	if extID == "" {
		return sdk.FollowupResult{}, preWriteRejectErr(
			"external_id is required for multica AppendFollowup",
			"ensure the dispatched task recorded its Multica issue identifier or UUID",
			nil,
		)
	}
	if strings.TrimSpace(req.Content) == "" {
		return sdk.FollowupResult{}, preWriteRejectErr(
			"followup content is required",
			"provide non-empty fenced follow-up text",
			nil,
		)
	}

	tmpPath, tmpErr := writeTempMarkdown("xtwin-multica-followup-*.md", req.Content)
	if tmpErr != nil {
		return sdk.FollowupResult{}, tmpErr
	}
	defer func() { _ = os.Remove(tmpPath) }()

	commentArgs := []string{
		cmdIssue, cmdComment, "add", extID,
		"--content-file", tmpPath,
		flagAllowExternalFile,
	}
	commentArgs = e.appendScopeFlags(commentArgs)
	commentArgs = append(commentArgs, flagOutput, outputJSON)

	stdout, stderr, err := e.runCLI(ctx, commentArgs)
	if err != nil {
		detail := cliErrorDetail(stdout, stderr, err)
		return sdk.FollowupResult{}, errcode.ErrExecutorFailed.
			WithMsg(fmt.Sprintf("multica issue comment add failed: %s", detail)).
			Wrap(err)
	}

	resStatus := "commented"
	woke := false
	if req.Wake {
		wakeArgs := []string{cmdIssue, cmdStatus, extID, statusTodo}
		wakeArgs = e.appendScopeFlags(wakeArgs)
		wakeArgs = append(wakeArgs, flagOutput, outputJSON)
		wOut, wErrOut, wErr := e.runCLI(ctx, wakeArgs)
		if wErr != nil {
			detail := cliErrorDetail(wOut, wErrOut, wErr)
			return sdk.FollowupResult{}, errcode.ErrExecutorFailed.
				WithMsg(fmt.Sprintf("multica issue wake status todo failed: %s", detail)).
				Wrap(wErr)
		}
		resStatus = statusTodo
		woke = true
	}

	return sdk.FollowupResult{
		ExternalID: extID,
		Status:     resStatus,
		Output:     fmt.Sprintf("appended follow-up comment to %s (woke=%v)", extID, woke),
		Woke:       woke,
		Metadata: map[string]string{
			sdk.MetaKeyExternalID: extID,
		},
		DurationMS: time.Since(start).Milliseconds(),
	}, nil
}

// HandoffTask resolves the target agent UUID before any write, assigns the Multica issue,
// updates `flow_record` metadata, posts a handoff comment, and wakes the target agent.
func (e *Executor) HandoffTask(ctx context.Context, req sdk.HandoffRequest) (sdk.HandoffResult, error) {
	start := time.Now()
	extID := strings.TrimSpace(req.ExternalID)
	if extID == "" {
		return sdk.HandoffResult{}, preWriteRejectErr(
			"external_id is required for multica HandoffTask",
			"ensure the task carries a valid Multica issue identifier or UUID",
			nil,
		)
	}
	toAgent := strings.TrimSpace(req.ToAgent)
	if toAgent == "" {
		return sdk.HandoffResult{}, preWriteRejectErr(
			"to_agent is required for multica HandoffTask",
			"specify a target agent name, role_key, or UUID",
			nil,
		)
	}

	targetUUID, dirErr := e.ResolveAgentID(ctx, toAgent)
	if dirErr != nil {
		_, fallbackRef, _ := resolveOrchestratorTarget(sdk.DispatchRequest{
			AgentName: toAgent,
			Metadata:  req.Metadata,
		}, e.cfg.ProjectID)
		if fallbackRef != "" && !strings.EqualFold(fallbackRef, toAgent) {
			if resolvedID, fbErr := e.ResolveAgentID(ctx, fallbackRef); fbErr == nil {
				targetUUID = resolvedID
				dirErr = nil
			}
		}
		if dirErr != nil {
			return sdk.HandoffResult{}, dirErr
		}
	}

	assignArgs := []string{cmdIssue, "assign", extID, "--to-id", targetUUID}
	assignArgs = e.appendScopeFlags(assignArgs)
	assignArgs = append(assignArgs, flagOutput, outputJSON)
	if stdout, stderr, err := e.runCLI(ctx, assignArgs); err != nil {
		detail := cliErrorDetail(stdout, stderr, err)
		return sdk.HandoffResult{}, errcode.ErrExecutorFailed.
			WithMsg(fmt.Sprintf("multica issue assign failed: %s", detail)).
			Wrap(err)
	}

	flowRecordJSON, recErr := buildHandoffFlowRecord(req, targetUUID, e.ensureDirectory().now().UTC())
	if recErr != nil {
		return sdk.HandoffResult{}, errcode.ErrInternal.WithMsg("failed building handoff flow_record").Wrap(recErr)
	}
	metaArgs := []string{
		cmdIssue, "metadata", "set", extID,
		"--key", "flow_record",
		"--value", flowRecordJSON,
		"--type", "string",
	}
	metaArgs = e.appendScopeFlags(metaArgs)
	metaArgs = append(metaArgs, flagOutput, outputJSON)
	if stdout, stderr, err := e.runCLI(ctx, metaArgs); err != nil {
		detail := cliErrorDetail(stdout, stderr, err)
		return sdk.HandoffResult{}, errcode.ErrExecutorFailed.
			WithMsg(fmt.Sprintf("multica flow_record metadata update failed: %s", detail)).
			Wrap(err)
	}

	commentText := formatHandoffComment(req, targetUUID)
	tmpPath, tmpErr := writeTempMarkdown("xtwin-multica-handoff-*.md", commentText)
	if tmpErr != nil {
		return sdk.HandoffResult{}, tmpErr
	}
	defer func() { _ = os.Remove(tmpPath) }()

	commentArgs := []string{
		cmdIssue, cmdComment, "add", extID,
		"--content-file", tmpPath,
		flagAllowExternalFile,
	}
	commentArgs = e.appendScopeFlags(commentArgs)
	commentArgs = append(commentArgs, flagOutput, outputJSON)
	if stdout, stderr, err := e.runCLI(ctx, commentArgs); err != nil {
		detail := cliErrorDetail(stdout, stderr, err)
		return sdk.HandoffResult{}, errcode.ErrExecutorFailed.
			WithMsg(fmt.Sprintf("multica handoff comment failed: %s", detail)).
			Wrap(err)
	}

	status := "assigned"
	if req.Wake {
		wakeArgs := []string{cmdIssue, cmdStatus, extID, statusTodo}
		wakeArgs = e.appendScopeFlags(wakeArgs)
		wakeArgs = append(wakeArgs, flagOutput, outputJSON)
		if stdout, stderr, err := e.runCLI(ctx, wakeArgs); err != nil {
			detail := cliErrorDetail(stdout, stderr, err)
			return sdk.HandoffResult{}, errcode.ErrExecutorFailed.
				WithMsg(fmt.Sprintf("multica handoff wake status todo failed: %s", detail)).
				Wrap(err)
		}
		status = statusTodo
	}

	return sdk.HandoffResult{
		ExternalID: extID,
		ToAgent:    toAgent,
		Status:     status,
		Output:     fmt.Sprintf("handed off Multica issue %s to %s (%s)", extID, toAgent, targetUUID),
		Metadata: map[string]string{
			sdk.MetaKeyExternalID: extID,
			"assignee_id":         targetUUID,
			"flow_record":         flowRecordJSON,
		},
		DurationMS: time.Since(start).Milliseconds(),
	}, nil
}

// Health verifies Multica CLI availability and workspace configuration.
func (e *Executor) Health(_ context.Context) sdk.HealthReport {
	if e.execFn == nil {
		if _, err := exec.LookPath(e.cfg.CLIBin); err != nil {
			return sdk.HealthReport{
				Name:       e.Name(),
				Kind:       string(sdk.PluginKindExecutor),
				State:      sdk.HealthDanger,
				Detail:     fmt.Sprintf("multica binary %q not found", e.cfg.CLIBin),
				ActionHint: "install Multica or set executors.multica.cli_bin in config.yaml",
			}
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

func (e *Executor) appendScopeFlags(args []string) []string {
	if strings.TrimSpace(e.cfg.Profile) != "" {
		args = append(args, flagProfile, strings.TrimSpace(e.cfg.Profile))
	}
	if strings.TrimSpace(e.cfg.WorkspaceID) != "" {
		args = append(args, flagWorkspaceID, strings.TrimSpace(e.cfg.WorkspaceID))
	}
	return args
}

func (e *Executor) runCLI(ctx context.Context, args []string) (string, string, error) {
	ctx = e.withFallbackLimiter(ctx)
	if _, hasDeadline := ctx.Deadline(); !hasDeadline {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, defaultCLITimeout)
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

func writeTempMarkdown(pattern, content string) (string, error) {
	tmpFile, tmpErr := os.CreateTemp("", pattern)
	if tmpErr != nil {
		return "", errcode.ErrInternal.WithMsg("failed creating multica markdown temp file").Wrap(tmpErr)
	}
	tmpPath := tmpFile.Name()
	if _, wErr := tmpFile.WriteString(content); wErr != nil {
		_ = tmpFile.Close()
		_ = os.Remove(tmpPath)
		return "", errcode.ErrInternal.WithMsg("failed writing multica markdown temp file").Wrap(wErr)
	}
	if cErr := tmpFile.Close(); cErr != nil {
		_ = os.Remove(tmpPath)
		return "", errcode.ErrInternal.WithMsg("failed closing multica markdown temp file").Wrap(cErr)
	}
	return tmpPath, nil
}

func cliErrorDetail(stdout, stderr string, err error) string {
	detail := logger.RedactSecrets(strings.TrimSpace(stderr))
	if detail == "" {
		detail = logger.RedactSecrets(strings.TrimSpace(stdout))
	}
	if detail == "" && err != nil {
		detail = logger.RedactSecrets(err.Error())
	}
	return detail
}

func resolveOrchestratorTarget(req sdk.DispatchRequest, fallbackProjectID string) (projectID, agentRef, handoffTarget string) {
	targetJSON := make(map[string]string)
	if req.Metadata != nil {
		if raw := strings.TrimSpace(req.Metadata[sdk.MetaKeyOrchestratorTarget]); raw != "" {
			var parsed map[string]any
			if json.Unmarshal([]byte(raw), &parsed) == nil {
				for k, v := range parsed {
					if s, ok := v.(string); ok {
						if clean := strings.TrimSpace(s); clean != "" {
							targetJSON[strings.TrimSpace(k)] = clean
						}
					}
				}
			}
		}
		projectID = firstNonEmpty(
			req.Metadata[sdk.MetaKeyOrchestratorTargetPrefix+"project_id"],
			req.Metadata[sdk.MetaKeyOrchestratorTargetPrefix+"project"],
			targetJSON["project_id"],
			targetJSON["project"],
			fallbackProjectID,
		)
		agentRef = firstNonEmpty(
			req.Metadata[sdk.MetaKeyOrchestratorTargetPrefix+"agent_id"],
			req.Metadata[sdk.MetaKeyOrchestratorTargetPrefix+"agent"],
			req.Metadata[sdk.MetaKeyOrchestratorTargetPrefix+"role_key"],
			targetJSON["agent_id"],
			targetJSON["agent"],
			targetJSON["role_key"],
			req.AgentName,
		)
		handoffTarget = firstNonEmpty(
			req.Metadata[sdk.MetaKeyHandoffTarget],
			req.Metadata[sdk.MetaKeyOrchestratorTargetPrefix+sdk.MetaKeyHandoffTarget],
			targetJSON[sdk.MetaKeyHandoffTarget],
		)
		return projectID, agentRef, handoffTarget
	}
	return strings.TrimSpace(fallbackProjectID), strings.TrimSpace(req.AgentName), ""
}

func buildHandoffFlowRecord(req sdk.HandoffRequest, targetUUID string, now time.Time) (string, error) {
	md := map[string]string{
		"flow_state":             "fixing",
		"flow_version":           "1",
		"flow_hops":              "1",
		"flow_handoff_from":      strings.TrimSpace(req.FromAgent),
		"flow_handoff_to":        strings.TrimSpace(req.ToAgent),
		"flow_handoff_target_id": strings.TrimSpace(targetUUID),
		"flow_updated_at":        now.Format(time.RFC3339),
	}
	if role := strings.TrimSpace(req.Role); role != "" {
		md["handoff_role"] = role
	}
	if taskID := strings.TrimSpace(req.TaskID); taskID != "" {
		md["xtwin_task_id"] = taskID
	}
	envelope := map[string]any{
		"schema":   1,
		"metadata": md,
	}
	raw, err := json.Marshal(envelope)
	if err != nil {
		return "", err
	}
	return string(raw), nil
}

func formatHandoffComment(req sdk.HandoffRequest, targetUUID string) string {
	var b strings.Builder
	b.WriteString("## Handoff\n")
	if from := strings.TrimSpace(req.FromAgent); from != "" {
		b.WriteString("- From: ")
		b.WriteString(from)
		b.WriteByte('\n')
	}
	b.WriteString("- To: ")
	b.WriteString(strings.TrimSpace(req.ToAgent))
	b.WriteString(" (`")
	b.WriteString(targetUUID)
	b.WriteString("`)\n")
	if role := strings.TrimSpace(req.Role); role != "" {
		b.WriteString("- Role: ")
		b.WriteString(role)
		b.WriteByte('\n')
	}
	if summary := strings.TrimSpace(req.Summary); summary != "" {
		b.WriteString("\n### Context\n")
		b.WriteString(summary)
		b.WriteByte('\n')
	}
	return b.String()
}

func firstNonEmpty(values ...string) string {
	for _, v := range values {
		if clean := strings.TrimSpace(v); clean != "" {
			return clean
		}
	}
	return ""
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

func isValidMulticaStatus(s string) bool {
	if s == "" || len(s) > 32 {
		return false
	}
	for i := 0; i < len(s); i++ {
		c := s[i]
		if !((c >= 'a' && c <= 'z') || (c >= '0' && c <= '9') || c == '_') {
			return false
		}
	}
	return true
}
