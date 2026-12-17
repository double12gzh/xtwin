package multica

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/double12gzh/xtwin/internal/config"
	"github.com/double12gzh/xtwin/internal/orchsync"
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
		"agents/autopilots/nightly.md": "# Nightly Check\nRun read-only probes.",
		"sync/orchestrator-sync.yaml": `version: "1"
target_plugin: multica
projects:
  - key: ops
    display_name: Operations
    icon: "🔧"
agents:
  - role_key: triage
    display_name: "Ops · Triage"
autopilots:
  - name: nightly-probe
    title: Nightly Read-Only Probe
    cron: "0 2 * * *"
    timezone: UTC
    agent: triage
    project: Operations
    playbook_file: ./agents/autopilots/nightly.md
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

func TestMulticaSyncTargetApplyReconcilesDeclaredFields(t *testing.T) {
	ctx := context.Background()
	ws := buildTestSyncWorkspace(t)
	bundle, err := orchsync.Load(ws, "")
	if err != nil {
		t.Fatalf("Load failed: %v", err)
	}
	ex := New(config.MulticaExecutorConfig{CLIBin: "multica", WorkspaceID: "ws-1"})

	var cliCalls []string
	ex.execFn = func(_ context.Context, _ string, args []string) (string, string, error) {
		cliCalls = append(cliCalls, strings.Join(args, " "))
		switch {
		case len(args) >= 2 && args[0] == "project" && args[1] == "list":
			return `{"projects":[{"id":"p0","title":"Sandbox"}]}`, "", nil
		case len(args) >= 2 && args[0] == "agent" && args[1] == "list":
			return `{"agents":[{"id":"a1","name":"Ops · Triage","instructions":"stale"}]}`, "", nil
		case len(args) >= 2 && args[0] == "autopilot" && args[1] == "list":
			return `{"autopilots":[{"id":"ap1","title":"Nightly Read-Only Probe","assignee_id":"a1","project_id":"p0","description":"# Nightly Check\nRun read-only probes."}]}`, "", nil
		case len(args) >= 2 && args[0] == "autopilot" && args[1] == "trigger-list":
			return `{"triggers":[{"id":"trig-1","kind":"schedule","cron_expression":"0 4 * * *","timezone":"UTC"}]}`, "", nil
		case len(args) >= 2 && args[0] == "project" && args[1] == "create":
			return `{"id":"proj-new-1"}`, "", nil
		default:
			return `{"ok":true}`, "", nil
		}
	}

	res, err := orchsync.Apply(ctx, bundle, ex, orchsync.ApplyOptions{})
	if err != nil || !res.OK || !res.Applied {
		t.Fatalf("expected live Apply success, got res=%+v err=%v", res, err)
	}
	if len(res.Changes["projects"].Created) != 1 || len(res.Changes["agents"].Updated) != 1 || len(res.Changes["autopilots"].Updated) != 1 {
		t.Fatalf("unexpected sync changes: %+v", res.Changes)
	}
	joined := strings.Join(cliCalls, "\n")
	for _, want := range []string{
		"project create --title Operations --icon 🔧 --output json --workspace-id ws-1",
		"agent update a1 --instructions You are Triage.\nAlways redact secrets. --output json",
		"autopilot trigger-update ap1 trig-1 --cron 0 2 * * * --timezone UTC",
	} {
		if !strings.Contains(joined, want) {
			t.Fatalf("expected CLI call %q, got:\n%s", want, joined)
		}
	}
	if !strings.Contains(joined, "autopilot update ap1 --project proj-new-1 --output json") {
		t.Fatalf("expected autopilot project move to the newly created project:\n%s", joined)
	}
	if strings.Contains(joined, "--description") || strings.Contains(joined, "--agent") {
		t.Fatalf("unchanged autopilot description/agent must not be rewritten:\n%s", joined)
	}
}

func TestMulticaSyncTargetCreatesAndScopeOverride(t *testing.T) {
	ctx := context.Background()
	t.Setenv("MULTICA_RUNTIME_ID", "rt-env")
	ex := New(config.MulticaExecutorConfig{CLIBin: "multica", WorkspaceID: "ws-1"})
	scoped, ok := ex.WithSyncScope("ws-2", "alt").(*Executor)
	if !ok || scoped.cfg.WorkspaceID != "ws-2" || scoped.cfg.Profile != "alt" || ex.cfg.WorkspaceID != "ws-1" {
		t.Fatalf("unexpected scoped executor: %+v", scoped)
	}

	var calls []string
	scoped.execFn = func(_ context.Context, _ string, args []string) (string, string, error) {
		calls = append(calls, strings.Join(args, " "))
		switch {
		case args[0] == "agent" && args[1] == "create":
			return `{"agent":{"id":"a-new"}}`, "", nil
		case args[0] == "project" && args[1] == "create":
			return `{"id":"p-new"}`, "", nil
		case args[0] == "autopilot" && args[1] == "create":
			return `{"id":"ap-new"}`, "", nil
		}
		return `{}`, "", nil
	}
	rep, err := scoped.ApplySyncOps(ctx, sdk.SyncApplyRequest{Ops: []sdk.SyncOp{
		{Kind: sdk.SyncKindAgent, Action: sdk.SyncActionCreate, Target: "triage", Fields: []string{sdk.SyncFieldAgents, sdk.SyncFieldAgentInstructions},
			Agent: &sdk.SyncDesiredAgent{RoleKey: "triage", Name: "Ops Triage", Instructions: "Persona"}},
		{Kind: sdk.SyncKindProject, Action: sdk.SyncActionCreate, Target: "Operations", Fields: []string{sdk.SyncFieldProjects},
			Project: &sdk.SyncDesiredProject{Title: "Operations"}},
		{Kind: sdk.SyncKindAutopilot, Action: sdk.SyncActionCreate, Target: "Nightly", Fields: []string{sdk.SyncFieldAutopilots, sdk.SyncFieldAutopilotCron, sdk.SyncFieldAutopilotAgent, sdk.SyncFieldAutopilotProject},
			Autopilot: &sdk.SyncDesiredAutopilot{Title: "Nightly", Agent: "triage", Project: "Operations", Cron: "0 2 * * *", Timezone: "UTC"}},
	}})
	if err != nil {
		t.Fatal(err)
	}
	for _, r := range rep.Results {
		if r.Error != "" {
			t.Fatalf("unexpected op error: %+v", r)
		}
	}
	joined := strings.Join(calls, "\n")
	for _, want := range []string{
		"agent create --name Ops Triage --runtime-id rt-env --instructions Persona --output json --profile alt --workspace-id ws-2",
		"autopilot create --title Nightly --mode create_issue --agent a-new --project p-new",
		"autopilot trigger-add ap-new --kind schedule --cron 0 2 * * * --timezone UTC",
	} {
		if !strings.Contains(joined, want) {
			t.Fatalf("expected CLI call %q, got:\n%s", want, joined)
		}
	}
}
