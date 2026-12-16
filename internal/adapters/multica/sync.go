package multica

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"unicode/utf8"

	"gopkg.in/yaml.v3"

	"github.com/double12gzh/xtwin/internal/config"
	"github.com/double12gzh/xtwin/internal/skills"
	"github.com/double12gzh/xtwin/pkg/errcode"
	"github.com/double12gzh/xtwin/pkg/logger"
	"github.com/double12gzh/xtwin/pkg/sdk"
)

const (
	defaultSyncManifestRel = "sync/orchestrator-sync.yaml"
	maxSyncPromptRunes     = 22000
	defaultAutopilotTZ     = "UTC"
)

var (
	_ sdk.SyncableOrchestrator = (*Executor)(nil)

	reSyncUnexpandedPlaceholder = regexp.MustCompile(`\{\{[^{}]*\}\}`)
	reSyncPersonalPath          = regexp.MustCompile(`/(?:Users|home)/([A-Za-z0-9_][A-Za-z0-9_.-]*)`)
	reSyncCron5Field            = regexp.MustCompile(`^\S+\s+\S+\s+\S+\s+\S+\s+\S+$`)
	reSyncHexColor              = regexp.MustCompile(`^#[0-9a-fA-F]{6}$`)
)

type loadedSyncBundle struct {
	workspaceRoot string
	cfg           syncWorkspaceConfigView
	spec          sdk.OrchestratorSyncSpec
	fragmentDirs  []string
	skillsDir     string
	plan          sdk.SyncPlan
	skillIssues   []sdk.DriftItem
	agentIssues   []sdk.DriftItem
}

type syncWorkspaceConfigView struct {
	Workspace struct {
		Name string `yaml:"name"`
	} `yaml:"workspace"`
	Agents map[string]struct {
		SoulFile string `yaml:"soul_file"`
	} `yaml:"agents"`
}

// Plan parses workspace config and orchestrator-sync.yaml, expands prompt fragments,
// hashes rendered instructions and declarative skills, and returns a normalized SyncPlan.
func (e *Executor) Plan(_ context.Context, workspaceRoot, manifestPath string) (sdk.SyncPlan, error) {
	bundle, err := loadSyncBundle(workspaceRoot, manifestPath)
	if err != nil {
		return sdk.SyncPlan{}, err
	}
	return bundle.plan, nil
}

// VerifyDrift validates local SSOT consistency and optionally compares against a live
// Multica CLI snapshot (`live=true`) or caller-supplied RemoteSyncSnapshot.
func (e *Executor) VerifyDrift(
	ctx context.Context,
	workspaceRoot, manifestPath string,
	live bool,
	snapshot *sdk.RemoteSyncSnapshot,
) (sdk.DriftReport, error) {
	bundle, err := loadSyncBundle(workspaceRoot, manifestPath)
	if err != nil {
		return sdk.DriftReport{}, err
	}

	drifts := collectLocalSSOTDrifts(bundle)
	snap := snapshot
	if live && snap == nil {
		collected, colErr := e.CollectRemoteSnapshot(ctx)
		if colErr != nil {
			return sdk.DriftReport{}, colErr
		}
		snap = &collected
	}
	if snap != nil {
		drifts = append(drifts, compareRemoteSnapshotDrift(bundle, *snap)...)
	}
	if drifts == nil {
		drifts = []sdk.DriftItem{}
	}

	return sdk.DriftReport{
		OK:             len(drifts) == 0,
		Workspace:      bundle.workspaceRoot,
		AgentCount:     len(bundle.plan.Agents),
		ProjectCount:   len(bundle.plan.Projects),
		SquadCount:     len(bundle.plan.Squads),
		SkillCount:     len(bundle.plan.Skills),
		AutopilotCount: len(bundle.plan.Autopilots),
		DriftCount:     len(drifts),
		Drifts:         drifts,
	}, nil
}

// Apply verifies local SSOT invariants fail-closed and performs one-way SSOT -> Multica reconciliation
// when dryRun is false. When dryRun is true, no external mutations are issued.
func (e *Executor) Apply(ctx context.Context, workspaceRoot, manifestPath string, dryRun bool) (sdk.SyncResult, error) {
	driftReport, err := e.VerifyDrift(ctx, workspaceRoot, manifestPath, false, nil)
	if err != nil {
		return sdk.SyncResult{}, err
	}
	bundle, err := loadSyncBundle(workspaceRoot, manifestPath)
	if err != nil {
		return sdk.SyncResult{}, err
	}
	summary := buildSyncSummary(bundle.plan)
	if !driftReport.OK {
		return sdk.SyncResult{
			OK:           false,
			Mode:         syncModeLabel(dryRun),
			Applied:      false,
			TargetPlugin: bundle.plan.TargetPlugin,
			Summary:      summary,
			DriftReport:  &driftReport,
			Errors:       []string{"SSOT preflight drift check failed"},
		}, nil
	}
	if dryRun {
		return sdk.SyncResult{
			OK:           true,
			Mode:         "dry-run",
			Applied:      false,
			TargetPlugin: bundle.plan.TargetPlugin,
			Summary:      summary,
			Plan:         &bundle.plan,
		}, nil
	}

	remote, err := e.CollectRemoteSnapshot(ctx)
	if err != nil {
		return sdk.SyncResult{
			OK:           false,
			Mode:         "apply",
			Applied:      false,
			TargetPlugin: bundle.plan.TargetPlugin,
			Summary:      summary,
			Errors:       []string{logger.RedactSecrets(err.Error())},
		}, nil
	}

	changes := map[string]sdk.SyncBucketChanges{
		"projects":   {Created: []string{}, Unchanged: []string{}},
		"agents":     {Created: []string{}, Updated: []string{}, Unchanged: []string{}},
		"autopilots": {Created: []string{}, Updated: []string{}, Unchanged: []string{}},
	}
	var errs []string

	projByTitle := e.reconcileSyncProjects(ctx, bundle.plan.Projects, remote.Projects, changes, &errs)
	e.reconcileSyncAgents(ctx, bundle, remote.Agents, changes, &errs)
	e.reconcileSyncAutopilots(ctx, bundle.plan, remote.Autopilots, projByTitle, changes, &errs)

	return sdk.SyncResult{
		OK:           len(errs) == 0,
		Mode:         "apply",
		Applied:      len(errs) == 0,
		TargetPlugin: bundle.plan.TargetPlugin,
		Summary:      summary,
		Changes:      changes,
		Errors:       errs,
	}, nil
}

