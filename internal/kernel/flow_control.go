package kernel

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"go.uber.org/zap"

	"github.com/double12gzh/xtwin/internal/config"
	"github.com/double12gzh/xtwin/internal/gitutil"
	"github.com/double12gzh/xtwin/internal/kernel/guard"
	"github.com/double12gzh/xtwin/internal/kernel/intake"
	"github.com/double12gzh/xtwin/internal/store"
	"github.com/double12gzh/xtwin/pkg/errcode"
	"github.com/double12gzh/xtwin/pkg/logger"
	"github.com/double12gzh/xtwin/pkg/sdk"
)

func (e *Engine) handleControlWorkflowAction(ctx context.Context, ev sdk.Event, route intake.RouteResult, start time.Time, replyPrefix string) (store.GateState, string, error) {
	if !e.isOwnerDMWorkflowAuthorized(ctx, ev, route.Action) {
		e.recordAudit(ctx, ev.ActorID, "control."+route.Action, guard.NonEmpty(ev.ThreadID, "channel"), "denied", "owner DM required", time.Since(start).Milliseconds())
		return store.GateState{}, "", errcode.ErrUnauthorized.WithMsg(fmt.Sprintf("/%s is restricted to owner DM or trusted CLI/Web control plane", route.Action))
	}
	if e.store == nil {
		return store.GateState{}, "", errcode.ErrConfigInvalid.WithMsg("workspace store is required for workflow commands")
	}

	switch route.Action {
	case intake.ActionFix:
		return e.handleControlFix(ctx, ev, route, start, replyPrefix)
	case intake.ActionHandoff:
		return e.handleControlHandoff(ctx, ev, route, start, replyPrefix)
	case intake.ActionDeploy:
		return e.handleControlOpsAction(ctx, ev, route, start, replyPrefix, false)
	case intake.ActionRollback:
		return e.handleControlOpsAction(ctx, ev, route, start, replyPrefix, true)
	case intake.ActionFlow:
		return e.handleControlFlow(ctx, ev, route, start, replyPrefix)
	default:
		return store.GateState{}, "", errcode.ErrParamInvalid.WithMsg("unsupported workflow action " + route.Action)
	}
}

func (e *Engine) isOwnerDMWorkflowAuthorized(ctx context.Context, ev sdk.Event, action string) bool {
	if IsTrustedControlPlane(ctx) && strings.TrimSpace(ev.ActorID) != "" &&
		(ev.Channel == guard.ControlChannelWeb || ev.Channel == guard.ControlChannelCLI) {
		return true
	}
	if !intake.IsDirectMessageEvent(ev) {
		return false
	}
	if !e.Radar().IsConfiguredOwner(ev.ActorID) {
		return false
	}
	return e.isControlAuthorized(ctx, ev, action)
}

func parseReposAndNote(tokens []string, cfg *config.Config) (repos []string, note string, err error) {
	noteTokens := make([]string, 0, len(tokens))
	for i := 0; i < len(tokens); i++ {
		tok := strings.TrimSpace(tokens[i])
		switch {
		case tok == "--repos":
			if i+1 >= len(tokens) {
				return nil, "", errcode.ErrParamInvalid.WithMsg("--repos requires a comma-separated list of repository names")
			}
			i++
			for _, r := range strings.Split(tokens[i], ",") {
				if clean := strings.TrimSpace(r); clean != "" {
					repos = append(repos, clean)
				}
			}
		case strings.HasPrefix(tok, "--repos="):
			raw := strings.TrimPrefix(tok, "--repos=")
			for _, r := range strings.Split(raw, ",") {
				if clean := strings.TrimSpace(r); clean != "" {
					repos = append(repos, clean)
				}
			}
		default:
			noteTokens = append(noteTokens, tok)
		}
	}
	if cfg != nil && len(cfg.Repos) > 0 && len(repos) > 0 {
		for _, repo := range repos {
			if _, ok := cfg.Repos[repo]; !ok {
				return nil, "", errcode.ErrParamInvalid.WithMsg(fmt.Sprintf("unknown repo %q in workspace repos config", repo))
			}
		}
	}
	return repos, strings.TrimSpace(strings.Join(noteTokens, " ")), nil
}

