package multica

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/double12gzh/xtwin/internal/config"
	"github.com/double12gzh/xtwin/pkg/sdk"
)

func buildTestSyncWorkspace(t *testing.T) string {
	t.Helper()
	ws := t.TempDir()
	files := map[string]string{
		"config.yaml": `version: "1"
preset: team
workspace:
  name: demo-sync-ws
roles:
  default: triage
agents:
  triage:
    soul_file: ./agents/triage/SOUL.md
`,
		"agents/fragments/shared.md":   "Always redact secrets.",
		"agents/triage/SOUL.md":        "You are Triage.\n{{fragment:shared}}",
		"agents/squads/core.md":        "# Core Squad Playbook\nFollow SLA.",
		"agents/autopilots/nightly.md": "# Nightly Check\nRun read-only probes.",
		"plugins/runbook-pack/plugin.yaml": `api_version: xtwin.io/v1alpha1
name: runbook-pack
kind: pack
transport: declarative
`,
		"plugins/runbook-pack/SKILL.md": "---\nname: runbook-pack\ndescription: Generic runbook helper\n---\nInstructions.\n",
		"sync/orchestrator-sync.yaml": `version: "1"
target_plugin: multica
skills_dir: ./plugins
projects:
  - key: ops
    display_name: Operations
    icon: "🔧"
    lead: triage
    agents: [triage]
labels:
  - name: triage
    color: "#2F80ED"
squads:
  - name: Core Squad
    team: ops
    playbook_file: ./agents/squads/core.md
    members: [triage]
agents:
  - role_key: triage
    display_name: "Ops · Triage"
    team: ops
    max_concurrent_tasks: 2
    skills: [runbook-pack]
autopilots:
  - name: nightly-probe
    title: Nightly Read-Only Probe
    cron: "0 2 * * *"
    timezone: UTC
    agent: triage
    project: Operations
    playbook_file: ./agents/autopilots/nightly.md
    description: Run nightly checks
unmanaged_allowlist:
  projects: [Sandbox]
  autopilot_title_prefixes: ["[Scheduled]"]
`,
	}
	for rel, content := range files {
		abs := filepath.Join(ws, filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(abs), 0o750); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(abs, []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	return ws
}

func TestMulticaSyncPlanVerifyDriftAndApply(t *testing.T) {
	ctx := context.Background()
	ws := buildTestSyncWorkspace(t)
	ex := New(config.MulticaExecutorConfig{CLIBin: "multica"})

	// 1. Plan renders expanded instructions hash and declarative skills.
	plan, err := ex.Plan(ctx, ws, "")
	if err != nil {
		t.Fatalf("Plan failed: %v", err)
	}
	if plan.TargetPlugin != "multica" || len(plan.Agents) != 1 || len(plan.Skills) != 1 {
		t.Fatalf("unexpected SyncPlan: %+v", plan)
	}
	if plan.Agents[0].InstructionsSHA256 == "" || plan.Agents[0].InstructionsChars <= len("You are Triage.") {
		t.Fatalf("expected fragment-expanded instructions in SyncPlan, got %+v", plan.Agents[0])
	}

	// 2. Clean VerifyDrift with matching snapshot & allowlisted extras passes.
	cleanSnap := &sdk.RemoteSyncSnapshot{
		Projects: []sdk.RemoteSyncProject{
			{ID: "p1", Title: "Operations"},
			{ID: "p2", Title: "Sandbox"},
		},
		Agents: []sdk.RemoteSyncAgent{
			{ID: "a1", RoleKey: "triage", Name: "Ops · Triage", InstructionsSHA256: plan.Agents[0].InstructionsSHA256},
		},
		Autopilots: []sdk.RemoteSyncAutopilot{
			{ID: "ap1", Title: "Nightly Read-Only Probe", Cron: "0 2 * * *", Description: "Run nightly checks"},
			{ID: "ap2", Title: "[Scheduled] Adhoc", Cron: "0 3 * * *"},
		},
	}
	cleanRep, err := ex.VerifyDrift(ctx, ws, "", false, cleanSnap)
	if err != nil || !cleanRep.OK || cleanRep.DriftCount != 0 {
		t.Fatalf("expected zero drift for matching snapshot, got rep=%+v err=%v", cleanRep, err)
	}

	// 3. Drifted snapshot detects instructions_drift, unmanaged_agent, and autopilot cron drift.
	driftedSnap := &sdk.RemoteSyncSnapshot{
		Projects: []sdk.RemoteSyncProject{{ID: "p1", Title: "Operations"}, {ID: "p9", Title: "UnknownProj"}},
		Agents: []sdk.RemoteSyncAgent{
			{ID: "a1", RoleKey: "triage", Name: "Ops · Triage", InstructionsSHA256: "deadbeef"},
			{ID: "a2", RoleKey: "rogue", Name: "Rogue Agent"},
		},
		Autopilots: []sdk.RemoteSyncAutopilot{
			{ID: "ap1", Title: "Nightly Read-Only Probe", Cron: "0 4 * * *"},
		},
	}
	driftRep, err := ex.VerifyDrift(ctx, ws, "", false, driftedSnap)
	if err != nil || driftRep.OK || driftRep.DriftCount < 4 {
		t.Fatalf("expected multiple drift findings, got rep=%+v err=%v", driftRep, err)
	}

	// 4. Dry-run Apply never invokes CLI.
	ex.execFn = func(_ context.Context, _ string, args []string) (string, string, error) {
		t.Fatalf("unexpected CLI invocation in dry-run Apply: %v", args)
		return "", "", nil
	}
	dryRes, err := ex.Apply(ctx, ws, "", true)
	if err != nil || !dryRes.OK || dryRes.Applied || dryRes.Mode != "dry-run" {
		t.Fatalf("unexpected dry-run Apply result: res=%+v err=%v", dryRes, err)
	}

	// 5. Live Apply reconciles missing project, drifted agent instructions, and drifted autopilot trigger.
	var cliCalls []string
	ex.execFn = func(_ context.Context, _ string, args []string) (string, string, error) {
		cliCalls = append(cliCalls, strings.Join(args, " "))
		switch {
		case len(args) >= 2 && args[0] == "project" && args[1] == "list":
			return `{"projects":[]}`, "", nil
		case len(args) >= 2 && args[0] == "agent" && args[1] == "list":
			return `{"agents":[{"id":"a1","role_key":"triage","name":"Ops · Triage","instructions_sha256":"stale"}]}`, "", nil
		case len(args) >= 2 && args[0] == "autopilot" && args[1] == "list":
			return `{"autopilots":[{"id":"ap1","title":"Nightly Read-Only Probe","description":"Run nightly checks"}]}`, "", nil
		case len(args) >= 2 && args[0] == "autopilot" && args[1] == "trigger-list":
			return `{"triggers":[{"id":"trig-1","kind":"schedule","cron_expression":"0 4 * * *"}]}`, "", nil
		case len(args) >= 2 && args[0] == "project" && args[1] == "create":
			return `{"id":"proj-new-1"}`, "", nil
		default:
			return `{"ok":true}`, "", nil
		}
	}
	applyRes, err := ex.Apply(ctx, ws, "", false)
	if err != nil || !applyRes.OK || !applyRes.Applied {
		t.Fatalf("expected live Apply success, got res=%+v err=%v", applyRes, err)
	}
	if len(applyRes.Changes["projects"].Created) != 1 ||
		len(applyRes.Changes["agents"].Updated) != 1 ||
		len(applyRes.Changes["autopilots"].Updated) != 1 {
		t.Fatalf("unexpected sync changes: %+v", applyRes.Changes)
	}
	joined := strings.Join(cliCalls, "\n")
	if !strings.Contains(joined, "agent update a1 --instructions") ||
		!strings.Contains(joined, "autopilot trigger-update ap1 trig-1 --cron 0 2 * * *") {
		t.Fatalf("expected agent update & trigger-update calls, got:\n%s", joined)
	}

	// 6. Broken SSOT blocks Apply fail-closed (no remote CLI calls).
	if err := os.WriteFile(filepath.Join(ws, "agents/triage/SOUL.md"), []byte("Bad path /Users/alice/secret.txt and {{UNEXPANDED}}"), 0o600); err != nil {
		t.Fatal(err)
	}
	ex.execFn = func(_ context.Context, _ string, args []string) (string, string, error) {
		t.Fatalf("expected Apply fail-closed before CLI calls on invalid SSOT: %v", args)
		return "", "", nil
	}
	failRes, err := ex.Apply(ctx, ws, "", false)
	if err != nil || failRes.OK || failRes.DriftReport == nil || failRes.DriftReport.DriftCount < 2 {
		t.Fatalf("expected fail-closed SSOT failure, got res=%+v err=%v", failRes, err)
	}
}

func TestSyncBundleLoadsIncludedConfigFiles(t *testing.T) {
	ws := t.TempDir()
	files := map[string]string{
		"config.yaml": `version: "1"
preset: team
includes:
  - config.d/agents.yaml
workspace:
  name: demo-includes-ws
roles:
  default: triage
executor:
  type: echo
`,
		"config.d/agents.yaml": `agents:
  triage:
    soul_file: ./agents/triage/SOUL.md
`,
		"agents/fragments/shared.md": "Always redact secrets.",
		"agents/triage/SOUL.md":      "You are Triage.\n{{fragment:shared}}",
		"sync/orchestrator-sync.yaml": `version: "1"
target_plugin: multica
projects:
  - key: ops
    display_name: Operations
    lead: triage
    agents: [triage]
agents:
  - role_key: triage
    display_name: "Ops · Triage"
    team: ops
    skills: []
autopilots: []
`,
	}
	for rel, content := range files {
		abs := filepath.Join(ws, filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(abs), 0o750); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(abs, []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
	}

	ctx := context.Background()
	ex := New(config.MulticaExecutorConfig{CLIBin: "multica"})

	plan, err := ex.Plan(ctx, ws, "")
	if err != nil {
		t.Fatalf("Plan with includes failed: %v", err)
	}
	if plan.WorkspaceName != "demo-includes-ws" || len(plan.Agents) != 1 || plan.Agents[0].RoleKey != "triage" {
		t.Fatalf("unexpected plan from included config: %+v", plan)
	}
	if plan.Agents[0].InstructionsSHA256 == "" || plan.Agents[0].InstructionsChars <= len("You are Triage.") {
		t.Fatalf("expected fragment-expanded instructions in SyncPlan, got %+v", plan.Agents[0])
	}

	rep, err := ex.VerifyDrift(ctx, ws, "", false, nil)
	if err != nil {
		t.Fatalf("VerifyDrift with includes failed: %v", err)
	}
	if !rep.OK || rep.DriftCount != 0 {
		t.Fatalf("expected clean drift report with includes, got %+v", rep)
	}

	// Adding an extra agent in config.d/agents.yaml without adding it to orchestrator-sync.yaml triggers drift.
	if err := os.WriteFile(filepath.Join(ws, "agents", "coder.md"), []byte("Coder."), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(ws, "config.d", "agents.yaml"), []byte(`agents:
  triage:
    soul_file: ./agents/triage/SOUL.md
  coder:
    soul_file: ./agents/coder.md
`), 0o600); err != nil {
		t.Fatal(err)
	}
	repDrift, err := ex.VerifyDrift(ctx, ws, "", false, nil)
	if err != nil {
		t.Fatalf("VerifyDrift after adding unreferenced included agent failed: %v", err)
	}
	if repDrift.OK || repDrift.DriftCount == 0 {
		t.Fatalf("expected missing_in_manifest drift for unreferenced included agent, got %+v", repDrift)
	}
	foundMissing := false
	for _, d := range repDrift.Drifts {
		if d.Kind == "missing_in_sync_manifest" && d.Target == "coder" {
			foundMissing = true
			break
		}
	}
	if !foundMissing {
		t.Fatalf("expected missing_in_sync_manifest drift for coder, got %+v", repDrift.Drifts)
	}
}
