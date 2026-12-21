package knowledge

import (
	"context"
	"encoding/json"
	"math"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/double12gzh/xtwin/internal/config"
	"github.com/double12gzh/xtwin/internal/pluginhost"
	"github.com/double12gzh/xtwin/internal/store"
	"github.com/double12gzh/xtwin/pkg/sdk"
)

func TestGenerateIndexSupersedeAndCodeDrift(t *testing.T) {
	ctx := context.Background()
	tmp := t.TempDir()
	vaultDir := filepath.Join(tmp, "vault")
	repoDir := filepath.Join(tmp, "order-repo")
	if err := os.MkdirAll(filepath.Join(vaultDir, "01-Notes"), 0o750); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(vaultDir, "00-Drafts"), 0o750); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(repoDir, "internal", "order"), 0o750); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(repoDir, "internal", "order", "handler.go"), []byte("package order\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	st, err := store.Open(ctx, filepath.Join(tmp, "data"), "KB", "AUTO", "echo")
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()

	kbCfg := config.KnowledgeConfig{
		Enabled: true,
		Vaults: []config.VaultConfig{
			{
				ID:           "default",
				Mode:         config.VaultModeLocal,
				RootPath:     vaultDir,
				DraftsDir:    "00-Drafts",
				PublishedDir: "01-Notes",
			},
		},
	}
	vault, err := NewLocalVault(kbCfg.Vaults[0])
	if err != nil {
		t.Fatal(err)
	}

	// Write active notes + draft note + old note to be superseded.
	freshNote := "---\ntitle: Order Retry Policy\nstatus: published\ntags:\n  - order-api\n  - retry\nsummary: Exponential backoff runbook for order-api retries.\ncode_refs:\n  - internal/order/handler.go\n---\n\nAlways verify `internal/order/handler.go` before changing retry budgets. Also see [[old-guide|Legacy Guide]].\n"
	driftedNote := "---\ntitle: Order Legacy Handler\nstatus: published\ntags:\n  - order-api\nsummary: Exponential backoff runbook for order-api retries.\ncode_refs:\n  - internal/order/deleted_handler.go\n---\n\nAlways verify `internal/order/deleted_handler.go` and `cmd/worker/gone.go` before changing retry budgets.\n"
	oldNote := "---\ntitle: Legacy Order Guide\nstatus: published\nsummary: Deprecated legacy procedure.\n---\n\nLegacy content.\n"
	newNote := "---\ntitle: Modern Order Guide\nstatus: published\ntags:\n  - guide\nsummary: Replacement runbook for order operations.\n---\n\nModern replacement content.\n"
	draftNote := "---\ntitle: Unverified Draft\nstatus: draft\ncuration_tier: raw_candidate\n---\n\nDraft content.\n"

	for rel, body := range map[string]string{
		"01-Notes/order-retry.md":  freshNote,
		"01-Notes/order-legacy.md": driftedNote,
		"01-Notes/old-guide.md":    oldNote,
		"01-Notes/new-guide.md":    newNote,
		"00-Drafts/candidate.md":   draftNote,
	} {
		if err := os.WriteFile(filepath.Join(vaultDir, filepath.FromSlash(rel)), []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
	}

	syncer := NewConfiguredSyncer(st, kbCfg)
	if _, err := syncer.SyncVault(ctx, vault, false); err != nil {
		t.Fatal(err)
	}

	searcher := NewSearcher(st, WithVaults(vault), WithSearchCodeRoots(repoDir))
	gov := NewGovernor(kbCfg, st, searcher, syncer, vault)

	// 1. Supersede old-guide.md -> new-guide.md: updates frontmatter & rewrites [[old-guide|Legacy Guide]] in active notes.
	supRes, err := gov.SupersedeNote(ctx, "default", "01-Notes/old-guide.md", "01-Notes/new-guide.md", "ops-admin")
	if err != nil {
		t.Fatalf("SupersedeNote failed: %v", err)
	}
	if supRes.Status != store.KBStatusSuperseded || supRes.SupersededBy != "01-Notes/new-guide.md" || supRes.RewrittenFiles != 1 {
		t.Fatalf("unexpected SupersedeNote result: %+v", supRes)
	}
	oldDisk, err := vault.ReadFile(ctx, "01-Notes/old-guide.md")
	if err != nil {
		t.Fatal(err)
	}
	parsedOld, err := ParseDocument(oldDisk.Content)
	if err != nil || parsedOld.Frontmatter.Status != store.KBStatusSuperseded || parsedOld.Frontmatter.SupersededBy != "01-Notes/new-guide.md" {
		t.Fatalf("expected superseded frontmatter on old-guide.md, got %+v err=%v", parsedOld.Frontmatter, err)
	}
	rewrittenRetry, err := vault.ReadFile(ctx, "01-Notes/order-retry.md")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(rewrittenRetry.Content), "[[01-Notes/new-guide|Legacy Guide]]") {
		t.Fatalf("expected wikilink rewritten to 01-Notes/new-guide, got:\n%s", string(rewrittenRetry.Content))
	}

	// 2. GenerateIndex writes deterministic _index.md excluding drafts, superseded notes, and _index.md itself.
	idxRes, err := gov.GenerateIndex(ctx, "default", "ops-admin")
	if err != nil {
		t.Fatalf("GenerateIndex failed: %v", err)
	}
	if idxRes.IndexRelPath != CatalogIndexRelPath || idxRes.EntryCount != 3 {
		t.Fatalf("expected 3 published active entries in _index.md, got %+v", idxRes)
	}
	idxDisk, err := vault.ReadFile(ctx, CatalogIndexRelPath)
	if err != nil {
		t.Fatal(err)
	}
	idxText := string(idxDisk.Content)
	if !strings.Contains(idxText, "- [[01-Notes/order-retry.md]] — Order Retry Policy:") ||
		strings.Contains(idxText, "old-guide.md") ||
		strings.Contains(idxText, "candidate.md") {
		t.Fatalf("unexpected _index.md content:\n%s", idxText)
	}

	// SyncVault must NOT index _index.md recursively into kb_notes.
	if _, err := syncer.SyncVault(ctx, vault, true); err != nil {
		t.Fatal(err)
	}
	if _, exists, err := st.GetKBNote(ctx, "default", CatalogIndexRelPath); err != nil || exists {
		t.Fatalf("expected _index.md excluded from kb_notes table, exists=%v err=%v", exists, err)
	}

	// 3. Linter with code roots flags deleted_handler.go & cmd/worker/gone.go as LintIssueCodeDrift, and 0 broken links on _index.md.
	linter := NewLinter(st, WithLintVaults(vault), WithLintCodeRoots(repoDir))
	lintRep, err := linter.Run(ctx, "default")
	if err != nil {
		t.Fatalf("Linter.Run failed: %v", err)
	}
	if lintRep.Summary.BrokenWikiLinks != 0 || lintRep.Summary.InvalidFrontmatter != 0 {
		t.Fatalf("expected zero broken wikilinks or invalid frontmatter (including _index.md), got %+v", lintRep)
	}
	if lintRep.Summary.CodeDrift < 2 {
		t.Fatalf("expected >= 2 code_drift issues on order-legacy.md, got summary=%+v issues=%+v", lintRep.Summary, lintRep.Issues)
	}

	// 4. Searcher demotes drifted note by 0.7x and PreDispatchRetriever prepends CodeDriftBanner.
	searchNoRoots := NewSearcher(st, WithVaults(vault))
	baseRes, err := searchNoRoots.Search(ctx, SearchRequest{Query: "order-api retry backoff", VaultID: "default", TopK: 5, SkipTelemetry: true})
	if err != nil {
		t.Fatal(err)
	}
	var baseDriftedScore float64
	for _, h := range baseRes.Hits {
		if h.RelPath == "01-Notes/order-legacy.md" {
			baseDriftedScore = h.Score
		}
	}
	if baseDriftedScore <= 0 {
		t.Fatalf("expected positive base score for order-legacy.md, got %+v", baseRes.Hits)
	}

	driftRes, err := searcher.Search(ctx, SearchRequest{Query: "order-api retry backoff", VaultID: "default", TopK: 5, SkipTelemetry: true})
	if err != nil {
		t.Fatal(err)
	}
	var driftedHit *SearchHit
	for i := range driftRes.Hits {
		if driftRes.Hits[i].RelPath == "01-Notes/order-legacy.md" {
			driftedHit = &driftRes.Hits[i]
		}
	}
	if driftedHit == nil || !driftedHit.CodeDrift {
		t.Fatalf("expected CodeDrift=true on order-legacy.md hit, got %+v", driftRes.Hits)
	}
	if math.Abs(driftedHit.Score-baseDriftedScore*0.7) > 1e-6 {
		t.Fatalf("expected drifted score %.6f (0.7 * %.6f), got %.6f", baseDriftedScore*0.7, baseDriftedScore, driftedHit.Score)
	}

	retriever := NewPreDispatchRetriever(searcher, st)
	injected, err := retriever.RetrieveForDispatch(ctx, "order-legacy deleted_handler", 3, 2400, false)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(injected, CodeDriftBanner) {
		t.Fatalf("expected injected context to contain %q, got:\n%s", CodeDriftBanner, injected)
	}
}