func (e *Engine) findTaskByIDOrExternal(ctx context.Context, ref string) (store.Task, bool) {
	trimmed := strings.TrimSpace(ref)
	if trimmed == "" || e.store == nil {
		return store.Task{}, false
	}
	if t, err := e.store.GetTask(ctx, trimmed); err == nil {
		return t, true
	}
	tasks, err := e.store.ListTasks(ctx, 200)
	if err != nil {
		return store.Task{}, false
	}
	for _, t := range tasks {
		if strings.EqualFold(strings.TrimSpace(t.ExternalID), trimmed) ||
			strings.EqualFold(strings.TrimSpace(t.SourceRef), trimmed) {
			return t, true
		}
	}
	return store.Task{}, false
}

func (e *Engine) resolveCoderAgent(cfg *config.Config, baseAgent string) (string, config.AgentConfig) {
	if cfg != nil && baseAgent != "" {
		if agCfg, ok := guard.LookupAgentConfigCaseInsensitive(cfg.Agents, baseAgent); ok {
			if target := strings.TrimSpace(agCfg.DecisionCodeTarget); target != "" {
				resolved, _ := guard.LookupAgentConfigCaseInsensitive(cfg.Agents, target)
				return target, resolved
			}
		}
	}
	if e.router != nil {
		for _, alias := range []string{"coder", "dev", "engineer"} {
			if name, _, ok := e.router.ResolveAgentAlias(alias); ok {
				var agCfg config.AgentConfig
				if cfg != nil {
					agCfg, _ = guard.LookupAgentConfigCaseInsensitive(cfg.Agents, name)
				}
				return name, agCfg
			}
		}
	}
	if cfg != nil {
		for name, agCfg := range cfg.Agents {
			if agCfg.IsolateWorktree {
				return name, agCfg
			}
		}
		def := strings.TrimSpace(cfg.Roles.Default)
		agCfg, _ := guard.LookupAgentConfigCaseInsensitive(cfg.Agents, def)
		return def, agCfg
	}
	return "", config.AgentConfig{}
}

