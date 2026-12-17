package orchsync

import (
	"fmt"
	"path/filepath"
	"regexp"
	"strings"
	"unicode/utf8"

	"gopkg.in/yaml.v3"

	"github.com/double12gzh/xtwin/internal/config"
	"github.com/double12gzh/xtwin/pkg/errcode"
	"github.com/double12gzh/xtwin/pkg/sdk"
)

const (
	// DefaultManifestRel is the workspace-relative default sync manifest path.
	DefaultManifestRel = "sync/orchestrator-sync.yaml"
	// DefaultAutopilotTimezone is used for schedule triggers when a manifest omits timezone.
	DefaultAutopilotTimezone = "UTC"
	// maxPromptRunes bounds rendered agent personas (SOUL + MEMORY) to keep orchestrator prompts sane.
	maxPromptRunes = 22000

	noteMetadataNotSynced = "agents[].team, squads[].team and projects[].agents are local grouping metadata and are not synced by design"
)

var (
	reUnexpandedPlaceholder = regexp.MustCompile(`\{\{[^{}]*\}\}`)
	rePersonalPath          = regexp.MustCompile(`/(?:Users|home)/([A-Za-z0-9_][A-Za-z0-9_.-]*)`)
)

// Bundle is a loaded, rendered, and locally validated sync manifest.
type Bundle struct {
	WorkspaceRoot string
	Spec          sdk.OrchestratorSyncSpec
	Plan          sdk.SyncPlan

	configAgents      map[string]struct{}
	agents            []agentEntry
	skills            []skillPack
	squadInstructions map[string]string
	autopilotPrompts  map[string]string
	issues            []sdk.DriftItem
}

type agentEntry struct {
	spec     sdk.SyncAgentSpec
	rendered sdk.SyncRenderedAgent
	persona  string
}

// TargetPlugin returns the manifest's declared sync target plugin name.
func (b *Bundle) TargetPlugin() string {
	return strings.TrimSpace(b.Spec.TargetPlugin)
}

