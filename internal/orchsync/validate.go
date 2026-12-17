package orchsync

import (
	"fmt"
	"regexp"
	"sort"
	"strings"

	"github.com/double12gzh/xtwin/pkg/sdk"
)

var (
	reCron5Field = regexp.MustCompile(`^\S+\s+\S+\s+\S+\s+\S+\s+\S+$`)
	reHexColor   = regexp.MustCompile(`^#[0-9a-fA-F]{6}$`)
)

const (
	handoffModeLeader       = "leader"
	handoffModeDirect       = "direct"
	autopilotActive         = "active"
	autopilotPaused         = "paused"
	visibilityPrivate       = "private"
	visibilityWorkspace     = "workspace"
	subscriberPolicyCreator = "creator"
)

// LocalDrifts validates local SSOT invariants (config <-> manifest consistency, persona
// rendering, skill packs, references, enums) without contacting any remote target.
func (b *Bundle) LocalDrifts() []sdk.DriftItem {
	drifts := append([]sdk.DriftItem(nil), b.issues...)
	drifts = append(drifts, b.skillPolicyDrifts()...)
	drifts = append(drifts, b.agentDrifts()...)
	drifts = append(drifts, b.labelDrifts()...)
	drifts = append(drifts, b.squadDrifts()...)
	drifts = append(drifts, b.projectDrifts()...)
	drifts = append(drifts, b.autopilotDrifts()...)
	return drifts
}

func (b *Bundle) skillSets() (local, external map[string]struct{}) {
	local = make(map[string]struct{}, len(b.skills))
	for _, sk := range b.skills {
		local[sk.rendered.Name] = struct{}{}
	}
	external = trimmedSet(b.Spec.ExternalSkills)
	return local, external
}

func (b *Bundle) skillPolicyDrifts() []sdk.DriftItem {
	localSkills, externalSkills := b.skillSets()
	var drifts []sdk.DriftItem
	drifts = append(drifts, duplicateDrifts("external_skill", b.Spec.ExternalSkills)...)
	seenConflict := map[string]struct{}{}
	for _, raw := range b.Spec.ExternalSkills {
		name := strings.TrimSpace(raw)
		if name == "" {
			continue
		}
		if _, dup := seenConflict[name]; dup {
			continue
		}
		if _, inLocal := localSkills[name]; inLocal {
			seenConflict[name] = struct{}{}
			drifts = append(drifts, sdk.DriftItem{
				Kind:   "conflicting_external_skill",
				Target: name,
				Detail: fmt.Sprintf("External skill %q conflicts with local skill pack in skills_dir", name),
			})
		}
	}
	drifts = append(drifts, duplicateDrifts("managed_only_skill", b.Spec.ManagedOnlySkills)...)
	seenUnknown := map[string]struct{}{}
	for _, raw := range b.Spec.ManagedOnlySkills {
		name := strings.TrimSpace(raw)
		if name == "" {
			continue
		}
		if _, dup := seenUnknown[name]; dup {
			continue
		}
		_, inLocal := localSkills[name]
		_, inExt := externalSkills[name]
		if !inLocal && !inExt {
			seenUnknown[name] = struct{}{}
			drifts = append(drifts, sdk.DriftItem{
				Kind:   "unknown_managed_only_skill",
				Target: name,
				Detail: fmt.Sprintf("managed_only_skills entry %q not found in skills_dir or external_skills", name),
			})
		}
	}
	drifts = append(drifts, duplicateDrifts("archived_agent", b.Spec.ArchivedAgents)...)
	return drifts
}

func (b *Bundle) hasConfigAgent(rk string) bool {
	_, ok := b.configAgents[strings.TrimSpace(rk)]
	return ok
}

func duplicateDrifts(kind string, names []string) []sdk.DriftItem {
	seen := make(map[string]int, len(names))
	var out []sdk.DriftItem
	for _, n := range names {
		n = strings.TrimSpace(n)
		if n == "" {
			continue
		}
		seen[n]++
		if seen[n] == 2 {
			out = append(out, sdk.DriftItem{
				Kind:   "duplicate_" + kind,
				Target: n,
				Detail: fmt.Sprintf("Duplicate %s %q in orchestrator-sync.yaml", kind, n),
			})
		}
	}
	return out
}

