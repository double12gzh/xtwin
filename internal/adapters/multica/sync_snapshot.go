package multica

import (
	"context"
	"encoding/json"
	"fmt"
	"math"
	"strconv"
	"strings"

	"github.com/double12gzh/xtwin/internal/orchsync"
	"github.com/double12gzh/xtwin/pkg/errcode"
	"github.com/double12gzh/xtwin/pkg/logger"
	"github.com/double12gzh/xtwin/pkg/sdk"
)

const (
	cmdSkill     = "skill"
	cmdSquad     = "squad"
	cmdLabel     = "label"
	cmdRuntime   = "runtime"
	cmdWorkspace = "workspace"
	verbList     = "list"
	verbGet      = "get"
	flagArchived = "--archived"
)

func (e *Executor) syncQuery(ctx context.Context, subcmd []string, keys ...string) ([]map[string]any, error) {
	stdout, err := e.syncRead(ctx, subcmd)
	if err != nil {
		return nil, err
	}
	return parseEnvelopeSlice(stdout, keys...)
}

func (e *Executor) syncRead(ctx context.Context, subcmd []string) (string, error) {
	args := append(append([]string(nil), subcmd...), flagOutput, outputJSON)
	args = e.appendScopeFlags(args)
	stdout, stderr, err := e.runCLI(ctx, args)
	if err != nil {
		detail := firstNonEmpty(stderr, stdout)
		return "", errcode.ErrExecutorFailed.WithMsg(fmt.Sprintf("multica %s failed: %s", strings.Join(subcmd, " "), logger.RedactSecrets(detail))).Wrap(err)
	}
	return stdout, nil
}

func (e *Executor) syncGetObject(ctx context.Context, subcmd []string, key string) (map[string]any, error) {
	stdout, err := e.syncRead(ctx, subcmd)
	if err != nil {
		return nil, err
	}
	var obj map[string]any
	if jErr := json.Unmarshal([]byte(strings.TrimSpace(stdout)), &obj); jErr != nil {
		return nil, errcode.ErrExecutorFailed.WithMsg(fmt.Sprintf("multica %s returned invalid JSON", strings.Join(subcmd, " "))).Wrap(jErr)
	}
	if inner, ok := obj[key].(map[string]any); ok {
		return inner, nil
	}
	return obj, nil
}

// CollectSyncSnapshot queries live Multica state: workspace settings, skills (deep content for
// requested skills), agents (including archived), projects (including archived), squads with
// leader and members, labels, and autopilots with schedule triggers.
func (e *Executor) CollectSyncSnapshot(ctx context.Context, req sdk.SyncSnapshotRequest) (sdk.RemoteSyncSnapshot, error) {
	var snap sdk.RemoteSyncSnapshot
	snap.WorkspaceSettings = e.collectWorkspaceSettings(ctx)

	runtimes, runtimeProviders := e.collectRuntimes(ctx)
	snap.Runtimes = runtimes

	skills, skillNames, err := e.collectSkills(ctx, req.DeepSkills)
	if err != nil {
		return sdk.RemoteSyncSnapshot{}, err
	}
	snap.Skills = skills

	agents, err := e.collectAgents(ctx, skillNames, runtimeProviders)
	if err != nil {
		return sdk.RemoteSyncSnapshot{}, err
	}
	snap.Agents = agents
	agentNames := make(map[string]string, len(agents))
	for _, a := range agents {
		agentNames[a.ID] = a.Name
	}

	projects, err := e.collectProjects(ctx, agentNames)
	if err != nil {
		return sdk.RemoteSyncSnapshot{}, err
	}
	snap.Projects = projects
	projectTitles := make(map[string]string, len(projects))
	for _, p := range projects {
		projectTitles[p.ID] = p.Title
	}

	if snap.Squads, err = e.collectSquads(ctx, agentNames); err != nil {
		return sdk.RemoteSyncSnapshot{}, err
	}
	if snap.Labels, err = e.collectLabels(ctx); err != nil {
		return sdk.RemoteSyncSnapshot{}, err
	}
	if snap.Autopilots, err = e.collectAutopilots(ctx, agentNames, projectTitles); err != nil {
		return sdk.RemoteSyncSnapshot{}, err
	}
	return snap, nil
}

