package multica

import (
	"context"
	"strings"
	"testing"

	"github.com/double12gzh/xtwin/internal/config"
	"github.com/double12gzh/xtwin/pkg/sdk"
)

func TestMulticaSnapshotRuntimesAndSubscribers(t *testing.T) {
	ex := New(config.MulticaExecutorConfig{CLIBin: "multica", WorkspaceID: "ws-1"})
	ex.execFn = func(_ context.Context, _ string, args []string) (string, string, error) {
		key := strings.Join(args[:min(len(args), 2)], " ")
		switch key {
		case "runtime list":
			return `[{"id":"rt-1","provider":"Codex","status":"offline"},{"id":"rt-2","provider":"Codex","status":"online"}]`, "", nil
		case "agent list":
			return `[{"id":"a1","name":"ops-bot","runtime_id":"rt-2","instructions":"Persona"}]`, "", nil
		case "autopilot list":
			return `[{"id":"ap1","title":"Nightly","created_by_id":"u-owner","created_by_type":"member","subscribers":["u-1",{"user_id":"u-2"},{"id":"u-3"}]}]`, "", nil
		case "autopilot trigger-list":
			return `[]`, "", nil
		default:
			return `[]`, "", nil
		}
	}

	snap, err := ex.CollectSyncSnapshot(context.Background(), sdk.SyncSnapshotRequest{})
	if err != nil {
		t.Fatal(err)
	}
	if len(snap.Runtimes) != 2 || snap.Runtimes[1].Provider != "codex" || snap.Runtimes[1].Status != "online" {
		t.Fatalf("unexpected runtimes: %+v", snap.Runtimes)
	}
	if len(snap.Agents) != 1 || snap.Agents[0].RuntimeProvider != "codex" {
		t.Fatalf("expected agent runtime_provider=codex, got %+v", snap.Agents)
	}
	if len(snap.Autopilots) != 1 {
		t.Fatalf("expected 1 autopilot, got %+v", snap.Autopilots)
	}
	ap := snap.Autopilots[0]
	if ap.CreatedByID != "u-owner" || ap.CreatedByType != "member" || strings.Join(ap.Subscribers, ",") != "u-1,u-2,u-3" {
		t.Fatalf("unexpected autopilot creator/subscribers: %+v", ap)
	}
}