// Load parses the workspace config and sync manifest, renders personas, skill packs, squad
// instructions, and autopilot prompts, and records local rendering issues.
func Load(workspaceRoot, manifestPath string) (*Bundle, error) {
	wsAbs, err := resolveRegularDir(workspaceRoot)
	if err != nil {
		return nil, errcode.ErrConfigInvalid.WithMsg("invalid workspace root").Wrap(err)
	}
	cfg, err := config.LoadIsolated(wsAbs, "")
	if err != nil {
		return nil, errcode.ErrConfigInvalid.WithMsg("failed loading workspace config.yaml").Wrap(err)
	}

	manifestRel := strings.TrimSpace(manifestPath)
	if manifestRel == "" {
		manifestRel = DefaultManifestRel
	}
	specRaw, err := readConfinedFile(wsAbs, manifestRel)
	if err != nil {
		return nil, errcode.ErrConfigInvalid.WithMsg("failed reading orchestrator sync manifest").Wrap(err)
	}
	var spec sdk.OrchestratorSyncSpec
	if err := yaml.Unmarshal([]byte(specRaw), &spec); err != nil {
		return nil, errcode.ErrConfigInvalid.WithMsg("invalid orchestrator sync manifest YAML").Wrap(err)
	}
	spec.TargetPlugin = strings.TrimSpace(spec.TargetPlugin)
	if spec.TargetPlugin == "" {
		return nil, errcode.ErrConfigInvalid.WithMsg("orchestrator sync manifest must declare target_plugin")
	}
	if strings.TrimSpace(spec.Version) == "" {
		spec.Version = "1"
	}

	b := &Bundle{
		WorkspaceRoot:     wsAbs,
		Spec:              spec,
		configAgents:      make(map[string]struct{}, len(cfg.Agents)),
		squadInstructions: make(map[string]string, len(spec.Squads)),
		autopilotPrompts:  make(map[string]string, len(spec.Autopilots)),
	}
	for name := range cfg.Agents {
		b.configAgents[name] = struct{}{}
	}

	b.Spec.SkillAssignment = normalizeMode(spec.SkillAssignment)
	b.Spec.MemberReconcile = normalizeMode(spec.MemberReconcile)
	for field, mode := range map[string]string{"skill_assignment": b.Spec.SkillAssignment, "member_reconcile": b.Spec.MemberReconcile} {
		if mode != sdk.SyncModeAdditive && mode != sdk.SyncModeExact {
			b.issues = append(b.issues, sdk.DriftItem{
				Kind:   "invalid_sync_mode",
				Target: field,
				Detail: fmt.Sprintf("%s must be %q or %q, got %q", field, sdk.SyncModeAdditive, sdk.SyncModeExact, mode),
			})
		}
	}

	fragmentDirs := []string{filepath.Join(wsAbs, "agents", "fragments")}
	for _, relDir := range spec.FragmentsDirs {
		if strings.TrimSpace(relDir) == "" {
			continue
		}
		if absDir, dErr := resolveConfinedDir(wsAbs, relDir); dErr == nil {
			fragmentDirs = append(fragmentDirs, absDir)
		}
	}

	skillsRel := firstNonEmpty(spec.SkillsDir, "plugins")
	skillsAbs, dErr := resolveConfinedDir(wsAbs, skillsRel)
	if dErr != nil {
		skillsAbs = filepath.Join(wsAbs, "plugins")
	}
	var notes []string
	packs, skillIssues, skillNotes := scanSkillPacks(skillsAbs)
	b.skills = packs
	b.issues = append(b.issues, skillIssues...)
	notes = append(notes, skillNotes...)

	b.renderAgents(cfg, fragmentDirs)
	notes = append(notes, b.renderPlaybooks()...)
	if hasMetadataOnlyFields(spec) {
		notes = append(notes, noteMetadataNotSynced)
	}

	wsName := firstNonEmpty(cfg.Workspace.Name, filepath.Base(wsAbs))
	renderedAgents := make([]sdk.SyncRenderedAgent, 0, len(b.agents))
	for _, ag := range b.agents {
		renderedAgents = append(renderedAgents, ag.rendered)
	}
	renderedSkills := make([]sdk.SyncRenderedSkill, 0, len(b.skills))
	for _, sk := range b.skills {
		renderedSkills = append(renderedSkills, sk.rendered)
	}
	b.Plan = sdk.SyncPlan{
		Version:            b.Spec.Version,
		TargetPlugin:       b.Spec.TargetPlugin,
		WorkspaceName:      wsName,
		ExternalSkills:     spec.ExternalSkills,
		ManagedOnlySkills:  spec.ManagedOnlySkills,
		ArchivedAgents:     spec.ArchivedAgents,
		SkillAssignment:    b.Spec.SkillAssignment,
		MemberReconcile:    b.Spec.MemberReconcile,
		WorkspaceSettings:  spec.WorkspaceSettings,
		Projects:           nonNilSlice(spec.Projects),
		Labels:             nonNilSlice(spec.Labels),
		Squads:             nonNilSlice(spec.Squads),
		Agents:             renderedAgents,
		Skills:             renderedSkills,
		Autopilots:         nonNilSlice(spec.Autopilots),
		UnmanagedAllowlist: spec.UnmanagedAllowlist,
		Notes:              notes,
	}
	return b, nil
}

func normalizeMode(mode string) string {
	m := strings.ToLower(strings.TrimSpace(mode))
	if m == "" {
		return sdk.SyncModeAdditive
	}
	return m
}

func hasMetadataOnlyFields(spec sdk.OrchestratorSyncSpec) bool {
	for _, ag := range spec.Agents {
		if strings.TrimSpace(ag.Team) != "" {
			return true
		}
	}
	for _, sq := range spec.Squads {
		if strings.TrimSpace(sq.Team) != "" {
			return true
		}
	}
	for _, p := range spec.Projects {
		if len(p.Agents) > 0 {
			return true
		}
	}
	return false
}

func (b *Bundle) renderAgents(cfg *config.Config, fragmentDirs []string) {
	b.agents = make([]agentEntry, 0, len(b.Spec.Agents))
	for _, ag := range b.Spec.Agents {
		rk := strings.TrimSpace(ag.RoleKey)
		agCfg := cfg.Agents[rk]
		soulRel := firstNonEmpty(agCfg.SoulFile, fmt.Sprintf("./agents/%s/SOUL.md", rk))
		persona, issues := RenderPersona(b.WorkspaceRoot, rk, soulRel, agCfg.MemoryFile, fragmentDirs)
		b.issues = append(b.issues, issues...)
		b.issues = append(b.issues, personaIssues(rk, persona)...)

		skillList := ag.Skills
		if skillList == nil {
			skillList = []string{}
		}
		maxTasks := ag.MaxConcurrentTasks
		if maxTasks < 0 {
			maxTasks = 0
		}
		b.agents = append(b.agents, agentEntry{
			spec:    ag,
			persona: persona,
			rendered: sdk.SyncRenderedAgent{
				RoleKey:              rk,
				DisplayName:          firstNonEmpty(ag.DisplayName, rk),
				Description:          strings.TrimSpace(ag.Description),
				Visibility:           strings.TrimSpace(ag.Visibility),
				Team:                 strings.TrimSpace(ag.Team),
				RuntimeProvider:      strings.TrimSpace(ag.RuntimeProvider),
				Model:                strings.TrimSpace(ag.Model),
				ThinkingLevel:        strings.TrimSpace(ag.ThinkingLevel),
				MaxConcurrentTasks:   maxTasks,
				Skills:               skillList,
				CustomArgs:           ag.CustomArgs,
				ConversationStarters: ag.ConversationStarters,
				SoulFile:             workspaceRelative(b.WorkspaceRoot, soulRel),
				MemoryFile:           workspaceRelative(b.WorkspaceRoot, agCfg.MemoryFile),
				InstructionsChars:    utf8.RuneCountInString(persona),
				InstructionsSHA256:   SHA256Hex(persona),
			},
		})
	}
}

