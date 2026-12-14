package doctor

import (
	"context"
	"fmt"
	"strings"
	"time"

	"github.com/double12gzh/xtwin/internal/config"
	"github.com/double12gzh/xtwin/internal/knowledge"
	"github.com/double12gzh/xtwin/internal/store"
	"github.com/double12gzh/xtwin/pkg/logger"
	"github.com/double12gzh/xtwin/pkg/sdk"
)

const (
	doctorKindKnowledge         = "knowledge"
	doctorCheckKBIndexFreshness = "kb_index_freshness"
	doctorCheckKBHealth         = "kb_health"
	kbIndexSyncHint             = "run 'xtwin kb sync' to refresh the knowledge index"
	kbLintHint                  = "run 'xtwin kb lint' for per-note remediation hints"
	kbSyncCursorKey             = "job:kb_vault_sync"
	kbSyncStaleThreshold        = 60 * time.Minute
)

func checkKBIndexFreshness(ctx context.Context, cfg *config.Config, st Store) sdk.HealthReport {
	if st == nil {
		return sdk.HealthReport{
			Name:       doctorCheckKBIndexFreshness,
			Kind:       doctorKindKnowledge,
			State:      sdk.HealthWarning,
			Detail:     "workspace store is not initialized",
			ActionHint: kbIndexSyncHint,
		}
	}

	vaults, _, err := knowledge.BuildVaults(
		cfg.Knowledge,
		knowledge.WithGitStore(st),
		knowledge.WithGitDataDir(cfg.Workspace.DataDir),
	)
	if err != nil {
		return sdk.HealthReport{
			Name:       doctorCheckKBIndexFreshness,
			Kind:       doctorKindKnowledge,
			State:      sdk.HealthWarning,
			Detail:     fmt.Sprintf("failed building knowledge vaults: %s", logger.RedactSecrets(err.Error())),
			ActionHint: kbIndexSyncHint,
		}
	}
	if len(vaults) == 0 {
		return sdk.HealthReport{
			Name:       doctorCheckKBIndexFreshness,
			Kind:       doctorKindKnowledge,
			State:      sdk.HealthWarning,
			Detail:     "knowledge.enabled is true but no vaults are configured",
			ActionHint: "configure knowledge.vaults in config.yaml",
		}
	}

	var (
		totalFiles     int
		totalIndexed   int
		pendingChanges int
		hardErrors     []string
		vaultWarnings  []string
		indexedNotes   []store.KBNote
	)

	for _, v := range vaults {
		if v == nil {
			continue
		}
		existingNotes, listErr := st.ListKBNotes(ctx, v.ID())
		if listErr != nil {
			return sdk.HealthReport{
				Name:       doctorCheckKBIndexFreshness,
				Kind:       doctorKindKnowledge,
				State:      sdk.HealthDanger,
				Detail:     fmt.Sprintf("failed reading kb_notes for vault %q: %s", v.ID(), logger.RedactSecrets(listErr.Error())),
				ActionHint: kbIndexSyncHint,
			}
		}
		totalIndexed += len(existingNotes)

		vh := v.Health(ctx)
		if vh.State == sdk.HealthDanger {
			hardErrors = append(hardErrors, fmt.Sprintf("%s: %s", v.ID(), vh.Detail))
			continue
		}
		if vh.State == sdk.HealthWarning || vh.State == sdk.HealthUnknown {
			vaultWarnings = append(vaultWarnings, fmt.Sprintf("%s: %s", v.ID(), vh.Detail))
			pendingChanges += len(existingNotes)
			continue
		}

		files, filesErr := v.ListFiles(ctx)
		if filesErr != nil {
			hardErrors = append(hardErrors, fmt.Sprintf("%s: %s", v.ID(), logger.RedactSecrets(filesErr.Error())))
			continue
		}

		existingMap := make(map[string]store.KBNote, len(existingNotes))
		for _, n := range existingNotes {
			existingMap[n.RelPath] = n
		}
		seen := make(map[string]struct{}, len(files))
		for _, vf := range files {
			if knowledge.IsCatalogIndexPath(vf.RelPath) {
				continue
			}
			totalFiles++
			seen[vf.RelPath] = struct{}{}
			prev, ok := existingMap[vf.RelPath]
			if !ok || prev.FileModTimeNS != vf.ModTimeNS || (vf.ContentSHA256 != "" && prev.ContentSHA256 != vf.ContentSHA256) {
				pendingChanges++
			}
		}
		for relPath := range existingMap {
			if _, ok := seen[relPath]; !ok {
				pendingChanges++
			}
		}
		indexedNotes = append(indexedNotes, existingNotes...)
	}

	if len(hardErrors) > 0 {
		return sdk.HealthReport{
			Name:       doctorCheckKBIndexFreshness,
			Kind:       doctorKindKnowledge,
			State:      sdk.HealthDanger,
			Detail:     strings.Join(hardErrors, "; "),
			ActionHint: kbIndexSyncHint,
		}
	}

	missingEmbeddings := 0
	if cfg.Knowledge.Embedding.Enabled && len(indexedNotes) > 0 {
		model := knowledge.NewEmbedder(cfg.Knowledge.Embedding, st).Model()
		embs, embErr := st.ListKBEmbeddings(ctx, "", model)
		if embErr != nil {
			return sdk.HealthReport{
				Name:       doctorCheckKBIndexFreshness,
				Kind:       doctorKindKnowledge,
				State:      sdk.HealthDanger,
				Detail:     fmt.Sprintf("failed reading kb_embeddings: %s", logger.RedactSecrets(embErr.Error())),
				ActionHint: kbIndexSyncHint,
			}
		}
		embByNote := make(map[string]store.KBEmbedding, len(embs))
		for _, e := range embs {
			if e.Dim > 0 && len(e.VectorBlob) == e.Dim*4 {
				embByNote[e.NoteID] = e
			}
		}
		for _, note := range indexedNotes {
			emb, ok := embByNote[note.ID]
			if !ok || emb.ContentSHA256 != note.ContentSHA256 {
				missingEmbeddings++
			}
		}
	}

	staleCursor := false
	if cfg.Scheduler.Enabled {
		cursors, curErr := st.ListCursors(ctx)
		if curErr != nil {
			return sdk.HealthReport{
				Name:       doctorCheckKBIndexFreshness,
				Kind:       doctorKindKnowledge,
				State:      sdk.HealthWarning,
				Detail:     fmt.Sprintf("failed reading sync_cursors for %s: %s", kbSyncCursorKey, logger.RedactSecrets(curErr.Error())),
				ActionHint: kbIndexSyncHint,
			}
		}
		now := time.Now().UTC()
		for _, c := range cursors {
			if c.Key != kbSyncCursorKey {
				continue
			}
			if ts, parseErr := time.Parse(time.RFC3339Nano, c.UpdatedAt); parseErr == nil {
				if now.Sub(ts) > kbSyncStaleThreshold {
					staleCursor = true
				}
			}
			break
		}
	}

	if len(vaultWarnings) > 0 || pendingChanges > 0 || missingEmbeddings > 0 || staleCursor {
		parts := []string{
			fmt.Sprintf("vaults=%d, files=%d, indexed=%d, pending_changes=%d", len(vaults), totalFiles, totalIndexed, pendingChanges),
		}
		if missingEmbeddings > 0 {
			parts = append(parts, fmt.Sprintf("missing_embeddings=%d", missingEmbeddings))
		}
		if staleCursor {
			parts = append(parts, fmt.Sprintf("%s stale (>60m)", kbSyncCursorKey))
		}
		if len(vaultWarnings) > 0 {
			parts = append(parts, strings.Join(vaultWarnings, "; "))
		}
		return sdk.HealthReport{
			Name:       doctorCheckKBIndexFreshness,
			Kind:       doctorKindKnowledge,
			State:      sdk.HealthWarning,
			Detail:     strings.Join(parts, "; "),
			ActionHint: kbIndexSyncHint,
		}
	}

	return sdk.HealthReport{
		Name:   doctorCheckKBIndexFreshness,
		Kind:   doctorKindKnowledge,
		State:  sdk.HealthHealthy,
		Detail: fmt.Sprintf("all %d vault(s) fresh (%d file(s), %d indexed note(s))", len(vaults), totalFiles, totalIndexed),
	}
}

