package multica

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"strings"

	"github.com/double12gzh/xtwin/internal/orchsync"
	"github.com/double12gzh/xtwin/pkg/errcode"
	"github.com/double12gzh/xtwin/pkg/logger"
	"github.com/double12gzh/xtwin/pkg/sdk"
)

const (
	cmdAutopilot             = "autopilot"
	syncVerbCreate           = "create"
	syncVerbUpdate           = "update"
	autopilotModeCreateIssue = "create_issue"
)

var _ sdk.SyncTarget = (*Executor)(nil)

// SyncCapabilities declares the manifest fields the Multica CLI adapter can write.
func (e *Executor) SyncCapabilities() sdk.SyncCapabilities {
	return sdk.SyncCapabilities{
		Writable: []string{
			sdk.SyncFieldAgents,
			sdk.SyncFieldAgentInstructions,
			sdk.SyncFieldAgentDisplayName,
			sdk.SyncFieldProjects,
			sdk.SyncFieldProjectIcon,
			sdk.SyncFieldAutopilots,
			sdk.SyncFieldAutopilotCron,
			sdk.SyncFieldAutopilotTimezone,
			sdk.SyncFieldAutopilotAgent,
			sdk.SyncFieldAutopilotProject,
			sdk.SyncFieldAutopilotPrompt,
		},
	}
}

// WithSyncScope returns a copy of the executor scoped to an alternate Multica workspace/profile.
func (e *Executor) WithSyncScope(workspaceID, profile string) sdk.SyncTarget {
	cfg := e.cfg
	if ws := strings.TrimSpace(workspaceID); ws != "" {
		cfg.WorkspaceID = ws
	}
	if prof := strings.TrimSpace(profile); prof != "" {
		cfg.Profile = prof
	}
	scoped := New(cfg)
	scoped.execFn = e.execFn
	e.limiterMu.RLock()
	scoped.limiter = e.limiter
	e.limiterMu.RUnlock()
	return scoped
}

func (e *Executor) syncQuery(ctx context.Context, subcmd []string, keys ...string) ([]map[string]any, error) {
	args := append(append([]string(nil), subcmd...), flagOutput, outputJSON)
	args = e.appendScopeFlags(args)
	stdout, stderr, err := e.runCLI(ctx, args)
	if err != nil {
		detail := firstNonEmpty(stderr, stdout)
		return nil, errcode.ErrExecutorFailed.WithMsg(fmt.Sprintf("multica %s failed: %s", strings.Join(subcmd, " "), logger.RedactSecrets(detail))).Wrap(err)
	}
	return parseEnvelopeSlice(stdout, keys...)
}

// CollectSyncSnapshot queries live Multica projects, agents, and autopilots (including schedule triggers).
func (e *Executor) CollectSyncSnapshot(ctx context.Context, _ sdk.SyncSnapshotRequest) (sdk.RemoteSyncSnapshot, error) {
	rawProjects, err := e.syncQuery(ctx, []string{cmdProject, "list"}, "projects")
	if err != nil {
		return sdk.RemoteSyncSnapshot{}, err
	}
	rawAgents, err := e.syncQuery(ctx, []string{cmdAgent, "list"}, "agents")
	if err != nil {
		return sdk.RemoteSyncSnapshot{}, err
	}
	rawAutopilots, err := e.syncQuery(ctx, []string{cmdAutopilot, "list"}, "autopilots")
	if err != nil {
		return sdk.RemoteSyncSnapshot{}, err
	}

	snap := sdk.RemoteSyncSnapshot{
		Projects:   make([]sdk.RemoteSyncProject, 0, len(rawProjects)),
		Agents:     make([]sdk.RemoteSyncAgent, 0, len(rawAgents)),
		Autopilots: make([]sdk.RemoteSyncAutopilot, 0, len(rawAutopilots)),
	}
	for _, p := range rawProjects {
		if mapString(p, "archived_at") != "" {
			continue
		}
		title := mapString(p, "title", "name")
		snap.Projects = append(snap.Projects, sdk.RemoteSyncProject{
			ID:          mapString(p, "id"),
			Title:       title,
			DisplayName: title,
			Icon:        mapString(p, "icon"),
		})
	}
	for _, a := range rawAgents {
		if mapString(a, "archived_at") != "" {
			continue
		}
		sha := mapString(a, "instructions_sha256")
		if instr := mapString(a, "instructions"); sha == "" && instr != "" {
			sha = orchsync.SHA256Hex(instr)
		}
		snap.Agents = append(snap.Agents, sdk.RemoteSyncAgent{
			ID:                 mapString(a, "id"),
			RoleKey:            mapString(a, "role_key", "name"),
			Name:               mapString(a, "name"),
			InstructionsSHA256: sha,
		})
	}
	agentNames := make(map[string]string, len(snap.Agents))
	for _, a := range snap.Agents {
		agentNames[a.ID] = a.Name
	}
	projectTitles := make(map[string]string, len(snap.Projects))
	for _, p := range snap.Projects {
		projectTitles[p.ID] = p.Title
	}
	for _, ap := range rawAutopilots {
		rap, tErr := e.remoteAutopilot(ctx, ap)
		if tErr != nil {
			return sdk.RemoteSyncSnapshot{}, tErr
		}
		if id := refID(ap, "agent", "assignee"); id != "" {
			rap.Agent = firstNonEmpty(agentNames[id], refName(ap, "agent", "assignee"), id)
		}
		if id := refID(ap, "project"); id != "" {
			rap.Project = firstNonEmpty(projectTitles[id], refName(ap, "project"), id)
		}
		snap.Autopilots = append(snap.Autopilots, rap)
	}
	return snap, nil
}