func (b *Bundle) agentDrifts() []sdk.DriftItem {
	var drifts []sdk.DriftItem
	manifestAgents := make(map[string]struct{}, len(b.agents))
	keys := make([]string, 0, len(b.agents))
	for _, ag := range b.agents {
		manifestAgents[ag.rendered.RoleKey] = struct{}{}
		keys = append(keys, ag.rendered.RoleKey)
	}
	drifts = append(drifts, duplicateDrifts("agent", keys)...)

	cfgKeys := make([]string, 0, len(b.configAgents))
	for k := range b.configAgents {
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

	localSkills, externalSkills := b.skillSets()
	for _, ag := range b.agents {
		rk := ag.rendered.RoleKey
		if !b.hasConfigAgent(rk) {
			drifts = append(drifts, sdk.DriftItem{
				Kind:   "missing_in_config",
				Target: rk,
				Detail: "Agent in orchestrator-sync.yaml missing from config.yaml",
			})
		}
		if ag.spec.MaxConcurrentTasks < 0 {
			drifts = append(drifts, sdk.DriftItem{
				Kind:   "invalid_agent_max_concurrent_tasks",
				Target: rk,
				Detail: fmt.Sprintf("max_concurrent_tasks must be positive, got %d", ag.spec.MaxConcurrentTasks),
			})
		}
		if vis := strings.TrimSpace(ag.spec.Visibility); vis != "" && vis != visibilityPrivate && vis != visibilityWorkspace {
			drifts = append(drifts, sdk.DriftItem{
				Kind:   "invalid_agent_visibility",
				Target: rk,
				Detail: fmt.Sprintf("visibility must be %q or %q, got %q", visibilityPrivate, visibilityWorkspace, vis),
			})
		}
		for _, sk := range ag.spec.Skills {
			sn := strings.TrimSpace(sk)
			_, inLocal := localSkills[sn]
			_, inExt := externalSkills[sn]
			if !inLocal && !inExt {
				drifts = append(drifts, sdk.DriftItem{
					Kind:   "missing_plugin_skill",
					Target: rk,
					Detail: fmt.Sprintf("Referenced skill %s missing under skills_dir and external_skills", sk),
				})
			}
		}
	}
	return drifts
}

func (b *Bundle) labelDrifts() []sdk.DriftItem {
	names := make([]string, 0, len(b.Spec.Labels))
	var drifts []sdk.DriftItem
	for _, lbl := range b.Spec.Labels {
		names = append(names, lbl.Name)
		if c := strings.TrimSpace(lbl.Color); c != "" && !reHexColor.MatchString(c) {
			drifts = append(drifts, sdk.DriftItem{
				Kind:   "invalid_label_color",
				Target: lbl.Name,
				Detail: fmt.Sprintf("Label color %q is not a valid #RRGGBB hex color", c),
			})
		}
	}
	return append(drifts, duplicateDrifts("label", names)...)
}

func (b *Bundle) squadDrifts() []sdk.DriftItem {
	names := make([]string, 0, len(b.Spec.Squads))
	var drifts []sdk.DriftItem
	for _, sq := range b.Spec.Squads {
		name := strings.TrimSpace(sq.Name)
		names = append(names, name)
		if pb := strings.TrimSpace(sq.PlaybookFile); pb != "" {
			if _, err := resolveConfinedRegularPath(b.WorkspaceRoot, pb); err != nil {
				drifts = append(drifts, sdk.DriftItem{
					Kind:   "missing_squad_playbook",
					Target: name,
					Detail: fmt.Sprintf("Squad playbook_file %q invalid or missing", pb),
				})
			}
		}
		leader := strings.TrimSpace(sq.Leader)
		switch {
		case leader == "":
			drifts = append(drifts, sdk.DriftItem{
				Kind:   "missing_squad_leader",
				Target: name,
				Detail: "Squad must declare a leader agent role key",
			})
		case !b.hasConfigAgent(leader):
			drifts = append(drifts, sdk.DriftItem{
				Kind:   "invalid_squad_leader",
				Target: name,
				Detail: fmt.Sprintf("Unknown squad leader %q", leader),
			})
		}
		if hm := strings.TrimSpace(sq.HandoffMode); hm != "" && hm != handoffModeLeader && hm != handoffModeDirect {
			drifts = append(drifts, sdk.DriftItem{
				Kind:   "invalid_squad_handoff_mode",
				Target: name,
				Detail: fmt.Sprintf("handoff_mode must be %q or %q, got %q", handoffModeLeader, handoffModeDirect, hm),
			})
		}
		members := trimmedSet(sq.Members)
		for _, member := range sq.Members {
			if !b.hasConfigAgent(member) {
				drifts = append(drifts, sdk.DriftItem{
					Kind:   "invalid_squad_member",
					Target: name,
					Detail: fmt.Sprintf("Unknown squad member %q", member),
				})
			}
		}
		roleKeys := make([]string, 0, len(sq.MemberRoles))
		for rk := range sq.MemberRoles {
			roleKeys = append(roleKeys, rk)
		}
		sort.Strings(roleKeys)
		for _, rk := range roleKeys {
			if _, ok := members[strings.TrimSpace(rk)]; !ok || strings.TrimSpace(sq.MemberRoles[rk]) == "" {
				drifts = append(drifts, sdk.DriftItem{
					Kind:   "invalid_squad_member_role",
					Target: name,
					Detail: fmt.Sprintf("member_roles entry %q must name a declared member with a non-empty role", rk),
				})
			}
		}
	}
	return append(drifts, duplicateDrifts("squad", names)...)
}

func (b *Bundle) projectDrifts() []sdk.DriftItem {
	titles := make([]string, 0, len(b.Spec.Projects))
	var drifts []sdk.DriftItem
	for _, p := range b.Spec.Projects {
		title := projectTitle(p)
		titles = append(titles, title)
		if lead := strings.TrimSpace(p.Lead); lead != "" && !b.hasConfigAgent(lead) {
			drifts = append(drifts, sdk.DriftItem{
				Kind:   "invalid_project_lead",
				Target: title,
				Detail: fmt.Sprintf("Unknown project lead agent %q", lead),
			})
		}
		for _, ag := range p.Agents {
			if !b.hasConfigAgent(ag) {
				drifts = append(drifts, sdk.DriftItem{
					Kind:   "invalid_project_agent",
					Target: title,
					Detail: fmt.Sprintf("Unknown project agent %q", ag),
				})
			}
		}
	}
	return append(drifts, duplicateDrifts("project", titles)...)
}

func (b *Bundle) autopilotDrifts() []sdk.DriftItem {
	projectTitles := make(map[string]struct{}, len(b.Spec.Projects))
	for _, p := range b.Spec.Projects {
		if title := projectTitle(p); title != "" {
			projectTitles[title] = struct{}{}
		}
	}
	titles := make([]string, 0, len(b.Spec.Autopilots))
	var drifts []sdk.DriftItem
	for _, ap := range b.Spec.Autopilots {
		apTarget := firstNonEmpty(autopilotTitle(ap), "unknown")
		titles = append(titles, autopilotTitle(ap))
		if !b.hasConfigAgent(ap.Agent) {
			drifts = append(drifts, sdk.DriftItem{
				Kind:   "invalid_autopilot_agent",
				Target: apTarget,
				Detail: fmt.Sprintf("Unknown autopilot agent %q", ap.Agent),
			})
		}
		if _, ok := projectTitles[strings.TrimSpace(ap.Project)]; !ok {
			drifts = append(drifts, sdk.DriftItem{
				Kind:   "invalid_autopilot_project",
				Target: apTarget,
				Detail: fmt.Sprintf("Unknown autopilot project %q", ap.Project),
			})
		}
		if !reCron5Field.MatchString(strings.TrimSpace(ap.Cron)) {
			drifts = append(drifts, sdk.DriftItem{
				Kind:   "invalid_autopilot_cron",
				Target: apTarget,
				Detail: fmt.Sprintf("Invalid 5-field cron %q", ap.Cron),
			})
		}
		if st := strings.TrimSpace(ap.Status); st != "" && st != autopilotActive && st != autopilotPaused {
			drifts = append(drifts, sdk.DriftItem{
				Kind:   "invalid_autopilot_status",
				Target: apTarget,
				Detail: fmt.Sprintf("status must be %q or %q, got %q", autopilotActive, autopilotPaused, st),
			})
		}
		if sp := strings.TrimSpace(ap.SubscriberPolicy); sp != "" && sp != subscriberPolicyCreator {
			drifts = append(drifts, sdk.DriftItem{
				Kind:   "invalid_autopilot_subscriber_policy",
				Target: apTarget,
				Detail: fmt.Sprintf("subscriber_policy must be empty or %q, got %q", subscriberPolicyCreator, sp),
			})
		}
		if pb := strings.TrimSpace(ap.PlaybookFile); pb != "" {
			if _, err := resolveConfinedRegularPath(b.WorkspaceRoot, pb); err != nil {
				drifts = append(drifts, sdk.DriftItem{
					Kind:   "missing_autopilot_playbook",
					Target: apTarget,
					Detail: fmt.Sprintf("Autopilot playbook_file %q invalid or missing", pb),
				})
			}
		}
	}
	return append(drifts, duplicateDrifts("autopilot", titles)...)
}
