package sdk

import (
	"context"
	"encoding/json"

	"gopkg.in/yaml.v3"
)

// Sync reconcile modes for list-valued manifest fields (agent skills, squad members).
const (
	// SyncModeAdditive ensures declared entries exist remotely and never removes extra remote entries.
	SyncModeAdditive = "additive"
	// SyncModeExact replaces the remote list with exactly the declared entries.
	SyncModeExact = "exact"
)

// SyncProjectSpec declares an orchestrator project entry in an SSOT sync manifest.
// Agents is local grouping/validation metadata and is not synced by design.
type SyncProjectSpec struct {
	Key            string   `json:"key,omitempty" yaml:"key,omitempty"`
	DisplayName    string   `json:"display_name,omitempty" yaml:"display_name,omitempty"`
	PreviousTitles []string `json:"previous_titles,omitempty" yaml:"previous_titles,omitempty"`
	Description    string   `json:"description,omitempty" yaml:"description,omitempty"`
	Icon           string   `json:"icon,omitempty" yaml:"icon,omitempty"`
	Status         string   `json:"status,omitempty" yaml:"status,omitempty"`
	Lead           string   `json:"lead,omitempty" yaml:"lead,omitempty"`
	Agents         []string `json:"agents,omitempty" yaml:"agents,omitempty"`
}

// SyncLabelSpec declares a declarative orchestrator label (name + hex color).
type SyncLabelSpec struct {
	Name        string `json:"name" yaml:"name"`
	Color       string `json:"color,omitempty" yaml:"color,omitempty"`
	Description string `json:"description,omitempty" yaml:"description,omitempty"`
}

// SyncSquadSpec declares a multi-agent squad entry and its shared playbook file.
// Team is local grouping metadata and is not synced by design. PlaybookFile content
// becomes the squad instructions. MemberRoles optionally pins a role per member role key.
type SyncSquadSpec struct {
	Name          string            `json:"name" yaml:"name"`
	PreviousNames []string          `json:"previous_names,omitempty" yaml:"previous_names,omitempty"`
	Description   string            `json:"description,omitempty" yaml:"description,omitempty"`
	Team          string            `json:"team,omitempty" yaml:"team,omitempty"`
	Leader        string            `json:"leader,omitempty" yaml:"leader,omitempty"`
	HandoffMode   string            `json:"handoff_mode,omitempty" yaml:"handoff_mode,omitempty"`
	PlaybookFile  string            `json:"playbook_file,omitempty" yaml:"playbook_file,omitempty"`
	Members       []string          `json:"members,omitempty" yaml:"members,omitempty"`
	MemberRoles   map[string]string `json:"member_roles,omitempty" yaml:"member_roles,omitempty"`
}

// SyncConversationStarter declares one conversation starter entry (optional label + prompt).
// Accepts either a plain string ("Prompt") or an object ({label: "...", prompt: "..."})
// in YAML and JSON.
type SyncConversationStarter struct {
	Label  string `json:"label,omitempty" yaml:"label,omitempty"`
	Prompt string `json:"prompt" yaml:"prompt"`
}

// UnmarshalYAML accepts either a scalar string or a {label, prompt} mapping.
func (s *SyncConversationStarter) UnmarshalYAML(value *yaml.Node) error {
	if value.Kind == yaml.ScalarNode {
		var prompt string
		if err := value.Decode(&prompt); err != nil {
			return err
		}
		*s = SyncConversationStarter{Prompt: prompt}
		return nil
	}
	type rawStarter SyncConversationStarter
	var raw rawStarter
	if err := value.Decode(&raw); err != nil {
		return err
	}
	*s = SyncConversationStarter(raw)
	return nil
}

// UnmarshalJSON accepts either a JSON string or a {label, prompt} object.
func (s *SyncConversationStarter) UnmarshalJSON(data []byte) error {
	var prompt string
	if err := json.Unmarshal(data, &prompt); err == nil {
		*s = SyncConversationStarter{Prompt: prompt}
		return nil
	}
	type rawStarter SyncConversationStarter
	var raw rawStarter
	if err := json.Unmarshal(data, &raw); err != nil {
		return err
	}
	*s = SyncConversationStarter(raw)
	return nil
}