// refID extracts a referenced object ID from `<base>_id` or a nested `<base>` object.
func refID(m map[string]any, bases ...string) string {
	for _, base := range bases {
		if id := mapString(m, base+"_id"); id != "" {
			return id
		}
		if inner, ok := m[base].(map[string]any); ok {
			if id := mapString(inner, "id"); id != "" {
				return id
			}
		}
	}
	return ""
}

// refName extracts a referenced object's display name from `<base>_name` or a nested `<base>` object.
func refName(m map[string]any, bases ...string) string {
	for _, base := range bases {
		if name := mapString(m, base+"_name", base+"_title"); name != "" {
			return name
		}
		if inner, ok := m[base].(map[string]any); ok {
			if name := mapString(inner, "name", "title"); name != "" {
				return name
			}
		}
	}
	return ""
}

func (e *Executor) remoteAutopilot(ctx context.Context, ap map[string]any) (sdk.RemoteSyncAutopilot, error) {
	apID := mapString(ap, "id")
	rap := sdk.RemoteSyncAutopilot{
		ID:          apID,
		Title:       mapString(ap, "title", "name"),
		Name:        mapString(ap, "name", "title"),
		Cron:        mapString(ap, "cron", "schedule"),
		Timezone:    mapString(ap, "timezone"),
		Description: mapString(ap, "description"),
	}
	if rap.Cron != "" || apID == "" {
		return rap, nil
	}
	trigs, err := e.syncQuery(ctx, []string{cmdAutopilot, "trigger-list", apID}, "triggers")
	if err != nil {
		return rap, err
	}
	for _, tr := range trigs {
		if strings.EqualFold(mapString(tr, "kind"), "schedule") {
			rap.Cron = mapString(tr, "cron_expression", "cron")
			rap.Timezone = mapString(tr, "timezone")
			rap.TriggerID = mapString(tr, "id")
			break
		}
	}
	return rap, nil
}

// syncApplyState tracks logical-to-remote ID bindings while executing ordered ops.
type syncApplyState struct {
	bindings   sdk.SyncBindings
	autopilots map[string]sdk.RemoteSyncAutopilot
	runtimeID  string
}

