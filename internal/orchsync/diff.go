package orchsync

import (
	"bytes"
	"encoding/json"
	"fmt"
	"sort"
	"strings"

	"github.com/double12gzh/xtwin/pkg/sdk"
)

const (
	bucketSkills     = "skills"
	bucketAgents     = "agents"
	bucketProjects   = "projects"
	bucketSquads     = "squads"
	bucketLabels     = "labels"
	bucketAutopilots = "autopilots"
	bucketWorkspace  = "workspace"

	squadRoleLeader     = "leader"
	memberTypeAgent     = "agent"
	createdByTypeMember = "member"
	shaPreviewLen       = 12
)

var bucketByKind = map[string]string{
	sdk.SyncKindWorkspace: bucketWorkspace,
	sdk.SyncKindSkill:     bucketSkills,
	sdk.SyncKindAgent:     bucketAgents,
	sdk.SyncKindProject:   bucketProjects,
	sdk.SyncKindSquad:     bucketSquads,
	sdk.SyncKindLabel:     bucketLabels,
	sdk.SyncKindAutopilot: bucketAutopilots,
}

// diffResult is the declared-field comparison of a bundle against a remote snapshot.
type diffResult struct {
	ops       []sdk.SyncOp
	drifts    []sdk.DriftItem
	blocking  []fieldRef
	archived  []string
	unchanged map[string][]string
	bindings  sdk.SyncBindings
}

type differ struct {
	b    *Bundle
	snap sdk.RemoteSyncSnapshot
	caps sdk.SyncCapabilities
	res  diffResult
	// nameToRole maps remote agent names (display name or role key) to manifest role keys.
	nameToRole map[string]string
	declared   []fieldRef
}

// computeDiff compares every declared field against snap. Writable differences become ordered
// ops (skills, agents, projects, squads, labels, autopilots); unwritable declared fields that
// differ or cannot be read are reported as blocking. Remote objects absent from the manifest are
// only reported (never deleted).
func computeDiff(b *Bundle, snap sdk.RemoteSyncSnapshot, caps sdk.SyncCapabilities) diffResult {
	d := &differ{
		b:    b,
		snap: snap,
		caps: caps,
		res: diffResult{
			unchanged: map[string][]string{},
			bindings: sdk.SyncBindings{
				Agents:     map[string]string{},
				Skills:     map[string]string{},
				Projects:   map[string]string{},
				Squads:     map[string]string{},
				Labels:     map[string]string{},
				Autopilots: map[string]string{},
			},
		},
		nameToRole: map[string]string{},
		declared:   b.declaredFields(),
	}
	for _, ag := range b.agents {
		d.nameToRole[ag.rendered.RoleKey] = ag.rendered.RoleKey
		d.nameToRole[ag.rendered.DisplayName] = ag.rendered.RoleKey
	}
	d.diffWorkspace()
	d.diffSkills()
	d.diffAgents()
	d.diffProjects()
	d.diffSquads()
	d.diffLabels()
	d.diffAutopilots()
	return d.res
}

func driftKind(kind, field string) string {
	switch field {
	case sdk.SyncFieldAgentInstructions:
		return "remote_instructions_drift"
	case sdk.SyncFieldAutopilotCron:
		return "remote_autopilot_cron_drift"
	}
	if strings.HasPrefix(field, sdk.SyncFieldWorkspaceSettings+".") {
		return "remote_workspace_setting_drift"
	}
	suffix := field
	if i := strings.LastIndex(field, "."); i >= 0 {
		suffix = field[i+1:]
	}
	return fmt.Sprintf("remote_%s_%s_drift", kind, suffix)
}

func (d *differ) drift(kind, target, detail string) {
	d.res.drifts = append(d.res.drifts, sdk.DriftItem{Kind: kind, Target: target, Detail: detail})
}

// check evaluates one declared field on an existing remote object and reports whether an op
// must write it. Unwritable fields that are readable and equal are no-ops; otherwise blocking.
func (d *differ) check(kind, target, field string, equal, readable bool, detail func() string) bool {
	if d.caps.CanWrite(field) {
		if equal || !readable {
			return false
		}
		d.drift(driftKind(kind, field), target, detail())
		return true
	}
	canRead := readable && d.caps.CanRead(field)
	if canRead && equal {
		return false
	}
	d.res.blocking = append(d.res.blocking, fieldRef{field: field, target: target})
	if canRead {
		d.drift(driftKind(kind, field), target, detail())
	}
	return false
}

// createFields filters declared fields for a new object into writable fields, recording the
// rest as blocking. It returns ok=false when the target cannot create the object at all.
func (d *differ) createFields(target string, declared []string) ([]string, bool) {
	if len(declared) == 0 || !d.caps.CanWrite(declared[0]) {
		for _, f := range declared {
			d.res.blocking = append(d.res.blocking, fieldRef{field: f, target: target})
		}
		return nil, false
	}
	fields := make([]string, 0, len(declared))
	for _, f := range declared {
		if d.caps.CanWrite(f) {
			fields = append(fields, f)
		} else {
			d.res.blocking = append(d.res.blocking, fieldRef{field: f, target: target})
		}
	}
	return fields, true
}

func (d *differ) declaredFor(target string, resourceField string) []string {
	prefix := resourceField + "."
	var out []string
	for _, r := range d.declared {
		if r.target == target && (r.field == resourceField || strings.HasPrefix(r.field, prefix)) {
			out = append(out, r.field)
		}
	}
	return out
}

func (d *differ) unchanged(kind, target string) {
	bucket := bucketByKind[kind]
	d.res.unchanged[bucket] = append(d.res.unchanged[bucket], target)
}

func (d *differ) archivedObject(kind, target string) {
	d.drift("remote_archived_"+kind, target, fmt.Sprintf("Matching remote %s is archived; restore it manually (no duplicate is created)", kind))
	d.res.archived = append(d.res.archived, fmt.Sprintf("%s %s is archived remotely; restore it manually", kind, target))
}