func TestCurateFromResolvedTaskAndRuleOfThreeGraduation(t *testing.T) {
	ctx := context.Background()
	tmp := t.TempDir()
	vaultDir := filepath.Join(tmp, "vault")
	pluginsDir := filepath.Join(tmp, "plugins")
	if err := os.MkdirAll(filepath.Join(vaultDir, "01-Notes"), 0o750); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(vaultDir, "00-Drafts"), 0o750); err != nil {
		t.Fatal(err)
	}

	st, err := store.Open(ctx, filepath.Join(tmp, "data"), "KB", "AUTO", "echo")
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()

	kbCfg := config.KnowledgeConfig{
		Enabled:           true,
		AutoCurateOnClose: true,
		Vaults: []config.VaultConfig{
			{
				ID:           "default",
				Mode:         config.VaultModeLocal,
				RootPath:     vaultDir,
				DraftsDir:    "00-Drafts",
				PublishedDir: "01-Notes",
			},
		},
	}
	vault, err := NewLocalVault(kbCfg.Vaults[0])
	if err != nil {
		t.Fatal(err)
	}
	syncer := NewConfiguredSyncer(st, kbCfg)
	searcher := NewSearcher(st, WithVaults(vault))
	gov := NewGovernor(kbCfg, st, searcher, syncer, vault)

	// 1. CurateFromResolvedTask redacts secrets and creates a candidate draft without auto-publishing.
	task, err := st.CreateTask(ctx, "Fix payment-worker timeout", "ops-bot", store.TaskStatusClosed, "cli", "", "req-task-1")
	if err != nil {
		t.Fatal(err)
	}
	curated, err := gov.CurateFromResolvedTask(ctx, task, "Rotated API_KEY=sk-proj-secret1234567890abcdef and tuned pool size to 32.")
	if err != nil {
		t.Fatalf("CurateFromResolvedTask failed: %v", err)
	}
	if curated.Status != store.KBDraftStatusPendingReview || !strings.HasPrefix(curated.DraftRelPath, "00-Drafts/") {
		t.Fatalf("expected sanitized draft in 00-Drafts/, got %+v", curated)
	}
	draftFile, err := vault.ReadFile(ctx, curated.DraftRelPath)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(draftFile.Content), "sk-proj-secret1234567890abcdef") {
		t.Fatalf("secret leaked into curated draft:\n%s", string(draftFile.Content))
	}

	// 2. Seed two published notes: one with 3 distinct request_ids, one with only 2 distinct request_ids (despite 4 total hits).
	hotBody := "---\ntitle: Payment Worker Pool Tuning\nstatus: published\ntags:\n  - payment-worker\nsummary: Standard pool sizing SOP for payment-worker.\n---\n\n## Steps\n1. Set pool_size=32.\n2. Verify p95 latency.\n"
	coldBody := "---\ntitle: Minor FAQ\nstatus: published\nsummary: Rarely used FAQ.\n---\n\nFAQ body.\n"
	if err := os.WriteFile(filepath.Join(vaultDir, "01-Notes", "payment-pool-sop.md"), []byte(hotBody), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(vaultDir, "01-Notes", "minor-faq.md"), []byte(coldBody), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := syncer.SyncVault(ctx, vault, false); err != nil {
		t.Fatal(err)
	}

	if err := st.RecordKBTelemetry(ctx,
		store.KBTelemetryEntry{RequestID: "req-1", VaultID: "default", RelPath: "01-Notes/payment-pool-sop.md", Score: 0.9, Source: store.KBTelemetrySourceInject},
		store.KBTelemetryEntry{RequestID: "req-2", VaultID: "default", RelPath: "01-Notes/payment-pool-sop.md", Score: 0.9, Source: store.KBTelemetrySourceSearch},
		store.KBTelemetryEntry{RequestID: "req-3", VaultID: "default", RelPath: "01-Notes/payment-pool-sop.md", Score: 0.9, Source: store.KBTelemetrySourceTool},
		store.KBTelemetryEntry{RequestID: "req-1", VaultID: "default", RelPath: "01-Notes/minor-faq.md", Score: 0.8, Source: store.KBTelemetrySourceInject},
		store.KBTelemetryEntry{RequestID: "req-1", VaultID: "default", RelPath: "01-Notes/minor-faq.md", Score: 0.8, Source: store.KBTelemetrySourceTool},
		store.KBTelemetryEntry{RequestID: "req-2", VaultID: "default", RelPath: "01-Notes/minor-faq.md", Score: 0.8, Source: store.KBTelemetrySourceSearch},
		store.KBTelemetryEntry{RequestID: "", VaultID: "default", RelPath: "01-Notes/minor-faq.md", Score: 0.8, Source: store.KBTelemetrySourceSearch},
	); err != nil {
		t.Fatal(err)
	}

	gradPlan, err := gov.QueueGraduations(ctx, GraduateRequest{
		VaultID: "default",
		MinHits: 3,
		ActorID: "ops-admin",
	})
	if err != nil {
		t.Fatalf("QueueGraduations failed: %v", err)
	}
	if len(gradPlan.Queued) != 1 || gradPlan.Queued[0].RelPath != "01-Notes/payment-pool-sop.md" {
		t.Fatalf("expected only payment-pool-sop.md queued under Rule-of-Three, got %+v", gradPlan)
	}
	cand := gradPlan.Queued[0]
	if cand.ApprovalID == "" || cand.TargetFingerprint == "" || cand.PackSlug == "" {
		t.Fatalf("expected non-empty approval_id, target_fingerprint, and pack_slug, got %+v", cand)
	}

	// 3. Reject symlink PluginsDir escape via ExecuteGraduation!
	outsideDir := filepath.Join(tmp, "outside")
	if err := os.MkdirAll(outsideDir, 0o750); err != nil {
		t.Fatal(err)
	}
	symlinkPlugins := filepath.Join(tmp, "plugins-symlink")
	if err := os.Symlink(outsideDir, symlinkPlugins); err != nil {
		t.Fatal(err)
	}
	if _, err := gov.ExecuteGraduation(ctx, ExecuteGraduateRequest{
		ApprovalID: cand.ApprovalID,
		VaultID:    "default",
		NoteID:     cand.NoteID,
		RelPath:    cand.RelPath,
		NoteSHA256: cand.ContentSHA256,
		PackSlug:   cand.PackSlug,
		PluginsDir: symlinkPlugins,
		ActorID:    "ops-admin",
	}); err == nil {
		t.Fatal("expected symlink PluginsDir to be rejected by os.Lstat confinement")
	}
	if _, err := gov.ExecuteGraduation(ctx, ExecuteGraduateRequest{
		ApprovalID: cand.ApprovalID,
		VaultID:    "default",
		NoteID:     cand.NoteID,
		RelPath:    cand.RelPath,
		NoteSHA256: cand.ContentSHA256,
		PackSlug:   "../escape",
		PluginsDir: pluginsDir,
		ActorID:    "ops-admin",
	}); err == nil {
		t.Fatal("expected .. pack_slug traversal to be rejected")
	}

	// 4. Valid ExecuteGraduation writes confined L1 pack (plugin.yaml + SKILL.md) loadable by pluginhost.Load!
	execRes, err := gov.ExecuteGraduation(ctx, ExecuteGraduateRequest{
		ApprovalID: cand.ApprovalID,
		VaultID:    "default",
		NoteID:     cand.NoteID,
		RelPath:    cand.RelPath,
		NoteSHA256: cand.ContentSHA256,
		PackSlug:   cand.PackSlug,
		PluginsDir: pluginsDir,
		ActorID:    "ops-admin",
	})
	if err != nil {
		t.Fatalf("ExecuteGraduation failed: %v", err)
	}
	if _, err := os.Stat(filepath.Join(execRes.PackDir, "plugin.yaml")); err != nil {
		t.Fatalf("expected plugin.yaml in %s: %v", execRes.PackDir, err)
	}
	if _, err := os.Stat(filepath.Join(execRes.PackDir, "SKILL.md")); err != nil {
		t.Fatalf("expected SKILL.md in %s: %v", execRes.PackDir, err)
	}

	wsCfg := &config.Config{
		Workspace: config.WorkspaceConfig{PluginsDir: pluginsDir},
		Agents:    map[string]config.AgentConfig{"assistant": {RoutePrefix: "/ask"}},
	}
	host, err := pluginhost.Load(wsCfg, sdk.NewRegistry())
	if err != nil {
		t.Fatalf("pluginhost.Load failed on graduated L1 pack: %v", err)
	}
	var foundPack bool
	for _, p := range host.DeclarativePacks() {
		if p.Manifest.Name != execRes.PackSlug {
			continue
		}
		foundPack = true
		if len(p.AttachTo) != 0 {
			t.Fatalf("expected graduated pack to omit wildcard attach_to, got %#v", p.AttachTo)
		}
		if !strings.Contains(strings.Join(p.SkillContents, "\n"), "Payment Worker Pool Tuning") {
			t.Fatalf("expected graduated pack SkillContents to include note content, got %#v", p.SkillContents)
		}
	}
	if !foundPack {
		t.Fatalf("expected graduated pack %q loaded in DeclarativePacks", execRes.PackSlug)
	}
	addendum := host.SystemPromptAddendum("assistant")
	if strings.Contains(addendum, "Payment Worker Pool Tuning") {
		t.Fatalf("expected graduated SKILL.md NOT wildcard-injected into unrelated assistant prompt, got:\n%s", addendum)
	}
}

