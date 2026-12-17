package sdk

import (
	"context"
	"strings"
)

// Declarable sync manifest field identifiers used by SyncCapabilities and unsupported-field reports.
// Workspace settings are reported per key as `workspace_settings.<key>`.
const (
	SyncFieldWorkspaceSettings = "workspace_settings"

	SyncFieldSkills                 = "skills"
	SyncFieldSkillContent           = "skills.content"
	SyncFieldSkillDescription       = "skills.description"
	SyncFieldSkillFiles             = "skills.files"
	SyncFieldAgents                 = "agents"
	SyncFieldAgentName              = "agents.name"
	SyncFieldAgentInstructions      = "agents.instructions"
	SyncFieldAgentDisplayName       = "agents.display_name"
	SyncFieldAgentDescription       = "agents.description"
	SyncFieldAgentVisibility        = "agents.visibility"
	SyncFieldAgentRuntimeProvider   = "agents.runtime_provider"
	SyncFieldAgentModel             = "agents.model"
	SyncFieldAgentThinking          = "agents.thinking_level"
	SyncFieldAgentMaxTasks          = "agents.max_concurrent_tasks"
	SyncFieldAgentSkills            = "agents.skills"
	SyncFieldAgentCustomArgs        = "agents.custom_args"
	SyncFieldAgentStarters          = "agents.conversation_starters"
	SyncFieldProjects               = "projects"
	SyncFieldProjectTitle           = "projects.title"
	SyncFieldProjectDescription     = "projects.description"
	SyncFieldProjectIcon            = "projects.icon"
	SyncFieldProjectStatus          = "projects.status"
	SyncFieldProjectLead            = "projects.lead"
	SyncFieldSquads                 = "squads"
	SyncFieldSquadName              = "squads.name"
	SyncFieldSquadDescription       = "squads.description"
	SyncFieldSquadLeader            = "squads.leader"
	SyncFieldSquadHandoffMode       = "squads.handoff_mode"
	SyncFieldSquadPlaybook          = "squads.playbook_file"
	SyncFieldSquadMembers           = "squads.members"
	SyncFieldSquadMemberRoles       = "squads.member_roles"
	SyncFieldLabels                 = "labels"
	SyncFieldLabelColor             = "labels.color"
	SyncFieldLabelDescription       = "labels.description"
	SyncFieldAutopilots             = "autopilots"
	SyncFieldAutopilotTitle         = "autopilots.title"
	SyncFieldAutopilotTitleTemplate = "autopilots.issue_title_template"
	SyncFieldAutopilotCron          = "autopilots.cron"
	SyncFieldAutopilotTimezone      = "autopilots.timezone"
	SyncFieldAutopilotAgent         = "autopilots.agent"
	SyncFieldAutopilotProject       = "autopilots.project"
	SyncFieldAutopilotStatus        = "autopilots.status"
	SyncFieldAutopilotPrompt        = "autopilots.description"
	SyncFieldAutopilotSubscribers   = "autopilots.subscribers"
)

// Sync resource kinds carried by SyncOp.Kind.
const (
	SyncKindWorkspace = "workspace"
	SyncKindSkill     = "skill"
	SyncKindAgent     = "agent"
	SyncKindProject   = "project"
	SyncKindSquad     = "squad"
	SyncKindLabel     = "label"
	SyncKindAutopilot = "autopilot"
)

// Sync operation actions carried by SyncOp.Action.
const (
	SyncActionCreate = "create"
	SyncActionUpdate = "update"
)

// SyncCapabilities declares which manifest fields a sync target can write and read.
// Writable fields are implicitly readable. A capability entry matches a field exactly or
// as a dotted prefix (for example `workspace_settings` matches `workspace_settings.theme`).
type SyncCapabilities struct {
	Writable []string `json:"writable"`
	Readable []string `json:"readable,omitempty"`
}

// CanWrite reports whether field is covered by a writable capability entry.
func (c SyncCapabilities) CanWrite(field string) bool {
	return syncFieldCovered(c.Writable, field)
}

