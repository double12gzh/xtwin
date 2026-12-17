package multica

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"strconv"
	"strings"

	"github.com/double12gzh/xtwin/pkg/logger"
	"github.com/double12gzh/xtwin/pkg/sdk"
)

const (
	cmdAutopilot             = "autopilot"
	syncVerbCreate           = "create"
	syncVerbUpdate           = "update"
	autopilotModeCreateIssue = "create_issue"
	defaultSquadMemberRole   = "member"
	runtimeStatusOnline      = "online"
	subscriberPolicyCreator  = "creator"
	maxConversationStarters  = 3
	maxStarterLabelRunes     = 79
	flagSkillIDs             = "--skill-ids"
	flagMemberID             = "--member-id"
	flagBaseRevision         = "--base-revision"
	flagContent              = "--content"
	flagDescription          = "--description"
	flagInstructions         = "--instructions"
	flagRuntimeID            = "--runtime-id"
	flagSubscriber           = "--subscriber"
	envMulticaRuntimeID      = "MULTICA_RUNTIME_ID"
)

var _ sdk.SyncTarget = (*Executor)(nil)

// SyncCapabilities declares the manifest fields the Multica CLI adapter can write. Workspace
// settings are readable (`workspace get`) but not writable through the Multica CLI.
func (e *Executor) SyncCapabilities() sdk.SyncCapabilities {
	return sdk.SyncCapabilities{
		Writable: []string{
			sdk.SyncFieldSkills,
			sdk.SyncFieldAgents,
			sdk.SyncFieldProjects,
			sdk.SyncFieldSquads,
			sdk.SyncFieldLabels,
			sdk.SyncFieldAutopilots,
		},
		Readable: []string{sdk.SyncFieldWorkspaceSettings},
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

// syncApplyState tracks logical-to-remote ID bindings while executing ordered ops.
type syncApplyState struct {
	bindings          sdk.SyncBindings
	autopilots        map[string]sdk.RemoteSyncAutopilot
	skills            map[string]sdk.RemoteSyncSkill
	runtimes          []sdk.RemoteSyncRuntime
	runtimesLoaded    bool
	runtimeID         string
	currentUserID     string
	currentUserErr    error
	currentUserLoaded bool
}

// ApplySyncOps executes ordered declared-field write operations against the Multica CLI.
// Only fields listed in each op are written; omitted manifest fields are never touched.
func (e *Executor) ApplySyncOps(ctx context.Context, req sdk.SyncApplyRequest) (sdk.SyncApplyReport, error) {
	st := &syncApplyState{
		bindings:       cloneBindings(req.Bindings),
		autopilots:     make(map[string]sdk.RemoteSyncAutopilot, len(req.Snapshot.Autopilots)),
		skills:         make(map[string]sdk.RemoteSyncSkill, len(req.Snapshot.Skills)),
		runtimes:       req.Snapshot.Runtimes,
		runtimesLoaded: len(req.Snapshot.Runtimes) > 0,
	}
	for _, ap := range req.Snapshot.Autopilots {
		st.autopilots[ap.ID] = ap
	}
	for _, sk := range req.Snapshot.Skills {
		st.skills[sk.ID] = sk
	}
	report := sdk.SyncApplyReport{Results: make([]sdk.SyncOpResult, 0, len(req.Ops))}
	for _, op := range req.Ops {
		res := sdk.SyncOpResult{Kind: op.Kind, Action: op.Action, Target: op.Target, RemoteID: op.RemoteID, Fields: op.Fields}
		var (
			id  string
			err error
		)
		switch op.Kind {
		case sdk.SyncKindSkill:
			id, err = e.applySkillOp(ctx, st, op)
		case sdk.SyncKindAgent:
			id, err = e.applyAgentOp(ctx, st, op)
		case sdk.SyncKindProject:
			id, err = e.applyProjectOp(ctx, st, op)
		case sdk.SyncKindSquad:
			id, err = e.applySquadOp(ctx, st, op)
		case sdk.SyncKindLabel:
			id, err = e.applyLabelOp(ctx, st, op)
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

// runSyncWrite runs one mutating CLI call and returns its stdout.
func (e *Executor) runSyncWrite(ctx context.Context, args []string) (string, error) {
	full := e.appendScopeFlags(append(append([]string(nil), args...), flagOutput, outputJSON))
	stdout, stderr, err := e.runCLI(ctx, full)
	if err != nil {
		return "", fmt.Errorf("multica %s: %s", strings.Join(args[:min(len(args), 3)], " "), logger.RedactSecrets(firstNonEmpty(stderr, stdout, err.Error())))
	}
	return stdout, nil
}

func (e *Executor) runSyncCreate(ctx context.Context, args []string) (string, error) {
	stdout, err := e.runSyncWrite(ctx, args)
	if err != nil {
		return "", err
	}
	id, _ := parseWriteResponse(stdout)
	if id == "" {
		return "", fmt.Errorf("multica %s %s returned no object id", args[0], args[1])
	}
	return id, nil
}

// parseWriteResponse extracts the object ID and (when present) revision from a write response.
func parseWriteResponse(stdout string) (string, int64) {
	var obj map[string]any
	if json.Unmarshal([]byte(strings.TrimSpace(stdout)), &obj) != nil {
		return "", 0
	}
	for _, key := range []string{"agent", "project", "autopilot", "skill", "squad", "label", "data"} {
		if inner, ok := obj[key].(map[string]any); ok {
			if id := mapString(inner, "id"); id != "" {
				return id, mapInt64(inner, "revision")
			}
		}
	}
	return mapString(obj, "id"), mapInt64(obj, "revision")
}

func (e *Executor) resolveSyncRuntimeID(ctx context.Context, st *syncApplyState) string {
	if st.runtimeID == "" {
		st.runtimeID = firstNonEmpty(e.cfg.RuntimeID, os.Getenv(envMulticaRuntimeID), e.resolveDefaultRuntimeID(ctx))
	}
	return st.runtimeID
}

func (e *Executor) resolveRuntimeIDByProvider(ctx context.Context, st *syncApplyState, provider string) (string, error) {
	want := strings.TrimSpace(provider)
	if !st.runtimesLoaded {
		st.runtimes, _ = e.collectRuntimes(ctx)
		st.runtimesLoaded = true
	}
	var fallback string
	for _, rt := range st.runtimes {
		if rt.ID == "" || !strings.EqualFold(rt.Provider, want) {
			continue
		}
		if strings.EqualFold(rt.Status, runtimeStatusOnline) {
			return rt.ID, nil
		}
		if fallback == "" {
			fallback = rt.ID
		}
	}
	if fallback != "" {
		return fallback, nil
	}
	return "", fmt.Errorf("no runtime found for provider %q", want)
}

func (e *Executor) resolveCurrentUserID(ctx context.Context, st *syncApplyState) (string, error) {
	if st.currentUserLoaded {
		return st.currentUserID, st.currentUserErr
	}
	st.currentUserLoaded = true
	args := e.appendScopeFlags([]string{"user", "profile", verbGet, flagOutput, outputJSON})
	stdout, stderr, err := e.runCLI(ctx, args)
	if err != nil {
		st.currentUserErr = fmt.Errorf("multica user profile get: %s", logger.RedactSecrets(firstNonEmpty(stderr, stdout, err.Error())))
		return "", st.currentUserErr
	}
	var obj map[string]any
	if strings.TrimSpace(stdout) == "" || json.Unmarshal([]byte(strings.TrimSpace(stdout)), &obj) != nil {
		st.currentUserErr = fmt.Errorf("multica user profile get returned invalid JSON")
		return "", st.currentUserErr
	}
	var id string
	for _, key := range []string{"user", "data"} {
		if inner, ok := obj[key].(map[string]any); ok {
			if id = mapString(inner, "id", "user_id"); id != "" {
				break
			}
		}
	}
	if id == "" {
		id = mapString(obj, "id", "user_id")
	}
	if id == "" {
		st.currentUserErr = fmt.Errorf("multica user profile get returned no user id")
		return "", st.currentUserErr
	}
	st.currentUserID = id
	return st.currentUserID, nil
}

func (e *Executor) resolveDefaultRuntimeID(ctx context.Context) string {
	args := e.appendScopeFlags([]string{cmdRuntime, verbList, flagOutput, outputJSON})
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

func (e *Executor) applySkillOp(ctx context.Context, st *syncApplyState, op sdk.SyncOp) (string, error) {
	sk := op.Skill
	if sk == nil {
		return "", fmt.Errorf("skill op missing desired state")
	}
	id := op.RemoteID
	var revision int64
	if op.Action == sdk.SyncActionCreate {
		args := []string{cmdSkill, syncVerbCreate, "--name", sk.Name, flagContent, sk.Content}
		if op.HasField(sdk.SyncFieldSkillDescription) {
			args = append(args, flagDescription, sk.Description)
		}
		created, err := e.runSyncCreate(ctx, args)
		if err != nil {
			return "", err
		}
		id = created
		st.bindings.Skills[sk.Name] = id
	} else {
		revision = st.skills[id].Revision
		if op.HasField(sdk.SyncFieldSkillContent) || op.HasField(sdk.SyncFieldSkillDescription) {
			args := []string{cmdSkill, syncVerbUpdate, id}
			if op.HasField(sdk.SyncFieldSkillContent) {
				args = append(args, flagContent, sk.Content)
			}
			if op.HasField(sdk.SyncFieldSkillDescription) {
				args = append(args, flagDescription, sk.Description)
			}
			args = appendRevision(args, revision)
			out, err := e.runSyncWrite(ctx, args)
			if err != nil {
				return id, err
			}
			_, revision = parseWriteResponse(out)
		}
	}
	if op.HasField(sdk.SyncFieldSkillFiles) {
		for _, f := range sk.Files {
			args := appendRevision([]string{cmdSkill, "files", "upsert", id, "--path", f.Path, flagContent, f.Content}, revision)
			out, err := e.runSyncWrite(ctx, args)
			if err != nil {
				return id, err
			}
			_, revision = parseWriteResponse(out)
		}
	}
	return id, nil
}

func appendRevision(args []string, revision int64) []string {
	if revision > 0 {
		return append(args, flagBaseRevision, strconv.FormatInt(revision, 10))
	}
	return args
}

func conversationStartersJSON(starters []sdk.SyncConversationStarter) (string, error) {
	if len(starters) > maxConversationStarters {
		return "", fmt.Errorf("multica supports at most %d conversation_starters, got %d", maxConversationStarters, len(starters))
	}
	type starter struct {
		Label  string `json:"label"`
		Prompt string `json:"prompt"`
	}
	items := make([]starter, 0, len(starters))
	for _, s := range starters {
		label := strings.TrimSpace(s.Label)
		if label == "" {
			first := strings.SplitN(strings.TrimSpace(s.Prompt), "\n", 2)[0]
			label = TruncateTitle(first, maxStarterLabelRunes)
		}
		items = append(items, starter{Label: label, Prompt: s.Prompt})
	}
	raw, err := json.Marshal(items)
	return string(raw), err
}

func (e *Executor) agentFieldArgs(op sdk.SyncOp) ([]string, error) {
	ag := op.Agent
	var args []string
	if op.Action == sdk.SyncActionUpdate {
		if op.HasField(sdk.SyncFieldAgentDisplayName) || op.HasField(sdk.SyncFieldAgentName) {
			args = append(args, "--name", ag.Name)
		}
		if op.HasField(sdk.SyncFieldAgentInstructions) {
			args = append(args, flagInstructions, ag.Instructions)
		}
	}
	if op.HasField(sdk.SyncFieldAgentDescription) {
		args = append(args, flagDescription, ag.Description)
	}
	if op.HasField(sdk.SyncFieldAgentVisibility) {
		args = append(args, "--visibility", ag.Visibility)
	}
	if op.HasField(sdk.SyncFieldAgentModel) {
		args = append(args, "--model", ag.Model)
	}
	if op.HasField(sdk.SyncFieldAgentThinking) {
		args = append(args, "--thinking-level", ag.ThinkingLevel)
	}
	if op.HasField(sdk.SyncFieldAgentMaxTasks) {
		args = append(args, "--max-concurrent-tasks", strconv.Itoa(ag.MaxConcurrentTasks))
	}
	if op.HasField(sdk.SyncFieldAgentCustomArgs) {
		raw, err := json.Marshal(nonNilStrings(ag.CustomArgs))
		if err != nil {
			return nil, err
		}
		args = append(args, "--custom-args", string(raw))
	}
	if op.HasField(sdk.SyncFieldAgentStarters) {
		raw, err := conversationStartersJSON(ag.ConversationStarters)
		if err != nil {
			return nil, err
		}
		args = append(args, "--conversation-starters", raw)
	}
	return args, nil
}

func nonNilStrings(in []string) []string {
	if in == nil {
		return []string{}
	}
	return in
}

func (e *Executor) applyAgentOp(ctx context.Context, st *syncApplyState, op sdk.SyncOp) (string, error) {
	ag := op.Agent
	if ag == nil {
		return "", fmt.Errorf("agent op missing desired state")
	}
	fieldArgs, err := e.agentFieldArgs(op)
	if err != nil {
		return op.RemoteID, err
	}
	id := op.RemoteID
	if op.Action == sdk.SyncActionCreate {
		var runtimeID string
		if strings.TrimSpace(ag.RuntimeProvider) != "" {
			var rErr error
			runtimeID, rErr = e.resolveRuntimeIDByProvider(ctx, st, ag.RuntimeProvider)
			if rErr != nil {
				return "", rErr
			}
		} else {
			runtimeID = e.resolveSyncRuntimeID(ctx, st)
			if runtimeID == "" {
				return "", fmt.Errorf("missing runtime id (set executors.multica.runtime_id, %s, or start a runtime)", envMulticaRuntimeID)
			}
		}
		args := append([]string{cmdAgent, syncVerbCreate, "--name", ag.Name, flagRuntimeID, runtimeID, flagInstructions, ag.Instructions}, fieldArgs...)
		created, cErr := e.runSyncCreate(ctx, args)
		if cErr != nil {
			return "", cErr
		}
		id = created
		st.bindings.Agents[ag.RoleKey] = id
	} else {
		if op.HasField(sdk.SyncFieldAgentRuntimeProvider) {
			runtimeID, rErr := e.resolveRuntimeIDByProvider(ctx, st, ag.RuntimeProvider)
			if rErr != nil {
				return id, rErr
			}
			fieldArgs = append(fieldArgs, flagRuntimeID, runtimeID)
		}
		if len(fieldArgs) > 0 {
			if _, uErr := e.runSyncWrite(ctx, append([]string{cmdAgent, syncVerbUpdate, id}, fieldArgs...)); uErr != nil {
				return id, uErr
			}
		}
	}
	if op.HasField(sdk.SyncFieldAgentSkills) {
		skillIDs := make([]string, 0, len(ag.Skills))
		for _, name := range ag.Skills {
			sid := st.bindings.Skills[name]
			if sid == "" {
				return id, fmt.Errorf("unresolved skill %q", name)
			}
			skillIDs = append(skillIDs, sid)
		}
		verb := "add"
		if ag.SkillsExact {
			verb = "set"
		} else if len(skillIDs) == 0 {
			return id, nil
		}
		if _, sErr := e.runSyncWrite(ctx, []string{cmdAgent, "skills", verb, id, flagSkillIDs, strings.Join(skillIDs, ",")}); sErr != nil {
			return id, sErr
		}
	}
	return id, nil
}

func (e *Executor) applyProjectOp(ctx context.Context, st *syncApplyState, op sdk.SyncOp) (string, error) {
	p := op.Project
	if p == nil {
		return "", fmt.Errorf("project op missing desired state")
	}
	var fieldArgs []string
	if op.Action == sdk.SyncActionUpdate && op.HasField(sdk.SyncFieldProjectTitle) {
		fieldArgs = append(fieldArgs, "--title", p.Title)
	}
	if op.HasField(sdk.SyncFieldProjectDescription) {
		fieldArgs = append(fieldArgs, flagDescription, p.Description)
	}
	if op.HasField(sdk.SyncFieldProjectIcon) {
		fieldArgs = append(fieldArgs, "--icon", p.Icon)
	}
	if op.HasField(sdk.SyncFieldProjectStatus) {
		fieldArgs = append(fieldArgs, "--status", p.Status)
	}
	if op.HasField(sdk.SyncFieldProjectLead) {
		fieldArgs = append(fieldArgs, "--lead", p.Lead)
	}
	if op.Action == sdk.SyncActionCreate {
		id, err := e.runSyncCreate(ctx, append([]string{cmdProject, syncVerbCreate, "--title", p.Title}, fieldArgs...))
		if err != nil {
			return "", err
		}
		st.bindings.Projects[p.Title] = id
		return id, nil
	}
	if len(fieldArgs) == 0 {
		return op.RemoteID, nil
	}
	_, err := e.runSyncWrite(ctx, append([]string{cmdProject, syncVerbUpdate, op.RemoteID}, fieldArgs...))
	return op.RemoteID, err
}

func (st *syncApplyState) agentID(roleKey string) (string, error) {
	if id := st.bindings.Agents[roleKey]; id != "" {
		return id, nil
	}
	return "", fmt.Errorf("unresolved agent %q", roleKey)
}

func (e *Executor) applySquadOp(ctx context.Context, st *syncApplyState, op sdk.SyncOp) (string, error) {
	sq := op.Squad
	if sq == nil {
		return "", fmt.Errorf("squad op missing desired state")
	}
	id := op.RemoteID
	var updArgs []string
	if op.Action == sdk.SyncActionCreate {
		leaderID, err := st.agentID(sq.Leader)
		if err != nil {
			return "", err
		}
		createArgs := []string{cmdSquad, syncVerbCreate, "--name", sq.Name, "--leader", leaderID}
		if op.HasField(sdk.SyncFieldSquadDescription) {
			createArgs = append(createArgs, flagDescription, sq.Description)
		}
		created, cErr := e.runSyncCreate(ctx, createArgs)
		if cErr != nil {
			return "", cErr
		}
		id = created
		st.bindings.Squads[sq.Name] = id
	} else {
		if op.HasField(sdk.SyncFieldSquadName) {
			updArgs = append(updArgs, "--name", sq.Name)
		}
		if op.HasField(sdk.SyncFieldSquadDescription) {
			updArgs = append(updArgs, flagDescription, sq.Description)
		}
		if op.HasField(sdk.SyncFieldSquadLeader) {
			leaderID, err := st.agentID(sq.Leader)
			if err != nil {
				return id, err
			}
			updArgs = append(updArgs, "--leader", leaderID)
		}
	}
	if op.HasField(sdk.SyncFieldSquadHandoffMode) {
		updArgs = append(updArgs, "--handoff-mode", sq.HandoffMode)
	}
	if op.HasField(sdk.SyncFieldSquadPlaybook) {
		updArgs = append(updArgs, flagInstructions, sq.Instructions)
	}
	if len(updArgs) > 0 {
		if _, err := e.runSyncWrite(ctx, append([]string{cmdSquad, syncVerbUpdate, id}, updArgs...)); err != nil {
			return id, err
		}
	}
	if op.HasField(sdk.SyncFieldSquadMembers) {
		for _, m := range sq.AddMembers {
			agentID, err := st.agentID(m.Agent)
			if err != nil {
				return id, err
			}
			role := firstNonEmpty(m.Role, defaultSquadMemberRole)
			if _, err := e.runSyncWrite(ctx, []string{cmdSquad, "member", "add", id, flagMemberID, agentID, "--type", memberTypeAgentFlag, "--role", role}); err != nil {
				return id, err
			}
		}
		for _, m := range sq.RemoveMembers {
			if _, err := e.runSyncWrite(ctx, []string{cmdSquad, "member", "remove", id, flagMemberID, m.ID, "--type", memberTypeAgentFlag}); err != nil {
				return id, err
			}
		}
	}
	if op.HasField(sdk.SyncFieldSquadMemberRoles) {
		for _, m := range sq.SetRoles {
			if _, err := e.runSyncWrite(ctx, []string{cmdSquad, "member", "set-role", id, flagMemberID, m.RemoteID, "--member-type", memberTypeAgentFlag, "--role", m.Role}); err != nil {
				return id, err
			}
		}
	}
	return id, nil
}

const memberTypeAgentFlag = "agent"

func (e *Executor) applyLabelOp(ctx context.Context, st *syncApplyState, op sdk.SyncOp) (string, error) {
	lbl := op.Label
	if lbl == nil {
		return "", fmt.Errorf("label op missing desired state")
	}
	var fieldArgs []string
	if op.HasField(sdk.SyncFieldLabelColor) {
		fieldArgs = append(fieldArgs, "--color", lbl.Color)
	}
	if op.HasField(sdk.SyncFieldLabelDescription) {
		fieldArgs = append(fieldArgs, flagDescription, lbl.Description)
	}
	if op.Action == sdk.SyncActionCreate {
		if !op.HasField(sdk.SyncFieldLabelColor) {
			return "", fmt.Errorf("multica requires a color to create label %q", lbl.Name)
		}
		id, err := e.runSyncCreate(ctx, append([]string{cmdLabel, syncVerbCreate, "--name", lbl.Name}, fieldArgs...))
		if err != nil {
			return "", err
		}
		st.bindings.Labels[lbl.Name] = id
		return id, nil
	}
	if len(fieldArgs) == 0 {
		return op.RemoteID, nil
	}
	_, err := e.runSyncWrite(ctx, append([]string{cmdLabel, syncVerbUpdate, op.RemoteID}, fieldArgs...))
	return op.RemoteID, err
}

func (e *Executor) applyAutopilotOp(ctx context.Context, st *syncApplyState, op sdk.SyncOp) (string, error) {
	ap := op.Autopilot
	if ap == nil {
		return "", fmt.Errorf("autopilot op missing desired state")
	}
	var fieldArgs []string
	if op.HasField(sdk.SyncFieldAutopilotPrompt) {
		fieldArgs = append(fieldArgs, flagDescription, ap.Description)
	}
	if op.HasField(sdk.SyncFieldAutopilotTitleTemplate) {
		fieldArgs = append(fieldArgs, "--issue-title-template", ap.IssueTitleTemplate)
	}
	if op.HasField(sdk.SyncFieldAutopilotAgent) {
		agentID, err := st.agentID(ap.Agent)
		if err != nil {
			return op.RemoteID, err
		}
		fieldArgs = append(fieldArgs, "--agent", agentID)
	}
	if op.HasField(sdk.SyncFieldAutopilotProject) {
		pid := st.bindings.Projects[ap.Project]
		if pid == "" {
			return op.RemoteID, fmt.Errorf("unresolved project %q", ap.Project)
		}
		fieldArgs = append(fieldArgs, "--project", pid)
	}

	if op.Action == sdk.SyncActionCreate {
		if strings.EqualFold(strings.TrimSpace(ap.SubscriberPolicy), subscriberPolicyCreator) || len(ap.Subscribers) > 0 {
			seen := map[string]struct{}{}
			addSub := func(subID string) {
				subID = strings.TrimSpace(subID)
				if subID == "" {
					return
				}
				if _, ok := seen[subID]; ok {
					return
				}
				seen[subID] = struct{}{}
				fieldArgs = append(fieldArgs, flagSubscriber, subID)
			}
			if strings.EqualFold(strings.TrimSpace(ap.SubscriberPolicy), subscriberPolicyCreator) {
				creatorID, uErr := e.resolveCurrentUserID(ctx, st)
				if uErr != nil {
					return "", uErr
				}
				addSub(creatorID)
			}
			for _, subID := range ap.Subscribers {
				addSub(subID)
			}
		}
		id, err := e.runSyncCreate(ctx, append([]string{cmdAutopilot, syncVerbCreate, "--title", ap.Title, "--mode", autopilotModeCreateIssue}, fieldArgs...))
		if err != nil {
			return "", err
		}
		st.bindings.Autopilots[ap.Title] = id
		if op.HasField(sdk.SyncFieldAutopilotStatus) {
			if _, sErr := e.runSyncWrite(ctx, []string{cmdAutopilot, syncVerbUpdate, id, "--status", ap.Status}); sErr != nil {
				return id, sErr
			}
		}
		if op.HasField(sdk.SyncFieldAutopilotCron) {
			if _, tErr := e.runSyncWrite(ctx, []string{cmdAutopilot, "trigger-add", id, "--kind", "schedule", "--cron", ap.Cron, "--timezone", ap.Timezone}); tErr != nil {
				return id, tErr
			}
		}
		return id, nil
	}

	if op.HasField(sdk.SyncFieldAutopilotTitle) {
		fieldArgs = append(fieldArgs, "--title", ap.Title)
	}
	if op.HasField(sdk.SyncFieldAutopilotStatus) {
		fieldArgs = append(fieldArgs, "--status", ap.Status)
	}
	if op.HasField(sdk.SyncFieldAutopilotSubscribers) {
		seen := map[string]struct{}{}
		for _, subID := range ap.Subscribers {
			subID = strings.TrimSpace(subID)
			if subID == "" {
				continue
			}
			if _, ok := seen[subID]; ok {
				continue
			}
			seen[subID] = struct{}{}
			fieldArgs = append(fieldArgs, flagSubscriber, subID)
		}
	}
	if len(fieldArgs) > 0 {
		if _, err := e.runSyncWrite(ctx, append([]string{cmdAutopilot, syncVerbUpdate, op.RemoteID}, fieldArgs...)); err != nil {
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