// CollectRemoteSnapshot queries live Multica projects, agents, and autopilots (including schedule triggers).
func (e *Executor) CollectRemoteSnapshot(ctx context.Context) (sdk.RemoteSyncSnapshot, error) {
	query := func(subcmd []string, keys ...string) ([]map[string]any, error) {
		args := append(append([]string(nil), subcmd...), flagOutput, outputJSON)
		args = e.appendScopeFlags(args)
		stdout, stderr, err := e.runCLI(ctx, args)
		if err != nil {
			detail := strings.TrimSpace(stderr)
			if detail == "" {
				detail = strings.TrimSpace(stdout)
			}
			return nil, errcode.ErrExecutorFailed.WithMsg(fmt.Sprintf("multica %s failed: %s", strings.Join(subcmd, " "), logger.RedactSecrets(detail))).Wrap(err)
		}
		items, parseErr := parseEnvelopeSlice(stdout, keys...)
		if parseErr != nil {
			return nil, parseErr
		}
		return items, nil
	}

	rawProjects, err := query([]string{cmdProject, "list"}, "projects")
	if err != nil {
		return sdk.RemoteSyncSnapshot{}, err
	}
	rawAgents, err := query([]string{cmdAgent, "list"}, "agents")
	if err != nil {
		return sdk.RemoteSyncSnapshot{}, err
	}
	rawAutopilots, err := query([]string{"autopilot", "list"}, "autopilots")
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
		title := firstNonEmpty(mapString(p, "title", "name"))
		snap.Projects = append(snap.Projects, sdk.RemoteSyncProject{
			ID:          mapString(p, "id"),
			Title:       title,
			DisplayName: title,
		})
	}
	for _, a := range rawAgents {
		if mapString(a, "archived_at") != "" {
			continue
		}
		instr := mapString(a, "instructions")
		sha := mapString(a, "instructions_sha256")
		if sha == "" && instr != "" {
			sha = sha256Hex(instr)
		}
		snap.Agents = append(snap.Agents, sdk.RemoteSyncAgent{
			ID:                 mapString(a, "id"),
			RoleKey:            firstNonEmpty(mapString(a, "role_key", "name")),
			Name:               mapString(a, "name"),
			InstructionsSHA256: sha,
		})
	}
	for _, ap := range rawAutopilots {
		apID := mapString(ap, "id")
		cron := firstNonEmpty(mapString(ap, "cron", "schedule"))
		tz := mapString(ap, "timezone")
		trigID := ""
		if cron == "" && apID != "" {
			tArgs := e.appendScopeFlags([]string{"autopilot", "trigger-list", apID, flagOutput, outputJSON})
			tOut, _, tErr := e.runCLI(ctx, tArgs)
			if tErr == nil && strings.TrimSpace(tOut) != "" {
				if trigs, trErr := parseEnvelopeSlice(tOut, "triggers"); trErr == nil {
					for _, tr := range trigs {
						if strings.EqualFold(mapString(tr, "kind"), "schedule") {
							cron = firstNonEmpty(mapString(tr, "cron_expression", "cron"))
							tz = mapString(tr, "timezone")
							trigID = mapString(tr, "id")
							break
						}
					}
				}
			}
		}
		title := firstNonEmpty(mapString(ap, "title", "name"))
		name := firstNonEmpty(mapString(ap, "name", "title"))
		snap.Autopilots = append(snap.Autopilots, sdk.RemoteSyncAutopilot{
			ID:          apID,
			Title:       title,
			Name:        name,
			Cron:        cron,
			Timezone:    tz,
			TriggerID:   trigID,
			Description: mapString(ap, "description"),
		})
	}
	return snap, nil
}

