package multica

import (
	"context"
	"strings"
	"testing"

	"github.com/double12gzh/xtwin/internal/config"
	"github.com/double12gzh/xtwin/internal/orchsync"
	"github.com/double12gzh/xtwin/pkg/sdk"
)

func fullSnapshotFake(calls *[]string) ExecFunc {
	return func(_ context.Context, _ string, args []string) (string, string, error) {
		*calls = append(*calls, strings.Join(args, " "))
		key := strings.Join(args[:min(len(args), 3)], " ")
		switch {
		case strings.HasPrefix(key, "workspace get"):
			return `{"id":"ws-1","settings":{"co_authored_by_enabled":true}}`, "", nil
		case strings.HasPrefix(key, "skill list"):
			return `{"skills":[{"id":"s1","name":"runbook-pack"},{"id":"s2","name":"shared-lib"}]}`, "", nil
		case strings.HasPrefix(key, "skill get s1"):
			return `{"skill":{"id":"s1","name":"runbook-pack","description":"Helper","content":"---\nname: runbook-pack\n---\nBody\n","revision":7,"files":[{"id":"f1","path":"references/guide.md","content":"Guide\n"}]}}`, "", nil
		case strings.HasPrefix(key, "agent list"):
			return `{"agents":[
{"id":"a1","name":"Ops Triage","description":"First responder","visibility":"workspace","instructions":"Persona","model":"m1","thinking_level":"high","max_concurrent_tasks":3,"skills":[{"id":"s1"},"s2"],"custom_args":["--fast"],"conversation_starters":[{"label":"Hi","prompt":"Say hi"}]},
{"id":"a2","name":"old","archived_at":"2026-01-01"}]}`, "", nil
		case key == "project list --output":
			return `[{"id":"p1","title":"Operations","description":"Ops project","icon":"🔧","status":"planned","lead_id":"a1"}]`, "", nil
		case key == "project list --archived":
			return `[{"id":"p2","title":"Legacy"}]`, "", nil
		case strings.HasPrefix(key, "squad list"):
			return `{"squads":[{"id":"q1","name":"Core Squad"}]}`, "", nil
		case strings.HasPrefix(key, "squad get q1"):
			return `{"id":"q1","name":"Core Squad","description":"Core delivery","leader_id":"a1","handoff_mode":"leader","instructions":"Playbook\n"}`, "", nil
		case strings.HasPrefix(key, "squad member list"):
			return `{"members":[{"member_id":"a1","member_type":"agent","role":"leader"},{"member_id":"a2","member_type":"agent","role":"Reviews things"}]}`, "", nil
		case strings.HasPrefix(key, "label list"):
			return `{"labels":[{"id":"l1","name":"incident","color":"#2F80ED"}]}`, "", nil
		case strings.HasPrefix(key, "autopilot list"):
			return `{"autopilots":[{"id":"ap1","title":"Nightly","issue_title_template":"[Nightly] {{date}}","status":"paused","agent":{"id":"a1","name":"Ops Triage"},"project_id":"p1","description":"Prompt"}]}`, "", nil
		case strings.HasPrefix(key, "autopilot trigger-list"):
			return `{"triggers":[{"id":"t1","kind":"schedule","cron_expression":"0 2 * * *","timezone":"UTC"}]}`, "", nil
		}
		return `{}`, "", nil
	}
}

