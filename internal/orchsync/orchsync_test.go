package orchsync

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/double12gzh/xtwin/internal/config"
	"github.com/double12gzh/xtwin/pkg/sdk"
)

const baseConfigYAML = `version: "1"
preset: team
workspace:
  name: acme-sync
roles:
  default: triage
agents:
  triage:
    soul_file: ./agents/triage/SOUL.md
    memory_file: ./agents/triage/MEMORY.md
  coder:
    soul_file: ./agents/coder/SOUL.md
`

const fullManifestYAML = `version: "1"
target_plugin: fake
skills_dir: ./plugins
workspace_settings:
  co_authored_by_enabled: true
projects:
  - key: ops
    display_name: Operations
    icon: "🔧"
    lead: triage
    agents: [triage]
labels:
  - name: incident
    color: "#2F80ED"
squads:
  - name: Core Squad
    team: ops
    leader: triage
    handoff_mode: leader
    playbook_file: ./agents/squads/core.md
    members: [triage, coder]
agents:
  - role_key: triage
    display_name: "Ops Triage"
    team: ops
    model: sample-model
    max_concurrent_tasks: 2
    skills: [runbook-pack]
  - role_key: coder
autopilots:
  - name: nightly-probe
    title: Nightly Probe
    cron: "0 2 * * *"
    agent: triage
    project: Operations
    playbook_file: ./agents/autopilots/nightly.md
    description: Short local note
unmanaged_allowlist:
  projects: [Sandbox]
  agents: [ops-bot]
  autopilot_title_prefixes: ["[Scheduled]"]
`