func (d *differ) addOp(op sdk.SyncOp) {
	if len(op.Fields) == 0 {
		d.unchanged(op.Kind, op.Target)
		return
	}
	d.res.ops = append(d.res.ops, op)
}

func shaPreview(s string) string {
	if len(s) > shaPreviewLen {
		return s[:shaPreviewLen]
	}
	return s
}

func expectedGot(expected, got any) func() string {
	return func() string { return fmt.Sprintf("Expected %v, got %v", quoteIfString(expected), quoteIfString(got)) }
}

func quoteIfString(v any) any {
	if s, ok := v.(string); ok {
		return fmt.Sprintf("%q", s)
	}
	return v
}

func stringSlicesEqual(a, b []string) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if strings.TrimSpace(a[i]) != strings.TrimSpace(b[i]) {
			return false
		}
	}
	return true
}

func startersEqual(declared, remote []sdk.SyncConversationStarter) bool {
	if len(declared) != len(remote) {
		return false
	}
	for i := range declared {
		if strings.TrimSpace(declared[i].Prompt) != strings.TrimSpace(remote[i].Prompt) {
			return false
		}
		if lbl := strings.TrimSpace(declared[i].Label); lbl != "" && lbl != strings.TrimSpace(remote[i].Label) {
			return false
		}
	}
	return true
}

func jsonEqual(a, b any) bool {
	ra, errA := json.Marshal(a)
	rb, errB := json.Marshal(b)
	if errA != nil || errB != nil {
		return false
	}
	var na, nb any
	if json.Unmarshal(ra, &na) != nil || json.Unmarshal(rb, &nb) != nil {
		return false
	}
	ca, _ := json.Marshal(na)
	cb, _ := json.Marshal(nb)
	return bytes.Equal(ca, cb)
}