func personaIssues(rk, persona string) []sdk.DriftItem {
	if persona == "" {
		return nil
	}
	var issues []sdk.DriftItem
	if chars := utf8.RuneCountInString(persona); chars > maxPromptRunes {
		issues = append(issues, sdk.DriftItem{
			Kind:   "prompt_budget",
			Target: rk,
			Detail: fmt.Sprintf("Rendered persona exceeds %d runes (%d)", maxPromptRunes, chars),
		})
	}
	if reUnexpandedPlaceholder.MatchString(persona) {
		issues = append(issues, sdk.DriftItem{
			Kind:   "unexpanded_placeholder",
			Target: rk,
			Detail: "Unexpanded {{...}} placeholder in persona",
		})
	}
	for _, m := range rePersonalPath.FindAllStringSubmatch(persona, -1) {
		if len(m) >= 2 && !isBenignPathUser(m[1]) {
			issues = append(issues, sdk.DriftItem{
				Kind:   "pii_personal_path",
				Target: rk,
				Detail: fmt.Sprintf("Personal home path %s found in persona", m[0]),
			})
		}
	}
	return issues
}

func isBenignPathUser(user string) bool {
	switch strings.ToLower(strings.TrimSpace(user)) {
	case "xxx", "user", "example", "demo", "runner":
		return true
	default:
		return false
	}
}

func workspaceRelative(wsAbs, p string) string {
	clean := strings.TrimSpace(p)
	if clean == "" || !filepath.IsAbs(clean) {
		return clean
	}
	if rel, err := filepath.Rel(wsAbs, clean); err == nil && !strings.HasPrefix(rel, "..") {
		return "./" + filepath.ToSlash(rel)
	}
	return clean
}

// renderPlaybooks reads squad and autopilot playbook files. Playbook read failures are reported
// by local validation; here only successfully read content is recorded.
func (b *Bundle) renderPlaybooks() []string {
	var notes []string
	for _, sq := range b.Spec.Squads {
		if pb := strings.TrimSpace(sq.PlaybookFile); pb != "" {
			if raw, err := readConfinedFile(b.WorkspaceRoot, pb); err == nil {
				b.squadInstructions[strings.TrimSpace(sq.Name)] = strings.TrimSpace(raw)
			}
		}
	}
	for _, ap := range b.Spec.Autopilots {
		title := autopilotTitle(ap)
		pb := strings.TrimSpace(ap.PlaybookFile)
		if pb == "" {
			if desc := strings.TrimSpace(ap.Description); desc != "" {
				b.autopilotPrompts[title] = desc
			}
			continue
		}
		if raw, err := readConfinedFile(b.WorkspaceRoot, pb); err == nil {
			b.autopilotPrompts[title] = strings.TrimSpace(raw)
		}
		if strings.TrimSpace(ap.Description) != "" {
			notes = append(notes, fmt.Sprintf("autopilot %s: description superseded by playbook_file (kept as local documentation)", title))
		}
	}
	return notes
}

func projectTitle(p sdk.SyncProjectSpec) string {
	return firstNonEmpty(p.DisplayName, p.Key)
}

func autopilotTitle(ap sdk.SyncAutopilotSpec) string {
	return firstNonEmpty(ap.Title, ap.Name)
}

func (b *Bundle) displayNameOf(roleKey string) string {
	for _, ag := range b.agents {
		if ag.rendered.RoleKey == roleKey {
			return ag.rendered.DisplayName
		}
	}
	return roleKey
}