// ApplySyncOps executes ordered declared-field write operations against the Multica CLI.
func (e *Executor) ApplySyncOps(ctx context.Context, req sdk.SyncApplyRequest) (sdk.SyncApplyReport, error) {
	st := &syncApplyState{
		bindings:   cloneBindings(req.Bindings),
		autopilots: make(map[string]sdk.RemoteSyncAutopilot, len(req.Snapshot.Autopilots)),
	}
	for _, ap := range req.Snapshot.Autopilots {
		st.autopilots[ap.ID] = ap
	}
	report := sdk.SyncApplyReport{Results: make([]sdk.SyncOpResult, 0, len(req.Ops))}
	for _, op := range req.Ops {
		res := sdk.SyncOpResult{Kind: op.Kind, Action: op.Action, Target: op.Target, RemoteID: op.RemoteID, Fields: op.Fields}
		var (
			id  string
			err error
		)
		switch op.Kind {
		case sdk.SyncKindAgent:
			id, err = e.applyAgentOp(ctx, st, op)
		case sdk.SyncKindProject:
			id, err = e.applyProjectOp(ctx, st, op)
		case sdk.SyncKindAutopilot:
			id, err = e.applyAutopilotOp(ctx, st, op)
		default:
			err = fmt.Errorf("unsupported sync op kind %q", op.Kind)
		}
		if id != "" {
			res.RemoteID = id
		}
		if err != nil {
			res.Error = logger.RedactSecrets(err.Error())
		}
		report.Results = append(report.Results, res)
	}
	return report, nil
}

func cloneBindings(in sdk.SyncBindings) sdk.SyncBindings {
	cp := func(m map[string]string) map[string]string {
		out := make(map[string]string, len(m))
		for k, v := range m {
			out[k] = v
		}
		return out
	}
	return sdk.SyncBindings{
		Agents:     cp(in.Agents),
		Skills:     cp(in.Skills),
		Projects:   cp(in.Projects),
		Squads:     cp(in.Squads),
		Labels:     cp(in.Labels),
		Autopilots: cp(in.Autopilots),
	}
}

// runSyncWrite runs one mutating CLI call and returns the created/updated object ID if present.
func (e *Executor) runSyncWrite(ctx context.Context, args []string) (string, error) {
	full := e.appendScopeFlags(append(append([]string(nil), args...), flagOutput, outputJSON))
	stdout, stderr, err := e.runCLI(ctx, full)
	if err != nil {
		return "", fmt.Errorf("multica %s %s: %s", args[0], args[1], logger.RedactSecrets(firstNonEmpty(stderr, stdout, err.Error())))
	}
	return parseCreatedID(stdout), nil
}

func parseCreatedID(stdout string) string {
	var obj map[string]any
	if json.Unmarshal([]byte(strings.TrimSpace(stdout)), &obj) != nil {
		return ""
	}
	for _, key := range []string{"agent", "project", "autopilot", "skill", "squad", "label", "data"} {
		if inner, ok := obj[key].(map[string]any); ok {
			if id := mapString(inner, "id"); id != "" {
				return id
			}
		}
	}
	return mapString(obj, "id")
}

func (e *Executor) resolveSyncRuntimeID(ctx context.Context, st *syncApplyState) string {
	if st.runtimeID != "" {
		return st.runtimeID
	}
	st.runtimeID = firstNonEmpty(os.Getenv("MULTICA_RUNTIME_ID"), e.resolveDefaultRuntimeID(ctx))
	return st.runtimeID
}

func (e *Executor) applyAgentOp(ctx context.Context, st *syncApplyState, op sdk.SyncOp) (string, error) {
	ag := op.Agent
	if ag == nil {
		return "", fmt.Errorf("agent op missing desired state")
	}
	if op.Action == sdk.SyncActionCreate {
		runtimeID := e.resolveSyncRuntimeID(ctx, st)
		if runtimeID == "" {
			return "", fmt.Errorf("missing --runtime-id (set MULTICA_RUNTIME_ID or start a runtime)")
		}
		id, err := e.runSyncWrite(ctx, []string{cmdAgent, syncVerbCreate, "--name", ag.Name, "--runtime-id", runtimeID, "--instructions", ag.Instructions})
		if err != nil {
			return "", err
		}
		st.bindings.Agents[ag.RoleKey] = id
		return id, nil
	}
	args := []string{cmdAgent, syncVerbUpdate, op.RemoteID}
	if op.HasField(sdk.SyncFieldAgentInstructions) {
		args = append(args, "--instructions", ag.Instructions)
	}
	if op.HasField(sdk.SyncFieldAgentDisplayName) {
		args = append(args, "--name", ag.Name)
	}
	_, err := e.runSyncWrite(ctx, args)
	return op.RemoteID, err
}