func checkKBHealth(ctx context.Context, cfg *config.Config, st Store) sdk.HealthReport {
	if st == nil {
		return sdk.HealthReport{
			Name:       doctorCheckKBHealth,
			Kind:       doctorKindKnowledge,
			State:      sdk.HealthWarning,
			Detail:     "workspace store is not initialized",
			ActionHint: kbLintHint,
		}
	}

	vaults, _, err := knowledge.BuildVaults(
		cfg.Knowledge,
		knowledge.WithGitStore(st),
		knowledge.WithGitDataDir(cfg.Workspace.DataDir),
	)
	if err != nil {
		return sdk.HealthReport{
			Name:       doctorCheckKBHealth,
			Kind:       doctorKindKnowledge,
			State:      sdk.HealthWarning,
			Detail:     fmt.Sprintf("failed building knowledge vaults: %s", logger.RedactSecrets(err.Error())),
			ActionHint: kbLintHint,
		}
	}

	healthyVaults := make([]knowledge.VaultProvider, 0, len(vaults))
	var vaultWarnings []string
	for _, v := range vaults {
		if v == nil {
			continue
		}
		vh := v.Health(ctx)
		if vh.State != sdk.HealthHealthy {
			vaultWarnings = append(vaultWarnings, fmt.Sprintf("%s: %s", v.ID(), vh.Detail))
			continue
		}
		healthyVaults = append(healthyVaults, v)
	}

	var report knowledge.LintReport
	if len(healthyVaults) > 0 {
		var lintErr error
		report, lintErr = knowledge.NewLinter(
			st,
			knowledge.WithLintVaults(healthyVaults...),
			knowledge.WithLintCodeRoots(cfg.CodeRoots()...),
			knowledge.WithLintCodeDriftSeverity(cfg.Knowledge.Lint.EffectiveCodeDriftSeverity()),
			knowledge.WithLintIgnoreCodePrefixes(cfg.Knowledge.Lint.IgnoreCodePrefixes...),
		).Run(ctx, "")
		if lintErr != nil {
			return sdk.HealthReport{
				Name:       doctorCheckKBHealth,
				Kind:       doctorKindKnowledge,
				State:      sdk.HealthWarning,
				Detail:     fmt.Sprintf("knowledge linter failed: %s", logger.RedactSecrets(lintErr.Error())),
				ActionHint: kbLintHint,
			}
		}
	}

	actionableIssues := 0
	for _, iss := range report.Issues {
		if iss.Severity != knowledge.LintSeverityInfo {
			actionableIssues++
		}
	}

	pendingDrafts, draftErr := st.ListKBDrafts(ctx, "", store.KBDraftStatusPendingReview, 200)
	detail := fmt.Sprintf(
		"scanned=%d issues=%d (broken_wikilinks=%d, invalid_frontmatter=%d, expired=%d, zombies=%d) pending_drafts=%d",
		report.Scanned,
		report.IssueCount,
		report.Summary.BrokenWikiLinks,
		report.Summary.InvalidFrontmatter,
		report.Summary.ExpiredNotes,
		report.Summary.ZombieNotes,
		len(pendingDrafts),
	)
	if report.Summary.CodeDrift > 0 {
		detail = fmt.Sprintf("%s code_drift=%d", detail, report.Summary.CodeDrift)
	}
	if report.Summary.ReadErrors > 0 {
		detail = fmt.Sprintf("%s read_errors=%d", detail, report.Summary.ReadErrors)
	}
	if len(vaultWarnings) > 0 {
		detail = fmt.Sprintf("%s; %s", detail, strings.Join(vaultWarnings, "; "))
	}
	if draftErr != nil {
		detail = fmt.Sprintf("%s; drafts_err=%s", detail, logger.RedactSecrets(draftErr.Error()))
	}

	if actionableIssues > 0 || len(vaultWarnings) > 0 || draftErr != nil {
		return sdk.HealthReport{
			Name:       doctorCheckKBHealth,
			Kind:       doctorKindKnowledge,
			State:      sdk.HealthWarning,
			Detail:     detail,
			ActionHint: kbLintHint,
		}
	}

	return sdk.HealthReport{
		Name:   doctorCheckKBHealth,
		Kind:   doctorKindKnowledge,
		State:  sdk.HealthHealthy,
		Detail: detail,
	}
}