func loadSyncBundle(workspaceRoot, manifestPath string) (*loadedSyncBundle, error) {
	wsAbs, err := resolveRegularDir(workspaceRoot)
	if err != nil {
		return nil, errcode.ErrConfigInvalid.WithMsg("invalid workspace root").Wrap(err)
	}
	loadedCfg, err := config.LoadIsolated(wsAbs, "")
	if err != nil {
		return nil, errcode.ErrConfigInvalid.WithMsg("failed loading workspace config.yaml").Wrap(err)
	}
	var cfgView syncWorkspaceConfigView
	cfgView.Workspace.Name = loadedCfg.Workspace.Name
	cfgView.Agents = make(map[string]struct {
		SoulFile string `yaml:"soul_file"`
	}, len(loadedCfg.Agents))
	for name, ag := range loadedCfg.Agents {
		cfgView.Agents[name] = struct {
			SoulFile string `yaml:"soul_file"`
		}{SoulFile: ag.SoulFile}
	}

	manifestRel := strings.TrimSpace(manifestPath)
	if manifestRel == "" {
		manifestRel = defaultSyncManifestRel
	}
	manifestAbs, err := resolveConfinedRegularPath(wsAbs, manifestRel)
	if err != nil {
		return nil, errcode.ErrConfigInvalid.WithMsg("invalid sync manifest path").Wrap(err)
	}
	specRaw, err := os.ReadFile(manifestAbs) // #nosec G304 -- confined regular file inside workspace root
	if err != nil {
		return nil, errcode.ErrConfigInvalid.WithMsg("failed reading orchestrator sync manifest").Wrap(err)
	}
	var spec sdk.OrchestratorSyncSpec
	if err := yaml.Unmarshal(specRaw, &spec); err != nil {
		return nil, errcode.ErrConfigInvalid.WithMsg("invalid orchestrator sync manifest YAML").Wrap(err)
	}
	if strings.TrimSpace(spec.Version) == "" {
		spec.Version = "1"
	}
	if strings.TrimSpace(spec.TargetPlugin) == "" {
		spec.TargetPlugin = adapterName
	}

	fragmentDirs := make([]string, 0, 1+len(spec.FragmentsDirs))
	defaultFrags := filepath.Join(wsAbs, "agents", "fragments")
	fragmentDirs = append(fragmentDirs, defaultFrags)
	for _, relDir := range spec.FragmentsDirs {
		if absDir, ok := confineSubdir(wsAbs, relDir); ok {
			fragmentDirs = append(fragmentDirs, absDir)
		}
	}

	skillsRel := strings.TrimSpace(spec.SkillsDir)
	if skillsRel == "" {
		skillsRel = "plugins"
	}
	skillsAbs, err := resolveConfinedDir(wsAbs, skillsRel)
	if err != nil {
		skillsAbs = filepath.Join(wsAbs, "plugins")
	}

	renderedSkills, skillIssues := scanDeclarativeSkills(skillsAbs)
	renderedAgents, agentIssues := renderSyncAgents(wsAbs, cfgView, spec, fragmentDirs)

	wsName := strings.TrimSpace(cfgView.Workspace.Name)
	if wsName == "" {
		wsName = filepath.Base(wsAbs)
	}

	plan := sdk.SyncPlan{
		Version:            spec.Version,
		TargetPlugin:       spec.TargetPlugin,
		WorkspaceName:      wsName,
		WorkspaceSettings:  spec.WorkspaceSettings,
		Projects:           nonNilSlice(spec.Projects),
		Labels:             nonNilSlice(spec.Labels),
		Squads:             nonNilSlice(spec.Squads),
		Agents:             renderedAgents,
		Skills:             renderedSkills,
		Autopilots:         nonNilSlice(spec.Autopilots),
		UnmanagedAllowlist: spec.UnmanagedAllowlist,
	}

	return &loadedSyncBundle{
		workspaceRoot: wsAbs,
		cfg:           cfgView,
		spec:          spec,
		fragmentDirs:  fragmentDirs,
		skillsDir:     skillsAbs,
		plan:          plan,
		skillIssues:   skillIssues,
		agentIssues:   agentIssues,
	}, nil
}

func scanDeclarativeSkills(skillsDir string) ([]sdk.SyncRenderedSkill, []sdk.DriftItem) {
	entries, err := os.ReadDir(skillsDir)
	if err != nil {
		return []sdk.SyncRenderedSkill{}, nil
	}
	rendered := make([]sdk.SyncRenderedSkill, 0, len(entries))
	var issues []sdk.DriftItem
	for _, entry := range entries {
		if !entry.IsDir() {
			continue
		}
		packDir := filepath.Join(skillsDir, entry.Name())
		pyaml := filepath.Join(packDir, "plugin.yaml")
		info, lErr := os.Lstat(pyaml)
		if lErr != nil || info.Mode()&os.ModeSymlink != 0 || !info.Mode().IsRegular() {
			continue
		}
		pmRaw, rErr := os.ReadFile(pyaml) // #nosec G304 -- confined workspace plugin manifest
		if rErr != nil {
			continue
		}
		var pm struct {
			Name      string `yaml:"name"`
			Transport string `yaml:"transport"`
			Kind      string `yaml:"kind"`
		}
		_ = yaml.Unmarshal(pmRaw, &pm)
		name := firstNonEmpty(pm.Name, entry.Name())
		transport := firstNonEmpty(pm.Transport, "declarative")
		kind := firstNonEmpty(pm.Kind, "pack")

		skillSHA := ""
		skillPath := filepath.Join(packDir, "SKILL.md")
		if sInfo, sErr := os.Lstat(skillPath); sErr == nil && sInfo.Mode()&os.ModeSymlink == 0 && sInfo.Mode().IsRegular() {
			if sRaw, srErr := os.ReadFile(skillPath); srErr == nil { // #nosec G304 -- confined workspace SKILL.md
				skillSHA = sha256Hex(string(sRaw))
				if _, fmErr := skills.ValidateSkillFrontmatter(sRaw); fmErr != nil {
					issues = append(issues, sdk.DriftItem{
						Kind:   "invalid_skill_frontmatter",
						Target: name,
						Detail: fmErr.Error(),
					})
				}
			}
		}
		rendered = append(rendered, sdk.SyncRenderedSkill{
			Name:        name,
			Transport:   transport,
			Kind:        kind,
			SkillSHA256: skillSHA,
		})
	}
	sort.Slice(rendered, func(i, j int) bool { return rendered[i].Name < rendered[j].Name })
	return rendered, issues
}