func (e *Engine) handleControlFix(ctx context.Context, ev sdk.Event, route intake.RouteResult, start time.Time, replyPrefix string) (store.GateState, string, error) {
	fields := strings.Fields(route.Body)
	if len(fields) == 0 {
		return store.GateState{}, "", errcode.ErrParamInvalid.WithMsg("usage: /fix <task-or-ext-id> [--repos r1,r2] [note]")
	}
	targetRef := fields[0]
	cfg := e.currentConfig()
	repos, note, err := parseReposAndNote(fields[1:], cfg)
	if err != nil {
		return store.GateState{}, "", err
	}

	task, foundTask := e.findTaskByIDOrExternal(ctx, targetRef)
	coderAgent, coderCfg := e.resolveCoderAgent(cfg, task.AgentName)
	if coderAgent == "" {
		return store.GateState{}, "", errcode.ErrConfigInvalid.WithMsg("no target coding agent configured for /fix")
	}

	var owners []string
	maxHops := 8
	if cfg != nil {
		owners = cfg.Gate.OwnerIDs
		maxHops = cfg.Gate.EffectiveMaxHandoffHops()
	}
	if !guard.IsActorAllowedForCodeFix(ev, coderCfg.CodeFixAllowlist, owners) {
		e.recordAudit(ctx, ev.ActorID, "flow.fix_denied", targetRef, "denied", "actor not in code_fix_allowlist", time.Since(start).Milliseconds())
		return store.GateState{}, "", errcode.ErrUnauthorized.WithMsg(fmt.Sprintf("actor %q is not in code_fix_allowlist for %q", ev.ActorID, coderAgent))
	}

	gate, err := e.store.GetGateState(ctx)
	if err != nil {
		return store.GateState{}, "", err
	}
	summary := guard.NonEmpty(note, fmt.Sprintf("Owner requested /fix for %s", targetRef))
	meta := map[string]string{
		guard.MetaKeyIntent: guard.IntentCodeFix,
		"isolate_worktree":  "true",
		"fix_requested_by":  ev.ActorID,
		"fix_target_ref":    targetRef,
	}
	if len(repos) > 0 {
		meta["repos"] = strings.Join(repos, ",")
	}

	if foundTask && !store.IsTerminalTaskStatus(task.Status) && !strings.EqualFold(gate.Mode, config.GateAllManual) {
		updated, hErr := e.store.HandoffTask(ctx, store.TaskHandoffRequest{
			TaskID:     task.ID,
			ActorAgent: guard.NonEmpty(task.AgentName, coderAgent),
			ToAgent:    coderAgent,
			Role:       "implement",
			Summary:    summary,
			MaxHops:    maxHops,
		})
		if hErr != nil {
			return store.GateState{}, "", hErr
		}
		if orch := e.resolveOrchestratorExecutor(); orch != nil && strings.TrimSpace(task.ExternalID) != "" {
			if _, extErr := orch.HandoffTask(ctx, sdk.HandoffRequest{
				TaskID:     task.ID,
				ExternalID: task.ExternalID,
				FromAgent:  task.AgentName,
				ToAgent:    coderAgent,
				Role:       "implement",
				Summary:    summary,
				Metadata:   meta,
			}); extErr != nil {
				logger.Warn(ctx, "external orchestrator handoff failed on /fix (non-fatal)",
					zap.Error(extErr))
			}
		}
		e.recordAudit(ctx, ev.ActorID, "flow.fix", updated.ID, "ok", fmt.Sprintf("coder=%s repos=%s", coderAgent, strings.Join(repos, ",")), time.Since(start).Milliseconds())
		return gate, fmt.Sprintf("%s /fix handed off task %s -> %s (worktree=isolated, hops=%d)", replyPrefix, updated.ID, coderAgent, updated.HopCount), nil
	}

	repoJoined := strings.Join(repos, ",")
	if foundTask {
		meta[sdk.MetaKeyTaskID] = task.ID
		if task.ExternalID != "" {
			meta[sdk.MetaKeyExternalID] = task.ExternalID
		}
	}
	payload := ApprovalPayload{
		TaskID:   task.ID,
		Repo:     repoJoined,
		Prompt:   fmt.Sprintf("/fix %s --repos %s\n%s", targetRef, repoJoined, summary),
		Metadata: meta,
	}
	dmThread := guard.NonEmpty(e.Radar().ResolveOwnerDMThread(ctx, ev.Channel), ev.ThreadID)
	apr, reqErr := e.RequestApproval(ctx, store.ApprovalKindTaskDispatch, coderAgent, fmt.Sprintf("Code fix %s -> %s", targetRef, coderAgent), payload, ev.Channel, dmThread)
	if reqErr != nil {
		return store.GateState{}, "", reqErr
	}
	confirmURL := e.MintActionConfirmURL(apr)
	e.recordAudit(ctx, ev.ActorID, "flow.fix_queued", apr.ID, metricStatusPendingApproval, fmt.Sprintf("coder=%s ref=%s", coderAgent, targetRef), time.Since(start).Milliseconds())
	reply := fmt.Sprintf("%s /fix queued approval %s -> %s (repos=%s)", replyPrefix, apr.ID, coderAgent, guard.NonEmpty(repoJoined, "-"))
	if confirmURL != "" {
		reply += "\nConfirm: " + confirmURL
	}
	return gate, reply, nil
}