// collectWorkspaceSettings reads workspace settings; nil means unreadable (never fatal, since
// settings are only compared, not written).
func (e *Executor) collectWorkspaceSettings(ctx context.Context) map[string]any {
	args := []string{cmdWorkspace, verbGet}
	if ws := strings.TrimSpace(e.cfg.WorkspaceID); ws != "" {
		args = append(args, ws)
	}
	if prof := strings.TrimSpace(e.cfg.Profile); prof != "" {
		args = append(args, flagProfile, prof)
	}
	args = append(args, flagOutput, outputJSON)
	stdout, _, err := e.runCLI(ctx, args)
	if err != nil {
		return nil
	}
	var obj map[string]any
	if json.Unmarshal([]byte(strings.TrimSpace(stdout)), &obj) != nil {
		return nil
	}
	if inner, ok := obj["workspace"].(map[string]any); ok {
		obj = inner
	}
	if settings, ok := obj["settings"].(map[string]any); ok {
		return settings
	}
	return nil
}

func (e *Executor) collectSkills(ctx context.Context, deep []string) ([]sdk.RemoteSyncSkill, map[string]string, error) {
	raw, err := e.syncQuery(ctx, []string{cmdSkill, verbList}, "skills")
	if err != nil {
		return nil, nil, err
	}
	deepSet := make(map[string]struct{}, len(deep))
	for _, n := range deep {
		deepSet[strings.TrimSpace(n)] = struct{}{}
	}
	names := make(map[string]string, len(raw))
	out := make([]sdk.RemoteSyncSkill, 0, len(raw))
	for _, s := range raw {
		rs := sdk.RemoteSyncSkill{
			ID:          mapString(s, "id"),
			Name:        mapString(s, "name"),
			Description: mapString(s, "description"),
			Archived:    isArchivedEntry(s),
		}
		names[rs.ID] = rs.Name
		if _, want := deepSet[rs.Name]; want && rs.ID != "" && !rs.Archived {
			detail, dErr := e.syncGetObject(ctx, []string{cmdSkill, verbGet, rs.ID, "--with-content"}, "skill")
			if dErr != nil {
				return nil, nil, dErr
			}
			rs.Description = mapString(detail, "description")
			rs.Content = rawString(detail, "content")
			rs.Revision = mapInt64(detail, "revision")
			for _, f := range extractObjectSlice(detail, "files") {
				rs.Files = append(rs.Files, sdk.RemoteSyncSkillFile{
					ID:            mapString(f, "id"),
					Path:          mapString(f, "path"),
					ContentSHA256: orchsync.SHA256Hex(strings.TrimSpace(rawString(f, "content"))),
				})
			}
			rs.Deep = true
		}
		out = append(out, rs)
	}
	return out, names, nil
}

// collectRuntimes lists workspace runtimes; best-effort (never fatal on older CLIs).
func (e *Executor) collectRuntimes(ctx context.Context) ([]sdk.RemoteSyncRuntime, map[string]string) {
	raw, err := e.syncQuery(ctx, []string{cmdRuntime, verbList}, "runtimes")
	if err != nil || len(raw) == 0 {
		return nil, map[string]string{}
	}
	out := make([]sdk.RemoteSyncRuntime, 0, len(raw))
	providers := make(map[string]string, len(raw))
	for _, r := range raw {
		rt := sdk.RemoteSyncRuntime{
			ID:       mapString(r, "id"),
			Provider: strings.ToLower(mapString(r, "provider")),
			Status:   strings.ToLower(mapString(r, "status")),
		}
		if rt.ID == "" {
			continue
		}
		out = append(out, rt)
		if rt.Provider != "" {
			providers[rt.ID] = rt.Provider
		}
	}
	return out, providers
}

func (e *Executor) collectAgents(ctx context.Context, skillNames, runtimeProviders map[string]string) ([]sdk.RemoteSyncAgent, error) {
	raw, err := e.syncQuery(ctx, []string{cmdAgent, verbList, "--include-archived"}, "agents")
	if err != nil {
		return nil, err
	}
	out := make([]sdk.RemoteSyncAgent, 0, len(raw))
	for _, a := range raw {
		sha := mapString(a, "instructions_sha256")
		if instr := mapString(a, "instructions"); sha == "" && instr != "" {
			sha = orchsync.SHA256Hex(instr)
		}
		var skills []string
		for _, ref := range objectRefs(a, "skills") {
			skills = append(skills, firstNonEmpty(skillNames[ref.id], ref.name, ref.id))
		}
		runtimeID := refID(a, cmdRuntime)
		runtimeProvider := strings.ToLower(firstNonEmpty(runtimeProviders[runtimeID], mapString(a, "runtime_provider")))
		out = append(out, sdk.RemoteSyncAgent{
			ID:                   mapString(a, "id"),
			RoleKey:              mapString(a, "role_key", "name"),
			Name:                 mapString(a, "name"),
			Description:          mapString(a, "description"),
			Visibility:           mapString(a, "visibility"),
			RuntimeProvider:      runtimeProvider,
			InstructionsSHA256:   sha,
			Model:                mapString(a, "model"),
			ThinkingLevel:        mapString(a, "thinking_level"),
			MaxConcurrentTasks:   int(mapInt64(a, "max_concurrent_tasks")),
			Skills:               skills,
			CustomArgs:           jsonStringList(a["custom_args"]),
			ConversationStarters: parseConversationStarters(a["conversation_starters"]),
			Archived:             isArchivedEntry(a),
		})
	}
	return out, nil
}

