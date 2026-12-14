package sdk

import "context"

// SyncProjectSpec declares an orchestrator project entry in an SSOT sync manifest.
type SyncProjectSpec struct {
	Key         string   `json:"key,omitempty" yaml:"key,omitempty"`
	DisplayName string   `json:"display_name,omitempty" yaml:"display_name,omitempty"`
	Icon        string   `json:"icon,omitempty" yaml:"icon,omitempty"`
	Lead        string   `json:"lead,omitempty" yaml:"lead,omitempty"`
	Agents      []string `json:"agents,omitempty" yaml:"agents,omitempty"`
}

// SyncLabelSpec declares a declarative orchestrator label (name + hex color).
type SyncLabelSpec struct {
	Name        string `json:"name" yaml:"name"`
	Color       string `json:"color,omitempty" yaml:"color,omitempty"`
	Description string `json:"description,omitempty" yaml:"description,omitempty"`
}

// SyncSquadSpec declares a multi-agent squad entry and its shared playbook file.
type SyncSquadSpec struct {
	Name         string   `json:"name" yaml:"name"`
	Team         string   `json:"team,omitempty" yaml:"team,omitempty"`
	PlaybookFile string   `json:"playbook_file,omitempty" yaml:"playbook_file,omitempty"`
	Members      []string `json:"members,omitempty" yaml:"members,omitempty"`
}

// SyncAgentSpec declares a single orchestrator agent synced from an XTwin workspace.
type SyncAgentSpec struct {
	RoleKey              string   `json:"role_key" yaml:"role_key"`
	DisplayName          string   `json:"display_name,omitempty" yaml:"display_name,omitempty"`
	Team                 string   `json:"team,omitempty" yaml:"team,omitempty"`
	Model                string   `json:"model,omitempty" yaml:"model,omitempty"`
	ThinkingLevel        string   `json:"thinking_level,omitempty" yaml:"thinking_level,omitempty"`
	MaxConcurrentTasks   int      `json:"max_concurrent_tasks,omitempty" yaml:"max_concurrent_tasks,omitempty"`
	Skills               []string `json:"skills,omitempty" yaml:"skills,omitempty"`
	CustomArgs           []string `json:"custom_args,omitempty" yaml:"custom_args,omitempty"`
	ConversationStarters []string `json:"conversation_starters,omitempty" yaml:"conversation_starters,omitempty"`
}

// SyncAutopilotSpec declares a scheduled autopilot entry in an SSOT sync manifest.
type SyncAutopilotSpec struct {
	Name         string `json:"name,omitempty" yaml:"name,omitempty"`
	Title        string `json:"title,omitempty" yaml:"title,omitempty"`
	Cron         string `json:"cron,omitempty" yaml:"cron,omitempty"`
	Timezone     string `json:"timezone,omitempty" yaml:"timezone,omitempty"`
	Agent        string `json:"agent,omitempty" yaml:"agent,omitempty"`
	Project      string `json:"project,omitempty" yaml:"project,omitempty"`
	Status       string `json:"status,omitempty" yaml:"status,omitempty"`
	PlaybookFile string `json:"playbook_file,omitempty" yaml:"playbook_file,omitempty"`
	Description  string `json:"description,omitempty" yaml:"description,omitempty"`
}

// SyncUnmanagedAllowlist lists remote items intentionally exempt from unmanaged drift alarms.
type SyncUnmanagedAllowlist struct {
	Projects               []string `json:"projects,omitempty" yaml:"projects,omitempty"`
	Squads                 []string `json:"squads,omitempty" yaml:"squads,omitempty"`
	AutopilotTitlePrefixes []string `json:"autopilot_title_prefixes,omitempty" yaml:"autopilot_title_prefixes,omitempty"`
}

// OrchestratorSyncSpec represents a declarative `orchestrator-sync.yaml` manifest.
type OrchestratorSyncSpec struct {
	Version            string                 `json:"version,omitempty" yaml:"version,omitempty"`
	TargetPlugin       string                 `json:"target_plugin,omitempty" yaml:"target_plugin,omitempty"`
	SkillsDir          string                 `json:"skills_dir,omitempty" yaml:"skills_dir,omitempty"`
	FragmentsDirs      []string               `json:"fragments_dirs,omitempty" yaml:"fragments_dirs,omitempty"`
	WorkspaceSettings  map[string]any         `json:"workspace_settings,omitempty" yaml:"workspace_settings,omitempty"`
	Projects           []SyncProjectSpec      `json:"projects,omitempty" yaml:"projects,omitempty"`
	Labels             []SyncLabelSpec        `json:"labels,omitempty" yaml:"labels,omitempty"`
	Squads             []SyncSquadSpec        `json:"squads,omitempty" yaml:"squads,omitempty"`
	Agents             []SyncAgentSpec        `json:"agents,omitempty" yaml:"agents,omitempty"`
	Autopilots         []SyncAutopilotSpec    `json:"autopilots,omitempty" yaml:"autopilots,omitempty"`
	UnmanagedAllowlist SyncUnmanagedAllowlist `json:"unmanaged_allowlist,omitempty" yaml:"unmanaged_allowlist,omitempty"`
}