func (e *Engine) handleControlHandoff(ctx context.Context, ev sdk.Event, route intake.RouteResult, start time.Time, replyPrefix string) (store.GateState, string, error) {
	fields := strings.Fields(route.Body)
	if len(fields) < 2 {
		return store.GateState{}, "", errcode.ErrParamInvalid.WithMsg("usage: /handoff <task-or-ext-id> <role> [--repos r1,r2] [note]")
	}
	targetRef := fields[0]
	roleArg := fields[1]
	cfg := e.currentConfig()
	repos, note, err := parseReposAndNote(fields[2:], cfg)
	if err != nil {
		return store.GateState{}, "", err
	}

	toAgent := ""
	if e.router != nil {
		if resolved, _, ok := e.router.ResolveAgentAlias(roleArg); ok {
			toAgent = resolved
		} else if resolved, _, ok := e.router.ResolveAgent(roleArg); ok {
			toAgent = resolved
		}
	}
	if toAgent == "" {
		return store.GateState{}, "", errcode.ErrParamInvalid.WithMsg(fmt.Sprintf("unknown target role/agent %q", roleArg))
	}

	task, found := e.findTaskByIDOrExternal(ctx, targetRef)
	if !found {
		return store.GateState{}, "", errcode.ErrTaskNotFound.WithMsg(fmt.Sprintf("task %q not found", targetRef))
	}

	maxHops := 8
	if cfg != nil {
		maxHops = cfg.Gate.EffectiveMaxHandoffHops()
	}
	summary := guard.NonEmpty(note, fmt.Sprintf("Owner handoff to %s", toAgent))
	updated, hErr := e.store.HandoffTask(ctx, store.TaskHandoffRequest{
		TaskID:     task.ID,
		ActorAgent: guard.NonEmpty(task.AgentName, toAgent),
		ToAgent:    toAgent,
		Role:       "implement",
		Summary:    summary,
		MaxHops:    maxHops,
	})
	if hErr != nil {
		return store.GateState{}, "", hErr
	}
	if len(repos) > 0 {
		_, _ = e.store.UpdateTask(ctx, updated.ID, store.TaskPatch{Repo: strings.Join(repos, ",")})
	}
	if orch := e.resolveOrchestratorExecutor(); orch != nil && strings.TrimSpace(task.ExternalID) != "" {
		_, _ = orch.HandoffTask(ctx, sdk.HandoffRequest{
			TaskID:     task.ID,
			ExternalID: task.ExternalID,
			FromAgent:  task.AgentName,
			ToAgent:    toAgent,
			Role:       "implement",
			Summary:    summary,
		})
	}
	gate, _ := e.store.GetGateState(ctx)
	e.recordAudit(ctx, ev.ActorID, "flow.handoff", updated.ID, "ok", fmt.Sprintf("%s -> %s (hops=%d)", task.AgentName, toAgent, updated.HopCount), time.Since(start).Milliseconds())
	return gate, fmt.Sprintf("%s handed off %s: %s -> %s (hops=%d/%d)", replyPrefix, updated.ID, guard.NonEmpty(task.AgentName, "-"), toAgent, updated.HopCount, maxHops), nil
}

func (e *Engine) handleControlOpsAction(ctx context.Context, ev sdk.Event, route intake.RouteResult, start time.Time, replyPrefix string, isRollback bool) (store.GateState, string, error) {
	fields := strings.Fields(route.Body)
	if isRollback && len(fields) < 3 {
		return store.GateState{}, "", errcode.ErrParamInvalid.WithMsg("usage: /rollback <service> <env> <version>")
	}
	if !isRollback && len(fields) < 2 {
		return store.GateState{}, "", errcode.ErrParamInvalid.WithMsg("usage: /deploy <service> <env> [branch]")
	}
	service := fields[0]
	env := fields[1]
	versionOrBranch := ""
	if len(fields) >= 3 {
		versionOrBranch = fields[2]
	}

	cfg := e.currentConfig()
	var prodKWs, allowedEnvs []string
	if cfg != nil {
		prodKWs = cfg.EffectiveProdEnvKeywords()
		allowedEnvs = cfg.Gate.AllowedOpsEnvs
	} else {
		prodKWs = config.DefaultProdEnvKeywords()
	}

	actionLabel := "deploy"
	if isRollback {
		actionLabel = "rollback"
	}
	if config.IsProductionOpsEnvWithKeywords(env, prodKWs) {
		e.recordAudit(ctx, ev.ActorID, "ops."+actionLabel+"_blocked", service, "blocked", fmt.Sprintf("reason=%s env=%s", guard.ReasonOpsProdForbidden, env), time.Since(start).Milliseconds())
		return store.GateState{}, "", errcode.ErrGateBlocked.WithMsg(fmt.Sprintf("%s: production environment %q is blocked by ops_policy", guard.ReasonOpsProdForbidden, env))
	}
	if len(allowedEnvs) > 0 && !containsFoldString(allowedEnvs, env) {
		e.recordAudit(ctx, ev.ActorID, "ops."+actionLabel+"_blocked", service, "blocked", fmt.Sprintf("reason=%s env=%s", guard.ReasonOpsEnvNotAllowlist, env), time.Since(start).Milliseconds())
		return store.GateState{}, "", errcode.ErrGateBlocked.WithMsg(fmt.Sprintf("%s: environment %q is not in gate.allowed_ops_envs (%s)", guard.ReasonOpsEnvNotAllowlist, env, strings.Join(allowedEnvs, ", ")))
	}

	targetAgent := "ops"
	if cfg != nil {
		if _, ok := guard.LookupAgentConfigCaseInsensitive(cfg.Agents, targetAgent); !ok {
			targetAgent = cfg.Roles.Default
		}
	}
	meta := map[string]string{
		"ops_action":             actionLabel,
		"service":                service,
		guard.MetaKeyIntent:      guard.IntentTriage,
		guard.MetaKeyResolvedEnv: env,
	}
	if versionOrBranch != "" {
		if isRollback {
			meta["version"] = versionOrBranch
		} else {
			meta["branch"] = versionOrBranch
		}
	}
	subject := fmt.Sprintf("%s %s (%s)", actionLabel, service, env)
	if versionOrBranch != "" {
		subject = fmt.Sprintf("%s %s (%s @ %s)", actionLabel, service, env, versionOrBranch)
	}
	payload := ApprovalPayload{
		Prompt:   fmt.Sprintf("Approve %s", subject),
		Metadata: meta,
	}
	dmThread := guard.NonEmpty(e.Radar().ResolveOwnerDMThread(ctx, ev.Channel), ev.ThreadID)
	apr, reqErr := e.RequestApproval(ctx, store.ApprovalKindTaskDispatch, targetAgent, subject, payload, ev.Channel, dmThread)
	if reqErr != nil {
		return store.GateState{}, "", reqErr
	}
	confirmURL := e.MintActionConfirmURL(apr)
	gate, _ := e.store.GetGateState(ctx)
	e.recordAudit(ctx, ev.ActorID, "ops."+actionLabel+"_queued", apr.ID, metricStatusPendingApproval, subject, time.Since(start).Milliseconds())
	reply := fmt.Sprintf("%s %s confirmation queued: %s (%s, fp=%s)", replyPrefix, actionLabel, apr.ID, subject, guard.TruncateRunes(apr.TargetFingerprint, 12))
	if confirmURL != "" {
		reply += "\nConfirm: " + confirmURL
	}
	return gate, reply, nil
}