func renderSyncAgents(
	wsAbs string,
	cfg syncWorkspaceConfigView,
	spec sdk.OrchestratorSyncSpec,
	fragmentDirs []string,
) ([]sdk.SyncRenderedAgent, []sdk.DriftItem) {
	out := make([]sdk.SyncRenderedAgent, 0, len(spec.Agents))
	var issues []sdk.DriftItem

	for _, ag := range spec.Agents {
		rk := strings.TrimSpace(ag.RoleKey)
		agCfg := cfg.Agents[rk]
		soulRel := firstNonEmpty(agCfg.SoulFile, fmt.Sprintf("./agents/%s/SOUL.md", rk))

		expanded := ""
		if soulAbs, err := resolveConfinedRegularPath(wsAbs, soulRel); err != nil {
			issues = append(issues, sdk.DriftItem{
				Kind:   "missing_soul",
				Target: rk,
				Detail: fmt.Sprintf("Missing or invalid SOUL file %s", soulRel),
			})
		} else if rawBytes, rErr := os.ReadFile(soulAbs); rErr != nil { // #nosec G304 -- confined SOUL.md inside workspace root
			issues = append(issues, sdk.DriftItem{
				Kind:   "missing_soul",
				Target: rk,
				Detail: fmt.Sprintf("Failed reading SOUL file %s: %v", soulRel, rErr),
			})
		} else {
			trimmed := strings.TrimSpace(string(rawBytes))
			exp, expErr := config.ExpandPromptFragments(trimmed, fragmentDirs...)
			if expErr != nil {
				issues = append(issues, sdk.DriftItem{
					Kind:   "invalid_soul_fragments",
					Target: rk,
					Detail: expErr.Error(),
				})
				expanded = trimmed
			} else {
				expanded = exp
			}
		}

		maxTasks := ag.MaxConcurrentTasks
		if maxTasks <= 0 {
			maxTasks = 1
		}
		skillList := ag.Skills
		if skillList == nil {
			skillList = []string{}
		}
		chars := utf8.RuneCountInString(expanded)
		if expanded != "" {
			if chars > maxSyncPromptRunes {
				issues = append(issues, sdk.DriftItem{
					Kind:   "prompt_budget",
					Target: rk,
					Detail: fmt.Sprintf("Expanded SOUL exceeds %d runes (%d)", maxSyncPromptRunes, chars),
				})
			}
			if reSyncUnexpandedPlaceholder.MatchString(expanded) {
				issues = append(issues, sdk.DriftItem{
					Kind:   "unexpanded_placeholder",
					Target: rk,
					Detail: "Unexpanded {{...}} placeholder in SOUL",
				})
			}
			for _, m := range reSyncPersonalPath.FindAllStringSubmatch(expanded, -1) {
				if len(m) >= 2 && !isBenignSyncPathUser(m[1]) {
					issues = append(issues, sdk.DriftItem{
						Kind:   "pii_personal_path",
						Target: rk,
						Detail: fmt.Sprintf("Personal home path %s found in SOUL", m[0]),
					})
				}
			}
		}

		out = append(out, sdk.SyncRenderedAgent{
			RoleKey:              rk,
			DisplayName:          firstNonEmpty(ag.DisplayName, rk),
			Team:                 strings.TrimSpace(ag.Team),
			Model:                strings.TrimSpace(ag.Model),
			ThinkingLevel:        strings.TrimSpace(ag.ThinkingLevel),
			MaxConcurrentTasks:   maxTasks,
			Skills:               skillList,
			CustomArgs:           ag.CustomArgs,
			ConversationStarters: ag.ConversationStarters,
			SoulFile:             soulRel,
			InstructionsChars:    chars,
			InstructionsSHA256:   sha256Hex(expanded),
		})
	}
	return out, issues
}