// SyncRenderedAgent summarizes one agent's resolved SSOT sync specification.
type SyncRenderedAgent struct {
	RoleKey              string   `json:"role_key"`
	DisplayName          string   `json:"display_name"`
	Team                 string   `json:"team,omitempty"`
	Model                string   `json:"model,omitempty"`
	ThinkingLevel        string   `json:"thinking_level,omitempty"`
	MaxConcurrentTasks   int      `json:"max_concurrent_tasks"`
	Skills               []string `json:"skills"`
	CustomArgs           []string `json:"custom_args,omitempty"`
	ConversationStarters []string `json:"conversation_starters,omitempty"`
	SoulFile             string   `json:"soul_file"`
	InstructionsChars    int      `json:"instructions_chars"`
	InstructionsSHA256   string   `json:"instructions_sha256"`
}

// SyncRenderedSkill summarizes one declarative pack skill present in the workspace.
type SyncRenderedSkill struct {
	Name        string `json:"name"`
	Transport   string `json:"transport"`
	Kind        string `json:"kind"`
	SkillSHA256 string `json:"skill_sha256,omitempty"`
}

// SyncPlan captures the rendered one-way SSOT sync plan.
type SyncPlan struct {
	Version            string                 `json:"version"`
	TargetPlugin       string                 `json:"target_plugin"`
	WorkspaceName      string                 `json:"workspace_name"`
	WorkspaceSettings  map[string]any         `json:"workspace_settings,omitempty"`
	Projects           []SyncProjectSpec      `json:"projects"`
	Labels             []SyncLabelSpec        `json:"labels,omitempty"`
	Squads             []SyncSquadSpec        `json:"squads"`
	Agents             []SyncRenderedAgent    `json:"agents"`
	Skills             []SyncRenderedSkill    `json:"skills"`
	Autopilots         []SyncAutopilotSpec    `json:"autopilots"`
	UnmanagedAllowlist SyncUnmanagedAllowlist `json:"unmanaged_allowlist,omitempty"`
}

// SyncBucketChanges tracks created, updated, and unchanged targets per resource kind.
type SyncBucketChanges struct {
	Created   []string `json:"created"`
	Updated   []string `json:"updated,omitempty"`
	Unchanged []string `json:"unchanged"`
}

// SyncResult captures the outcome of Plan/Apply one-way SSOT synchronization.
type SyncResult struct {
	OK           bool                         `json:"ok"`
	Mode         string                       `json:"mode"` // dry-run | apply
	Applied      bool                         `json:"applied"`
	TargetPlugin string                       `json:"target_plugin"`
	Summary      map[string]int               `json:"summary"`
	Plan         *SyncPlan                    `json:"plan,omitempty"`
	Changes      map[string]SyncBucketChanges `json:"changes,omitempty"`
	DriftReport  *DriftReport                 `json:"drift_report,omitempty"`
	Errors       []string                     `json:"errors,omitempty"`
}

// DriftItem describes a single SSOT consistency or remote state drift finding.
type DriftItem struct {
	Kind   string `json:"kind"`
	Target string `json:"target"`
	Detail string `json:"detail"`
}

// DriftReport aggregates all SSOT and remote drift findings for VerifyDrift.
type DriftReport struct {
	OK             bool        `json:"ok"`
	Workspace      string      `json:"workspace"`
	AgentCount     int         `json:"agent_count"`
	ProjectCount   int         `json:"project_count"`
	SquadCount     int         `json:"squad_count"`
	SkillCount     int         `json:"skill_count"`
	AutopilotCount int         `json:"autopilot_count"`
	DriftCount     int         `json:"drift_count"`
	Drifts         []DriftItem `json:"drifts"`
}

// RemoteSyncProject describes one remote orchestrator project in a drift snapshot.
type RemoteSyncProject struct {
	ID          string `json:"id,omitempty"`
	Title       string `json:"title,omitempty"`
	DisplayName string `json:"display_name,omitempty"`
}

// RemoteSyncAgent describes one remote orchestrator agent in a drift snapshot.
type RemoteSyncAgent struct {
	ID                 string `json:"id,omitempty"`
	RoleKey            string `json:"role_key,omitempty"`
	Name               string `json:"name,omitempty"`
	InstructionsSHA256 string `json:"instructions_sha256,omitempty"`
}

// RemoteSyncAutopilot describes one remote orchestrator autopilot in a drift snapshot.
type RemoteSyncAutopilot struct {
	ID          string `json:"id,omitempty"`
	Title       string `json:"title,omitempty"`
	Name        string `json:"name,omitempty"`
	Cron        string `json:"cron,omitempty"`
	Timezone    string `json:"timezone,omitempty"`
	TriggerID   string `json:"trigger_id,omitempty"`
	Description string `json:"description,omitempty"`
}

// RemoteSyncSnapshot is the normalized external orchestrator state used by VerifyDrift and Apply.
type RemoteSyncSnapshot struct {
	Projects   []RemoteSyncProject   `json:"projects"`
	Agents     []RemoteSyncAgent     `json:"agents"`
	Autopilots []RemoteSyncAutopilot `json:"autopilots"`
}

// SyncableOrchestrator abstracts one-way SSOT synchronization and drift verification
// to an external multi-agent orchestrator (such as Multica).
type SyncableOrchestrator interface {
	Name() string
	Plan(ctx context.Context, workspaceRoot, manifestPath string) (SyncPlan, error)
	Apply(ctx context.Context, workspaceRoot, manifestPath string, dryRun bool) (SyncResult, error)
	VerifyDrift(ctx context.Context, workspaceRoot, manifestPath string, live bool, snapshot *RemoteSyncSnapshot) (DriftReport, error)
}