func (e *Executor) collectProjects(ctx context.Context, agentNames map[string]string) ([]sdk.RemoteSyncProject, error) {
	active, err := e.syncQuery(ctx, []string{cmdProject, verbList}, "projects")
	if err != nil {
		return nil, err
	}
	archived, err := e.syncQuery(ctx, []string{cmdProject, verbList, flagArchived}, "projects")
	if err != nil {
		return nil, err
	}
	out := make([]sdk.RemoteSyncProject, 0, len(active)+len(archived))
	add := func(p map[string]any, isArchived bool) {
		title := mapString(p, "title", "name")
		lead := ""
		if id := refID(p, "lead"); id != "" {
			lead = firstNonEmpty(agentNames[id], refName(p, "lead"), id)
		} else {
			lead = firstNonEmpty(refName(p, "lead"), mapString(p, "lead"))
		}
		out = append(out, sdk.RemoteSyncProject{
			ID:          mapString(p, "id"),
			Title:       title,
			DisplayName: title,
			Description: mapString(p, "description"),
			Icon:        mapString(p, "icon"),
			Status:      mapString(p, "status"),
			Lead:        lead,
			Archived:    isArchived || isArchivedEntry(p),
		})
	}
	for _, p := range active {
		add(p, false)
	}
	for _, p := range archived {
		add(p, true)
	}
	return out, nil
}

func (e *Executor) collectSquads(ctx context.Context, agentNames map[string]string) ([]sdk.RemoteSyncSquad, error) {
	raw, err := e.syncQuery(ctx, []string{cmdSquad, verbList}, "squads")
	if err != nil {
		return nil, err
	}
	out := make([]sdk.RemoteSyncSquad, 0, len(raw))
	for _, s := range raw {
		rs := sdk.RemoteSyncSquad{ID: mapString(s, "id"), Name: mapString(s, "name"), Archived: isArchivedEntry(s)}
		if rs.ID == "" || rs.Archived {
			out = append(out, rs)
			continue
		}
		detail, dErr := e.syncGetObject(ctx, []string{cmdSquad, verbGet, rs.ID}, "squad")
		if dErr != nil {
			return nil, dErr
		}
		rs.Description = mapString(detail, "description")
		rs.LeaderID = refID(detail, "leader")
		rs.Leader = firstNonEmpty(agentNames[rs.LeaderID], refName(detail, "leader"))
		rs.HandoffMode = mapString(detail, "handoff_mode")
		rs.InstructionsSHA256 = orchsync.SHA256Hex(strings.TrimSpace(rawString(detail, "instructions")))
		members, mErr := e.syncQuery(ctx, []string{cmdSquad, "member", verbList, rs.ID}, "members")
		if mErr != nil {
			return nil, mErr
		}
		for _, m := range members {
			id := firstNonEmpty(mapString(m, "member_id"), refID(m, "agent"), mapString(m, "id"))
			rs.Members = append(rs.Members, sdk.RemoteSyncSquadMember{
				ID:   id,
				Name: firstNonEmpty(agentNames[id], mapString(m, "name"), refName(m, "agent")),
				Type: mapString(m, "member_type", "type"),
				Role: mapString(m, "role"),
			})
		}
		out = append(out, rs)
	}
	return out, nil
}

func (e *Executor) collectLabels(ctx context.Context) ([]sdk.RemoteSyncLabel, error) {
	raw, err := e.syncQuery(ctx, []string{cmdLabel, verbList}, "labels")
	if err != nil {
		return nil, err
	}
	out := make([]sdk.RemoteSyncLabel, 0, len(raw))
	for _, l := range raw {
		out = append(out, sdk.RemoteSyncLabel{
			ID:          mapString(l, "id"),
			Name:        mapString(l, "name"),
			Color:       mapString(l, "color"),
			Description: mapString(l, "description"),
		})
	}
	return out, nil
}