func TestProposeSkillDraftAndExecuteGraduation(t *testing.T) {
	ctx := context.Background()
	pluginsDir := t.TempDir()
	st, err := store.Open(ctx, filepath.Join(t.TempDir(), "data"), "SK", "auto", "echo")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = st.Close() }()

	gov := NewGovernor(config.KnowledgeConfig{Enabled: true}, st, nil, nil)
	gov.SetPluginsDir(pluginsDir)

	// 1. Propose direct skill pack draft (with secret redacted cleanly).
	draft1, err := gov.ProposeSkillDraft(ctx, SkillDraftRequest{
		SkillName: "redis-timeout-ops",
		Title:     "Redis Timeout Triage Guide",
		Body:      "Always inspect slowlog before flushing pools; token sk-1234567890abcdef1234567890 should be redacted.",
		Actor:     "alice",
	})
	if err != nil {
		t.Fatalf("ProposeSkillDraft failed: %v", err)
	}
	if draft1.AlreadyPending || draft1.ArchiveMode != ArchiveModeSkillPack || draft1.TargetPath != "redis-timeout-ops/SKILL.md" {
		t.Fatalf("unexpected draft1 result: %+v", draft1)
	}

	// Repeat proposal deduplicates to the pending approval.
	draftDup, err := gov.ProposeSkillDraft(ctx, SkillDraftRequest{
		SkillName: "redis-timeout-ops",
		Title:     "Redis Timeout Triage Guide",
		Body:      "Always inspect slowlog before flushing pools; token sk-1234567890abcdef1234567890 should be redacted.",
		Actor:     "alice",
	})
	if err != nil || !draftDup.AlreadyPending || draftDup.ApprovalID != draft1.ApprovalID {
		t.Fatalf("expected duplicate skill draft to reuse pending approval %s, got %+v err=%v", draft1.ApprovalID, draftDup, err)
	}

	// Execute graduation materializes plugin.yaml + SKILL.md with valid YAML frontmatter and zero leaked secrets.
	apr, err := st.GetApproval(ctx, draft1.ApprovalID)
	if err != nil {
		t.Fatal(err)
	}
	var payload store.ApprovalPayload
	if err := json.Unmarshal([]byte(apr.PayloadJSON), &payload); err != nil {
		t.Fatal(err)
	}
	if strings.Contains(payload.Prompt, "sk-1234567890abcdef1234567890") {
		t.Fatalf("expected secret redacted in stored draft prompt, got %q", payload.Prompt)
	}
	res1, err := gov.ExecuteGraduation(ctx, ExecuteGraduateRequest{
		ApprovalID:     apr.ID,
		NoteSHA256:     payload.Metadata[store.ApprovalMetaNoteSHA256],
		PackSlug:       payload.Metadata[store.ApprovalMetaPackSlug],
		PluginsDir:     pluginsDir,
		PromptFallback: payload.Prompt,
		ActorID:        "alice",
	})
	if err != nil {
		t.Fatalf("ExecuteGraduation for direct skill pack failed: %v", err)
	}
	skillBytes, err := os.ReadFile(res1.SkillPath)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(string(skillBytes), "---\n") || !strings.Contains(string(skillBytes), "name: redis-timeout-ops") {
		t.Fatalf("expected valid YAML frontmatter in materialized SKILL.md, got:\n%s", string(skillBytes))
	}

	// 2. Propose a reference doc draft targeting an existing skill pack's references/<file>.md.
	draftRef, err := gov.ProposeSkillDraft(ctx, SkillDraftRequest{
		SkillName:     "redis-timeout-ops",
		Title:         "Cluster Failover Checklist",
		ReferenceFile: "failover.md",
		Body:          "Verify sentinel quorum >= 2 before forcing failover.",
		Actor:         "alice",
	})
	if err != nil {
		t.Fatalf("ProposeSkillDraft reference failed: %v", err)
	}
	if draftRef.ArchiveMode != ArchiveModeSkillReference || draftRef.TargetPath != "redis-timeout-ops/references/failover.md" {
		t.Fatalf("unexpected reference draft result: %+v", draftRef)
	}
	aprRef, err := st.GetApproval(ctx, draftRef.ApprovalID)
	if err != nil {
		t.Fatal(err)
	}
	var payloadRef store.ApprovalPayload
	if err := json.Unmarshal([]byte(aprRef.PayloadJSON), &payloadRef); err != nil {
		t.Fatal(err)
	}
	resRef, err := gov.ExecuteGraduation(ctx, ExecuteGraduateRequest{
		ApprovalID:     aprRef.ID,
		NoteSHA256:     payloadRef.Metadata[store.ApprovalMetaNoteSHA256],
		PackSlug:       payloadRef.Metadata[store.ApprovalMetaPackSlug],
		TargetSkill:    payloadRef.Metadata[ApprovalMetaTargetSkill],
		TargetRefFile:  payloadRef.Metadata[ApprovalMetaTargetRefFile],
		ArchiveMode:    ArchiveModeSkillReference,
		PluginsDir:     pluginsDir,
		PromptFallback: payloadRef.Prompt,
		ActorID:        "alice",
	})
	if err != nil {
		t.Fatalf("ExecuteGraduation for reference draft failed: %v", err)
	}
	refData, err := os.ReadFile(resRef.SkillPath)
	if err != nil || !strings.Contains(string(refData), "Verify sentinel quorum") {
		t.Fatalf("expected materialized reference file, got err=%v data=%q", err, string(refData))
	}
}