func TestMulticaApplyRuntimeProviderRenamesAndSubscribers(t *testing.T) {
	ctx := context.Background()
	ex := New(config.MulticaExecutorConfig{CLIBin: "multica", WorkspaceID: "ws-1"})
	var calls []string
	ex.execFn = func(_ context.Context, _ string, args []string) (string, string, error) {
		calls = append(calls, strings.Join(args, " "))
		switch {
		case len(args) >= 3 && args[0] == "user" && args[1] == "profile" && args[2] == "get":
			return `{"id":"u-self"}`, "", nil
		case args[0] == "agent" && args[1] == "create":
			return `{"id":"a-new"}`, "", nil
		case args[0] == "autopilot" && args[1] == "create":
			return `{"id":"ap-new"}`, "", nil
		default:
			return `{"ok":true}`, "", nil
		}
	}

	req := sdk.SyncApplyRequest{
		Bindings: sdk.SyncBindings{
			Agents:   map[string]string{"triage": "a1"},
			Projects: map[string]string{"Operations v2": "p1"},
		},
		Snapshot: sdk.RemoteSyncSnapshot{
			Runtimes: []sdk.RemoteSyncRuntime{
				{ID: "rt-codex-off", Provider: "codex", Status: "offline"},
				{ID: "rt-codex-on", Provider: "codex", Status: "online"},
				{ID: "rt-claude-off", Provider: "claude", Status: "offline"},
			},
		},
		Ops: []sdk.SyncOp{
			{
				Kind: sdk.SyncKindAgent, Action: sdk.SyncActionCreate, Target: "coder",
				Fields: []string{sdk.SyncFieldAgents, sdk.SyncFieldAgentInstructions, sdk.SyncFieldAgentRuntimeProvider},
				Agent:  &sdk.SyncDesiredAgent{RoleKey: "coder", Name: "Coder", Instructions: "Code", RuntimeProvider: "codex"},
			},
			{
				Kind: sdk.SyncKindAgent, Action: sdk.SyncActionUpdate, Target: "triage", RemoteID: "a1",
				Fields: []string{sdk.SyncFieldAgentName, sdk.SyncFieldAgentRuntimeProvider},
				Agent:  &sdk.SyncDesiredAgent{RoleKey: "triage", Name: "Triage v2", RuntimeProvider: "claude"},
			},
			{
				Kind: sdk.SyncKindAgent, Action: sdk.SyncActionUpdate, Target: "missing-rt", RemoteID: "a2",
				Fields: []string{sdk.SyncFieldAgentRuntimeProvider},
				Agent:  &sdk.SyncDesiredAgent{RoleKey: "missing-rt", Name: "Missing", RuntimeProvider: "unknown-provider"},
			},
			{
				Kind: sdk.SyncKindProject, Action: sdk.SyncActionUpdate, Target: "Operations v2", RemoteID: "p1",
				Fields:  []string{sdk.SyncFieldProjectTitle},
				Project: &sdk.SyncDesiredProject{Title: "Operations v2"},
			},
			{
				Kind: sdk.SyncKindSquad, Action: sdk.SyncActionUpdate, Target: "Core v2", RemoteID: "q1",
				Fields: []string{sdk.SyncFieldSquadName},
				Squad:  &sdk.SyncDesiredSquad{Name: "Core v2"},
			},
			{
				Kind: sdk.SyncKindAutopilot, Action: sdk.SyncActionCreate, Target: "New Watch",
				Fields: []string{sdk.SyncFieldAutopilots, sdk.SyncFieldAutopilotSubscribers},
				Autopilot: &sdk.SyncDesiredAutopilot{
					Title:            "New Watch",
					SubscriberPolicy: "creator",
					Subscribers:      []string{"u-extra", "u-self"},
				},
			},
			{
				Kind: sdk.SyncKindAutopilot, Action: sdk.SyncActionUpdate, Target: "Existing Watch", RemoteID: "ap1",
				Fields:    []string{sdk.SyncFieldAutopilotSubscribers},
				Autopilot: &sdk.SyncDesiredAutopilot{Title: "Existing Watch", Subscribers: []string{"u-1", "u-2"}},
			},
		},
	}

	rep, err := ex.ApplySyncOps(ctx, req)
	if err != nil {
		t.Fatal(err)
	}
	for _, r := range rep.Results {
		if r.Target == "missing-rt" {
			if !strings.Contains(r.Error, `no runtime found for provider "unknown-provider"`) {
				t.Fatalf("expected missing runtime error, got %+v", r)
			}
			continue
		}
		if r.Error != "" {
			t.Fatalf("unexpected op error: %+v", r)
		}
	}

	joined := strings.Join(calls, "\n")
	for _, want := range []string{
		"agent create --name Coder --runtime-id rt-codex-on --instructions Code",
		"agent update a1 --name Triage v2 --runtime-id rt-claude-off",
		"project update p1 --title Operations v2",
		"squad update q1 --name Core v2",
		"user profile get --output json --workspace-id ws-1",
		"autopilot create --title New Watch --mode create_issue --subscriber u-self --subscriber u-extra",
		"autopilot update ap1 --subscriber u-1 --subscriber u-2",
	} {
		if !strings.Contains(joined, want) {
			t.Fatalf("expected CLI call %q in:\n%s", want, joined)
		}
	}
}

func TestMulticaApplyAutopilotCreatorSubscriberResolutionError(t *testing.T) {
	cases := []struct {
		name      string
		stdout    string
		stderr    string
		wantError string
	}{
		{
			name:      "cli error",
			stderr:    "unknown command",
			wantError: "multica user profile get: unknown command",
		},
		{
			name:      "missing id",
			stdout:    `{"email":"user@example.com"}`,
			wantError: "multica user profile get returned no user id",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			ex := New(config.MulticaExecutorConfig{CLIBin: "multica", WorkspaceID: "ws-1"})
			var calledAutopilotCreate bool
			ex.execFn = func(_ context.Context, _ string, args []string) (string, string, error) {
				if len(args) >= 3 && args[0] == "user" && args[1] == "profile" && args[2] == "get" {
					if tc.stderr != "" {
						return "", tc.stderr, context.DeadlineExceeded
					}
					return tc.stdout, "", nil
				}
				if len(args) >= 2 && args[0] == "autopilot" && args[1] == "create" {
					calledAutopilotCreate = true
				}
				return `{"id":"ap-new"}`, "", nil
			}
			rep, err := ex.ApplySyncOps(context.Background(), sdk.SyncApplyRequest{
				Ops: []sdk.SyncOp{
					{
						Kind:   sdk.SyncKindAutopilot,
						Action: sdk.SyncActionCreate,
						Target: "New Watch",
						Fields: []string{sdk.SyncFieldAutopilots, sdk.SyncFieldAutopilotSubscribers},
						Autopilot: &sdk.SyncDesiredAutopilot{
							Title:            "New Watch",
							SubscriberPolicy: "creator",
						},
					},
				},
			})
			if err != nil {
				t.Fatal(err)
			}
			if calledAutopilotCreate {
				t.Fatalf("autopilot create must not be invoked when creator resolution fails")
			}
			if len(rep.Results) != 1 || !strings.Contains(rep.Results[0].Error, tc.wantError) {
				t.Fatalf("expected error containing %q, got %+v", tc.wantError, rep.Results)
			}
		})
	}
}