// SyncAgentSpec declares a single orchestrator agent synced from an XTwin workspace.
// Team is local grouping metadata and is not synced by design.
type SyncAgentSpec struct {
	RoleKey              string                    `json:"role_key" yaml:"role_key"`
	DisplayName          string                    `json:"display_name,omitempty" yaml:"display_name,omitempty"`
	PreviousNames        []string                  `json:"previous_names,omitempty" yaml:"previous_names,omitempty"`
	Description          string                    `json:"description,omitempty" yaml:"description,omitempty"`
	Visibility           string                    `json:"visibility,omitempty" yaml:"visibility,omitempty"`
	Team                 string                    `json:"team,omitempty" yaml:"team,omitempty"`
	RuntimeProvider      string                    `json:"runtime_provider,omitempty" yaml:"runtime_provider,omitempty"`
	Model                string                    `json:"model,omitempty" yaml:"model,omitempty"`
	ThinkingLevel        string                    `json:"thinking_level,omitempty" yaml:"thinking_level,omitempty"`
	MaxConcurrentTasks   int                       `json:"max_concurrent_tasks,omitempty" yaml:"max_concurrent_tasks,omitempty"`
	Skills               []string                  `json:"skills,omitempty" yaml:"skills,omitempty"`
	CustomArgs           []string                  `json:"custom_args,omitempty" yaml:"custom_args,omitempty"`
	ConversationStarters []SyncConversationStarter `json:"conversation_starters,omitempty" yaml:"conversation_starters,omitempty"`
}

// SyncAutopilotSpec declares a scheduled autopilot entry in an SSOT sync manifest.
// When PlaybookFile is set its content is the run prompt and Description is local documentation.
type SyncAutopilotSpec struct {
	Name               string   `json:"name,omitempty" yaml:"name,omitempty"`
	Title              string   `json:"title,omitempty" yaml:"title,omitempty"`
	IssueTitleTemplate string   `json:"issue_title_template,omitempty" yaml:"issue_title_template,omitempty"`
	Cron               string   `json:"cron,omitempty" yaml:"cron,omitempty"`
	Timezone           string   `json:"timezone,omitempty" yaml:"timezone,omitempty"`
	Agent              string   `json:"agent,omitempty" yaml:"agent,omitempty"`
	Project            string   `json:"project,omitempty" yaml:"project,omitempty"`
	Status             string   `json:"status,omitempty" yaml:"status,omitempty"`
	SubscriberPolicy   string   `json:"subscriber_policy,omitempty" yaml:"subscriber_policy,omitempty"`
	Subscribers        []string `json:"subscribers,omitempty" yaml:"subscribers,omitempty"`
	PlaybookFile       string   `json:"playbook_file,omitempty" yaml:"playbook_file,omitempty"`
	Description        string   `json:"description,omitempty" yaml:"description,omitempty"`
}

// SyncUnmanagedAllowlist lists remote items intentionally exempt from unmanaged drift alarms.
type SyncUnmanagedAllowlist struct {
	Agents                 []string `json:"agents,omitempty" yaml:"agents,omitempty"`
	Projects               []string `json:"projects,omitempty" yaml:"projects,omitempty"`
	Squads                 []string `json:"squads,omitempty" yaml:"squads,omitempty"`
	Labels                 []string `json:"labels,omitempty" yaml:"labels,omitempty"`
	AutopilotTitlePrefixes []string `json:"autopilot_title_prefixes,omitempty" yaml:"autopilot_title_prefixes,omitempty"`
}