func TestMulticaCollectFullSnapshot(t *testing.T) {
	var calls []string
	ex := New(config.MulticaExecutorConfig{CLIBin: "multica", WorkspaceID: "ws-1"})
	ex.execFn = fullSnapshotFake(&calls)
	snap, err := ex.CollectSyncSnapshot(context.Background(), sdk.SyncSnapshotRequest{DeepSkills: []string{"runbook-pack"}})
	if err != nil {
		t.Fatal(err)
	}
	if snap.WorkspaceSettings["co_authored_by_enabled"] != true {
		t.Fatalf("expected readable workspace settings, got %+v", snap.WorkspaceSettings)
	}
	if len(snap.Skills) != 2 || !snap.Skills[0].Deep || snap.Skills[0].Revision != 7 || len(snap.Skills[0].Files) != 1 ||
		snap.Skills[0].Files[0].ContentSHA256 != orchsync.SHA256Hex("Guide") || snap.Skills[1].Deep {
		t.Fatalf("unexpected skills: %+v", snap.Skills)
	}
	a := snap.Agents[0]
	if a.Description != "First responder" || a.Visibility != "workspace" || a.Model != "m1" || a.ThinkingLevel != "high" || a.MaxConcurrentTasks != 3 || strings.Join(a.Skills, ",") != "runbook-pack,shared-lib" ||
		strings.Join(a.CustomArgs, ",") != "--fast" || len(a.ConversationStarters) != 1 || a.ConversationStarters[0].Label != "Hi" || a.ConversationStarters[0].Prompt != "Say hi" || a.InstructionsSHA256 != orchsync.SHA256Hex("Persona") {
		t.Fatalf("unexpected agent: %+v", a)
	}
	if !snap.Agents[1].Archived {
		t.Fatalf("archived agent must be included and flagged: %+v", snap.Agents[1])
	}
	if len(snap.Projects) != 2 || snap.Projects[0].Description != "Ops project" || snap.Projects[0].Status != "planned" || snap.Projects[0].Lead != "Ops Triage" || !snap.Projects[1].Archived {
		t.Fatalf("unexpected projects: %+v", snap.Projects)
	}
	sq := snap.Squads[0]
	if sq.Description != "Core delivery" || sq.Leader != "Ops Triage" || sq.HandoffMode != "leader" || sq.InstructionsSHA256 != orchsync.SHA256Hex("Playbook") || len(sq.Members) != 2 || sq.Members[1].Name != "old" || sq.Members[1].Role != "Reviews things" {
		t.Fatalf("unexpected squad: %+v", sq)
	}
	ap := snap.Autopilots[0]
	if ap.IssueTitleTemplate != "[Nightly] {{date}}" || ap.Agent != "Ops Triage" || ap.Project != "Operations" || ap.Status != "paused" || ap.TriggerID != "t1" || ap.Cron != "0 2 * * *" {
		t.Fatalf("unexpected autopilot: %+v", ap)
	}
	joined := strings.Join(calls, "\n")
	if !strings.Contains(joined, "workspace get ws-1 --output json") || !strings.Contains(joined, "agent list --include-archived") || strings.Contains(joined, "skill get s2") {
		t.Fatalf("unexpected snapshot calls:\n%s", joined)
	}
}