func (e *Executor) applyProjectOp(ctx context.Context, st *syncApplyState, op sdk.SyncOp) (string, error) {
	p := op.Project
	if p == nil {
		return "", fmt.Errorf("project op missing desired state")
	}
	if op.Action == sdk.SyncActionCreate {
		args := []string{cmdProject, syncVerbCreate, "--title", p.Title}
		if op.HasField(sdk.SyncFieldProjectIcon) {
			args = append(args, "--icon", p.Icon)
		}
		id, err := e.runSyncWrite(ctx, args)
		if err != nil {
			return "", err
		}
		st.bindings.Projects[p.Title] = id
		return id, nil
	}
	args := []string{cmdProject, syncVerbUpdate, op.RemoteID}
	if op.HasField(sdk.SyncFieldProjectIcon) {
		args = append(args, "--icon", p.Icon)
	}
	_, err := e.runSyncWrite(ctx, args)
	return op.RemoteID, err
}

func (st *syncApplyState) agentRef(roleKey string) string {
	return firstNonEmpty(st.bindings.Agents[roleKey], roleKey)
}

func (e *Executor) applyAutopilotOp(ctx context.Context, st *syncApplyState, op sdk.SyncOp) (string, error) {
	ap := op.Autopilot
	if ap == nil {
		return "", fmt.Errorf("autopilot op missing desired state")
	}
	if op.Action == sdk.SyncActionCreate {
		args := []string{cmdAutopilot, syncVerbCreate, "--title", ap.Title, "--mode", autopilotModeCreateIssue, "--agent", st.agentRef(ap.Agent)}
		if op.HasField(sdk.SyncFieldAutopilotPrompt) {
			args = append(args, "--description", ap.Description)
		}
		if pid := st.bindings.Projects[ap.Project]; pid != "" && op.HasField(sdk.SyncFieldAutopilotProject) {
			args = append(args, "--project", pid)
		}
		id, err := e.runSyncWrite(ctx, args)
		if err != nil {
			return "", err
		}
		st.bindings.Autopilots[ap.Title] = id
		if id != "" && op.HasField(sdk.SyncFieldAutopilotCron) {
			if _, tErr := e.runSyncWrite(ctx, []string{cmdAutopilot, "trigger-add", id, "--kind", "schedule", "--cron", ap.Cron, "--timezone", ap.Timezone}); tErr != nil {
				return id, tErr
			}
		}
		return id, nil
	}

	args := []string{cmdAutopilot, syncVerbUpdate, op.RemoteID}
	if op.HasField(sdk.SyncFieldAutopilotPrompt) {
		args = append(args, "--description", ap.Description)
	}
	if op.HasField(sdk.SyncFieldAutopilotAgent) {
		args = append(args, "--agent", st.agentRef(ap.Agent))
	}
	if op.HasField(sdk.SyncFieldAutopilotProject) {
		pid := st.bindings.Projects[ap.Project]
		if pid == "" {
			return op.RemoteID, fmt.Errorf("unresolved project %q", ap.Project)
		}
		args = append(args, "--project", pid)
	}
	if len(args) > 3 {
		if _, err := e.runSyncWrite(ctx, args); err != nil {
			return op.RemoteID, err
		}
	}
	if op.HasField(sdk.SyncFieldAutopilotCron) || op.HasField(sdk.SyncFieldAutopilotTimezone) {
		existing := st.autopilots[op.RemoteID]
		var tArgs []string
		if existing.TriggerID != "" {
			tArgs = []string{cmdAutopilot, "trigger-update", op.RemoteID, existing.TriggerID, "--cron", ap.Cron, "--timezone", ap.Timezone}
		} else {
			tArgs = []string{cmdAutopilot, "trigger-add", op.RemoteID, "--kind", "schedule", "--cron", ap.Cron, "--timezone", ap.Timezone}
		}
		if _, err := e.runSyncWrite(ctx, tArgs); err != nil {
			return op.RemoteID, err
		}
	}
	return op.RemoteID, nil
}

func (e *Executor) resolveDefaultRuntimeID(ctx context.Context) string {
	args := e.appendScopeFlags([]string{"runtime", "list", flagOutput, outputJSON})
	stdout, _, err := e.runCLI(ctx, args)
	if err != nil || strings.TrimSpace(stdout) == "" {
		return ""
	}
	items, parseErr := parseEnvelopeSlice(stdout, "runtimes")
	if parseErr != nil {
		return ""
	}
	for _, rt := range items {
		if id := mapString(rt, "id"); id != "" {
			return id
		}
	}
	return ""
}