// OrchestratorSyncSpec represents a declarative `orchestrator-sync.yaml` manifest.
type OrchestratorSyncSpec struct {
	Version            string                 `json:"version,omitempty" yaml:"version,omitempty"`
	TargetPlugin       string                 `json:"target_plugin,omitempty" yaml:"target_plugin,omitempty"`
	SkillsDir          string                 `json:"skills_dir,omitempty" yaml:"skills_dir,omitempty"`
	ExternalSkills     []string               `json:"external_skills,omitempty" yaml:"external_skills,omitempty"`
	ManagedOnlySkills  []string               `json:"managed_only_skills,omitempty" yaml:"managed_only_skills,omitempty"`
	ArchivedAgents     []string               `json:"archived_agents,omitempty" yaml:"archived_agents,omitempty"`
	FragmentsDirs      []string               `json:"fragments_dirs,omitempty" yaml:"fragments_dirs,omitempty"`
	SkillAssignment    string                 `json:"skill_assignment,omitempty" yaml:"skill_assignment,omitempty"`
	MemberReconcile    string                 `json:"member_reconcile,omitempty" yaml:"member_reconcile,omitempty"`
	WorkspaceSettings  map[string]any         `json:"workspace_settings,omitempty" yaml:"workspace_settings,omitempty"`
	Projects           []SyncProjectSpec      `json:"projects,omitempty" yaml:"projects,omitempty"`
	Labels             []SyncLabelSpec        `json:"labels,omitempty" yaml:"labels,omitempty"`
	Squads             []SyncSquadSpec        `json:"squads,omitempty" yaml:"squads,omitempty"`
	Agents             []SyncAgentSpec        `json:"agents,omitempty" yaml:"agents,omitempty"`
	Autopilots         []SyncAutopilotSpec    `json:"autopilots,omitempty" yaml:"autopilots,omitempty"`
	UnmanagedAllowlist SyncUnmanagedAllowlist `json:"unmanaged_allowlist,omitempty" yaml:"unmanaged_allowlist,omitempty"`
}

// SyncRenderedAgent summarizes one agent's resolved SSOT sync specification.
// Instructions are SOUL (fragment-expanded) plus optional MEMORY joined by a `---` separator.
type SyncRenderedAgent struct {
	RoleKey              string                    `json:"role_key"`
	DisplayName          string                    `json:"display_name"`
	Description          string                    `json:"description,omitempty"`
	Visibility           string                    `json:"visibility,omitempty"`
	Team                 string                    `json:"team,omitempty"`
	RuntimeProvider      string                    `json:"runtime_provider,omitempty"`
	Model                string                    `json:"model,omitempty"`
	ThinkingLevel        string                    `json:"thinking_level,omitempty"`
	MaxConcurrentTasks   int                       `json:"max_concurrent_tasks,omitempty"`
	Skills               []string                  `json:"skills"`
	CustomArgs           []string                  `json:"custom_args,omitempty"`
	ConversationStarters []SyncConversationStarter `json:"conversation_starters,omitempty"`
	SoulFile             string                    `json:"soul_file"`
	MemoryFile           string                    `json:"memory_file,omitempty"`
	InstructionsChars    int                       `json:"instructions_chars"`
	InstructionsSHA256   string                    `json:"instructions_sha256"`
}

// SyncRenderedSkill summarizes one skill pack (directory with SKILL.md) present in the workspace.
type SyncRenderedSkill struct {
	Name        string `json:"name"`
	Transport   string `json:"transport"`
	Kind        string `json:"kind"`
	Description string `json:"description,omitempty"`
	FileCount   int    `json:"file_count,omitempty"`
	SkillSHA256 string `json:"skill_sha256,omitempty"`
}

// SyncUnsupportedField reports a declared manifest field the sync target cannot write.
// Readable marks fields whose remote value the target can still read and compare.
type SyncUnsupportedField struct {
	Field    string   `json:"field"`
	Targets  []string `json:"targets"`
	Readable bool     `json:"readable,omitempty"`
}