func writeFiles(t *testing.T, root string, files map[string]string) {
	t.Helper()
	for rel, content := range files {
		abs := filepath.Join(root, filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(abs), 0o750); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(abs, []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
	}
}

func buildWorkspace(t *testing.T, manifest string) string {
	t.Helper()
	ws := t.TempDir()
	writeFiles(t, ws, map[string]string{
		"config.yaml":                  baseConfigYAML,
		"agents/fragments/shared.md":   "Always redact secrets.",
		"agents/triage/SOUL.md":        "You are Triage.\n{{fragment:shared}}\n",
		"agents/triage/MEMORY.md":      "\nRemember the runbook.\n",
		"agents/coder/SOUL.md":         "You are Coder.",
		"agents/squads/core.md":        "# Core Squad\nFollow SLA.\n",
		"agents/autopilots/nightly.md": "Run read-only probes.\n",
		"plugins/runbook-pack/plugin.yaml": `name: runbook-pack
kind: pack
transport: declarative
`,
		"plugins/runbook-pack/SKILL.md":                "---\nname: runbook-pack\ndescription: Sample runbook helper\n---\nInstructions.\n",
		"plugins/runbook-pack/references/guide.md":     "Guide body.",
		"plugins/bare-skill/SKILL.md":                  "---\nname: bare-skill\ndescription: Skill without plugin manifest\n---\nBody.\n",
		"plugins/guard-hook/plugin.yaml":               "name: guard-hook\nkind: hook\ntransport: stdio\n",
		"plugins/sample-executor/plugin.yaml":          "name: sample-executor\nkind: executor\ntransport: stdio\n",
		"plugins/sample-executor/SKILL.md":             "---\nname: sample-executor\ndescription: not a skill pack\n---\n",
		"sync/orchestrator-sync.yaml":                  manifest,
		"plugins/runbook-pack/scripts/.hidden-ignored": "x",
	})
	return ws
}

func loadBundle(t *testing.T, manifest string) *Bundle {
	t.Helper()
	b, err := Load(buildWorkspace(t, manifest), "")
	if err != nil {
		t.Fatalf("Load failed: %v", err)
	}
	return b
}

type fakeTarget struct {
	caps    sdk.SyncCapabilities
	snap    sdk.RemoteSyncSnapshot
	applied []sdk.SyncApplyRequest
	snapReq sdk.SyncSnapshotRequest
	failOn  string
}

func (f *fakeTarget) Name() string                           { return "fake" }
func (f *fakeTarget) SyncCapabilities() sdk.SyncCapabilities { return f.caps }
func (f *fakeTarget) CollectSyncSnapshot(_ context.Context, req sdk.SyncSnapshotRequest) (sdk.RemoteSyncSnapshot, error) {
	f.snapReq = req
	return f.snap, nil
}

func (f *fakeTarget) ApplySyncOps(_ context.Context, req sdk.SyncApplyRequest) (sdk.SyncApplyReport, error) {
	f.applied = append(f.applied, req)
	rep := sdk.SyncApplyReport{}
	for _, op := range req.Ops {
		r := sdk.SyncOpResult{Kind: op.Kind, Action: op.Action, Target: op.Target, Fields: op.Fields}
		if op.Target == f.failOn {
			r.Error = "boom"
		}
		rep.Results = append(rep.Results, r)
	}
	return rep, nil
}

func allWritable() sdk.SyncCapabilities {
	return sdk.SyncCapabilities{Writable: []string{
		sdk.SyncFieldSkills, sdk.SyncFieldAgents, sdk.SyncFieldProjects, sdk.SyncFieldSquads,
		sdk.SyncFieldLabels, sdk.SyncFieldAutopilots,
	}, Readable: []string{sdk.SyncFieldWorkspaceSettings}}
}

func TestRenderPersonaMatchesReadAgentSoul(t *testing.T) {
	ws := buildWorkspace(t, fullManifestYAML)
	cfg, err := config.LoadIsolated(ws, "")
	if err != nil {
		t.Fatal(err)
	}
	want := cfg.ReadAgentSoul("triage")
	got, issues := RenderPersona(ws, "triage", cfg.Agents["triage"].SoulFile, cfg.Agents["triage"].MemoryFile, []string{filepath.Join(ws, "agents", "fragments")})
	if len(issues) != 0 {
		t.Fatalf("unexpected issues: %+v", issues)
	}
	if got != want || !strings.Contains(got, "Always redact secrets.") || !strings.Contains(got, PersonaSeparator+"Remember the runbook.") {
		t.Fatalf("persona mismatch:\n got=%q\nwant=%q", got, want)
	}

	// Missing MEMORY file is optional; SOUL-only persona has no separator.
	if err := os.Remove(filepath.Join(ws, "agents", "triage", "MEMORY.md")); err != nil {
		t.Fatal(err)
	}
	soulOnly, issues := RenderPersona(ws, "triage", cfg.Agents["triage"].SoulFile, cfg.Agents["triage"].MemoryFile, []string{filepath.Join(ws, "agents", "fragments")})
	if len(issues) != 0 || strings.Contains(soulOnly, PersonaSeparator) || soulOnly != cfg.ReadAgentSoul("triage") {
		t.Fatalf("expected SOUL-only persona, got %q issues=%+v", soulOnly, issues)
	}

	// MEMORY outside the workspace is rejected.
	_, issues = RenderPersona(ws, "triage", cfg.Agents["triage"].SoulFile, "/etc/hosts", []string{filepath.Join(ws, "agents", "fragments")})
	if len(issues) != 1 || issues[0].Kind != "invalid_memory_file" {
		t.Fatalf("expected invalid_memory_file issue, got %+v", issues)
	}
}

func TestLoadPlanSkillsAndNotes(t *testing.T) {
	b := loadBundle(t, fullManifestYAML)
	names := make([]string, 0, len(b.Plan.Skills))
	for _, sk := range b.Plan.Skills {
		names = append(names, sk.Name)
	}
	if strings.Join(names, ",") != "bare-skill,runbook-pack" {
		t.Fatalf("expected only real skill packs, got %v", names)
	}
	if b.Plan.Skills[1].FileCount != 1 || b.Plan.Skills[1].Description != "Sample runbook helper" {
		t.Fatalf("unexpected rendered skill: %+v", b.Plan.Skills[1])
	}
	if b.Plan.SkillAssignment != sdk.SyncModeAdditive || b.Plan.MemberReconcile != sdk.SyncModeAdditive {
		t.Fatalf("expected additive defaults, got %q/%q", b.Plan.SkillAssignment, b.Plan.MemberReconcile)
	}
	if b.Plan.Agents[0].MaxConcurrentTasks != 2 || b.Plan.Agents[1].MaxConcurrentTasks != 0 {
		t.Fatalf("max_concurrent_tasks must stay undeclared when omitted: %+v", b.Plan.Agents)
	}
	if b.Plan.Agents[0].MemoryFile != "./agents/triage/MEMORY.md" || b.Plan.Agents[0].SoulFile != "./agents/triage/SOUL.md" {
		t.Fatalf("expected workspace-relative persona paths, got %+v", b.Plan.Agents[0])
	}
	joined := strings.Join(b.Plan.Notes, "\n")
	if !strings.Contains(joined, noteMetadataNotSynced) || !strings.Contains(joined, "description superseded by playbook_file") {
		t.Fatalf("expected metadata and playbook notes, got %v", b.Plan.Notes)
	}
	if got := b.autopilotPrompts["Nightly Probe"]; got != "Run read-only probes." {
		t.Fatalf("expected playbook content as autopilot prompt, got %q", got)
	}
	if drifts := b.LocalDrifts(); len(drifts) != 0 {
		t.Fatalf("expected clean local SSOT, got %+v", drifts)
	}

	plan := Plan(b, sdk.SyncCapabilities{Writable: []string{sdk.SyncFieldAgents}})
	fields := map[string]sdk.SyncUnsupportedField{}
	for _, u := range plan.Unsupported {
		fields[u.Field] = u
	}
	if _, ok := fields["workspace_settings.co_authored_by_enabled"]; !ok {
		t.Fatalf("expected workspace setting reported unsupported, got %+v", plan.Unsupported)
	}
	if _, ok := fields[sdk.SyncFieldSquadLeader]; !ok {
		t.Fatalf("expected squads.leader reported unsupported, got %+v", plan.Unsupported)
	}
	for f := range fields {
		if strings.HasPrefix(f, "agents") {
			t.Fatalf("agents fields are writable and must not be unsupported: %s", f)
		}
		if strings.HasSuffix(f, ".team") || f == "projects.agents" {
			t.Fatalf("metadata field must never be unsupported: %s", f)
		}
	}
}

func TestLoadRequiresTargetPluginAndValidatesSchema(t *testing.T) {
	ws := buildWorkspace(t, "version: \"1\"\nagents: []\n")
	if _, err := Load(ws, ""); err == nil || !strings.Contains(err.Error(), "target_plugin") {
		t.Fatalf("expected target_plugin required error, got %v", err)
	}

	bad := `target_plugin: fake
skill_assignment: replace
projects:
  - display_name: Operations
    lead: ghost
    agents: [ghost]
squads:
  - name: Core
    handoff_mode: sideways
    members: [triage]
    member_roles: {coder: reviewer}
  - name: Core
    leader: ghost
agents:
  - role_key: triage
  - role_key: coder
autopilots:
  - title: Bad
    cron: "* *"
    agent: triage
    project: Operations
    status: running
`
	b := loadBundle(t, bad)
	kinds := map[string]bool{}
	for _, d := range b.LocalDrifts() {
		kinds[d.Kind] = true
	}
	for _, want := range []string{
		"invalid_sync_mode", "invalid_project_lead", "invalid_project_agent", "missing_squad_leader",
		"invalid_squad_leader", "invalid_squad_handoff_mode", "invalid_squad_member_role", "duplicate_squad",
		"invalid_autopilot_cron", "invalid_autopilot_status",
	} {
		if !kinds[want] {
			t.Fatalf("expected local drift %s, got %v", want, kinds)
		}
	}
}

func matchingSnapshot(b *Bundle) sdk.RemoteSyncSnapshot {
	var triageSHA, coderSHA string
	for _, ag := range b.Plan.Agents {
		switch ag.RoleKey {
		case "triage":
			triageSHA = ag.InstructionsSHA256
		case "coder":
			coderSHA = ag.InstructionsSHA256
		}
	}
	var runbook, bare skillPack
	for _, sk := range b.skills {
		if sk.rendered.Name == "runbook-pack" {
			runbook = sk
		} else {
			bare = sk
		}
	}
	return sdk.RemoteSyncSnapshot{
		WorkspaceSettings: map[string]any{"co_authored_by_enabled": true},
		Skills: []sdk.RemoteSyncSkill{
			{ID: "s1", Name: "runbook-pack", Description: "Sample runbook helper", Content: runbook.content, Deep: true,
				Files: []sdk.RemoteSyncSkillFile{{Path: "references/guide.md", ContentSHA256: SHA256Hex("Guide body.")}}},
			{ID: "s2", Name: " bare-skill ", Description: "Skill without plugin manifest", Content: stripFrontmatter(bare.content), Deep: true},
			{ID: "s3", Name: "shared-library-skill"},
		},
		Projects: []sdk.RemoteSyncProject{
			{ID: "p1", Title: "Operations ", Icon: "🔧", Lead: "Ops Triage"},
			{ID: "p2", Title: "Sandbox"},
		},
		Agents: []sdk.RemoteSyncAgent{
			{ID: "a1", Name: "Ops Triage", InstructionsSHA256: triageSHA, Model: "sample-model", MaxConcurrentTasks: 2, Skills: []string{"runbook-pack", "shared-library-skill"}},
			{ID: "a2", Name: "coder", InstructionsSHA256: coderSHA, Model: "ui-chosen-model"},
			{ID: "a3", Name: "ops-bot"},
		},
		Squads: []sdk.RemoteSyncSquad{{
			ID: "q1", Name: "Core Squad", Leader: "Ops Triage", LeaderID: "a1", HandoffMode: "leader",
			InstructionsSHA256: SHA256Hex("# Core Squad\nFollow SLA."),
			Members: []sdk.RemoteSyncSquadMember{
				{ID: "a1", Name: "Ops Triage", Type: "agent", Role: "leader"},
				{ID: "a2", Name: "coder", Type: "agent", Role: "Writes the code"},
				{ID: "a9", Name: "helper", Type: "agent", Role: "member"},
			},
		}},
		Labels: []sdk.RemoteSyncLabel{{ID: "l1", Name: "incident", Color: "#2f80ed"}},
		Autopilots: []sdk.RemoteSyncAutopilot{
			{ID: "ap1", Title: "Nightly Probe", Cron: "0 2 * * *", Agent: "Ops Triage", Project: "Operations", Description: "Run read-only probes."},
			{ID: "ap2", Title: "[Scheduled] Adhoc"},
		},
	}
}

func TestComputeDiffCleanSnapshotIsNoop(t *testing.T) {
	b := loadBundle(t, fullManifestYAML)
	diff := computeDiff(b, matchingSnapshot(b), allWritable())
	if len(diff.ops) != 0 || len(diff.drifts) != 0 || len(diff.blocking) != 0 {
		t.Fatalf("expected no-op diff, got ops=%+v drifts=%+v blocking=%+v", diff.ops, diff.drifts, diff.blocking)
	}
	if diff.bindings.Agents["triage"] != "a1" || diff.bindings.Projects["Operations"] != "p1" || diff.bindings.Squads["Core Squad"] != "q1" {
		t.Fatalf("unexpected bindings: %+v", diff.bindings)
	}
}

func opFor(ops []sdk.SyncOp, kind, target string) *sdk.SyncOp {
	for i := range ops {
		if ops[i].Kind == kind && ops[i].Target == target {
			return &ops[i]
		}
	}
	return nil
}

func TestComputeDiffDeclaredFieldsOnly(t *testing.T) {
	b := loadBundle(t, fullManifestYAML)
	snap := matchingSnapshot(b)
	snap.Agents[0].Model = "other-model"
	snap.Agents[0].InstructionsSHA256 = "stale"
	snap.Agents[0].Skills = []string{"shared-library-skill"}
	snap.Agents[1].InstructionsSHA256 = "stale"
	snap.Projects[0].Lead = "coder"
	snap.Squads[0].HandoffMode = "direct"
	snap.Squads[0].Members = snap.Squads[0].Members[:1]
	snap.Labels[0].Color = "#000000"
	snap.Autopilots[0].Cron = "0 4 * * *"
	snap.Autopilots[0].Description = "old prompt"
	snap.Skills[0].Files = nil

	diff := computeDiff(b, snap, allWritable())
	triage := opFor(diff.ops, sdk.SyncKindAgent, "triage")
	if triage == nil || strings.Join(triage.Fields, ",") != "agents.instructions,agents.model,agents.skills" {
		t.Fatalf("unexpected triage op: %+v", triage)
	}
	if strings.Join(triage.Agent.Skills, ",") != "runbook-pack" || triage.Agent.SkillsExact {
		t.Fatalf("additive skills must only add missing names: %+v", triage.Agent)
	}
	coder := opFor(diff.ops, sdk.SyncKindAgent, "coder")
	if coder == nil || strings.Join(coder.Fields, ",") != "agents.instructions" {
		t.Fatalf("undeclared coder model must never be written: %+v", coder)
	}
	squad := opFor(diff.ops, sdk.SyncKindSquad, "Core Squad")
	if squad == nil || !squad.HasField(sdk.SyncFieldSquadHandoffMode) || !squad.HasField(sdk.SyncFieldSquadMembers) ||
		len(squad.Squad.AddMembers) != 1 || squad.Squad.AddMembers[0].Agent != "coder" || len(squad.Squad.RemoveMembers) != 0 {
		t.Fatalf("unexpected squad op: %+v", squad)
	}
	if p := opFor(diff.ops, sdk.SyncKindProject, "Operations"); p == nil || strings.Join(p.Fields, ",") != "projects.lead" || p.Project.Lead != "Ops Triage" {
		t.Fatalf("unexpected project op: %+v", p)
	}
	if l := opFor(diff.ops, sdk.SyncKindLabel, "incident"); l == nil || strings.Join(l.Fields, ",") != "labels.color" {
		t.Fatalf("unexpected label op: %+v", l)
	}
	ap := opFor(diff.ops, sdk.SyncKindAutopilot, "Nightly Probe")
	if ap == nil || strings.Join(ap.Fields, ",") != "autopilots.cron,autopilots.description" || ap.Autopilot.Description != "Run read-only probes." || ap.Autopilot.Timezone != DefaultAutopilotTimezone {
		t.Fatalf("unexpected autopilot op: %+v", ap)
	}
	if sk := opFor(diff.ops, sdk.SyncKindSkill, "runbook-pack"); sk == nil || strings.Join(sk.Fields, ",") != "skills.files" || len(sk.Skill.Files) != 1 {
		t.Fatalf("unexpected skill op: %+v", sk)
	}
	kinds := map[string]bool{}
	for _, d := range diff.drifts {
		kinds[d.Kind] = true
	}
	for _, want := range []string{"remote_instructions_drift", "remote_agent_model_drift", "remote_squad_members_drift", "remote_autopilot_cron_drift", "remote_project_lead_drift"} {
		if !kinds[want] {
			t.Fatalf("expected drift %s, got %+v", want, diff.drifts)
		}
	}
	// Ops are ordered skills -> agents -> projects -> squads -> labels -> autopilots.
	order := map[string]int{sdk.SyncKindSkill: 0, sdk.SyncKindAgent: 1, sdk.SyncKindProject: 2, sdk.SyncKindSquad: 3, sdk.SyncKindLabel: 4, sdk.SyncKindAutopilot: 5}
	for i := 1; i < len(diff.ops); i++ {
		if order[diff.ops[i-1].Kind] > order[diff.ops[i].Kind] {
			t.Fatalf("ops out of order: %+v", diff.ops)
		}
	}
}

func TestComputeDiffExactModesAndMemberRoles(t *testing.T) {
	manifest := strings.Replace(fullManifestYAML, "target_plugin: fake\n", "target_plugin: fake\nskill_assignment: exact\nmember_reconcile: exact\n", 1)
	manifest = strings.Replace(manifest, "    members: [triage, coder]\n", "    members: [triage, coder]\n    member_roles: {coder: reviewer}\n", 1)
	b := loadBundle(t, manifest)
	diff := computeDiff(b, matchingSnapshot(b), allWritable())

	triage := opFor(diff.ops, sdk.SyncKindAgent, "triage")
	if triage == nil || !triage.Agent.SkillsExact || strings.Join(triage.Agent.Skills, ",") != "runbook-pack" {
		t.Fatalf("exact mode must replace skills with the declared set: %+v", triage)
	}
	squad := opFor(diff.ops, sdk.SyncKindSquad, "Core Squad")
	if squad == nil || len(squad.Squad.RemoveMembers) != 1 || squad.Squad.RemoveMembers[0].ID != "a9" {
		t.Fatalf("exact mode must remove extra non-leader members: %+v", squad)
	}
	if len(squad.Squad.SetRoles) != 1 || squad.Squad.SetRoles[0].RemoteID != "a2" || squad.Squad.SetRoles[0].Role != "reviewer" {
		t.Fatalf("declared member role must be set: %+v", squad.Squad)
	}
}

func TestComputeDiffAdditiveKeepsRemoteExtras(t *testing.T) {
	manifest := strings.Replace(fullManifestYAML, "    skills: [runbook-pack]\n", "    skills: []\n", 1)
	b := loadBundle(t, manifest)
	diff := computeDiff(b, matchingSnapshot(b), allWritable())
	if len(diff.ops) != 0 || len(diff.drifts) != 0 {
		t.Fatalf("additive mode with empty skills must not strip anything: ops=%+v drifts=%+v", diff.ops, diff.drifts)
	}
}

func TestComputeDiffArchivedUnmanagedAndCreates(t *testing.T) {
	b := loadBundle(t, fullManifestYAML)
	snap := matchingSnapshot(b)
	snap.Agents[1].Archived = true
	snap.Agents = append(snap.Agents, sdk.RemoteSyncAgent{ID: "a7", Name: "rogue"}, sdk.RemoteSyncAgent{ID: "a8", Name: "old", Archived: true})
	snap.Projects = append(snap.Projects, sdk.RemoteSyncProject{ID: "p9", Title: "Unknown"})
	snap.Squads = nil
	snap.Labels = append(snap.Labels, sdk.RemoteSyncLabel{ID: "l2", Name: "stray"})

	diff := computeDiff(b, snap, allWritable())
	if opFor(diff.ops, sdk.SyncKindAgent, "coder") != nil {
		t.Fatalf("archived agent must not be recreated or updated: %+v", diff.ops)
	}
	if len(diff.archived) != 1 || !strings.Contains(diff.archived[0], "agent coder is archived") {
		t.Fatalf("expected archived error, got %v", diff.archived)
	}
	create := opFor(diff.ops, sdk.SyncKindSquad, "Core Squad")
	if create == nil || create.Action != sdk.SyncActionCreate || create.Squad.Leader != "triage" || len(create.Squad.AddMembers) != 1 {
		t.Fatalf("expected squad create with leader and non-leader members: %+v", create)
	}
	kinds := map[string][]string{}
	for _, d := range diff.drifts {
		kinds[d.Kind] = append(kinds[d.Kind], d.Target)
	}
	if strings.Join(kinds["remote_unmanaged_agent"], ",") != "rogue" {
		t.Fatalf("expected only rogue unmanaged (ops-bot allowlisted, archived ignored), got %v", kinds["remote_unmanaged_agent"])
	}
	if strings.Join(kinds["remote_unmanaged_project"], ",") != "Unknown" || strings.Join(kinds["remote_unmanaged_label"], ",") != "stray" {
		t.Fatalf("unexpected unmanaged drifts: %v", kinds)
	}
	if len(kinds["remote_archived_agent"]) != 1 || len(kinds["remote_unmanaged_skill"]) != 0 {
		t.Fatalf("expected archived agent drift and no unmanaged skill drift: %v", kinds)
	}
}

func TestComputeDiffUnsupportedReadableNoop(t *testing.T) {
	b := loadBundle(t, fullManifestYAML)
	snap := matchingSnapshot(b)
	diff := computeDiff(b, snap, allWritable())
	if len(diff.blocking) != 0 {
		t.Fatalf("readable+equal unsupported workspace setting must be a no-op, got %+v", diff.blocking)
	}
	snap.WorkspaceSettings["co_authored_by_enabled"] = false
	diff = computeDiff(b, snap, allWritable())
	if len(diff.blocking) != 1 || diff.blocking[0].field != "workspace_settings.co_authored_by_enabled" {
		t.Fatalf("differing unsupported setting must block, got %+v", diff.blocking)
	}
	snap.WorkspaceSettings = nil
	diff = computeDiff(b, snap, allWritable())
	if len(diff.blocking) != 1 {
		t.Fatalf("unreadable unsupported setting must block, got %+v", diff.blocking)
	}
}

func TestApplyFailClosedSkipUnsupportedAndDryRun(t *testing.T) {
	b := loadBundle(t, fullManifestYAML)
	ctx := context.Background()
	snap := matchingSnapshot(b)
	snap.WorkspaceSettings["co_authored_by_enabled"] = false
	snap.Autopilots[0].Cron = "0 5 * * *"
	target := &fakeTarget{caps: allWritable(), snap: snap}

	dry, err := Apply(ctx, b, target, ApplyOptions{DryRun: true})
	if err != nil || !dry.OK || dry.Plan == nil || len(target.applied) != 0 || len(dry.Unsupported) != 1 || !dry.Unsupported[0].Readable {
		t.Fatalf("unexpected dry-run: res=%+v err=%v", dry, err)
	}

	res, err := Apply(ctx, b, target, ApplyOptions{})
	if err != nil || res.OK || len(target.applied) != 0 || len(res.Unsupported) != 1 || !strings.Contains(strings.Join(res.Errors, ";"), "--skip-unsupported") {
		t.Fatalf("expected fail-closed apply without writes, got res=%+v err=%v", res, err)
	}
	if strings.Join(target.snapReq.DeepSkills, ",") != "bare-skill,runbook-pack" {
		t.Fatalf("expected deep reads for managed skills, got %+v", target.snapReq)
	}

	res, err = Apply(ctx, b, target, ApplyOptions{SkipUnsupported: true})
	if err != nil || !res.OK || !res.Applied || len(res.Skipped) != 1 || len(target.applied) != 1 {
		t.Fatalf("expected skip-unsupported apply, got res=%+v err=%v", res, err)
	}
	if got := res.Changes[bucketAutopilots].Updated; len(got) != 1 || got[0] != "Nightly Probe" {
		t.Fatalf("unexpected autopilot changes: %+v", res.Changes)
	}
	if len(res.Changes[bucketAgents].Unchanged) != 2 {
		t.Fatalf("expected unchanged agents, got %+v", res.Changes[bucketAgents])
	}

	target.failOn = "Nightly Probe"
	res, _ = Apply(ctx, b, target, ApplyOptions{SkipUnsupported: true})
	if res.OK || len(res.Errors) != 1 || !strings.Contains(res.Errors[0], "autopilot update Nightly Probe: boom") {
		t.Fatalf("expected op failure surfaced, got %+v", res)
	}

	// Broken local SSOT fails closed before any remote read.
	if err := os.WriteFile(filepath.Join(b.WorkspaceRoot, "agents", "coder", "SOUL.md"), []byte("Bad /Users/alice/x {{X}}"), 0o600); err != nil {
		t.Fatal(err)
	}
	broken, err := Load(b.WorkspaceRoot, "")
	if err != nil {
		t.Fatal(err)
	}
	fresh := &fakeTarget{caps: allWritable(), snap: snap}
	res, err = Apply(ctx, broken, fresh, ApplyOptions{})
	if err != nil || res.OK || res.DriftReport == nil || res.DriftReport.DriftCount < 2 || len(fresh.applied) != 0 || fresh.snapReq.DeepSkills != nil {
		t.Fatalf("expected local preflight failure, got res=%+v err=%v", res, err)
	}
}

func TestVerifyDriftLiveAndSnapshot(t *testing.T) {
	b := loadBundle(t, fullManifestYAML)
	ctx := context.Background()
	target := &fakeTarget{caps: allWritable(), snap: matchingSnapshot(b)}
	rep, err := VerifyDrift(ctx, b, target, true, nil)
	if err != nil || !rep.OK || rep.DriftCount != 0 {
		t.Fatalf("expected clean live drift, got %+v err=%v", rep, err)
	}
	local, err := VerifyDrift(ctx, b, &fakeTarget{caps: sdk.SyncCapabilities{Writable: []string{sdk.SyncFieldAgents}}}, false, nil)
	if err != nil || !local.OK || len(local.Unsupported) == 0 {
		t.Fatalf("expected local-only report with potential unsupported fields, got %+v err=%v", local, err)
	}
	drifted := matchingSnapshot(b)
	drifted.Autopilots[0].Agent = "coder"
	rep, err = VerifyDrift(ctx, b, target, false, &drifted)
	if err != nil || rep.OK || rep.Drifts[0].Kind != "remote_autopilot_agent_drift" {
		t.Fatalf("expected autopilot agent drift, got %+v err=%v", rep, err)
	}
}

func TestMetadataFieldsAndConversationStarters(t *testing.T) {
	// Verify JSON unmarshaling of SyncConversationStarter accepts both plain string and object.
	var jsonStarters []sdk.SyncConversationStarter
	if err := json.Unmarshal([]byte(`["Quick check",{"label":"Status","prompt":"Report status"}]`), &jsonStarters); err != nil {
		t.Fatalf("json unmarshal starters failed: %v", err)
	}
	if len(jsonStarters) != 2 ||
		jsonStarters[0].Label != "" || jsonStarters[0].Prompt != "Quick check" ||
		jsonStarters[1].Label != "Status" || jsonStarters[1].Prompt != "Report status" {
		t.Fatalf("unexpected json starters: %+v", jsonStarters)
	}

	manifest := `version: "1"
target_plugin: fake
skills_dir: ./plugins
projects:
  - key: ops
    display_name: Operations
    description: Core operations project
    icon: "🔧"
    status: in_progress
    lead: triage
squads:
  - name: Core Squad
    description: Primary delivery squad
    leader: triage
    handoff_mode: leader
    playbook_file: ./agents/squads/core.md
    members: [triage, coder]
agents:
  - role_key: triage
    display_name: "Ops Triage"
    description: First responder agent
    visibility: workspace
    model: sample-model
    conversation_starters:
      - "Check status\nmore"
      - label: "Daily brief"
        prompt: "Summarize open incidents"
  - role_key: coder
autopilots:
  - name: nightly-probe
    title: Nightly Probe
    issue_title_template: "[Nightly] {{date}}"
    cron: "0 2 * * *"
    agent: triage
    project: Operations
    playbook_file: ./agents/autopilots/nightly.md
labels:
  - name: incident
    color: "#2F80ED"
unmanaged_allowlist:
  projects: [Sandbox]
  agents: [ops-bot]
  autopilot_title_prefixes: ["[Scheduled]"]
`
	b := loadBundle(t, manifest)
	if drifts := b.LocalDrifts(); len(drifts) != 0 {
		t.Fatalf("expected valid local SSOT, got %+v", drifts)
	}
	if got := b.Plan.Agents[0]; got.Description != "First responder agent" || got.Visibility != "workspace" || len(got.ConversationStarters) != 2 ||
		got.ConversationStarters[0].Label != "" || got.ConversationStarters[0].Prompt != "Check status\nmore" ||
		got.ConversationStarters[1].Label != "Daily brief" || got.ConversationStarters[1].Prompt != "Summarize open incidents" {
		t.Fatalf("unexpected rendered agent metadata: %+v", got)
	}

	// Clean snapshot matches: plain-string starter matches remote derived label; omitted fields on coder stay untouched.
	snap := matchingSnapshot(b)
	snap.Agents[0].Description = "First responder agent"
	snap.Agents[0].Visibility = "workspace"
	snap.Agents[0].ConversationStarters = []sdk.SyncConversationStarter{
		{Label: "Check status", Prompt: "Check status\nmore"},
		{Label: "Daily brief", Prompt: "Summarize open incidents"},
	}
	snap.Agents[1].Description = "ui-only description"
	snap.Agents[1].Visibility = "private"
	snap.Projects[0].Description = "Core operations project"
	snap.Projects[0].Status = "in_progress"
	snap.Squads[0].Description = "Primary delivery squad"
	snap.Autopilots[0].IssueTitleTemplate = "[Nightly] {{date}}"
	if diff := computeDiff(b, snap, allWritable()); len(diff.ops) != 0 || len(diff.drifts) != 0 {
		t.Fatalf("expected clean diff, got ops=%+v drifts=%+v", diff.ops, diff.drifts)
	}

	// Drift each new field (including starter label mismatch) and verify exact ops.
	snap.Agents[0].Description = "Old desc"
	snap.Agents[0].Visibility = "private"
	snap.Agents[0].ConversationStarters[1].Label = "Wrong label"
	snap.Projects[0].Description = "Old project desc"
	snap.Projects[0].Status = "backlog"
	snap.Squads[0].Description = "Old squad desc"
	snap.Autopilots[0].IssueTitleTemplate = "[Old] {{date}}"

	diff := computeDiff(b, snap, allWritable())
	triage := opFor(diff.ops, sdk.SyncKindAgent, "triage")
	if triage == nil || strings.Join(triage.Fields, ",") != "agents.description,agents.visibility,agents.conversation_starters" {
		t.Fatalf("unexpected triage op: %+v", triage)
	}
	if opFor(diff.ops, sdk.SyncKindAgent, "coder") != nil {
		t.Fatalf("omitted metadata fields on coder must never trigger an op: %+v", diff.ops)
	}
	proj := opFor(diff.ops, sdk.SyncKindProject, "Operations")
	if proj == nil || strings.Join(proj.Fields, ",") != "projects.description,projects.status" ||
		proj.Project.Description != "Core operations project" || proj.Project.Status != "in_progress" {
		t.Fatalf("unexpected project op: %+v", proj)
	}
	sq := opFor(diff.ops, sdk.SyncKindSquad, "Core Squad")
	if sq == nil || strings.Join(sq.Fields, ",") != "squads.description" || sq.Squad.Description != "Primary delivery squad" {
		t.Fatalf("unexpected squad op: %+v", sq)
	}
	ap := opFor(diff.ops, sdk.SyncKindAutopilot, "Nightly Probe")
	if ap == nil || strings.Join(ap.Fields, ",") != "autopilots.issue_title_template" || ap.Autopilot.IssueTitleTemplate != "[Nightly] {{date}}" {
		t.Fatalf("unexpected autopilot op: %+v", ap)
	}

	// Invalid agent visibility is caught by local validation.
	badVis := strings.Replace(manifest, "visibility: workspace", "visibility: public", 1)
	bBad := loadBundle(t, badVis)
	foundBadVis := false
	for _, d := range bBad.LocalDrifts() {
		if d.Kind == "invalid_agent_visibility" && d.Target == "triage" {
			foundBadVis = true
		}
	}
	if !foundBadVis {
		t.Fatalf("expected invalid_agent_visibility drift, got %+v", bBad.LocalDrifts())
	}
}