func collectLocalSSOTDrifts(bundle *loadedSyncBundle) []sdk.DriftItem {
	var drifts []sdk.DriftItem
	drifts = append(drifts, bundle.agentIssues...)
	drifts = append(drifts, bundle.skillIssues...)

	manifestAgents := make(map[string]struct{}, len(bundle.plan.Agents))
	for _, ag := range bundle.plan.Agents {
		manifestAgents[ag.RoleKey] = struct{}{}
	}
	cfgKeys := make([]string, 0, len(bundle.cfg.Agents))
	for k := range bundle.cfg.Agents {
		cfgKeys = append(cfgKeys, k)
	}
	sort.Strings(cfgKeys)
	for _, k := range cfgKeys {
		if _, ok := manifestAgents[k]; !ok {
			drifts = append(drifts, sdk.DriftItem{
				Kind:   "missing_in_sync_manifest",
				Target: k,
				Detail: "Agent in config.yaml missing from orchestrator-sync.yaml",
			})
		}
	}

	skillSet := make(map[string]struct{}, len(bundle.plan.Skills))
	for _, sk := range bundle.plan.Skills {
		skillSet[sk.Name] = struct{}{}
	}
	for _, ag := range bundle.plan.Agents {
		if _, ok := bundle.cfg.Agents[ag.RoleKey]; !ok {
			drifts = append(drifts, sdk.DriftItem{
				Kind:   "missing_in_config",
				Target: ag.RoleKey,
				Detail: "Agent in orchestrator-sync.yaml missing from config.yaml",
			})
		}
		for _, sk := range ag.Skills {
			if _, ok := skillSet[sk]; !ok {
				drifts = append(drifts, sdk.DriftItem{
					Kind:   "missing_plugin_skill",
					Target: ag.RoleKey,
					Detail: fmt.Sprintf("Referenced skill %s missing under skills_dir", sk),
				})
			}
		}
	}

	for _, lbl := range bundle.plan.Labels {
		if c := strings.TrimSpace(lbl.Color); c != "" && !reSyncHexColor.MatchString(c) {
			drifts = append(drifts, sdk.DriftItem{
				Kind:   "invalid_label_color",
				Target: lbl.Name,
				Detail: fmt.Sprintf("Label color %q is not a valid #RRGGBB hex color", c),
			})
		}
	}

	for _, sq := range bundle.plan.Squads {
		if pb := strings.TrimSpace(sq.PlaybookFile); pb != "" {
			if _, err := resolveConfinedRegularPath(bundle.workspaceRoot, pb); err != nil {
				drifts = append(drifts, sdk.DriftItem{
					Kind:   "missing_squad_playbook",
					Target: sq.Name,
					Detail: fmt.Sprintf("Squad playbook_file %q invalid or missing", pb),
				})
			}
		}
		for _, member := range sq.Members {
			if _, ok := bundle.cfg.Agents[member]; !ok {
				drifts = append(drifts, sdk.DriftItem{
					Kind:   "invalid_squad_member",
					Target: sq.Name,
					Detail: fmt.Sprintf("Unknown squad member %q", member),
				})
			}
		}
	}

	projectTitles := make(map[string]struct{}, len(bundle.plan.Projects))
	for _, p := range bundle.plan.Projects {
		if title := firstNonEmpty(p.DisplayName, p.Key); title != "" {
			projectTitles[title] = struct{}{}
		}
	}
	for _, ap := range bundle.plan.Autopilots {
		apTarget := firstNonEmpty(ap.Name, ap.Title, "unknown")
		if _, ok := bundle.cfg.Agents[ap.Agent]; !ok {
			drifts = append(drifts, sdk.DriftItem{
				Kind:   "invalid_autopilot_agent",
				Target: apTarget,
				Detail: fmt.Sprintf("Unknown autopilot agent %q", ap.Agent),
			})
		}
		if _, ok := projectTitles[ap.Project]; !ok {
			drifts = append(drifts, sdk.DriftItem{
				Kind:   "invalid_autopilot_project",
				Target: apTarget,
				Detail: fmt.Sprintf("Unknown autopilot project %q", ap.Project),
			})
		}
		if !reSyncCron5Field.MatchString(strings.TrimSpace(ap.Cron)) {
			drifts = append(drifts, sdk.DriftItem{
				Kind:   "invalid_autopilot_cron",
				Target: apTarget,
				Detail: fmt.Sprintf("Invalid 5-field cron %q", ap.Cron),
			})
		}
		if pb := strings.TrimSpace(ap.PlaybookFile); pb != "" {
			if _, err := resolveConfinedRegularPath(bundle.workspaceRoot, pb); err != nil {
				drifts = append(drifts, sdk.DriftItem{
					Kind:   "missing_autopilot_playbook",
					Target: apTarget,
					Detail: fmt.Sprintf("Autopilot playbook_file %q invalid or missing", pb),
				})
			}
		}
	}
	return drifts
}