// SyncPlan captures the rendered one-way SSOT sync plan.
type SyncPlan struct {
	Version            string                 `json:"version"`
	TargetPlugin       string                 `json:"target_plugin"`
	WorkspaceName      string                 `json:"workspace_name"`
	ExternalSkills     []string               `json:"external_skills,omitempty"`
	ManagedOnlySkills  []string               `json:"managed_only_skills,omitempty"`
	ArchivedAgents     []string               `json:"archived_agents,omitempty"`
	SkillAssignment    string                 `json:"skill_assignment,omitempty"`
	MemberReconcile    string                 `json:"member_reconcile,omitempty"`
	WorkspaceSettings  map[string]any         `json:"workspace_settings,omitempty"`
	Projects           []SyncProjectSpec      `json:"projects"`
	Labels             []SyncLabelSpec        `json:"labels,omitempty"`
	Squads             []SyncSquadSpec        `json:"squads"`
	Agents             []SyncRenderedAgent    `json:"agents"`
	Skills             []SyncRenderedSkill    `json:"skills"`
	Autopilots         []SyncAutopilotSpec    `json:"autopilots"`
	UnmanagedAllowlist SyncUnmanagedAllowlist `json:"unmanaged_allowlist,omitempty"`
	Unsupported        []SyncUnsupportedField `json:"unsupported,omitempty"`
	Notes              []string               `json:"notes,omitempty"`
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
	Operations   []SyncOpResult               `json:"operations,omitempty"`
	Unsupported  []SyncUnsupportedField       `json:"unsupported,omitempty"`
	Skipped      []SyncUnsupportedField       `json:"skipped,omitempty"`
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
	OK             bool                   `json:"ok"`
	Workspace      string                 `json:"workspace"`
	AgentCount     int                    `json:"agent_count"`
	ProjectCount   int                    `json:"project_count"`
	SquadCount     int                    `json:"squad_count"`
	SkillCount     int                    `json:"skill_count"`
	AutopilotCount int                    `json:"autopilot_count"`
	DriftCount     int                    `json:"drift_count"`
	Drifts         []DriftItem            `json:"drifts"`
	Unsupported    []SyncUnsupportedField `json:"unsupported,omitempty"`
}

// RemoteSyncProject describes one remote orchestrator project in a drift snapshot.
type RemoteSyncProject struct {
	ID          string `json:"id,omitempty"`
	Title       string `json:"title,omitempty"`
	DisplayName string `json:"display_name,omitempty"`
	Description string `json:"description,omitempty"`
	Icon        string `json:"icon,omitempty"`
	Status      string `json:"status,omitempty"`
	Lead        string `json:"lead,omitempty"`
	Archived    bool   `json:"archived,omitempty"`
}

// RemoteSyncRuntime describes one remote orchestrator runtime in a drift snapshot.
type RemoteSyncRuntime struct {
	ID       string `json:"id,omitempty"`
	Provider string `json:"provider,omitempty"`
	Status   string `json:"status,omitempty"`
}

// RemoteSyncAgent describes one remote orchestrator agent in a drift snapshot.
// Skills lists assigned skill names (or IDs when a name cannot be resolved).
type RemoteSyncAgent struct {
	ID                   string                    `json:"id,omitempty"`
	RoleKey              string                    `json:"role_key,omitempty"`
	Name                 string                    `json:"name,omitempty"`
	Description          string                    `json:"description,omitempty"`
	Visibility           string                    `json:"visibility,omitempty"`
	RuntimeProvider      string                    `json:"runtime_provider,omitempty"`
	InstructionsSHA256   string                    `json:"instructions_sha256,omitempty"`
	Model                string                    `json:"model,omitempty"`
	ThinkingLevel        string                    `json:"thinking_level,omitempty"`
	MaxConcurrentTasks   int                       `json:"max_concurrent_tasks,omitempty"`
	Skills               []string                  `json:"skills,omitempty"`
	CustomArgs           []string                  `json:"custom_args,omitempty"`
	ConversationStarters []SyncConversationStarter `json:"conversation_starters,omitempty"`
	Archived             bool                      `json:"archived,omitempty"`
}

// RemoteSyncAutopilot describes one remote orchestrator autopilot in a drift snapshot.
// Agent is the assignee agent name and Project the project title.
type RemoteSyncAutopilot struct {
	ID                 string   `json:"id,omitempty"`
	Title              string   `json:"title,omitempty"`
	Name               string   `json:"name,omitempty"`
	IssueTitleTemplate string   `json:"issue_title_template,omitempty"`
	Cron               string   `json:"cron,omitempty"`
	Timezone           string   `json:"timezone,omitempty"`
	TriggerID          string   `json:"trigger_id,omitempty"`
	Description        string   `json:"description,omitempty"`
	Agent              string   `json:"agent,omitempty"`
	Project            string   `json:"project,omitempty"`
	Status             string   `json:"status,omitempty"`
	CreatedByID        string   `json:"created_by_id,omitempty"`
	CreatedByType      string   `json:"created_by_type,omitempty"`
	Subscribers        []string `json:"subscribers,omitempty"`
	Archived           bool     `json:"archived,omitempty"`
}

