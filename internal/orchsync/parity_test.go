package orchsync

import (
	"context"
	"strings"
	"testing"

	"github.com/double12gzh/xtwin/pkg/sdk"
)

func writeTestWorkspace(t *testing.T, files map[string]string) string {
	t.Helper()
	ws := t.TempDir()
	writeFiles(t, ws, files)
	return ws
}

func TestExternalSkillsAndManagedOnlyValidation(t *testing.T) {
	ws := writeTestWorkspace(t, map[string]string{
		"config.yaml": `version: "1"
preset: team
workspace:
  name: acme-ws
roles:
  default: triage
agents:
  triage:
    soul_file: ./agents/triage/SOUL.md
`,
		"agents/triage/SOUL.md":       "You are Triage.",
		"plugins/local-pack/SKILL.md": "---\nname: local-pack\ndescription: Local pack\n---\nBody\n",
		"sync/orchestrator-sync.yaml": `version: "1"
target_plugin: fake
external_skills:
  - shared-lib
  - shared-lib
  - local-pack
managed_only_skills:
  - shared-lib
  - shared-lib
  - ghost-skill
archived_agents:
  - legacy-bot
  - legacy-bot
agents:
  - role_key: triage
    skills: [local-pack, shared-lib, nonexistent]
autopilots:
  - title: Bad Policy
    cron: "0 2 * * *"
    agent: triage
    project: Ops
    subscriber_policy: everyone
projects:
  - key: ops
    display_name: Ops
`,
	})
	b, err := Load(ws, "")
	if err != nil {
		t.Fatalf("Load failed: %v", err)
	}
	kinds := map[string]bool{}
	for _, d := range b.LocalDrifts() {
		kinds[d.Kind] = true
	}
	for _, want := range []string{
		"duplicate_external_skill",
		"conflicting_external_skill",
		"duplicate_managed_only_skill",
		"unknown_managed_only_skill",
		"duplicate_archived_agent",
		"missing_plugin_skill",
		"invalid_autopilot_subscriber_policy",
	} {
		if !kinds[want] {
			t.Fatalf("expected local drift kind %q, got %v", want, b.LocalDrifts())
		}
	}
}

func TestExternalSkillsBindingAndMissingDrift(t *testing.T) {
	ws := writeTestWorkspace(t, map[string]string{
		"config.yaml": `version: "1"
preset: team
workspace:
  name: acme-ws
roles:
  default: triage
agents:
  triage:
    soul_file: ./agents/triage/SOUL.md
`,
		"agents/triage/SOUL.md":       "You are Triage.",
		"plugins/local-pack/SKILL.md": "---\nname: local-pack\ndescription: Local pack\n---\nBody\n",
		"sync/orchestrator-sync.yaml": `version: "1"
target_plugin: fake
external_skills:
  - shared-lib
  - unused-ext
agents:
  - role_key: triage
    skills: [local-pack, shared-lib]
`,
	})
	b, err := Load(ws, "")
	if err != nil {
		t.Fatalf("Load failed: %v", err)
	}
	if local := b.LocalDrifts(); len(local) != 0 {
		t.Fatalf("expected zero local drifts, got %+v", local)
	}

	// Case 1: shared-lib exists remotely; should bind ID without uploading skill.
	target := &fakeTarget{
		caps: allWritable(),
		snap: sdk.RemoteSyncSnapshot{
			Skills: []sdk.RemoteSyncSkill{
				{ID: "sk-local", Name: "local-pack", Description: "Local pack", Content: "---\nname: local-pack\ndescription: Local pack\n---\nBody\n", Deep: true},
				{ID: "sk-shared", Name: "shared-lib"},
			},
			Agents: []sdk.RemoteSyncAgent{
				{ID: "ag-1", Name: "triage", InstructionsSHA256: SHA256Hex("You are Triage."), Skills: []string{"local-pack"}},
			},
		},
	}
	res, err := Apply(context.Background(), b, target, ApplyOptions{})
	if err != nil || !res.OK {
		t.Fatalf("expected Apply OK, got res=%+v err=%v", res, err)
	}
	if len(target.applied) != 1 {
		t.Fatalf("expected 1 apply call, got %d", len(target.applied))
	}
	applied := target.applied[0]
	if applied.Bindings.Skills["shared-lib"] != "sk-shared" {
		t.Fatalf("expected external skill binding sk-shared, got %+v", applied.Bindings.Skills)
	}
	for _, op := range applied.Ops {
		if op.Kind == sdk.SyncKindSkill {
			t.Fatalf("external skill must not produce SyncKindSkill op: %+v", op)
		}
	}
	if len(applied.Ops) != 1 || applied.Ops[0].Kind != sdk.SyncKindAgent ||
		strings.Join(applied.Ops[0].Agent.Skills, ",") != "shared-lib" {
		t.Fatalf("expected agent op attaching shared-lib, got %+v", applied.Ops)
	}

	// Case 2: referenced external skill missing remotely -> remote_missing_external_skill (unused-ext ignored).
	missingSnap := sdk.RemoteSyncSnapshot{
		Skills: []sdk.RemoteSyncSkill{
			{ID: "sk-local", Name: "local-pack", Description: "Local pack", Content: "---\nname: local-pack\ndescription: Local pack\n---\nBody\n", Deep: true},
		},
		Agents: []sdk.RemoteSyncAgent{
			{ID: "ag-1", Name: "triage", InstructionsSHA256: SHA256Hex("You are Triage."), Skills: []string{"local-pack", "shared-lib"}},
		},
	}
	rep, err := VerifyDrift(context.Background(), b, target, true, &missingSnap)
	if err != nil {
		t.Fatal(err)
	}
	if rep.OK || len(rep.Drifts) != 1 || rep.Drifts[0].Kind != "remote_missing_external_skill" || rep.Drifts[0].Target != "shared-lib" {
		t.Fatalf("expected remote_missing_external_skill for shared-lib only, got %+v", rep.Drifts)
	}
}

