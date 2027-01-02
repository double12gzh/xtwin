package kernel

import (
	"context"
	"os"
	"strings"
	"testing"

	"github.com/double12gzh/xtwin/internal/config"
	"github.com/double12gzh/xtwin/internal/store"
	"github.com/double12gzh/xtwin/pkg/sdk"
)

type kb3WayInteractiveChannel struct {
	name    string
	threads []string
	cards   []sdk.ApprovalCard
}

func (c *kb3WayInteractiveChannel) Name() string { return c.name }
func (c *kb3WayInteractiveChannel) Send(_ context.Context, _ string, _ string, _ map[string]string) error {
	return nil
}
func (c *kb3WayInteractiveChannel) Health(_ context.Context) sdk.HealthReport {
	return sdk.HealthReport{Name: c.name, Kind: "channel", State: sdk.HealthHealthy}
}
func (c *kb3WayInteractiveChannel) SendApprovalCard(_ context.Context, threadID string, card sdk.ApprovalCard) (string, error) {
	c.threads = append(c.threads, threadID)
	c.cards = append(c.cards, card)
	return "card-ref-3way-1", nil
}
func (c *kb3WayInteractiveChannel) UpdateCallbackCard(_ context.Context, _ string, _ sdk.ActionOutcome, _ string) error {
	return nil
}
func (c *kb3WayInteractiveChannel) ChannelCapabilities() sdk.ChannelCapabilities {
	return sdk.ChannelCapabilities{SupportsInteractiveCards: true}
}

type kb3WayAdapter struct {
	gradVerifyReqs []KBGraduateRequest
	gradExecReqs   []KBGraduateRequest
	promVerifyReqs []KBPromoteRequest
	promExecReqs   []KBPromoteRequest
}

func (a *kb3WayAdapter) VerifyGraduation(_ context.Context, req KBGraduateRequest) error {
	a.gradVerifyReqs = append(a.gradVerifyReqs, req)
	return nil
}

func (a *kb3WayAdapter) Graduate(_ context.Context, req KBGraduateRequest) (KBGraduateResult, error) {
	a.gradExecReqs = append(a.gradExecReqs, req)
	mode := "kb"
	if strings.Contains(req.SelectedOption, "Runbook") {
		mode = "runbook"
	} else if strings.Contains(req.SelectedOption, "Skill Reference") {
		mode = "skill_reference"
	}
	return KBGraduateResult{
		VaultID:     req.VaultID,
		NoteID:      req.NoteID,
		RelPath:     req.RelPath,
		ArchiveMode: mode,
		PackSlug:    req.PackSlug,
		TargetPath:  "/vault/" + mode + "/doc.md",
	}, nil
}

func (a *kb3WayAdapter) VerifyDraft(_ context.Context, req KBPromoteRequest) error {
	a.promVerifyReqs = append(a.promVerifyReqs, req)
	return nil
}

func (a *kb3WayAdapter) Promote(_ context.Context, req KBPromoteRequest) (KBPromoteResult, error) {
	a.promExecReqs = append(a.promExecReqs, req)
	return KBPromoteResult{
		DraftID:       req.DraftID,
		VaultID:       req.VaultID,
		DraftRelPath:  req.DraftRelPath,
		TargetRelPath: "02-Runbooks/pool-runbook.md",
		Status:        store.KBDraftStatusPromoted,
		ArchiveMode:   "runbook",
	}, nil
}