func (e *Executor) collectAutopilots(ctx context.Context, agentNames, projectTitles map[string]string) ([]sdk.RemoteSyncAutopilot, error) {
	raw, err := e.syncQuery(ctx, []string{cmdAutopilot, verbList}, "autopilots")
	if err != nil {
		return nil, err
	}
	out := make([]sdk.RemoteSyncAutopilot, 0, len(raw))
	for _, ap := range raw {
		rap := sdk.RemoteSyncAutopilot{
			ID:                 mapString(ap, "id"),
			Title:              mapString(ap, "title", "name"),
			Name:               mapString(ap, "name", "title"),
			IssueTitleTemplate: mapString(ap, "issue_title_template"),
			Cron:               mapString(ap, "cron", "schedule"),
			Timezone:           mapString(ap, "timezone"),
			Description:        rawString(ap, "description"),
			Status:             mapString(ap, "status"),
			CreatedByID:        mapString(ap, "created_by_id"),
			CreatedByType:      mapString(ap, "created_by_type"),
			Subscribers:        parseSubscribers(ap["subscribers"]),
			Archived:           isArchivedEntry(ap),
		}
		if id := refID(ap, "agent", "assignee"); id != "" {
			rap.Agent = firstNonEmpty(agentNames[id], refName(ap, "agent", "assignee"), id)
		}
		if id := refID(ap, "project"); id != "" {
			rap.Project = firstNonEmpty(projectTitles[id], refName(ap, "project"), id)
		}
		if rap.Cron == "" && rap.ID != "" {
			trigs, tErr := e.syncQuery(ctx, []string{cmdAutopilot, "trigger-list", rap.ID}, "triggers")
			if tErr != nil {
				return nil, tErr
			}
			for _, tr := range trigs {
				if strings.EqualFold(mapString(tr, "kind"), "schedule") {
					rap.Cron = mapString(tr, "cron_expression", "cron")
					rap.Timezone = mapString(tr, "timezone")
					rap.TriggerID = mapString(tr, "id")
					break
				}
			}
		}
		out = append(out, rap)
	}
	return out, nil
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

type objectRef struct {
	id   string
	name string
}

// objectRefs reads a list of IDs or {id,name} objects.
func objectRefs(m map[string]any, key string) []objectRef {
	arr, ok := m[key].([]any)
	if !ok {
		return nil
	}
	out := make([]objectRef, 0, len(arr))
	for _, el := range arr {
		switch v := el.(type) {
		case string:
			if s := strings.TrimSpace(v); s != "" {
				out = append(out, objectRef{id: s})
			}
		case map[string]any:
			ref := objectRef{id: mapString(v, "id", "skill_id"), name: mapString(v, "name")}
			if ref.id != "" || ref.name != "" {
				out = append(out, ref)
			}
		}
	}
	return out
}

// rawString returns a string field without trimming (content bodies).
func rawString(m map[string]any, key string) string {
	if s, ok := m[key].(string); ok {
		return s
	}
	return ""
}

func mapInt64(m map[string]any, key string) int64 {
	switch v := m[key].(type) {
	case float64:
		if v > math.MaxInt64 || v < math.MinInt64 {
			return 0
		}
		return int64(v)
	case int:
		return int64(v)
	case int64:
		return v
	case string:
		n, _ := strconv.ParseInt(strings.TrimSpace(v), 10, 64)
		return n
	}
	return 0
}

// jsonStringList reads a JSON array of strings, also accepting a JSON-encoded string.
func jsonStringList(v any) []string {
	switch t := v.(type) {
	case []any:
		out := make([]string, 0, len(t))
		for _, el := range t {
			if s, ok := el.(string); ok {
				out = append(out, s)
			}
		}
		return out
	case string:
		var arr []string
		if json.Unmarshal([]byte(t), &arr) == nil {
			return arr
		}
	}
	return nil
}

// parseSubscribers reads autopilot subscribers from string IDs or {user_id|id} objects.
func parseSubscribers(v any) []string {
	arr, ok := v.([]any)
	if !ok {
		return nil
	}
	out := make([]string, 0, len(arr))
	for _, el := range arr {
		switch t := el.(type) {
		case string:
			if s := strings.TrimSpace(t); s != "" {
				out = append(out, s)
			}
		case map[string]any:
			if id := mapString(t, "user_id", "id"); id != "" {
				out = append(out, id)
			}
		}
	}
	return out
}

// parseConversationStarters reads conversation starters as {label,prompt} from [{label,prompt}] or [string].
func parseConversationStarters(v any) []sdk.SyncConversationStarter {
	if s, ok := v.(string); ok {
		var decoded any
		if json.Unmarshal([]byte(s), &decoded) != nil {
			return nil
		}
		v = decoded
	}
	arr, ok := v.([]any)
	if !ok {
		return nil
	}
	out := make([]sdk.SyncConversationStarter, 0, len(arr))
	for _, el := range arr {
		switch t := el.(type) {
		case string:
			out = append(out, sdk.SyncConversationStarter{Prompt: t})
		case map[string]any:
			label := rawString(t, "label")
			prompt := rawString(t, "prompt")
			if prompt == "" {
				prompt = label
			}
			out = append(out, sdk.SyncConversationStarter{Label: label, Prompt: prompt})
		}
	}
	return out
}