func compareRemoteSnapshotDrift(bundle *loadedSyncBundle, snap sdk.RemoteSyncSnapshot) []sdk.DriftItem {
	drifts := make([]sdk.DriftItem, 0, len(bundle.plan.Agents)+len(bundle.plan.Autopilots)+len(snap.Projects))
	allowProjects := make(map[string]struct{}, len(bundle.plan.UnmanagedAllowlist.Projects))
	for _, p := range bundle.plan.UnmanagedAllowlist.Projects {
		allowProjects[strings.TrimSpace(p)] = struct{}{}
	}
	projectTitles := make(map[string]struct{}, len(bundle.plan.Projects))
	for _, p := range bundle.plan.Projects {
		if title := firstNonEmpty(p.DisplayName, p.Key); title != "" {
			projectTitles[title] = struct{}{}
		}
	}

	snapAgents := make(map[string]sdk.RemoteSyncAgent, len(snap.Agents))
	for _, ra := range snap.Agents {
		if key := firstNonEmpty(ra.RoleKey, ra.Name); key != "" {
			snapAgents[key] = ra
		}
		if ra.Name != "" {
			snapAgents[ra.Name] = ra
		}
	}
	expectedAgentIDs := make(map[string]struct{}, len(bundle.plan.Agents)*2)
	for _, ag := range bundle.plan.Agents {
		expectedAgentIDs[ag.RoleKey] = struct{}{}
		expectedAgentIDs[ag.DisplayName] = struct{}{}
		remote, found := snapAgents[ag.RoleKey]
		if !found {
			remote, found = snapAgents[ag.DisplayName]
		}
		if !found {
			drifts = append(drifts, sdk.DriftItem{
				Kind:   "remote_missing_agent",
				Target: ag.RoleKey,
				Detail: "Missing in external orchestrator snapshot",
			})
			continue
		}
		if remote.InstructionsSHA256 != "" && remote.InstructionsSHA256 != ag.InstructionsSHA256 {
			drifts = append(drifts, sdk.DriftItem{
				Kind:   "remote_instructions_drift",
				Target: ag.RoleKey,
				Detail: fmt.Sprintf("Expected %.12s, got %.12s", ag.InstructionsSHA256, remote.InstructionsSHA256),
			})
		}
	}
	for _, ra := range snap.Agents {
		key := firstNonEmpty(ra.RoleKey, ra.Name)
		if key == "" {
			continue
		}
		_, okKey := expectedAgentIDs[key]
		_, okName := expectedAgentIDs[ra.Name]
		if !okKey && !okName {
			drifts = append(drifts, sdk.DriftItem{
				Kind:   "remote_unmanaged_agent",
				Target: key,
				Detail: "Unmanaged agent present in orchestrator snapshot",
			})
		}
	}

	snapAPs := make(map[string]sdk.RemoteSyncAutopilot, len(snap.Autopilots))
	for _, rap := range snap.Autopilots {
		if key := firstNonEmpty(rap.Title, rap.Name); key != "" {
			snapAPs[key] = rap
		}
	}
	expectedAPNames := make(map[string]struct{}, len(bundle.plan.Autopilots)*2)
	for _, ap := range bundle.plan.Autopilots {
		title := firstNonEmpty(ap.Title, ap.Name)
		expectedAPNames[title] = struct{}{}
		if ap.Name != "" {
			expectedAPNames[ap.Name] = struct{}{}
		}
		remoteAP, found := snapAPs[title]
		if !found && ap.Name != "" {
			remoteAP, found = snapAPs[ap.Name]
		}
		if !found {
			drifts = append(drifts, sdk.DriftItem{
				Kind:   "remote_missing_autopilot",
				Target: title,
				Detail: "Missing autopilot in orchestrator snapshot",
			})
			continue
		}
		if strings.TrimSpace(remoteAP.Cron) != strings.TrimSpace(ap.Cron) {
			drifts = append(drifts, sdk.DriftItem{
				Kind:   "remote_autopilot_cron_drift",
				Target: title,
				Detail: fmt.Sprintf("Expected cron %q, got %q", ap.Cron, remoteAP.Cron),
			})
		}
	}
	for _, rap := range snap.Autopilots {
		title := firstNonEmpty(rap.Title, rap.Name)
		if title == "" {
			continue
		}
		if _, ok := expectedAPNames[title]; ok {
			continue
		}
		if hasAnyPrefix(title, bundle.plan.UnmanagedAllowlist.AutopilotTitlePrefixes) {
			continue
		}
		drifts = append(drifts, sdk.DriftItem{
			Kind:   "remote_unmanaged_autopilot",
			Target: title,
			Detail: "Unmanaged autopilot present in orchestrator snapshot",
		})
	}

	for _, rp := range snap.Projects {
		ptitle := firstNonEmpty(rp.Title, rp.DisplayName)
		if ptitle == "" {
			continue
		}
		if _, ok := projectTitles[ptitle]; ok {
			continue
		}
		if _, ok := allowProjects[ptitle]; ok {
			continue
		}
		drifts = append(drifts, sdk.DriftItem{
			Kind:   "remote_unmanaged_project",
			Target: ptitle,
			Detail: "Unmanaged project present in orchestrator snapshot",
		})
	}
	return drifts
}

func (e *Executor) reconcileSyncProjects(
	ctx context.Context,
	projects []sdk.SyncProjectSpec,
	remoteProjects []sdk.RemoteSyncProject,
	changes map[string]sdk.SyncBucketChanges,
	errs *[]string,
) map[string]string {
	bucket := changes["projects"]
	byTitle := make(map[string]string, len(remoteProjects)+len(projects))
	for _, rp := range remoteProjects {
		if title := firstNonEmpty(rp.Title, rp.DisplayName); title != "" {
			byTitle[title] = rp.ID
		}
	}
	for _, proj := range projects {
		title := firstNonEmpty(proj.DisplayName, proj.Key)
		if title == "" {
			continue
		}
		if _, exists := byTitle[title]; exists {
			bucket.Unchanged = append(bucket.Unchanged, title)
			continue
		}
		cmdArgs := []string{cmdProject, syncVerbCreate, "--title", title}
		if icon := strings.TrimSpace(proj.Icon); icon != "" {
			cmdArgs = append(cmdArgs, "--icon", icon)
		}
		cmdArgs = e.appendScopeFlags(append(cmdArgs, flagOutput, outputJSON))
		stdout, stderr, err := e.runCLI(ctx, cmdArgs)
		if err != nil {
			*errs = append(*errs, fmt.Sprintf("project create %s: %s", title, logger.RedactSecrets(firstNonEmpty(stderr, stdout, err.Error()))))
			continue
		}
		var created struct {
			ID string `json:"id"`
		}
		_ = json.Unmarshal([]byte(stdout), &created)
		byTitle[title] = created.ID
		bucket.Created = append(bucket.Created, title)
	}
	changes["projects"] = bucket
	return byTitle
}

const (
	syncVerbCreate = "create"
	syncVerbUpdate = "update"
)