func TestDeliverKBApprovalCardAndThreeWayExecution(t *testing.T) {
	ctx := context.Background()
	st, err := store.Open(ctx, t.TempDir(), "KB3", config.GateAllManual, "echo")
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()

	cfg := &config.Config{
		Workspace: config.WorkspaceConfig{PluginsDir: filepathJoinSafe(t.TempDir(), "plugins")},
		Identity:  config.IdentityConfig{ReplyPrefix: "[XTwin]"},
		Gate:      config.GateConfig{Mode: config.GateAllManual, OwnerIDs: []string{"owner-1"}},
		Roles:     config.RolesConfig{Default: "assistant"},
		Agents:    map[string]config.AgentConfig{"assistant": {}},
		Executor:  config.ExecutorConfig{Type: "echo", RenderMode: "markdown"},
	}
	dmCh := &kb3WayInteractiveChannel{name: "feishu"}
	eng := NewEngine(cfg, st, &fakeResolver{
		channels:  []sdk.Channel{dmCh},
		executors: map[string]sdk.Executor{"echo": &countingExec{}},
	})
	adapter := &kb3WayAdapter{}
	eng.SetKBGraduator(adapter)
	eng.SetKBPromoter(adapter)

	// Verify BuildKBApprovalCard + DeliverKBApprovalCard deliver 3-way options + skills_fts overlap to owner DM.
	options := []string{
		"Write to KB (01-Project-Knowledge)",
		"Write 5-Section Runbook (02-Runbooks)",
		"Update L1 Skill Reference (pg-pool-ops/references/pool-recovery.md)",
	}
	for i, chosen := range options {
		apr, reqErr := eng.RequestApproval(ctx, ApprovalKindKBGraduate, "default", "Graduate note "+chosen, ApprovalPayload{
			TaskID:   "note-" + string(rune('a'+i)),
			Repo:     "default",
			Prompt:   "# Pool Recovery\n\n## 1. Applicable Scenarios & Trigger Signals\nHTTP 503 pool saturation.",
			Question: "Choose archival destination:",
			Options:  options,
			Metadata: map[string]string{
				store.ApprovalMetaVaultID:     "default",
				store.ApprovalMetaNoteID:      "note-" + string(rune('a'+i)),
				store.ApprovalMetaNoteRelPath: "01-Notes/pool-recovery.md",
				store.ApprovalMetaNoteSHA256:  "deadbeef",
				store.ApprovalMetaPackSlug:    "pg-pool-ops",
				kbMetaArchiveKBDir:            "01-Project-Knowledge",
				kbMetaArchiveRunbookDir:       "02-Runbooks",
				kbMetaTargetSkill:             "pg-pool-ops",
				kbMetaTargetRefFile:           "pool-recovery.md",
				kbMetaSkillOverlapJSON:        `[{"rel_path":"pg-pool-ops/SKILL.md","bm25_score":6.42,"suggestion":"update_skill_reference"}]`,
			},
		}, "feishu", "owner-thread-1")
		if reqErr != nil {
			t.Fatal(reqErr)
		}

		ref, delErr := eng.DeliverKBApprovalCard(ctx, &apr, "feishu")
		if delErr != nil {
			t.Fatalf("DeliverKBApprovalCard failed: %v", delErr)
		}
		if ref != "card-ref-3way-1" || apr.ExternalRef != "card-ref-3way-1" {
			t.Fatalf("expected persisted card external ref, got ref=%q apr.ExternalRef=%q", ref, apr.ExternalRef)
		}
		card := dmCh.cards[len(dmCh.cards)-1]
		if len(card.Options) != 3 {
			t.Fatalf("expected 3-way options on card, got %v", card.Options)
		}
		if !strings.Contains(card.Summary, "skills_fts") || !strings.Contains(card.Summary, "pg-pool-ops/SKILL.md") {
			t.Fatalf("expected skills_fts overlap details on card summary, got %q", card.Summary)
		}
		view := sdk.BuildApprovalCardView(card)
		if len(view.Actions) < 3 {
			t.Fatalf("expected BuildApprovalCardView to preserve 3-way option buttons, got %+v", view.Actions)
		}

		out, actErr := eng.HandleAction(ctx, sdk.ActionEvent{
			ApprovalID:     apr.ID,
			Action:         "approve",
			SelectedOption: chosen,
			ActorID:        "owner-1",
			Channel:        "feishu",
		})
		if actErr != nil {
			t.Fatalf("HandleAction option %d (%q) failed: %v", i+1, chosen, actErr)
		}
		if out.Status != store.ApprovalApproved {
			t.Fatalf("expected approved outcome for option %d, got %+v", i+1, out)
		}
	}

	if len(adapter.gradVerifyReqs) != 3 || len(adapter.gradExecReqs) != 3 {
		t.Fatalf("expected 3 verify + 3 graduate calls, got verify=%d exec=%d", len(adapter.gradVerifyReqs), len(adapter.gradExecReqs))
	}
	for i, want := range options {
		req := adapter.gradExecReqs[i]
		if req.SelectedOption != want || req.TargetSkill != "pg-pool-ops" || req.TargetRefFile != "pool-recovery.md" {
			t.Fatalf("option %d request metadata mismatch: %+v", i+1, req)
		}
	}

	// Verify Outbox idempotency: replaying option 1 approval must NOT trigger another Graduate call.
	firstAprID := adapter.gradExecReqs[0].ApprovalID
	replayOut, err := eng.HandleAction(ctx, sdk.ActionEvent{
		ApprovalID:     firstAprID,
		Action:         "approve",
		SelectedOption: options[0],
		ActorID:        "owner-1",
		Channel:        "feishu",
	})
	if err != nil {
		t.Fatalf("replayed HandleAction failed: %v", err)
	}
	if replayOut.Status != "already_decided" || len(adapter.gradExecReqs) != 3 {
		t.Fatalf("expected idempotent Outbox replay without extra Graduate call, got out=%+v calls=%d", replayOut, len(adapter.gradExecReqs))
	}

	// Verify kb_promote forwards SelectedOption & 3-way archival metadata.
	draft, err := st.InsertKBDraft(ctx, store.KBDraft{
		VaultID:       "default",
		DraftRelPath:  "00-Drafts/pool.md",
		TargetRelPath: "01-Notes/pool.md",
		Status:        store.KBDraftStatusPendingReview,
		CreatedBy:     "scheduler",
	})
	if err != nil {
		t.Fatal(err)
	}
	aprProm, err := eng.RequestApproval(ctx, ApprovalKindKBPromote, "default", "Promote draft", ApprovalPayload{
		TaskID:  draft.ID,
		Repo:    "default",
		Prompt:  "# Pool Runbook",
		Options: options,
		Metadata: map[string]string{
			store.ApprovalMetaVaultID:       "default",
			store.ApprovalMetaDraftID:       draft.ID,
			store.ApprovalMetaDraftRelPath:  draft.DraftRelPath,
			store.ApprovalMetaTargetRelPath: draft.TargetRelPath,
			store.ApprovalMetaDraftSHA256:   "cafebabe",
			kbMetaArchiveKBDir:              "01-Project-Knowledge",
			kbMetaArchiveRunbookDir:         "02-Runbooks",
			kbMetaTargetSkill:               "pg-pool-ops",
			kbMetaTargetRefFile:             "pool-recovery.md",
		},
	}, "feishu", "owner-thread-1")
	if err != nil {
		t.Fatal(err)
	}
	outProm, err := eng.HandleAction(ctx, sdk.ActionEvent{
		ApprovalID:     aprProm.ID,
		Action:         "approve",
		SelectedOption: options[1],
		ActorID:        "owner-1",
		Channel:        "feishu",
	})
	if err != nil {
		t.Fatalf("kb_promote HandleAction failed: %v", err)
	}
	if outProm.Status != store.ApprovalApproved || len(adapter.promExecReqs) != 1 || adapter.promExecReqs[0].SelectedOption != options[1] {
		t.Fatalf("expected 1 kb_promote execution with option 2, got out=%+v reqs=%+v", outProm, adapter.promExecReqs)
	}
}

func filepathJoinSafe(parts ...string) string {
	return strings.Join(parts, "/")
}

func TestWriteFallbackGraduatedPackOmitsWildcardAttachTo(t *testing.T) {
	pluginsDir := t.TempDir()
	res, err := writeFallbackGraduatedPack(KBGraduateRequest{
		PackSlug:   "kb-skill-fallback-demo",
		PluginsDir: pluginsDir,
		Prompt:     "# Fallback Skill\n\n1. Inspect logs.\n",
	}, "Fallback Demo Skill")
	if err != nil {
		t.Fatalf("writeFallbackGraduatedPack failed: %v", err)
	}
	rawManifest, err := os.ReadFile(res.ManifestPath)
	if err != nil {
		t.Fatalf("read manifest failed: %v", err)
	}
	manifestStr := string(rawManifest)
	if strings.Contains(manifestStr, "attach_to") || strings.Contains(manifestStr, `"*"`) || strings.Contains(manifestStr, "- *") {
		t.Fatalf("expected fallback graduated plugin.yaml to omit wildcard attach_to, got:\n%s", manifestStr)
	}
}