func (e *Engine) handleControlFlow(ctx context.Context, ev sdk.Event, route intake.RouteResult, start time.Time, replyPrefix string) (store.GateState, string, error) {
	fields := strings.Fields(route.Body)
	sub := "status"
	var args []string
	if len(fields) > 0 {
		sub = strings.ToLower(strings.TrimSpace(fields[0]))
		args = fields[1:]
	}
	gate, err := e.store.GetGateState(ctx)
	if err != nil {
		return store.GateState{}, "", err
	}

	switch sub {
	case "status":
		if len(args) > 0 {
			t, found := e.findTaskByIDOrExternal(ctx, args[0])
			if !found {
				return store.GateState{}, "", errcode.ErrTaskNotFound.WithMsg(fmt.Sprintf("task %q not found", args[0]))
			}
			return gate, fmt.Sprintf("%s task %s status=%s agent=%s ext=%s hops=%d worktree=%s",
				replyPrefix, t.ID, t.Status, guard.NonEmpty(t.AgentName, "-"), guard.NonEmpty(t.ExternalID, "-"), t.HopCount, guard.NonEmpty(t.Worktree, "-")), nil
		}
		tasks, lErr := e.store.ListTasks(ctx, 10)
		if lErr != nil {
			return store.GateState{}, "", lErr
		}
		pending, _ := e.store.ListApprovals(ctx, store.ApprovalPending, 50)
		lines := []string{fmt.Sprintf("%s flow status: tasks=%d pending_approvals=%d", replyPrefix, len(tasks), len(pending))}
		for _, t := range tasks {
			lines = append(lines, fmt.Sprintf("- %s [%s] agent=%s %s", t.ID, t.Status, guard.NonEmpty(t.AgentName, "-"), guard.TruncateRunes(t.Title, 60)))
		}
		return gate, strings.Join(lines, "\n"), nil

	case "plan", "answer", "advance":
		if len(args) == 0 {
			return store.GateState{}, "", errcode.ErrParamInvalid.WithMsg(fmt.Sprintf("usage: /flow %s <task-id> [status|note]", sub))
		}
		t, found := e.findTaskByIDOrExternal(ctx, args[0])
		if !found {
			return store.GateState{}, "", errcode.ErrTaskNotFound.WithMsg(fmt.Sprintf("task %q not found", args[0]))
		}
		nextStatus := store.TaskStatusInProgress
		note := strings.TrimSpace(strings.Join(args[1:], " "))
		if sub == "advance" && len(args) >= 2 {
			cand := strings.ToLower(strings.TrimSpace(args[1]))
			switch cand {
			case store.TaskStatusOpen, store.TaskStatusPending, store.TaskStatusInProgress, store.TaskStatusPROpen, store.TaskStatusMerged, store.TaskStatusClosed:
				nextStatus = cand
				note = strings.TrimSpace(strings.Join(args[2:], " "))
			}
		}
		updated, uErr := e.store.UpdateTask(ctx, t.ID, store.TaskPatch{Status: nextStatus})
		if uErr != nil {
			return store.GateState{}, "", uErr
		}
		e.recordAudit(ctx, ev.ActorID, "flow."+sub, updated.ID, "ok", guard.NonEmpty(note, nextStatus), time.Since(start).Milliseconds())
		return gate, fmt.Sprintf("%s /flow %s updated %s -> %s", replyPrefix, sub, updated.ID, updated.Status), nil

	case "approve", "execute":
		if len(args) == 0 {
			return store.GateState{}, "", errcode.ErrParamInvalid.WithMsg(fmt.Sprintf("usage: /flow %s <APR-ID>", sub))
		}
		outcome, actErr := e.HandleAction(ctx, sdk.ActionEvent{
			ApprovalID: strings.TrimSpace(args[0]),
			Action:     sdk.ApprovalActionApprove,
			ActorID:    ev.ActorID,
			Channel:    ev.Channel,
			ThreadID:   ev.ThreadID,
			Metadata:   trustedControlMeta(ctx, ev),
		})
		if actErr != nil {
			return store.GateState{}, "", actErr
		}
		return gate, fmt.Sprintf("%s %s (%s)", replyPrefix, outcome.Title, outcome.Status), nil

	case "cancel":
		if len(args) == 0 {
			return store.GateState{}, "", errcode.ErrParamInvalid.WithMsg("usage: /flow cancel <task-id>")
		}
		t, found := e.findTaskByIDOrExternal(ctx, args[0])
		if !found {
			return store.GateState{}, "", errcode.ErrTaskNotFound.WithMsg(fmt.Sprintf("task %q not found", args[0]))
		}
		updated, uErr := e.store.UpdateTask(ctx, t.ID, store.TaskPatch{Status: store.TaskStatusCancelled})
		if uErr != nil {
			return store.GateState{}, "", uErr
		}
		e.detachTaskSubscriptionsAndPendingApprovals(ctx, updated.ID, ev.ActorID)
		e.recordAudit(ctx, ev.ActorID, "flow.cancel", updated.ID, "ok", "canceled by owner", time.Since(start).Milliseconds())
		return gate, fmt.Sprintf("%s canceled task %s -> %s", replyPrefix, updated.ID, updated.Status), nil

	case "snooze":
		if len(args) == 0 {
			return store.GateState{}, "", errcode.ErrParamInvalid.WithMsg("usage: /flow snooze <task-id> [duration]")
		}
		t, found := e.findTaskByIDOrExternal(ctx, args[0])
		if !found {
			return store.GateState{}, "", errcode.ErrTaskNotFound.WithMsg(fmt.Sprintf("task %q not found", args[0]))
		}
		durStr := "30m"
		if len(args) >= 2 {
			durStr = args[1]
		}
		dur, pErr := time.ParseDuration(durStr)
		if pErr != nil || dur <= 0 {
			return store.GateState{}, "", errcode.ErrParamInvalid.WithMsg(fmt.Sprintf("invalid snooze duration %q", durStr))
		}
		deadline := time.Now().UTC().Add(dur).Format(time.RFC3339)
		updated, uErr := e.store.UpdateTask(ctx, t.ID, store.TaskPatch{DeadlineAt: &deadline})
		if uErr != nil {
			return store.GateState{}, "", uErr
		}
		e.recordAudit(ctx, ev.ActorID, "flow.snooze", updated.ID, "ok", "deadline="+deadline, time.Since(start).Milliseconds())
		return gate, fmt.Sprintf("%s snoozed task %s for %s (deadline=%s)", replyPrefix, updated.ID, dur, deadline), nil

	case "worktree-gc":
		pruned, gErr := e.pruneStaleWorktrees(ctx)
		if gErr != nil {
			return store.GateState{}, "", gErr
		}
		e.recordAudit(ctx, ev.ActorID, "flow.worktree_gc", "worktrees", "ok", fmt.Sprintf("pruned=%d", pruned), time.Since(start).Milliseconds())
		return gate, fmt.Sprintf("%s worktree-gc complete (pruned=%d)", replyPrefix, pruned), nil

	default:
		return store.GateState{}, "", errcode.ErrParamInvalid.WithMsg(fmt.Sprintf("unknown /flow subcommand %q (expected status|plan|answer|approve|execute|advance|cancel|snooze|worktree-gc)", sub))
	}
}