func TestMulticaApplyFullOps(t *testing.T) {
	ctx := context.Background()
	t.Setenv("MULTICA_RUNTIME_ID", "rt-env")
	ex := New(config.MulticaExecutorConfig{CLIBin: "multica", RuntimeID: "rt-config"})
	var calls []string
	ex.execFn = func(_ context.Context, _ string, args []string) (string, string, error) {
		calls = append(calls, strings.Join(args, " "))
		switch {
		case args[1] == "create" && args[0] == "skill":
			return `{"skill":{"id":"s-new","revision":1}}`, "", nil
		case args[1] == "create" && args[0] == "agent":
			return `{"id":"a-new"}`, "", nil
		case args[1] == "create" && args[0] == "squad":
			return `{"id":"q-new"}`, "", nil
		case args[1] == "create" && args[0] == "label":
			return `{"id":"l-new"}`, "", nil
		case args[0] == "skill" && args[1] == "update":
			return `{"id":"s1","revision":8}`, "", nil
		}
		return `{}`, "", nil
	}
	req := sdk.SyncApplyRequest{
		Bindings: sdk.SyncBindings{Agents: map[string]string{"triage": "a1"}, Skills: map[string]string{"runbook-pack": "s1"}},
		Snapshot: sdk.RemoteSyncSnapshot{Skills: []sdk.RemoteSyncSkill{{ID: "s1", Name: "runbook-pack", Revision: 7}}},
		Ops: []sdk.SyncOp{
			{Kind: sdk.SyncKindSkill, Action: sdk.SyncActionUpdate, Target: "runbook-pack", RemoteID: "s1",
				Fields: []string{sdk.SyncFieldSkillContent, sdk.SyncFieldSkillFiles},
				Skill:  &sdk.SyncDesiredSkill{Name: "runbook-pack", Content: "NEW", Files: []sdk.SyncSkillFile{{Path: "references/guide.md", Content: "G2"}}}},
			{Kind: sdk.SyncKindSkill, Action: sdk.SyncActionCreate, Target: "bare", Fields: []string{sdk.SyncFieldSkills, sdk.SyncFieldSkillContent, sdk.SyncFieldSkillDescription},
				Skill: &sdk.SyncDesiredSkill{Name: "bare", Description: "Bare", Content: "B"}},
			{Kind: sdk.SyncKindAgent, Action: sdk.SyncActionUpdate, Target: "triage", RemoteID: "a1",
				Fields: []string{sdk.SyncFieldAgentDescription, sdk.SyncFieldAgentVisibility, sdk.SyncFieldAgentModel, sdk.SyncFieldAgentStarters, sdk.SyncFieldAgentSkills},
				Agent: &sdk.SyncDesiredAgent{
					RoleKey: "triage", Name: "Ops Triage", Description: "Updated triage", Visibility: "private", Instructions: "IGNORED", Model: "m2",
					ConversationStarters: []sdk.SyncConversationStarter{
						{Prompt: "Check status\nmore"},
						{Label: "Brief", Prompt: "Daily summary"},
					},
					Skills: []string{"bare"},
				}},
			{Kind: sdk.SyncKindAgent, Action: sdk.SyncActionCreate, Target: "coder", Fields: []string{sdk.SyncFieldAgents, sdk.SyncFieldAgentInstructions, sdk.SyncFieldAgentDescription, sdk.SyncFieldAgentVisibility, sdk.SyncFieldAgentMaxTasks, sdk.SyncFieldAgentSkills},
				Agent: &sdk.SyncDesiredAgent{RoleKey: "coder", Name: "coder", Description: "Writes code", Visibility: "workspace", Instructions: "P", MaxConcurrentTasks: 2, Skills: []string{"runbook-pack"}, SkillsExact: true}},
			{Kind: sdk.SyncKindSquad, Action: sdk.SyncActionCreate, Target: "Core", Fields: []string{sdk.SyncFieldSquads, sdk.SyncFieldSquadDescription, sdk.SyncFieldSquadLeader, sdk.SyncFieldSquadHandoffMode, sdk.SyncFieldSquadPlaybook, sdk.SyncFieldSquadMembers},
				Squad: &sdk.SyncDesiredSquad{Name: "Core", Description: "Core squad", Leader: "triage", HandoffMode: "direct", Instructions: "PB", AddMembers: []sdk.SyncSquadMemberChange{{Agent: "coder"}}}},
			{Kind: sdk.SyncKindSquad, Action: sdk.SyncActionUpdate, Target: "Other", RemoteID: "q2", Fields: []string{sdk.SyncFieldSquadDescription, sdk.SyncFieldSquadMembers, sdk.SyncFieldSquadMemberRoles},
				Squad: &sdk.SyncDesiredSquad{Name: "Other", Description: "Other squad", RemoveMembers: []sdk.RemoteSyncSquadMember{{ID: "a9"}}, SetRoles: []sdk.SyncSquadMemberChange{{Agent: "coder", RemoteID: "a-new", Role: "reviewer"}}}},
			{Kind: sdk.SyncKindLabel, Action: sdk.SyncActionCreate, Target: "nocolor", Fields: []string{sdk.SyncFieldLabels}, Label: &sdk.SyncDesiredLabel{Name: "nocolor"}},
			{Kind: sdk.SyncKindProject, Action: sdk.SyncActionUpdate, Target: "Operations", RemoteID: "p1", Fields: []string{sdk.SyncFieldProjectDescription, sdk.SyncFieldProjectStatus, sdk.SyncFieldProjectLead}, Project: &sdk.SyncDesiredProject{Title: "Operations", Description: "Ops desc", Status: "planned", Lead: "coder"}},
			{Kind: sdk.SyncKindAutopilot, Action: sdk.SyncActionUpdate, Target: "Nightly", RemoteID: "ap1", Fields: []string{sdk.SyncFieldAutopilotTitleTemplate, sdk.SyncFieldAutopilotStatus, sdk.SyncFieldAutopilotTitle},
				Autopilot: &sdk.SyncDesiredAutopilot{Title: "Nightly", IssueTitleTemplate: "[Nightly] {{date}}", Status: "active"}},
		},
	}
	rep, err := ex.ApplySyncOps(ctx, req)
	if err != nil {
		t.Fatal(err)
	}
	for _, r := range rep.Results {
		if r.Target == "nocolor" {
			if !strings.Contains(r.Error, "requires a color") {
				t.Fatalf("expected label color error, got %+v", r)
			}
			continue
		}
		if r.Error != "" {
			t.Fatalf("unexpected op error: %+v", r)
		}
	}
	joined := strings.Join(calls, "\n")
	for _, want := range []string{
		"skill update s1 --content NEW --base-revision 7",
		"skill files upsert s1 --path references/guide.md --content G2 --base-revision 8",
		"skill create --name bare --content B --description Bare",
		`agent update a1 --description Updated triage --visibility private --model m2 --conversation-starters [{"label":"Check status","prompt":"Check status\nmore"},{"label":"Brief","prompt":"Daily summary"}]`,
		"agent skills add a1 --skill-ids s-new",
		"agent create --name coder --runtime-id rt-config --instructions P --description Writes code --visibility workspace --max-concurrent-tasks 2",
		"agent skills set a-new --skill-ids s1",
		"squad create --name Core --leader a1 --description Core squad",
		"squad update q-new --handoff-mode direct --instructions PB",
		"squad update q2 --description Other squad",
		"squad member add q-new --member-id a-new --type agent --role member",
		"squad member remove q2 --member-id a9 --type agent",
		"squad member set-role q2 --member-id a-new --member-type agent --role reviewer",
		"project update p1 --description Ops desc --status planned --lead coder",
		"autopilot update ap1 --issue-title-template [Nightly] {{date}} --title Nightly --status active",
	} {
		if !strings.Contains(joined, want) {
			t.Fatalf("expected CLI call %q, got:\n%s", want, joined)
		}
	}
	if strings.Contains(joined, "IGNORED") || strings.Contains(joined, "--thinking-level") {
		t.Fatalf("undeclared/unchanged fields must not be written:\n%s", joined)
	}
}