func (d *differ) diffWorkspace() {
	keys := make([]string, 0, len(d.b.Spec.WorkspaceSettings))
	for k := range d.b.Spec.WorkspaceSettings {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	op := sdk.SyncOp{Kind: sdk.SyncKindWorkspace, Action: sdk.SyncActionUpdate, Target: sdk.SyncKindWorkspace, Workspace: &sdk.SyncDesiredWorkspace{Settings: map[string]any{}}}
	for _, k := range keys {
		want := d.b.Spec.WorkspaceSettings[k]
		got, present := d.snap.WorkspaceSettings[k]
		readable := d.snap.WorkspaceSettings != nil && present
		field := sdk.SyncFieldWorkspaceSettings + "." + k
		if d.check(sdk.SyncKindWorkspace, sdk.SyncKindWorkspace, field, readable && jsonEqual(want, got), readable, expectedGot(want, got)) {
			op.Fields = append(op.Fields, field)
			op.Workspace.Settings[k] = want
		}
	}
	if len(op.Fields) > 0 {
		d.res.ops = append(d.res.ops, op)
	}
}

// skillContentEqual compares SKILL.md content ignoring surrounding whitespace and, when the
// remote strips YAML frontmatter, comparing bodies only.
func skillContentEqual(local, remote string) bool {
	if strings.TrimSpace(local) == strings.TrimSpace(remote) {
		return true
	}
	return stripFrontmatter(local) == stripFrontmatter(remote)
}

func stripFrontmatter(text string) string {
	s := strings.TrimPrefix(strings.ReplaceAll(text, "\r\n", "\n"), "\ufeff")
	lines := strings.Split(s, "\n")
	if len(lines) == 0 || strings.TrimSpace(lines[0]) != "---" {
		return strings.TrimSpace(s)
	}
	for i := 1; i < len(lines); i++ {
		if strings.TrimSpace(lines[i]) == "---" {
			return strings.TrimSpace(strings.Join(lines[i+1:], "\n"))
		}
	}
	return strings.TrimSpace(s)
}

func (d *differ) diffSkills() {
	remote := make(map[string]sdk.RemoteSyncSkill, len(d.snap.Skills))
	for _, rs := range d.snap.Skills {
		key := strings.TrimSpace(rs.Name)
		if prev, ok := remote[key]; key == "" || (ok && !prev.Archived) {
			continue
		}
		remote[key] = rs
	}
	for _, sk := range d.b.skills {
		name := sk.rendered.Name
		desired := &sdk.SyncDesiredSkill{Name: name, Description: sk.rendered.Description, Content: sk.content}
		rs, found := remote[name]
		if !found {
			d.drift("remote_missing_skill", name, "Missing skill in orchestrator snapshot")
			fields, ok := d.createFields(name, d.declaredFor(name, sdk.SyncFieldSkills))
			if ok {
				desired.Files = sk.files
				d.res.ops = append(d.res.ops, sdk.SyncOp{Kind: sdk.SyncKindSkill, Action: sdk.SyncActionCreate, Target: name, Fields: fields, Skill: desired})
			}
			continue
		}
		d.res.bindings.Skills[name] = rs.ID
		if rs.Archived {
			d.archivedObject(sdk.SyncKindSkill, name)
			continue
		}
		op := sdk.SyncOp{Kind: sdk.SyncKindSkill, Action: sdk.SyncActionUpdate, Target: name, RemoteID: rs.ID, Skill: desired}
		if d.check(sdk.SyncKindSkill, name, sdk.SyncFieldSkillContent, skillContentEqual(sk.content, rs.Content), rs.Deep, func() string {
			return fmt.Sprintf("Expected SKILL.md %.12s, got %.12s", SHA256Hex(strings.TrimSpace(sk.content)), SHA256Hex(strings.TrimSpace(rs.Content)))
		}) {
			op.Fields = append(op.Fields, sdk.SyncFieldSkillContent)
		}
		if desired.Description != "" && d.check(sdk.SyncKindSkill, name, sdk.SyncFieldSkillDescription,
			strings.TrimSpace(rs.Description) == desired.Description, rs.Deep, expectedGot(desired.Description, rs.Description)) {
			op.Fields = append(op.Fields, sdk.SyncFieldSkillDescription)
		}
		if len(sk.files) > 0 {
			remoteFiles := make(map[string]string, len(rs.Files))
			for _, rf := range rs.Files {
				remoteFiles[strings.TrimSpace(rf.Path)] = rf.ContentSHA256
			}
			var changed []sdk.SyncSkillFile
			var changedPaths []string
			for _, f := range sk.files {
				if remoteFiles[f.Path] != SHA256Hex(strings.TrimSpace(f.Content)) {
					changed = append(changed, f)
					changedPaths = append(changedPaths, f.Path)
				}
			}
			if d.check(sdk.SyncKindSkill, name, sdk.SyncFieldSkillFiles, len(changed) == 0, rs.Deep, func() string {
				return fmt.Sprintf("Files missing or different: %s", strings.Join(changedPaths, ", "))
			}) {
				op.Fields = append(op.Fields, sdk.SyncFieldSkillFiles)
				desired.Files = changed
			}
		}
		d.addOp(op)
	}
	d.diffExternalSkills(remote)
}

func (d *differ) diffExternalSkills(remote map[string]sdk.RemoteSyncSkill) {
	if len(d.b.Spec.ExternalSkills) == 0 {
		return
	}
	referenced := map[string]struct{}{}
	for _, ag := range d.b.agents {
		for _, s := range ag.spec.Skills {
			if s = strings.TrimSpace(s); s != "" {
				referenced[s] = struct{}{}
			}
		}
	}
	seen := map[string]struct{}{}
	for _, raw := range d.b.Spec.ExternalSkills {
		name := strings.TrimSpace(raw)
		if name == "" {
			continue
		}
		if _, dup := seen[name]; dup {
			continue
		}
		seen[name] = struct{}{}
		if rs, found := remote[name]; found && !rs.Archived {
			d.res.bindings.Skills[name] = rs.ID
			continue
		}
		if _, used := referenced[name]; used {
			d.drift("remote_missing_external_skill", name, "Referenced external skill missing in orchestrator snapshot")
		}
	}
}

func (d *differ) diffAgents() {
	remote := make(map[string]sdk.RemoteSyncAgent, len(d.snap.Agents)*2)
	index := func(key string, ra sdk.RemoteSyncAgent) {
		key = strings.TrimSpace(key)
		if prev, ok := remote[key]; key == "" || (ok && !prev.Archived) {
			return
		}
		remote[key] = ra
	}
	for _, ra := range d.snap.Agents {
		index(ra.RoleKey, ra)
		index(ra.Name, ra)
	}
	matchedIDs := map[string]struct{}{}
	matchedRoleByID := map[string]string{}
	declaredSkillsByRole := make(map[string]map[string]struct{}, len(d.b.agents))
	for _, ag := range d.b.agents {
		rk := ag.rendered.RoleKey
		ra, found := remote[rk]
		if !found {
			ra, found = remote[ag.rendered.DisplayName]
		}
		matchedByPrevious := false
		if !found {
			for _, prev := range ag.spec.PreviousNames {
				prev = strings.TrimSpace(prev)
				if prev == "" {
					continue
				}
				if cand, ok := remote[prev]; ok {
					ra, found = cand, true
					matchedByPrevious = true
					break
				}
			}
		}
		desired := &sdk.SyncDesiredAgent{
			RoleKey:              rk,
			Name:                 ag.rendered.DisplayName,
			Description:          ag.rendered.Description,
			Visibility:           ag.rendered.Visibility,
			RuntimeProvider:      ag.rendered.RuntimeProvider,
			Instructions:         ag.persona,
			Model:                ag.rendered.Model,
			ThinkingLevel:        ag.rendered.ThinkingLevel,
			MaxConcurrentTasks:   ag.rendered.MaxConcurrentTasks,
			CustomArgs:           ag.spec.CustomArgs,
			ConversationStarters: ag.spec.ConversationStarters,
			SkillsExact:          d.b.Spec.SkillAssignment == sdk.SyncModeExact,
		}
		declaredSkills := make([]string, 0, len(ag.spec.Skills))
		for _, s := range ag.spec.Skills {
			declaredSkills = append(declaredSkills, strings.TrimSpace(s))
		}
		declaredSkillsByRole[rk] = trimmedSet(declaredSkills)
		if !found {
			d.drift("remote_missing_agent", rk, "Missing in external orchestrator snapshot")
			fields, ok := d.createFields(rk, d.declaredFor(rk, sdk.SyncFieldAgents))
			if ok {
				desired.Skills = declaredSkills
				d.res.ops = append(d.res.ops, sdk.SyncOp{Kind: sdk.SyncKindAgent, Action: sdk.SyncActionCreate, Target: rk, Fields: fields, Agent: desired})
			}
			continue
		}
		if ra.ID != "" {
			matchedIDs[ra.ID] = struct{}{}
			matchedRoleByID[ra.ID] = rk
		}
		if matchedByPrevious {
			if rn := strings.TrimSpace(ra.Name); rn != "" {
				d.nameToRole[rn] = rk
			}
			if rrk := strings.TrimSpace(ra.RoleKey); rrk != "" {
				d.nameToRole[rrk] = rk
			}
		}
		d.res.bindings.Agents[rk] = ra.ID
		if ra.Archived {
			d.archivedObject(sdk.SyncKindAgent, rk)
			continue
		}
		op := sdk.SyncOp{Kind: sdk.SyncKindAgent, Action: sdk.SyncActionUpdate, Target: rk, RemoteID: ra.ID, Agent: desired}
		want := func(field string, equal bool, detail func() string) {
			if d.check(sdk.SyncKindAgent, rk, field, equal, true, detail) {
				op.Fields = append(op.Fields, field)
			}
		}
		want(sdk.SyncFieldAgentInstructions, ra.InstructionsSHA256 == ag.rendered.InstructionsSHA256, func() string {
			return fmt.Sprintf("Expected %s, got %s", shaPreview(ag.rendered.InstructionsSHA256), shaPreview(ra.InstructionsSHA256))
		})
		if matchedByPrevious {
			want(sdk.SyncFieldAgentName, strings.TrimSpace(ra.Name) == desired.Name, expectedGot(desired.Name, ra.Name))
		} else if strings.TrimSpace(ag.spec.DisplayName) != "" {
			want(sdk.SyncFieldAgentDisplayName, strings.TrimSpace(ra.Name) == desired.Name, expectedGot(desired.Name, ra.Name))
		}
		if desired.Description != "" {
			want(sdk.SyncFieldAgentDescription, strings.TrimSpace(ra.Description) == desired.Description, expectedGot(desired.Description, ra.Description))
		}
		if desired.Visibility != "" {
			want(sdk.SyncFieldAgentVisibility, strings.TrimSpace(ra.Visibility) == desired.Visibility, expectedGot(desired.Visibility, ra.Visibility))
		}
		if desired.RuntimeProvider != "" {
			want(sdk.SyncFieldAgentRuntimeProvider, strings.EqualFold(strings.TrimSpace(ra.RuntimeProvider), desired.RuntimeProvider), expectedGot(desired.RuntimeProvider, ra.RuntimeProvider))
		}
		if desired.Model != "" {
			want(sdk.SyncFieldAgentModel, strings.TrimSpace(ra.Model) == desired.Model, expectedGot(desired.Model, ra.Model))
		}
		if desired.ThinkingLevel != "" {
			want(sdk.SyncFieldAgentThinking, strings.TrimSpace(ra.ThinkingLevel) == desired.ThinkingLevel, expectedGot(desired.ThinkingLevel, ra.ThinkingLevel))
		}
		if desired.MaxConcurrentTasks > 0 {
			want(sdk.SyncFieldAgentMaxTasks, ra.MaxConcurrentTasks == desired.MaxConcurrentTasks, expectedGot(desired.MaxConcurrentTasks, ra.MaxConcurrentTasks))
		}
		if len(declaredSkills) > 0 || (ag.spec.Skills != nil && desired.SkillsExact) {
			remoteSkills := trimmedSet(ra.Skills)
			declaredSet := trimmedSet(declaredSkills)
			var missing, extra []string
			for _, s := range declaredSkills {
				if _, ok := remoteSkills[s]; !ok {
					missing = append(missing, s)
				}
			}
			for _, s := range ra.Skills {
				if _, ok := declaredSet[strings.TrimSpace(s)]; !ok {
					extra = append(extra, strings.TrimSpace(s))
				}
			}
			equal := len(missing) == 0
			if desired.SkillsExact {
				equal = equal && len(extra) == 0
				desired.Skills = declaredSkills
			} else {
				desired.Skills = missing
			}
			want(sdk.SyncFieldAgentSkills, equal, func() string {
				if desired.SkillsExact {
					return fmt.Sprintf("Missing skills [%s], extra skills [%s]", strings.Join(missing, ", "), strings.Join(extra, ", "))
				}
				return fmt.Sprintf("Missing skills [%s]", strings.Join(missing, ", "))
			})
		}
		if ag.spec.CustomArgs != nil {
			want(sdk.SyncFieldAgentCustomArgs, stringSlicesEqual(ag.spec.CustomArgs, ra.CustomArgs), expectedGot(ag.spec.CustomArgs, ra.CustomArgs))
		}
		if ag.spec.ConversationStarters != nil {
			want(sdk.SyncFieldAgentStarters, startersEqual(ag.spec.ConversationStarters, ra.ConversationStarters), expectedGot(ag.spec.ConversationStarters, ra.ConversationStarters))
		}
		d.addOp(op)
	}

	d.checkManagedOnlySkills(matchedRoleByID, declaredSkillsByRole)
	d.checkArchivedAgents()

	allow := trimmedSet(d.b.Spec.UnmanagedAllowlist.Agents)
	archivedExpected := trimmedSet(d.b.Spec.ArchivedAgents)
	for _, ra := range d.snap.Agents {
		if ra.Archived {
			continue
		}
		if _, ok := matchedIDs[ra.ID]; ok && ra.ID != "" {
			continue
		}
		key := firstNonEmpty(ra.RoleKey, ra.Name)
		if key == "" {
			continue
		}
		if _, ok := d.nameToRole[strings.TrimSpace(ra.Name)]; ok {
			continue
		}
		if _, ok := d.nameToRole[strings.TrimSpace(ra.RoleKey)]; ok {
			continue
		}
		_, okKey := allow[key]
		_, okName := allow[strings.TrimSpace(ra.Name)]
		if okKey || okName {
			continue
		}
		_, okArchKey := archivedExpected[key]
		_, okArchName := archivedExpected[strings.TrimSpace(ra.Name)]
		if okArchKey || okArchName {
			continue
		}
		d.drift("remote_unmanaged_agent", key, "Unmanaged agent present in orchestrator snapshot")
	}
}

func (d *differ) checkManagedOnlySkills(matchedRoleByID map[string]string, declaredSkillsByRole map[string]map[string]struct{}) {
	managedOnly := trimmedSet(d.b.Spec.ManagedOnlySkills)
	if len(managedOnly) == 0 {
		return
	}
	for _, ra := range d.snap.Agents {
		if ra.Archived {
			continue
		}
		rk, isManaged := "", false
		if ra.ID != "" {
			rk, isManaged = matchedRoleByID[ra.ID]
		}
		if !isManaged {
			if r, ok := d.nameToRole[strings.TrimSpace(ra.RoleKey)]; ok {
				rk, isManaged = r, true
			} else if r, ok := d.nameToRole[strings.TrimSpace(ra.Name)]; ok {
				rk, isManaged = r, true
			}
		}
		var unauthorized []string
		seen := map[string]struct{}{}
		for _, s := range ra.Skills {
			sn := strings.TrimSpace(s)
			if _, restricted := managedOnly[sn]; !restricted {
				continue
			}
			if isManaged {
				if _, allowed := declaredSkillsByRole[rk][sn]; allowed {
					continue
				}
			}
			if _, dup := seen[sn]; !dup {
				seen[sn] = struct{}{}
				unauthorized = append(unauthorized, sn)
			}
		}
		if len(unauthorized) > 0 {
			sort.Strings(unauthorized)
			target := firstNonEmpty(ra.Name, ra.RoleKey, ra.ID)
			d.drift("remote_unauthorized_skill_binding", target,
				fmt.Sprintf("Agent has unauthorized managed-only skill(s): [%s]", strings.Join(unauthorized, ", ")))
		}
	}
}

func (d *differ) checkArchivedAgents() {
	if len(d.b.Spec.ArchivedAgents) == 0 {
		return
	}
	active := make(map[string]struct{}, len(d.snap.Agents)*2)
	for _, ra := range d.snap.Agents {
		if ra.Archived {
			continue
		}
		if k := strings.TrimSpace(ra.RoleKey); k != "" {
			active[k] = struct{}{}
		}
		if n := strings.TrimSpace(ra.Name); n != "" {
			active[n] = struct{}{}
		}
	}
	seen := map[string]struct{}{}
	for _, raw := range d.b.Spec.ArchivedAgents {
		name := strings.TrimSpace(raw)
		if name == "" {
			continue
		}
		if _, dup := seen[name]; dup {
			continue
		}
		seen[name] = struct{}{}
		if _, isActive := active[name]; isActive {
			d.drift("remote_unarchived_agent", name, "Agent listed in archived_agents is still active (not archived) remotely")
		}
	}
}

// agentRefEqual reports whether a remote agent reference (name) denotes manifest role key rk.
func (d *differ) agentRefEqual(remoteName, rk string) bool {
	name := strings.TrimSpace(remoteName)
	return name != "" && (name == rk || name == d.b.displayNameOf(rk))
}

func (d *differ) diffProjects() {
	remote := make(map[string]sdk.RemoteSyncProject, len(d.snap.Projects))
	for _, rp := range d.snap.Projects {
		key := firstNonEmpty(rp.Title, rp.DisplayName)
		if prev, ok := remote[key]; key == "" || (ok && !prev.Archived) {
			continue
		}
		remote[key] = rp
	}
	managed := map[string]struct{}{}
	matchedIDs := map[string]struct{}{}
	for _, p := range d.b.Spec.Projects {
		title := projectTitle(p)
		managed[title] = struct{}{}
		lead := strings.TrimSpace(p.Lead)
		desired := &sdk.SyncDesiredProject{
			Title:       title,
			Description: strings.TrimSpace(p.Description),
			Icon:        strings.TrimSpace(p.Icon),
			Status:      strings.TrimSpace(p.Status),
		}
		if lead != "" {
			desired.Lead = d.b.displayNameOf(lead)
		}
		rp, found := remote[title]
		matchedByPrevious := false
		if !found {
			for _, prev := range p.PreviousTitles {
				prev = strings.TrimSpace(prev)
				if prev == "" {
					continue
				}
				if cand, ok := remote[prev]; ok {
					rp, found = cand, true
					matchedByPrevious = true
					break
				}
			}
		}
		if !found {
			d.drift("remote_missing_project", title, "Missing project in orchestrator snapshot")
			if fields, ok := d.createFields(title, d.declaredFor(title, sdk.SyncFieldProjects)); ok {
				d.res.ops = append(d.res.ops, sdk.SyncOp{Kind: sdk.SyncKindProject, Action: sdk.SyncActionCreate, Target: title, Fields: fields, Project: desired})
			}
			continue
		}
		if rp.ID != "" {
			matchedIDs[rp.ID] = struct{}{}
		}
		if remoteTitle := firstNonEmpty(rp.Title, rp.DisplayName); remoteTitle != "" {
			managed[remoteTitle] = struct{}{}
		}
		d.res.bindings.Projects[title] = rp.ID
		if rp.Archived {
			d.archivedObject(sdk.SyncKindProject, title)
			continue
		}
		op := sdk.SyncOp{Kind: sdk.SyncKindProject, Action: sdk.SyncActionUpdate, Target: title, RemoteID: rp.ID, Project: desired}
		if matchedByPrevious {
			remoteTitle := firstNonEmpty(rp.Title, rp.DisplayName)
			if d.check(sdk.SyncKindProject, title, sdk.SyncFieldProjectTitle, strings.TrimSpace(remoteTitle) == title, true, expectedGot(title, remoteTitle)) {
				op.Fields = append(op.Fields, sdk.SyncFieldProjectTitle)
			}
		}
		if desired.Description != "" && d.check(sdk.SyncKindProject, title, sdk.SyncFieldProjectDescription, strings.TrimSpace(rp.Description) == desired.Description, true, expectedGot(desired.Description, rp.Description)) {
			op.Fields = append(op.Fields, sdk.SyncFieldProjectDescription)
		}
		if desired.Icon != "" && d.check(sdk.SyncKindProject, title, sdk.SyncFieldProjectIcon, strings.TrimSpace(rp.Icon) == desired.Icon, true, expectedGot(desired.Icon, rp.Icon)) {
			op.Fields = append(op.Fields, sdk.SyncFieldProjectIcon)
		}
		if desired.Status != "" && d.check(sdk.SyncKindProject, title, sdk.SyncFieldProjectStatus, strings.TrimSpace(rp.Status) == desired.Status, true, expectedGot(desired.Status, rp.Status)) {
			op.Fields = append(op.Fields, sdk.SyncFieldProjectStatus)
		}
		if lead != "" && d.check(sdk.SyncKindProject, title, sdk.SyncFieldProjectLead, d.agentRefEqual(rp.Lead, lead), true, expectedGot(desired.Lead, rp.Lead)) {
			op.Fields = append(op.Fields, sdk.SyncFieldProjectLead)
		}
		d.addOp(op)
	}
	allow := trimmedSet(d.b.Spec.UnmanagedAllowlist.Projects)
	for _, rp := range d.snap.Projects {
		title := firstNonEmpty(rp.Title, rp.DisplayName)
		if title == "" || rp.Archived {
			continue
		}
		if _, ok := matchedIDs[rp.ID]; ok && rp.ID != "" {
			continue
		}
		if _, ok := managed[title]; ok {
			continue
		}
		if _, ok := allow[title]; ok {
			continue
		}
		d.drift("remote_unmanaged_project", title, "Unmanaged project present in orchestrator snapshot")
	}
}

func (d *differ) diffSquads() {
	remote := make(map[string]sdk.RemoteSyncSquad, len(d.snap.Squads))
	for _, rs := range d.snap.Squads {
		key := strings.TrimSpace(rs.Name)
		if prev, ok := remote[key]; key == "" || (ok && !prev.Archived) {
			continue
		}
		remote[key] = rs
	}
	exact := d.b.Spec.MemberReconcile == sdk.SyncModeExact
	managed := map[string]struct{}{}
	matchedIDs := map[string]struct{}{}
	for _, sq := range d.b.Spec.Squads {
		name := strings.TrimSpace(sq.Name)
		managed[name] = struct{}{}
		leader := strings.TrimSpace(sq.Leader)
		roles := map[string]string{}
		for rk, role := range sq.MemberRoles {
			roles[strings.TrimSpace(rk)] = strings.TrimSpace(role)
		}
		var declaredMembers []string
		for _, m := range sq.Members {
			if m = strings.TrimSpace(m); m != "" && m != leader {
				declaredMembers = append(declaredMembers, m)
			}
		}
		instructions, hasInstructions := d.b.squadInstructions[name]
		desired := &sdk.SyncDesiredSquad{
			Name:         name,
			Description:  strings.TrimSpace(sq.Description),
			Leader:       leader,
			HandoffMode:  strings.TrimSpace(sq.HandoffMode),
			Instructions: instructions,
		}

		rs, found := remote[name]
		matchedByPrevious := false
		if !found {
			for _, prev := range sq.PreviousNames {
				prev = strings.TrimSpace(prev)
				if prev == "" {
					continue
				}
				if cand, ok := remote[prev]; ok {
					rs, found = cand, true
					matchedByPrevious = true
					break
				}
			}
		}
		if !found {
			d.drift("remote_missing_squad", name, "Missing squad in orchestrator snapshot")
			if fields, ok := d.createFields(name, d.declaredFor(name, sdk.SyncFieldSquads)); ok {
				for _, m := range declaredMembers {
					desired.AddMembers = append(desired.AddMembers, sdk.SyncSquadMemberChange{Agent: m, Role: roles[m]})
				}
				d.res.ops = append(d.res.ops, sdk.SyncOp{Kind: sdk.SyncKindSquad, Action: sdk.SyncActionCreate, Target: name, Fields: fields, Squad: desired})
			}
			continue
		}
		if rs.ID != "" {
			matchedIDs[rs.ID] = struct{}{}
		}
		if rn := strings.TrimSpace(rs.Name); rn != "" {
			managed[rn] = struct{}{}
		}
		d.res.bindings.Squads[name] = rs.ID
		if rs.Archived {
			d.archivedObject(sdk.SyncKindSquad, name)
			continue
		}
		op := sdk.SyncOp{Kind: sdk.SyncKindSquad, Action: sdk.SyncActionUpdate, Target: name, RemoteID: rs.ID, Squad: desired}
		want := func(field string, equal bool, detail func() string) {
			if d.check(sdk.SyncKindSquad, name, field, equal, true, detail) {
				op.Fields = append(op.Fields, field)
			}
		}
		if matchedByPrevious {
			want(sdk.SyncFieldSquadName, strings.TrimSpace(rs.Name) == name, expectedGot(name, rs.Name))
		}
		if desired.Description != "" {
			want(sdk.SyncFieldSquadDescription, strings.TrimSpace(rs.Description) == desired.Description, expectedGot(desired.Description, rs.Description))
		}
		if leader != "" {
			want(sdk.SyncFieldSquadLeader, d.agentRefEqual(rs.Leader, leader) || (rs.LeaderID != "" && rs.LeaderID == d.res.bindings.Agents[leader]),
				expectedGot(d.b.displayNameOf(leader), rs.Leader))
		}
		if desired.HandoffMode != "" {
			want(sdk.SyncFieldSquadHandoffMode, strings.TrimSpace(rs.HandoffMode) == desired.HandoffMode, expectedGot(desired.HandoffMode, rs.HandoffMode))
		}
		if hasInstructions {
			want(sdk.SyncFieldSquadPlaybook, rs.InstructionsSHA256 == SHA256Hex(instructions), func() string {
				return fmt.Sprintf("Expected instructions %s, got %s", shaPreview(SHA256Hex(instructions)), shaPreview(rs.InstructionsSHA256))
			})
		}

		present := map[string]sdk.RemoteSyncSquadMember{}
		var extras []sdk.RemoteSyncSquadMember
		declaredSet := trimmedSet(declaredMembers)
		for _, m := range rs.Members {
			if (m.Type != "" && m.Type != memberTypeAgent) || strings.EqualFold(m.Role, squadRoleLeader) || (rs.LeaderID != "" && m.ID == rs.LeaderID) {
				continue
			}
			rk, known := d.nameToRole[strings.TrimSpace(m.Name)]
			if known {
				if _, declared := declaredSet[rk]; declared {
					present[rk] = m
					continue
				}
			}
			extras = append(extras, m)
		}
		if len(sq.Members) > 0 || (sq.Members != nil && exact) {
			var missing []string
			for _, m := range declaredMembers {
				if _, ok := present[m]; !ok {
					missing = append(missing, m)
					desired.AddMembers = append(desired.AddMembers, sdk.SyncSquadMemberChange{Agent: m, Role: roles[m]})
				}
			}
			equal := len(missing) == 0
			if exact {
				equal = equal && len(extras) == 0
				desired.RemoveMembers = extras
			}
			want(sdk.SyncFieldSquadMembers, equal, func() string {
				extraNames := make([]string, 0, len(extras))
				for _, e := range extras {
					extraNames = append(extraNames, firstNonEmpty(e.Name, e.ID))
				}
				if exact {
					return fmt.Sprintf("Missing members [%s], extra members [%s]", strings.Join(missing, ", "), strings.Join(extraNames, ", "))
				}
				return fmt.Sprintf("Missing members [%s]", strings.Join(missing, ", "))
			})
			if !op.HasField(sdk.SyncFieldSquadMembers) {
				desired.AddMembers, desired.RemoveMembers = nil, nil
			}
		}
		if len(roles) > 0 {
			var mismatched []string
			rks := make([]string, 0, len(roles))
			for rk := range roles {
				rks = append(rks, rk)
			}
			sort.Strings(rks)
			for _, rk := range rks {
				m, ok := present[rk]
				if !ok || strings.TrimSpace(m.Role) == roles[rk] {
					continue
				}
				mismatched = append(mismatched, rk)
				desired.SetRoles = append(desired.SetRoles, sdk.SyncSquadMemberChange{Agent: rk, RemoteID: m.ID, Role: roles[rk]})
			}
			want(sdk.SyncFieldSquadMemberRoles, len(mismatched) == 0, func() string {
				return fmt.Sprintf("Member roles differ for [%s]", strings.Join(mismatched, ", "))
			})
			if !op.HasField(sdk.SyncFieldSquadMemberRoles) {
				desired.SetRoles = nil
			}
		}
		d.addOp(op)
	}
	allow := trimmedSet(d.b.Spec.UnmanagedAllowlist.Squads)
	for _, rs := range d.snap.Squads {
		name := strings.TrimSpace(rs.Name)
		if name == "" || rs.Archived {
			continue
		}
		if _, ok := matchedIDs[rs.ID]; ok && rs.ID != "" {
			continue
		}
		if _, ok := managed[name]; ok {
			continue
		}
		if _, ok := allow[name]; ok {
			continue
		}
		d.drift("remote_unmanaged_squad", name, "Unmanaged squad present in orchestrator snapshot")
	}
}

func (d *differ) diffLabels() {
	remote := make(map[string]sdk.RemoteSyncLabel, len(d.snap.Labels))
	for _, rl := range d.snap.Labels {
		if key := strings.TrimSpace(rl.Name); key != "" {
			remote[key] = rl
		}
	}
	managed := map[string]struct{}{}
	for _, lbl := range d.b.Spec.Labels {
		name := strings.TrimSpace(lbl.Name)
		managed[name] = struct{}{}
		desired := &sdk.SyncDesiredLabel{Name: name, Color: strings.TrimSpace(lbl.Color), Description: strings.TrimSpace(lbl.Description)}
		rl, found := remote[name]
		if !found {
			d.drift("remote_missing_label", name, "Missing label in orchestrator snapshot")
			if fields, ok := d.createFields(name, d.declaredFor(name, sdk.SyncFieldLabels)); ok {
				d.res.ops = append(d.res.ops, sdk.SyncOp{Kind: sdk.SyncKindLabel, Action: sdk.SyncActionCreate, Target: name, Fields: fields, Label: desired})
			}
			continue
		}
		d.res.bindings.Labels[name] = rl.ID
		op := sdk.SyncOp{Kind: sdk.SyncKindLabel, Action: sdk.SyncActionUpdate, Target: name, RemoteID: rl.ID, Label: desired}
		if desired.Color != "" && d.check(sdk.SyncKindLabel, name, sdk.SyncFieldLabelColor, strings.EqualFold(strings.TrimSpace(rl.Color), desired.Color), true, expectedGot(desired.Color, rl.Color)) {
			op.Fields = append(op.Fields, sdk.SyncFieldLabelColor)
		}
		if desired.Description != "" && d.check(sdk.SyncKindLabel, name, sdk.SyncFieldLabelDescription, strings.TrimSpace(rl.Description) == desired.Description, true, expectedGot(desired.Description, rl.Description)) {
			op.Fields = append(op.Fields, sdk.SyncFieldLabelDescription)
		}
		d.addOp(op)
	}
	allow := trimmedSet(d.b.Spec.UnmanagedAllowlist.Labels)
	for _, rl := range d.snap.Labels {
		name := strings.TrimSpace(rl.Name)
		if name == "" {
			continue
		}
		if _, ok := managed[name]; ok {
			continue
		}
		if _, ok := allow[name]; ok {
			continue
		}
		d.drift("remote_unmanaged_label", name, "Unmanaged label present in orchestrator snapshot")
	}
}

func (d *differ) diffAutopilots() {
	remote := make(map[string]sdk.RemoteSyncAutopilot, len(d.snap.Autopilots)*2)
	index := func(key string, ra sdk.RemoteSyncAutopilot) {
		key = strings.TrimSpace(key)
		if prev, ok := remote[key]; key == "" || (ok && !prev.Archived) {
			return
		}
		remote[key] = ra
	}
	for _, rap := range d.snap.Autopilots {
		index(rap.Title, rap)
		index(rap.Name, rap)
	}
	expected := map[string]struct{}{}
	for _, ap := range d.b.Spec.Autopilots {
		title := autopilotTitle(ap)
		name := strings.TrimSpace(ap.Name)
		expected[title] = struct{}{}
		if name != "" {
			expected[name] = struct{}{}
		}
		prompt, hasPrompt := d.b.autopilotPrompts[title]
		declaredSubs := mergeUniqueStrings(ap.Subscribers)
		desired := &sdk.SyncDesiredAutopilot{
			Title:              title,
			IssueTitleTemplate: strings.TrimSpace(ap.IssueTitleTemplate),
			Description:        prompt,
			Agent:              strings.TrimSpace(ap.Agent),
			Project:            strings.TrimSpace(ap.Project),
			Status:             strings.TrimSpace(ap.Status),
			SubscriberPolicy:   strings.TrimSpace(ap.SubscriberPolicy),
			Subscribers:        declaredSubs,
			Cron:               strings.TrimSpace(ap.Cron),
			Timezone:           firstNonEmpty(ap.Timezone, DefaultAutopilotTimezone),
		}
		rap, found := remote[title]
		if !found && name != "" {
			rap, found = remote[name]
		}
		if !found {
			d.drift("remote_missing_autopilot", title, "Missing autopilot in orchestrator snapshot")
			if fields, ok := d.createFields(title, d.declaredFor(title, sdk.SyncFieldAutopilots)); ok {
				d.res.ops = append(d.res.ops, sdk.SyncOp{Kind: sdk.SyncKindAutopilot, Action: sdk.SyncActionCreate, Target: title, Fields: fields, Autopilot: desired})
			}
			continue
		}
		d.res.bindings.Autopilots[title] = rap.ID
		if rap.Archived {
			d.archivedObject(sdk.SyncKindAutopilot, title)
			continue
		}
		op := sdk.SyncOp{Kind: sdk.SyncKindAutopilot, Action: sdk.SyncActionUpdate, Target: title, RemoteID: rap.ID, Autopilot: desired}
		want := func(field string, equal bool, detail func() string) {
			if d.check(sdk.SyncKindAutopilot, title, field, equal, true, detail) {
				op.Fields = append(op.Fields, field)
			}
		}
		if strings.TrimSpace(ap.Title) != "" && name != "" && strings.TrimSpace(ap.Title) != name {
			want(sdk.SyncFieldAutopilotTitle, strings.TrimSpace(rap.Title) == title, expectedGot(title, rap.Title))
		}
		if desired.IssueTitleTemplate != "" {
			want(sdk.SyncFieldAutopilotTitleTemplate, strings.TrimSpace(rap.IssueTitleTemplate) == desired.IssueTitleTemplate, expectedGot(desired.IssueTitleTemplate, rap.IssueTitleTemplate))
		}
		if desired.Cron != "" {
			want(sdk.SyncFieldAutopilotCron, strings.TrimSpace(rap.Cron) == desired.Cron, func() string {
				return fmt.Sprintf("Expected cron %q, got %q", desired.Cron, strings.TrimSpace(rap.Cron))
			})
		}
		if strings.TrimSpace(ap.Timezone) != "" {
			want(sdk.SyncFieldAutopilotTimezone, strings.TrimSpace(rap.Timezone) == desired.Timezone, expectedGot(desired.Timezone, rap.Timezone))
		}
		if desired.Agent != "" {
			want(sdk.SyncFieldAutopilotAgent, d.agentRefEqual(rap.Agent, desired.Agent), expectedGot(d.b.displayNameOf(desired.Agent), rap.Agent))
		}
		if desired.Project != "" {
			want(sdk.SyncFieldAutopilotProject, strings.TrimSpace(rap.Project) == desired.Project, expectedGot(desired.Project, rap.Project))
		}
		if desired.Status != "" {
			want(sdk.SyncFieldAutopilotStatus, strings.TrimSpace(rap.Status) == desired.Status, expectedGot(desired.Status, rap.Status))
		}
		if hasPrompt {
			want(sdk.SyncFieldAutopilotPrompt, strings.TrimSpace(rap.Description) == prompt, func() string {
				return fmt.Sprintf("Expected description %s, got %s", shaPreview(SHA256Hex(prompt)), shaPreview(SHA256Hex(strings.TrimSpace(rap.Description))))
			})
		}
		if desired.SubscriberPolicy == subscriberPolicyCreator || len(declaredSubs) > 0 {
			var required []string
			if desired.SubscriberPolicy == subscriberPolicyCreator &&
				strings.EqualFold(strings.TrimSpace(rap.CreatedByType), createdByTypeMember) &&
				strings.TrimSpace(rap.CreatedByID) != "" {
				required = append(required, strings.TrimSpace(rap.CreatedByID))
			}
			required = mergeUniqueStrings(required, declaredSubs)
			remoteSubs := trimmedSet(rap.Subscribers)
			var missing []string
			for _, sub := range required {
				if _, ok := remoteSubs[sub]; !ok {
					missing = append(missing, sub)
				}
			}
			if len(missing) > 0 {
				desired.Subscribers = mergeUniqueStrings(rap.Subscribers, missing)
			}
			want(sdk.SyncFieldAutopilotSubscribers, len(missing) == 0, func() string {
				return fmt.Sprintf("Missing subscribers [%s]", strings.Join(missing, ", "))
			})
		}
		d.addOp(op)
	}
	for _, rap := range d.snap.Autopilots {
		title := firstNonEmpty(rap.Title, rap.Name)
		if title == "" || rap.Archived {
			continue
		}
		if _, ok := expected[title]; ok {
			continue
		}
		if _, ok := expected[strings.TrimSpace(rap.Name)]; ok {
			continue
		}
		if hasAnyPrefix(title, d.b.Spec.UnmanagedAllowlist.AutopilotTitlePrefixes) {
			continue
		}
		d.drift("remote_unmanaged_autopilot", title, "Unmanaged autopilot present in orchestrator snapshot")
	}
}