// CanRead reports whether field is covered by a readable or writable capability entry.
func (c SyncCapabilities) CanRead(field string) bool {
	return syncFieldCovered(c.Writable, field) || syncFieldCovered(c.Readable, field)
}

func syncFieldCovered(entries []string, field string) bool {
	for _, e := range entries {
		e = strings.TrimSpace(e)
		if e == "" {
			continue
		}
		if e == field || strings.HasPrefix(field, e+".") {
			return true
		}
	}
	return false
}

// SyncSnapshotRequest scopes CollectSyncSnapshot. DeepSkills names skills whose content and
// files must be read; other skills may be listed shallowly (name/ID only).
type SyncSnapshotRequest struct {
	DeepSkills []string `json:"deep_skills,omitempty"`
}

// SyncSkillFile is one auxiliary file uploaded alongside a skill's SKILL.md content.
type SyncSkillFile struct {
	Path    string `json:"path"`
	Content string `json:"content"`
}

// SyncDesiredWorkspace is the desired state of declared workspace settings keys.
type SyncDesiredWorkspace struct {
	Settings map[string]any `json:"settings,omitempty"`
}

// SyncDesiredSkill is the rendered desired state of a skill pack. On update, Files lists only
// the files whose content differs remotely.
type SyncDesiredSkill struct {
	Name        string          `json:"name"`
	Description string          `json:"description,omitempty"`
	Content     string          `json:"content"`
	Files       []SyncSkillFile `json:"files,omitempty"`
}

// SyncDesiredAgent is the rendered desired state of an agent. Skills holds skill names; when
// SkillsExact is false Skills lists only the names to add (additive mode).
type SyncDesiredAgent struct {
	RoleKey              string                    `json:"role_key"`
	Name                 string                    `json:"name"`
	Description          string                    `json:"description,omitempty"`
	Visibility           string                    `json:"visibility,omitempty"`
	RuntimeProvider      string                    `json:"runtime_provider,omitempty"`
	Instructions         string                    `json:"instructions"`
	Model                string                    `json:"model,omitempty"`
	ThinkingLevel        string                    `json:"thinking_level,omitempty"`
	MaxConcurrentTasks   int                       `json:"max_concurrent_tasks,omitempty"`
	Skills               []string                  `json:"skills,omitempty"`
	SkillsExact          bool                      `json:"skills_exact,omitempty"`
	CustomArgs           []string                  `json:"custom_args,omitempty"`
	ConversationStarters []SyncConversationStarter `json:"conversation_starters,omitempty"`
}

// SyncDesiredProject is the desired state of a project. Lead is the lead agent's remote name.
type SyncDesiredProject struct {
	Title       string `json:"title"`
	Description string `json:"description,omitempty"`
	Icon        string `json:"icon,omitempty"`
	Status      string `json:"status,omitempty"`
	Lead        string `json:"lead,omitempty"`
}

// SyncSquadMemberChange describes one squad membership addition or role change.
// Agent is the manifest role key; RemoteID is set for existing members.
type SyncSquadMemberChange struct {
	Agent    string `json:"agent,omitempty"`
	RemoteID string `json:"remote_id,omitempty"`
	Role     string `json:"role,omitempty"`
}

// SyncDesiredSquad is the desired state of a squad. Leader is the leader agent role key.
type SyncDesiredSquad struct {
	Name          string                  `json:"name"`
	Description   string                  `json:"description,omitempty"`
	Leader        string                  `json:"leader,omitempty"`
	HandoffMode   string                  `json:"handoff_mode,omitempty"`
	Instructions  string                  `json:"instructions,omitempty"`
	AddMembers    []SyncSquadMemberChange `json:"add_members,omitempty"`
	RemoveMembers []RemoteSyncSquadMember `json:"remove_members,omitempty"`
	SetRoles      []SyncSquadMemberChange `json:"set_roles,omitempty"`
}

// SyncDesiredLabel is the desired state of a label.
type SyncDesiredLabel struct {
	Name        string `json:"name"`
	Color       string `json:"color,omitempty"`
	Description string `json:"description,omitempty"`
}