func TestManagedOnlySkillsGuard(t *testing.T) {
	ws := writeTestWorkspace(t, map[string]string{
		"config.yaml": `version: "1"
preset: team
workspace:
  name: acme-ws
roles:
  default: triage
agents:
  triage:
    soul_file: ./agents/triage/SOUL.md
  ops-bot:
    soul_file: ./agents/ops-bot/SOUL.md
`,
		"agents/triage/SOUL.md":  "You are Triage.",
		"agents/ops-bot/SOUL.md": "You are Ops.",
		"sync/orchestrator-sync.yaml": `version: "1"
target_plugin: fake
external_skills:
  - prod-deploy
managed_only_skills:
  - prod-deploy
agents:
  - role_key: triage
    skills: []
  - role_key: ops-bot
    skills: [prod-deploy]
unmanaged_allowlist:
  agents: [allowlisted-bot]
`,
	})
	b, err := Load(ws, "")
	if err != nil {
		t.Fatalf("Load failed: %v", err)
	}
	snap := sdk.RemoteSyncSnapshot{
		Skills: []sdk.RemoteSyncSkill{{ID: "sk-prod", Name: "prod-deploy"}},
		Agents: []sdk.RemoteSyncAgent{
			{ID: "a1", Name: "triage", InstructionsSHA256: SHA256Hex("You are Triage."), Skills: []string{"prod-deploy"}},
			{ID: "a2", Name: "ops-bot", InstructionsSHA256: SHA256Hex("You are Ops."), Skills: []string{"prod-deploy"}},
			{ID: "a3", Name: "allowlisted-bot", Skills: []string{"prod-deploy"}},
			{ID: "a4", Name: "archived-bot", Archived: true, Skills: []string{"prod-deploy"}},
		},
	}
	target := &fakeTarget{caps: allWritable(), snap: snap}
	rep, err := VerifyDrift(context.Background(), b, target, true, &snap)
	if err != nil {
		t.Fatal(err)
	}
	unauthTargets := map[string]bool{}
	for _, d := range rep.Drifts {
		if d.Kind == "remote_unauthorized_skill_binding" {
			unauthTargets[d.Target] = true
			if !strings.Contains(d.Detail, "prod-deploy") {
				t.Fatalf("expected detail to name prod-deploy, got %+v", d)
			}
		}
	}
	if !unauthTargets["triage"] || !unauthTargets["allowlisted-bot"] || unauthTargets["ops-bot"] || unauthTargets["archived-bot"] {
		t.Fatalf("unexpected unauthorized targets %+v from drifts %+v", unauthTargets, rep.Drifts)
	}
	// In additive mode, apply must NOT auto-strip skills from triage or allowlisted-bot.
	diff := computeDiff(b, snap, allWritable())
	if len(diff.ops) != 0 {
		t.Fatalf("expected no auto-strip ops in additive mode, got %+v", diff.ops)
	}
}

