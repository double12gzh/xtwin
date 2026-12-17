package multica

import (
	"context"
	"strings"
	"testing"

	"github.com/double12gzh/xtwin/internal/config"
	"github.com/double12gzh/xtwin/internal/orchsync"
	"github.com/double12gzh/xtwin/pkg/sdk"
)

// realShapeFake mirrors Multica 0.14.1 JSON key names/shapes with neutral placeholder values.
func realShapeFake() ExecFunc {
	return func(_ context.Context, _ string, args []string) (string, string, error) {
		key := strings.Join(args[:min(len(args), 3)], " ")
		switch {
		case strings.HasPrefix(key, "workspace get"):
			return `{"avatar_url":"","context":"","created_at":"2026-01-01T00:00:00Z","description":"","id":"ws-1","issue_prefix":"ACME","name":"acme","repos":[],"settings":{"co_authored_by_enabled":false},"slug":"acme","updated_at":"2026-01-01T00:00:00Z"}`, "", nil
		case strings.HasPrefix(key, "skill list"):
			return `[{"id":"s1","name":"runbook-pack","description":"Sample helper"},{"id":"s2","name":"shared-lib","description":"Library"}]`, "", nil
		case strings.HasPrefix(key, "skill get s1"):
			return `{"id":"s1","name":"runbook-pack","description":"Sample helper","content":"Body","files":[{"path":"references/guide.md","content":"Guide"}]}`, "", nil
		case strings.HasPrefix(key, "agent list"):
			return `[{"archived_at":null,"archived_by":null,"avatar_url":"","conversation_starters":[{"label":"Status","prompt":"Report status"}],"created_at":"2026-01-01T00:00:00Z","custom_args":["--verbose"],"custom_env_key_count":0,"description":"Primary ops bot","disabled_runtime_skills":[],"has_custom_env":false,"id":"a1","instructions":"Persona","invocation_targets":[],"max_concurrent_tasks":4,"mcp_config":null,"mcp_config_redacted":false,"model":"sample-model","name":"ops-bot","owner_id":"u1","permission_mode":"public_to","runtime_bound":true,"runtime_config":{},"runtime_id":"rt-1","runtime_mode":"local","service_tier":"","skills":[{"id":"s1","name":"runbook-pack","description":"Sample helper"},{"id":"s2","name":"shared-lib","description":"Library"}],"status":"idle","system_instructions":"","system_key":"","thinking_level":"medium","tool_details_visibility":"","updated_at":"2026-01-01T00:00:00Z","visibility":"workspace","workspace_id":"ws-1"},
{"archived_at":"2026-02-01T00:00:00Z","id":"a2","name":"retired-bot","skills":[],"status":"idle"},
{"archived_at":null,"id":"a3","name":"sample-reviewer","skills":[],"status":"idle"}]`, "", nil
		case key == "project list --output":
			return `[{"id":"p1","title":"Operations","icon":"🔧","status":"in_progress","visibility":"workspace","lead_type":"agent","lead_id":"a1","description":"Sample"}]`, "", nil
		case key == "project list --archived":
			return `[]`, "", nil
		case strings.HasPrefix(key, "squad list"):
			return `[{"id":"q1","name":"Core Squad","archived_at":null}]`, "", nil
		case strings.HasPrefix(key, "squad get q1"):
			return `{"archived_at":null,"archived_by":null,"avatar_url":"","created_at":"2026-01-01T00:00:00Z","creator_id":"u1","description":"Handles core ops","handoff_mode":"leader","id":"q1","instructions":"Squad playbook","leader_id":"a1","member_count":2,"member_preview":[],"name":"Core Squad","updated_at":"2026-01-01T00:00:00Z","workspace_id":"ws-1"}`, "", nil
		case strings.HasPrefix(key, "squad member list"):
			return `[{"member_id":"a1","member_type":"agent","role":"leader"},{"member_id":"a3","member_type":"agent","role":"Reviews changes before merge"}]`, "", nil
		case strings.HasPrefix(key, "label list"):
			return `[]`, "", nil
		case strings.HasPrefix(key, "autopilot list"):
			return `[{"id":"ap1","title":"Nightly Check","issue_title_template":"[Nightly] {{date}}","status":"active","assignee_id":"a1","project_id":"p1","description":"Run checks"}]`, "", nil
		case strings.HasPrefix(key, "autopilot trigger-list"):
			return `[{"id":"tr1","kind":"schedule","cron_expression":"0 2 * * *","timezone":"UTC"}]`, "", nil
		}
		return `[]`, "", nil
	}
}

func TestMulticaSnapshotParsesRealShapes(t *testing.T) {
	ex := New(config.MulticaExecutorConfig{CLIBin: "multica"})
	ex.execFn = realShapeFake()
	snap, err := ex.CollectSyncSnapshot(context.Background(), sdk.SyncSnapshotRequest{DeepSkills: []string{"runbook-pack"}})
	if err != nil {
		t.Fatal(err)
	}
	if v, ok := snap.WorkspaceSettings["co_authored_by_enabled"]; !ok || v != false {
		t.Fatalf("workspace settings not parsed: %+v", snap.WorkspaceSettings)
	}
	if !snap.Skills[0].Deep || snap.Skills[0].Content != "Body" || len(snap.Skills[0].Files) != 1 || snap.Skills[0].Files[0].Path != "references/guide.md" {
		t.Fatalf("skill not parsed: %+v", snap.Skills[0])
	}
	a := snap.Agents[0]
	if a.Archived || a.Name != "ops-bot" || a.Description != "Primary ops bot" || a.Visibility != "workspace" || a.Model != "sample-model" || a.ThinkingLevel != "medium" || a.MaxConcurrentTasks != 4 ||
		strings.Join(a.Skills, ",") != "runbook-pack,shared-lib" || strings.Join(a.CustomArgs, ",") != "--verbose" ||
		len(a.ConversationStarters) != 1 || a.ConversationStarters[0].Label != "Status" || a.ConversationStarters[0].Prompt != "Report status" || a.InstructionsSHA256 != orchsync.SHA256Hex("Persona") {
		t.Fatalf("agent not parsed: %+v", a)
	}
	if !snap.Agents[1].Archived || snap.Agents[2].Archived {
		t.Fatalf("archived_at null/non-null not handled: %+v", snap.Agents)
	}
	if p := snap.Projects[0]; p.Description != "Sample" || p.Status != "in_progress" || p.Lead != "ops-bot" || p.Icon != "🔧" || p.Archived {
		t.Fatalf("project not parsed: %+v", p)
	}
	sq := snap.Squads[0]
	if sq.Description != "Handles core ops" || sq.LeaderID != "a1" || sq.Leader != "ops-bot" || sq.HandoffMode != "leader" || sq.InstructionsSHA256 != orchsync.SHA256Hex("Squad playbook") || sq.Archived {
		t.Fatalf("squad not parsed: %+v", sq)
	}
	if len(sq.Members) != 2 || sq.Members[0].Role != "leader" || sq.Members[1].Name != "sample-reviewer" || sq.Members[1].Type != "agent" || sq.Members[1].Role != "Reviews changes before merge" {
		t.Fatalf("squad members not parsed: %+v", sq.Members)
	}
	if len(snap.Autopilots) != 1 || snap.Autopilots[0].IssueTitleTemplate != "[Nightly] {{date}}" || snap.Autopilots[0].Agent != "ops-bot" || snap.Autopilots[0].Project != "Operations" {
		t.Fatalf("autopilot not parsed: %+v", snap.Autopilots)
	}
}