func (e *Engine) resolveOrchestratorExecutor() sdk.SessionOrchestrator {
	plugins := e.currentPlugins()
	if plugins == nil {
		return nil
	}
	if ep, ok := plugins.(ExecutorProvider); ok && ep != nil {
		for _, ex := range ep.Executors() {
			if orch, isOrch := ex.(sdk.SessionOrchestrator); isOrch {
				return orch
			}
		}
	}
	return nil
}

func (e *Engine) pruneStaleWorktrees(ctx context.Context) (int, error) {
	cfg := e.currentConfig()
	if cfg == nil {
		return 0, nil
	}
	wsRoot := strings.TrimSpace(cfg.WorkspaceRoot)
	if wsRoot == "" && strings.TrimSpace(cfg.Workspace.DataDir) != "" {
		wsRoot = filepath.Dir(cfg.Workspace.DataDir)
	}
	if wsRoot == "" {
		return 0, nil
	}
	wtBaseDir := filepath.Join(wsRoot, ".worktrees")
	fi, statErr := os.Lstat(wtBaseDir)
	if statErr != nil {
		if os.IsNotExist(statErr) {
			return 0, nil
		}
		return 0, errcode.ErrInternal.WithMsg("failed inspecting .worktrees directory").Wrap(statErr)
	}
	if fi.Mode()&os.ModeSymlink != 0 || !fi.IsDir() {
		return 0, errcode.ErrSecurityHighRisk.WithMsg("workspace .worktrees must be a non-symlink directory")
	}

	activePaths := make(map[string]struct{})
	if e.store != nil {
		if tasks, err := e.store.ListTasks(ctx, 500); err == nil {
			for _, t := range tasks {
				if wt := strings.TrimSpace(t.Worktree); wt != "" && !store.IsTerminalTaskStatus(t.Status) {
					if absWT, absErr := filepath.Abs(wt); absErr == nil {
						activePaths[filepath.Clean(absWT)] = struct{}{}
					}
				}
			}
		}
	}

	entries, err := os.ReadDir(wtBaseDir)
	if err != nil {
		return 0, errcode.ErrInternal.WithMsg("failed reading .worktrees directory").Wrap(err)
	}
	pruned := 0
	for _, entry := range entries {
		if !entry.IsDir() {
			continue
		}
		candPath := filepath.Clean(filepath.Join(wtBaseDir, entry.Name()))
		if _, active := activePaths[candPath]; active {
			continue
		}
		if mainCheckout := gitutil.ResolveMainCheckout(ctx, candPath); mainCheckout != "" {
			_, _ = runIsolatedWorktreeGit(ctx, gitutil.CleanGitEnv(os.Environ()), true, "-C", mainCheckout, "worktree", "remove", "--force", candPath)
		}
		if _, remErr := os.Stat(candPath); remErr == nil {
			if rmErr := os.RemoveAll(candPath); rmErr == nil {
				pruned++
			}
		} else if os.IsNotExist(remErr) {
			pruned++
		}
	}
	return pruned, nil
}

func containsFoldString(list []string, target string) bool {
	trimmed := strings.TrimSpace(target)
	for _, item := range list {
		if strings.EqualFold(strings.TrimSpace(item), trimmed) {
			return true
		}
	}
	return false
}
