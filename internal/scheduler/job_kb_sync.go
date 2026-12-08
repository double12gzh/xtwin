package scheduler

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
	// JobKBVaultSync is the registered name of the 0-Token incremental knowledge vault sync job.
	JobKBVaultSync = "kb_vault_sync"

	// Keep <= 60m so sync_cursors["job:kb_vault_sync"] does not trip doctor's >60m freshness check.
	defaultKBVaultSyncEvery = 5 * time.Minute
)

// KBVaultSyncStore defines the persistence contract required by KBVaultSyncJob.
type KBVaultSyncStore interface {
	store.KnowledgeStore
	store.CursorStore
}

// KBVaultSyncJob runs 0-Token incremental knowledge vault synchronization across configured vaults.
type KBVaultSyncJob struct {
	cfg      *config.Config
	store    KBVaultSyncStore
	interval time.Duration
}

// NewKBVaultSyncJob builds the 0-Token incremental knowledge vault sync job.
func NewKBVaultSyncJob(cfg *config.Config, st KBVaultSyncStore) *KBVaultSyncJob {
	if store.IsNil(st) {
		st = nil
	}
	return &KBVaultSyncJob{
		cfg:      cfg,
		store:    st,
		interval: defaultKBVaultSyncEvery,
	}
}

// Name returns "kb_vault_sync".
func (j *KBVaultSyncJob) Name() string { return JobKBVaultSync }

// Interval returns the polling period (<= 60m to preserve sync_freshness).
func (j *KBVaultSyncJob) Interval() time.Duration { return j.interval }

// Run incrementally syncs all configured local and git vaults (or no-ops cleanly when knowledge.enabled is false).
func (j *KBVaultSyncJob) Run(ctx context.Context, dryRun bool) (sdk.JobResult, error) {
	if j.cfg == nil || !j.cfg.Knowledge.Enabled {
		return sdk.JobResult{Summary: "knowledge engine disabled; skipped"}, nil
	}
	if j.store == nil {
		return sdk.JobResult{Summary: "store not configured"}, nil
	}
	vaults, _, err := knowledge.BuildVaults(
		j.cfg.Knowledge,
		knowledge.WithGitStore(j.store),
		knowledge.WithGitDataDir(j.cfg.Workspace.DataDir),
	)
	if err != nil {
		return sdk.JobResult{}, err
	}
	if len(vaults) == 0 {
		return sdk.JobResult{Summary: "no knowledge vaults configured"}, nil
	}

	if dryRun {
		return j.previewDryRun(ctx, vaults)
	}

	syncer := knowledge.NewConfiguredSyncer(j.store, j.cfg.Knowledge)
	res := sdk.JobResult{}
	var totalIndexed, totalSkipped, totalDeleted, failedVaults int
	var failedMsgs []string
	for _, v := range vaults {
		stats, syncErr := syncer.SyncVault(ctx, v, false)
		if syncErr != nil {
			failedVaults++
			redactedErr := logger.RedactSecrets(syncErr.Error())
			failedMsgs = append(failedMsgs, fmt.Sprintf("%s: %s", v.ID(), redactedErr))
			res.Alerts = append(res.Alerts, sdk.AlertNotice{
				Key:      "kb_vault_sync:" + v.ID(),
				Severity: sdk.HealthWarning,
				Title:    fmt.Sprintf("KB vault %s sync failed", v.ID()),
				Body:     redactedErr,
			})
			continue
		}
		res.Checked += stats.Scanned
		res.Changed += stats.Indexed + stats.Deleted
		totalIndexed += stats.Indexed
		totalSkipped += stats.Skipped
		totalDeleted += stats.Deleted
	}
	res.Summary = fmt.Sprintf(
		"synced %d vault(s): scanned=%d indexed=%d skipped=%d deleted=%d",
		len(vaults), res.Checked, totalIndexed, totalSkipped, totalDeleted,
	)
	if failedVaults > 0 {
		res.Summary = fmt.Sprintf("%s failed=%d", res.Summary, failedVaults)
	}
	if len(vaults) > 0 && failedVaults == len(vaults) {
		return res, fmt.Errorf("all %d knowledge vault(s) failed to sync: %s", failedVaults, strings.Join(failedMsgs, "; "))
	}
	return res, nil
}

func (j *KBVaultSyncJob) previewDryRun(ctx context.Context, vaults []knowledge.VaultProvider) (sdk.JobResult, error) {
	res := sdk.JobResult{}
	for _, v := range vaults {
		existing, err := j.store.ListKBNotes(ctx, v.ID())
		if err != nil {
			return sdk.JobResult{}, err
		}
		existingMap := make(map[string]store.KBNote, len(existing))
		for _, n := range existing {
			existingMap[n.RelPath] = n
		}
		files, err := v.ListFiles(ctx)
		if err != nil {
			return sdk.JobResult{}, err
		}
		seen := make(map[string]struct{}, len(files))
		for _, vf := range files {
			if knowledge.IsCatalogIndexPath(vf.RelPath) {
				continue
			}
			res.Checked++
			seen[vf.RelPath] = struct{}{}
			prev, ok := existingMap[vf.RelPath]
			if !ok || prev.FileModTimeNS != vf.ModTimeNS || (vf.ContentSHA256 != "" && prev.ContentSHA256 != vf.ContentSHA256) {
				res.Changed++
			}
		}
		for relPath := range existingMap {
			if _, ok := seen[relPath]; !ok {
				res.Changed++
			}
		}
	}
	res.Summary = fmt.Sprintf("dry-run: checked %d vault(s), %d file(s), %d pending change(s)", len(vaults), res.Checked, res.Changed)
	return res, nil
}