// SyncDesiredAutopilot is the desired state of an autopilot. Agent is a role key and Project
// a project title; Description is the run prompt.
type SyncDesiredAutopilot struct {
	Title              string   `json:"title"`
	IssueTitleTemplate string   `json:"issue_title_template,omitempty"`
	Description        string   `json:"description,omitempty"`
	Agent              string   `json:"agent,omitempty"`
	Project            string   `json:"project,omitempty"`
	Status             string   `json:"status,omitempty"`
	SubscriberPolicy   string   `json:"subscriber_policy,omitempty"`
	Subscribers        []string `json:"subscribers,omitempty"`
	Cron               string   `json:"cron,omitempty"`
	Timezone           string   `json:"timezone,omitempty"`
}

// SyncOp is one ordered write operation. Targets must only write the listed Fields; omitted
// manifest fields are never cleared or overwritten.
type SyncOp struct {
	Kind      string                `json:"kind"`
	Action    string                `json:"action"`
	Target    string                `json:"target"`
	RemoteID  string                `json:"remote_id,omitempty"`
	Fields    []string              `json:"fields"`
	Workspace *SyncDesiredWorkspace `json:"workspace,omitempty"`
	Skill     *SyncDesiredSkill     `json:"skill,omitempty"`
	Agent     *SyncDesiredAgent     `json:"agent,omitempty"`
	Project   *SyncDesiredProject   `json:"project,omitempty"`
	Squad     *SyncDesiredSquad     `json:"squad,omitempty"`
	Label     *SyncDesiredLabel     `json:"label,omitempty"`
	Autopilot *SyncDesiredAutopilot `json:"autopilot,omitempty"`
}

// HasField reports whether op writes field.
func (op SyncOp) HasField(field string) bool {
	for _, f := range op.Fields {
		if f == field {
			return true
		}
	}
	return false
}

// SyncBindings maps manifest logical keys (agent role key, skill name, project title, squad name,
// label name, autopilot title) to already-existing remote IDs.
type SyncBindings struct {
	Agents     map[string]string `json:"agents,omitempty"`
	Skills     map[string]string `json:"skills,omitempty"`
	Projects   map[string]string `json:"projects,omitempty"`
	Squads     map[string]string `json:"squads,omitempty"`
	Labels     map[string]string `json:"labels,omitempty"`
	Autopilots map[string]string `json:"autopilots,omitempty"`
}

// SyncApplyRequest carries ordered ops, logical-to-remote bindings, and the snapshot the ops
// were diffed against.
type SyncApplyRequest struct {
	Ops      []SyncOp           `json:"ops"`
	Bindings SyncBindings       `json:"bindings"`
	Snapshot RemoteSyncSnapshot `json:"snapshot"`
}

// SyncOpResult reports the outcome of one SyncOp.
type SyncOpResult struct {
	Kind     string   `json:"kind"`
	Action   string   `json:"action"`
	Target   string   `json:"target"`
	RemoteID string   `json:"remote_id,omitempty"`
	Fields   []string `json:"fields,omitempty"`
	Error    string   `json:"error,omitempty"`
}

// SyncApplyReport aggregates per-op outcomes from ApplySyncOps.
type SyncApplyReport struct {
	Results []SyncOpResult `json:"results"`
}

// SyncTarget is implemented by external orchestrator adapters that accept one-way SSOT sync.
// Manifest loading, persona rendering, diffing, unsupported-field handling, and drift reporting
// live in an orchestrator-neutral layer; targets only collect remote state and execute ops.
type SyncTarget interface {
	Name() string
	SyncCapabilities() SyncCapabilities
	CollectSyncSnapshot(ctx context.Context, req SyncSnapshotRequest) (RemoteSyncSnapshot, error)
	ApplySyncOps(ctx context.Context, req SyncApplyRequest) (SyncApplyReport, error)
}

// SyncScopeOverrider is optionally implemented by SyncTargets that support per-invocation
// remote scope overrides (for example `--workspace-id` / `--profile`).
type SyncScopeOverrider interface {
	WithSyncScope(workspaceID, profile string) SyncTarget
}