func (e *Executor) reconcileSyncAgents(
	ctx context.Context,
	bundle *loadedSyncBundle,
	remoteAgents []sdk.RemoteSyncAgent,
	changes map[string]sdk.SyncBucketChanges,
	errs *[]string,
) {
	bucket := changes["agents"]
	byKey := make(map[string]sdk.RemoteSyncAgent, len(remoteAgents)*2)
	for _, ra := range remoteAgents {
		if ra.RoleKey != "" {
			byKey[ra.RoleKey] = ra
		}
		if ra.Name != "" {
			byKey[ra.Name] = ra
		}
	}

	defaultRuntimeID := strings.TrimSpace(os.Getenv("MULTICA_RUNTIME_ID"))
	for _, ag := range bundle.plan.Agents {
		existing, found := byKey[ag.RoleKey]
		if !found {
			existing, found = byKey[ag.DisplayName]
		}
		if found && existing.InstructionsSHA256 == ag.InstructionsSHA256 {
			bucket.Unchanged = append(bucket.Unchanged, ag.RoleKey)
			continue
		}
		expanded, expErr := loadExpandedAgentSoul(bundle.workspaceRoot, ag.SoulFile, bundle.fragmentDirs)
		if expErr != nil {
			*errs = append(*errs, fmt.Sprintf("agent read %s: %v", ag.RoleKey, expErr))
			continue
		}
		var (
			cmdArgs []string
			action  string
		)
		if found && existing.ID != "" {
			cmdArgs = e.appendScopeFlags([]string{cmdAgent, syncVerbUpdate, existing.ID, "--instructions", expanded, flagOutput, outputJSON})
			action = syncVerbUpdate
		} else {
			if defaultRuntimeID == "" {
				defaultRuntimeID = e.resolveDefaultRuntimeID(ctx)
			}
			if defaultRuntimeID == "" {
				*errs = append(*errs, fmt.Sprintf("agent create %s: missing --runtime-id (set MULTICA_RUNTIME_ID or start a runtime)", ag.RoleKey))
				continue
			}
			cmdArgs = e.appendScopeFlags([]string{
				cmdAgent, syncVerbCreate,
				"--name", ag.DisplayName,
				"--runtime-id", defaultRuntimeID,
				"--instructions", expanded,
				flagOutput, outputJSON,
			})
			action = syncVerbCreate
		}
		stdout, stderr, err := e.runCLI(ctx, cmdArgs)
		if err != nil {
			*errs = append(*errs, fmt.Sprintf("agent %s %s: %s", action, ag.RoleKey, logger.RedactSecrets(firstNonEmpty(stderr, stdout, err.Error()))))
			continue
		}
		if action == syncVerbUpdate {
			bucket.Updated = append(bucket.Updated, ag.RoleKey)
		} else {
			bucket.Created = append(bucket.Created, ag.RoleKey)
		}
	}
	changes["agents"] = bucket
}