func TestRuntimeProviderRenamesArchivedAndSubscribers(t *testing.T) {
	ws := writeTestWorkspace(t, map[string]string{
		"config.yaml": `version: "1"
preset: team
workspace:
  name: acme-ws
roles:
  default: triage
agents:
  triage:
    soul_file: ./agents/triage/SOUL.md
`,
		"agents/triage/SOUL.md": "You are Triage.",
		"sync/orchestrator-sync.yaml": `version: "1"
target_plugin: fake
archived_agents:
  - retired-active
  - retired-done
projects:
  - key: ops
    display_name: Operations v2
    previous_titles: [Operations v1]
squads:
  - name: Core Squad v2
    previous_names: [Core Squad v1]
    leader: triage
agents:
  - role_key: triage
    display_name: "Ops · Triage v2"
    previous_names: ["Ops · Triage v1"]
    runtime_provider: codex
autopilots:
  - title: Nightly Check
    cron: "0 2 * * *"
    timezone: UTC
    agent: triage
    project: Operations v2
    subscriber_policy: creator
    subscribers: [user-extra]
`,
	})
	b, err := Load(ws, "")
	if err != nil {
		t.Fatalf("Load failed: %v", err)
	}
	if local := b.LocalDrifts(); len(local) != 0 {
		t.Fatalf("expected zero local drifts, got %+v", local)
	}
	if len(b.Plan.Agents) != 1 || b.Plan.Agents[0].RuntimeProvider != "codex" {
		t.Fatalf("expected plan agent runtime_provider=codex, got %+v", b.Plan.Agents)
	}

	snap := sdk.RemoteSyncSnapshot{
		Agents: []sdk.RemoteSyncAgent{
			{ID: "ag-1", Name: "Ops · Triage v1", RuntimeProvider: "claude", InstructionsSHA256: SHA256Hex("You are Triage.")},
			{ID: "ag-old-1", Name: "retired-active", Archived: false},
			{ID: "ag-old-2", Name: "retired-done", Archived: true},
		},
		Projects: []sdk.RemoteSyncProject{
			{ID: "pr-1", Title: "Operations v1"},
		},
		Squads: []sdk.RemoteSyncSquad{
			{ID: "sq-1", Name: "Core Squad v1", LeaderID: "ag-1", Leader: "Ops · Triage v1"},
		},
		Autopilots: []sdk.RemoteSyncAutopilot{
			{
				ID:            "ap-1",
				Title:         "Nightly Check",
				Cron:          "0 2 * * *",
				Timezone:      "UTC",
				Agent:         "Ops · Triage v1",
				Project:       "Operations v2",
				CreatedByID:   "user-creator",
				CreatedByType: "member",
				Subscribers:   []string{"user-existing"},
			},
		},
	}

	target := &fakeTarget{caps: allWritable(), snap: snap}
	rep, err := VerifyDrift(context.Background(), b, target, true, &snap)
	if err != nil {
		t.Fatal(err)
	}
	driftKinds := map[string]bool{}
	for _, d := range rep.Drifts {
		driftKinds[d.Kind] = true
	}
	for _, want := range []string{
		"remote_agent_name_drift",
		"remote_agent_runtime_provider_drift",
		"remote_unarchived_agent",
		"remote_project_title_drift",
		"remote_squad_name_drift",
		"remote_autopilot_subscribers_drift",
	} {
		if !driftKinds[want] {
			t.Fatalf("expected drift kind %q, got %+v", want, rep.Drifts)
		}
	}
	for _, forbidden := range []string{
		"remote_unmanaged_agent",
		"remote_unmanaged_project",
		"remote_unmanaged_squad",
		"remote_agent_display_name_drift",
		"remote_missing_agent",
		"remote_missing_project",
		"remote_missing_squad",
	} {
		if driftKinds[forbidden] {
			t.Fatalf("did not expect drift kind %q, got %+v", forbidden, rep.Drifts)
		}
	}

	diff := computeDiff(b, snap, allWritable())
	opByKind := map[string]sdk.SyncOp{}
	for _, op := range diff.ops {
		opByKind[op.Kind] = op
	}
	if op := opByKind[sdk.SyncKindAgent]; op.Action != sdk.SyncActionUpdate || op.RemoteID != "ag-1" ||
		!op.HasField(sdk.SyncFieldAgentName) || !op.HasField(sdk.SyncFieldAgentRuntimeProvider) {
		t.Fatalf("unexpected agent rename/runtime op: %+v", op)
	}
	if op := opByKind[sdk.SyncKindProject]; op.Action != sdk.SyncActionUpdate || op.RemoteID != "pr-1" || !op.HasField(sdk.SyncFieldProjectTitle) {
		t.Fatalf("unexpected project rename op: %+v", op)
	}
	if op := opByKind[sdk.SyncKindSquad]; op.Action != sdk.SyncActionUpdate || op.RemoteID != "sq-1" || !op.HasField(sdk.SyncFieldSquadName) {
		t.Fatalf("unexpected squad rename op: %+v", op)
	}
	if op := opByKind[sdk.SyncKindAutopilot]; op.Action != sdk.SyncActionUpdate || !op.HasField(sdk.SyncFieldAutopilotSubscribers) ||
		strings.Join(op.Autopilot.Subscribers, ",") != "user-existing,user-creator,user-extra" {
		t.Fatalf("unexpected autopilot subscribers op: %+v", op)
	}
}
