package orchsync

import (
	"sort"
	"strings"

	"github.com/double12gzh/xtwin/pkg/sdk"
)

// fieldRef names one declared manifest field on one target object.
type fieldRef struct {
	field  string
	target string
}

// declaredFields enumerates every remote-intent field the manifest declares. Pure metadata
// (agents[].team, squads[].team, projects[].agents) is intentionally excluded.
func (b *Bundle) declaredFields() []fieldRef {
	var out []fieldRef
	add := func(field, target string) { out = append(out, fieldRef{field: field, target: target}) }

	settingKeys := make([]string, 0, len(b.Spec.WorkspaceSettings))
	for k := range b.Spec.WorkspaceSettings {
		settingKeys = append(settingKeys, k)
	}
	sort.Strings(settingKeys)
	for _, k := range settingKeys {
		add(sdk.SyncFieldWorkspaceSettings+"."+k, sdk.SyncKindWorkspace)
	}

	for _, sk := range b.skills {
		name := sk.rendered.Name
		add(sdk.SyncFieldSkills, name)
		add(sdk.SyncFieldSkillContent, name)
		if sk.rendered.Description != "" {
			add(sdk.SyncFieldSkillDescription, name)
		}
		if len(sk.files) > 0 {
			add(sdk.SyncFieldSkillFiles, name)
		}
	}

	for _, ag := range b.agents {
		rk := ag.rendered.RoleKey
		add(sdk.SyncFieldAgents, rk)
		add(sdk.SyncFieldAgentInstructions, rk)
		if strings.TrimSpace(ag.spec.DisplayName) != "" {
			add(sdk.SyncFieldAgentDisplayName, rk)
		}
		if ag.rendered.Description != "" {
			add(sdk.SyncFieldAgentDescription, rk)
		}
		if ag.rendered.Visibility != "" {
			add(sdk.SyncFieldAgentVisibility, rk)
		}
		if ag.rendered.RuntimeProvider != "" {
			add(sdk.SyncFieldAgentRuntimeProvider, rk)
		}
		if ag.rendered.Model != "" {
			add(sdk.SyncFieldAgentModel, rk)
		}
		if ag.rendered.ThinkingLevel != "" {
			add(sdk.SyncFieldAgentThinking, rk)
		}
		if ag.rendered.MaxConcurrentTasks > 0 {
			add(sdk.SyncFieldAgentMaxTasks, rk)
		}
		if len(ag.spec.Skills) > 0 || (ag.spec.Skills != nil && b.Spec.SkillAssignment == sdk.SyncModeExact) {
			add(sdk.SyncFieldAgentSkills, rk)
		}
		if ag.spec.CustomArgs != nil {
			add(sdk.SyncFieldAgentCustomArgs, rk)
		}
		if ag.spec.ConversationStarters != nil {
			add(sdk.SyncFieldAgentStarters, rk)
		}
	}

	for _, p := range b.Spec.Projects {
		title := projectTitle(p)
		add(sdk.SyncFieldProjects, title)
		if strings.TrimSpace(p.Description) != "" {
			add(sdk.SyncFieldProjectDescription, title)
		}
		if strings.TrimSpace(p.Icon) != "" {
			add(sdk.SyncFieldProjectIcon, title)
		}
		if strings.TrimSpace(p.Status) != "" {
			add(sdk.SyncFieldProjectStatus, title)
		}
		if strings.TrimSpace(p.Lead) != "" {
			add(sdk.SyncFieldProjectLead, title)
		}
	}

	for _, sq := range b.Spec.Squads {
		name := strings.TrimSpace(sq.Name)
		add(sdk.SyncFieldSquads, name)
		if strings.TrimSpace(sq.Description) != "" {
			add(sdk.SyncFieldSquadDescription, name)
		}
		if strings.TrimSpace(sq.Leader) != "" {
			add(sdk.SyncFieldSquadLeader, name)
		}
		if strings.TrimSpace(sq.HandoffMode) != "" {
			add(sdk.SyncFieldSquadHandoffMode, name)
		}
		if strings.TrimSpace(sq.PlaybookFile) != "" {
			add(sdk.SyncFieldSquadPlaybook, name)
		}
		if len(sq.Members) > 0 || (sq.Members != nil && b.Spec.MemberReconcile == sdk.SyncModeExact) {
			add(sdk.SyncFieldSquadMembers, name)
		}
		if len(sq.MemberRoles) > 0 {
			add(sdk.SyncFieldSquadMemberRoles, name)
		}
	}

	for _, lbl := range b.Spec.Labels {
		name := strings.TrimSpace(lbl.Name)
		add(sdk.SyncFieldLabels, name)
		if strings.TrimSpace(lbl.Color) != "" {
			add(sdk.SyncFieldLabelColor, name)
		}
		if strings.TrimSpace(lbl.Description) != "" {
			add(sdk.SyncFieldLabelDescription, name)
		}
	}

	for _, ap := range b.Spec.Autopilots {
		title := autopilotTitle(ap)
		add(sdk.SyncFieldAutopilots, title)
		if strings.TrimSpace(ap.Title) != "" && strings.TrimSpace(ap.Name) != "" && strings.TrimSpace(ap.Title) != strings.TrimSpace(ap.Name) {
			add(sdk.SyncFieldAutopilotTitle, title)
		}
		if strings.TrimSpace(ap.IssueTitleTemplate) != "" {
			add(sdk.SyncFieldAutopilotTitleTemplate, title)
		}
		if strings.TrimSpace(ap.Cron) != "" {
			add(sdk.SyncFieldAutopilotCron, title)
		}
		if strings.TrimSpace(ap.Timezone) != "" {
			add(sdk.SyncFieldAutopilotTimezone, title)
		}
		if strings.TrimSpace(ap.Agent) != "" {
			add(sdk.SyncFieldAutopilotAgent, title)
		}
		if strings.TrimSpace(ap.Project) != "" {
			add(sdk.SyncFieldAutopilotProject, title)
		}
		if strings.TrimSpace(ap.Status) != "" {
			add(sdk.SyncFieldAutopilotStatus, title)
		}
		if _, ok := b.autopilotPrompts[title]; ok {
			add(sdk.SyncFieldAutopilotPrompt, title)
		}
		if strings.TrimSpace(ap.SubscriberPolicy) != "" || len(ap.Subscribers) > 0 {
			add(sdk.SyncFieldAutopilotSubscribers, title)
		}
	}
	return out
}

// groupUnsupported groups field references by field, preserving first-seen field order.
func groupUnsupported(refs []fieldRef, caps sdk.SyncCapabilities) []sdk.SyncUnsupportedField {
	if len(refs) == 0 {
		return nil
	}
	index := make(map[string]int)
	var out []sdk.SyncUnsupportedField
	for _, r := range refs {
		i, ok := index[r.field]
		if !ok {
			i = len(out)
			index[r.field] = i
			out = append(out, sdk.SyncUnsupportedField{Field: r.field, Readable: caps.CanRead(r.field)})
		}
		out[i].Targets = append(out[i].Targets, r.target)
	}
	return out
}

// potentialUnsupported lists declared fields the target cannot write (before any remote read).
func (b *Bundle) potentialUnsupported(caps sdk.SyncCapabilities) []sdk.SyncUnsupportedField {
	var refs []fieldRef
	for _, r := range b.declaredFields() {
		if !caps.CanWrite(r.field) {
			refs = append(refs, r)
		}
	}
	return groupUnsupported(refs, caps)
}