func (e *Executor) reconcileSyncAutopilots(
	ctx context.Context,
	plan sdk.SyncPlan,
	remoteAutopilots []sdk.RemoteSyncAutopilot,
	projByTitle map[string]string,
	changes map[string]sdk.SyncBucketChanges,
	errs *[]string,
) {
	bucket := changes["autopilots"]
	byTitle := make(map[string]sdk.RemoteSyncAutopilot, len(remoteAutopilots)*2)
	for _, rap := range remoteAutopilots {
		if rap.Title != "" {
			byTitle[rap.Title] = rap
		}
		if rap.Name != "" {
			byTitle[rap.Name] = rap
		}
	}
	displayByRole := make(map[string]string, len(plan.Agents))
	for _, ag := range plan.Agents {
		displayByRole[ag.RoleKey] = ag.DisplayName
	}

	for _, ap := range plan.Autopilots {
		title := firstNonEmpty(ap.Title, ap.Name)
		cron := strings.TrimSpace(ap.Cron)
		tz := firstNonEmpty(ap.Timezone, defaultAutopilotTZ)
		desc := strings.TrimSpace(ap.Description)
		agentDisplay := firstNonEmpty(displayByRole[ap.Agent], ap.Agent)

		existing, found := byTitle[title]
		if !found && ap.Name != "" {
			existing, found = byTitle[ap.Name]
		}
		if found && strings.TrimSpace(existing.Cron) == cron && (existing.Description == "" || strings.TrimSpace(existing.Description) == desc) {
			bucket.Unchanged = append(bucket.Unchanged, title)
			continue
		}
		if found && existing.ID != "" {
			updArgs := e.appendScopeFlags([]string{"autopilot", syncVerbUpdate, existing.ID, "--description", desc, flagOutput, outputJSON})
			if stdout, stderr, err := e.runCLI(ctx, updArgs); err != nil {
				*errs = append(*errs, fmt.Sprintf("autopilot update %s: %s", title, logger.RedactSecrets(firstNonEmpty(stderr, stdout, err.Error()))))
				continue
			}
			if cron != "" && strings.TrimSpace(existing.Cron) != cron {
				var tArgs []string
				if existing.TriggerID != "" {
					tArgs = e.appendScopeFlags([]string{"autopilot", "trigger-update", existing.ID, existing.TriggerID, "--cron", cron, "--timezone", tz, flagOutput, outputJSON})
				} else {
					tArgs = e.appendScopeFlags([]string{"autopilot", "trigger-add", existing.ID, "--kind", "schedule", "--cron", cron, "--timezone", tz, flagOutput, outputJSON})
				}
				if stdout, stderr, err := e.runCLI(ctx, tArgs); err != nil {
					*errs = append(*errs, fmt.Sprintf("autopilot trigger %s: %s", title, logger.RedactSecrets(firstNonEmpty(stderr, stdout, err.Error()))))
					continue
				}
			}
			bucket.Updated = append(bucket.Updated, title)
			continue
		}

		cArgs := []string{
			"autopilot", syncVerbCreate,
			"--title", title,
			"--mode", "create_issue",
			"--agent", agentDisplay,
			"--description", desc,
		}
		if pid := strings.TrimSpace(projByTitle[ap.Project]); pid != "" {
			cArgs = append(cArgs, "--project", pid)
		}
		cArgs = e.appendScopeFlags(append(cArgs, flagOutput, outputJSON))
		stdout, stderr, err := e.runCLI(ctx, cArgs)
		if err != nil {
			*errs = append(*errs, fmt.Sprintf("autopilot create %s: %s", title, logger.RedactSecrets(firstNonEmpty(stderr, stdout, err.Error()))))
			continue
		}
		var created struct {
			ID string `json:"id"`
		}
		_ = json.Unmarshal([]byte(stdout), &created)
		if created.ID != "" && cron != "" {
			tArgs := e.appendScopeFlags([]string{"autopilot", "trigger-add", created.ID, "--kind", "schedule", "--cron", cron, "--timezone", tz, flagOutput, outputJSON})
			if tOut, tErrOut, tErr := e.runCLI(ctx, tArgs); tErr != nil {
				*errs = append(*errs, fmt.Sprintf("autopilot trigger-add %s: %s", title, logger.RedactSecrets(firstNonEmpty(tErrOut, tOut, tErr.Error()))))
				continue
			}
		}
		bucket.Created = append(bucket.Created, title)
	}
	changes["autopilots"] = bucket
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

func loadExpandedAgentSoul(wsAbs, soulRel string, fragmentDirs []string) (string, error) {
	soulAbs, err := resolveConfinedRegularPath(wsAbs, soulRel)
	if err != nil {
		return "", err
	}
	raw, err := os.ReadFile(soulAbs) // #nosec G304 -- confined SOUL.md inside workspace
	if err != nil {
		return "", err
	}
	return config.ExpandPromptFragments(strings.TrimSpace(string(raw)), fragmentDirs...)
}

func resolveRegularDir(root string) (string, error) {
	abs, err := filepath.Abs(strings.TrimSpace(root))
	if err != nil {
		return "", err
	}
	info, err := os.Stat(abs)
	if err != nil || !info.IsDir() {
		return "", fmt.Errorf("directory %q does not exist", abs)
	}
	return abs, nil
}

func resolveConfinedRegularPath(wsAbs, rel string) (string, error) {
	cleaned := filepath.Clean(strings.TrimSpace(rel))
	target := cleaned
	if !filepath.IsAbs(target) {
		target = filepath.Join(wsAbs, cleaned)
	}
	target = filepath.Clean(target)
	relToRoot, err := filepath.Rel(wsAbs, target)
	if err != nil || relToRoot == ".." || strings.HasPrefix(relToRoot, ".."+string(filepath.Separator)) {
		return "", fmt.Errorf("path %q escapes workspace root", rel)
	}
	info, err := os.Lstat(target)
	if err != nil {
		return "", err
	}
	if info.Mode()&os.ModeSymlink != 0 || !info.Mode().IsRegular() {
		return "", fmt.Errorf("path %q must be a regular non-symlink file", rel)
	}
	return target, nil
}

func resolveConfinedDir(wsAbs, rel string) (string, error) {
	target := strings.TrimSpace(rel)
	if !filepath.IsAbs(target) {
		target = filepath.Join(wsAbs, target)
	}
	target = filepath.Clean(target)
	relToRoot, err := filepath.Rel(wsAbs, target)
	if err != nil || relToRoot == ".." || strings.HasPrefix(relToRoot, ".."+string(filepath.Separator)) {
		return "", fmt.Errorf("directory %q escapes workspace root", rel)
	}
	info, err := os.Lstat(target)
	if err != nil || info.Mode()&os.ModeSymlink != 0 || !info.IsDir() {
		return "", fmt.Errorf("directory %q invalid", rel)
	}
	return target, nil
}

func confineSubdir(wsAbs, rel string) (string, bool) {
	if strings.TrimSpace(rel) == "" {
		return "", false
	}
	d, err := resolveConfinedDir(wsAbs, rel)
	return d, err == nil
}

func sha256Hex(text string) string {
	if text == "" {
		return ""
	}
	sum := sha256.Sum256([]byte(text))
	return hex.EncodeToString(sum[:])
}

func syncModeLabel(dryRun bool) string {
	if dryRun {
		return "dry-run"
	}
	return "apply"
}

func buildSyncSummary(plan sdk.SyncPlan) map[string]int {
	return map[string]int{
		"agents":     len(plan.Agents),
		"projects":   len(plan.Projects),
		"squads":     len(plan.Squads),
		"skills":     len(plan.Skills),
		"autopilots": len(plan.Autopilots),
	}
}

func isBenignSyncPathUser(user string) bool {
	switch strings.ToLower(strings.TrimSpace(user)) {
	case "xxx", "user", "example", "demo", "runner":
		return true
	default:
		return false
	}
}

func hasAnyPrefix(s string, prefixes []string) bool {
	for _, p := range prefixes {
		if p != "" && strings.HasPrefix(s, p) {
			return true
		}
	}
	return false
}

func nonNilSlice[T any](items []T) []T {
	if items == nil {
		return []T{}
	}
	return items
}