// RemoteSyncSkillFile describes one auxiliary file stored with a remote skill. ContentSHA256 is
// the SHA-256 of the whitespace-trimmed file content.
type RemoteSyncSkillFile struct {
	ID            string `json:"id,omitempty"`
	Path          string `json:"path"`
	ContentSHA256 string `json:"content_sha256,omitempty"`
}

// RemoteSyncSkill describes one remote skill. Content is only populated for deep-read skills.
type RemoteSyncSkill struct {
	ID          string                `json:"id,omitempty"`
	Name        string                `json:"name,omitempty"`
	Description string                `json:"description,omitempty"`
	Content     string                `json:"content,omitempty"`
	Revision    int64                 `json:"revision,omitempty"`
	Files       []RemoteSyncSkillFile `json:"files,omitempty"`
	Deep        bool                  `json:"deep,omitempty"`
	Archived    bool                  `json:"archived,omitempty"`
}

// RemoteSyncSquadMember describes one squad membership (Name is the agent name when resolvable).
type RemoteSyncSquadMember struct {
	ID   string `json:"id,omitempty"`
	Name string `json:"name,omitempty"`
	Type string `json:"type,omitempty"`
	Role string `json:"role,omitempty"`
}

// RemoteSyncSquad describes one remote squad including leader and membership.
type RemoteSyncSquad struct {
	ID                 string                  `json:"id,omitempty"`
	Name               string                  `json:"name,omitempty"`
	Description        string                  `json:"description,omitempty"`
	Leader             string                  `json:"leader,omitempty"`
	LeaderID           string                  `json:"leader_id,omitempty"`
	HandoffMode        string                  `json:"handoff_mode,omitempty"`
	InstructionsSHA256 string                  `json:"instructions_sha256,omitempty"`
	Members            []RemoteSyncSquadMember `json:"members,omitempty"`
	Archived           bool                    `json:"archived,omitempty"`
}

// RemoteSyncLabel describes one remote label.
type RemoteSyncLabel struct {
	ID          string `json:"id,omitempty"`
	Name        string `json:"name,omitempty"`
	Color       string `json:"color,omitempty"`
	Description string `json:"description,omitempty"`
}

// RemoteSyncSnapshot is the normalized external orchestrator state used by drift checks and apply.
// WorkspaceSettings is nil when the target cannot read workspace settings.
type RemoteSyncSnapshot struct {
	WorkspaceSettings map[string]any        `json:"workspace_settings,omitempty"`
	Runtimes          []RemoteSyncRuntime   `json:"runtimes,omitempty"`
	Skills            []RemoteSyncSkill     `json:"skills,omitempty"`
	Projects          []RemoteSyncProject   `json:"projects"`
	Agents            []RemoteSyncAgent     `json:"agents"`
	Squads            []RemoteSyncSquad     `json:"squads,omitempty"`
	Labels            []RemoteSyncLabel     `json:"labels,omitempty"`
	Autopilots        []RemoteSyncAutopilot `json:"autopilots"`
}

// SyncableOrchestrator abstracts one-way SSOT synchronization and drift verification
// to an external multi-agent orchestrator.
//
// Deprecated: implement SyncTarget instead. The `xtwin sync` CLI resolves SyncTarget
// implementations and renders plans, diffs, and drift in an orchestrator-neutral layer.
type SyncableOrchestrator interface {
	Name() string
	Plan(ctx context.Context, workspaceRoot, manifestPath string) (SyncPlan, error)
	Apply(ctx context.Context, workspaceRoot, manifestPath string, dryRun bool) (SyncResult, error)
	VerifyDrift(ctx context.Context, workspaceRoot, manifestPath string, live bool, snapshot *RemoteSyncSnapshot) (DriftReport, error)
}
