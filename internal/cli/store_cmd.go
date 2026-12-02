package cli

import (
	"fmt"
	"strings"

	"github.com/spf13/cobra"

	"github.com/double12gzh/xtwin/internal/config"
	"github.com/double12gzh/xtwin/internal/store"
	"github.com/double12gzh/xtwin/pkg/errcode"
	"github.com/double12gzh/xtwin/pkg/logger"
	"github.com/double12gzh/xtwin/pkg/response"
)

func (a *app) newStoreCmd() *cobra.Command {
	var actor string
	storeCmd := &cobra.Command{
		Use:   "store",
		Short: "Online SQLite backup, integrity-checked restore, and storage maintenance",
	}
	storeCmd.PersistentFlags().StringVar(&actor, "actor", "cli-operator", "Operator ID recorded in audit logs")

	var (
		destDir string
		keep    int
	)
	backupCmd := &cobra.Command{
		Use:   "backup",
		Short: "Create an online VACUUM INTO SQLite backup (0600, integrity-verified) and prune old snapshots",
		RunE: func(cmd *cobra.Command, _ []string) error {
			ctx := cmd.Context()
			cfg, err := config.Load(a.workspaceDir, a.configPath)
			if err != nil {
				return err
			}
			if strings.EqualFold(strings.TrimSpace(cfg.Store.Driver), config.StoreDriverPostgres) {
				return errcode.ErrConfigInvalid.
					WithMsg("local store backup is only supported for SQLite workspaces").
					WithHint("use pg_dump / pg_restore for PostgreSQL workspaces")
			}

			st, err := store.Open(ctx, cfg.Workspace.DataDir, cfg.Workspace.TaskIDPrefix, cfg.Gate.Mode, cfg.Executor.Type)
			if err != nil {
				return err
			}
			defer func() { _ = st.Close() }()

			res, err := st.Backup(ctx, destDir, keep)
			if err != nil {
				return err
			}
			_ = st.RecordAudit(ctx, store.AuditEntry{
				RequestID: logger.RequestIDFromContext(ctx),
				Actor:     actor,
				Action:    "store.backup",
				Target:    res.BackupPath,
				Status:    "ok",
				Summary:   fmt.Sprintf("created verified sqlite backup (%d bytes, kept=%d)", res.SizeBytes, res.Kept),
			})
			return response.OK(ctx, map[string]any{
				"backup": res,
			})
		},
	}
	backupCmd.Flags().StringVar(&destDir, "dir", "", "Destination directory for backup files (defaults to <data_dir>/backups)")
	backupCmd.Flags().IntVar(&keep, "keep", 14, "Maximum number of xtwin-backup-*.db files to retain")

	restoreCmd := &cobra.Command{
		Use:   "restore <backup-file>",
		Short: "Validate and atomically restore a SQLite backup file into the workspace store",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			ctx := cmd.Context()
			cfg, err := config.Load(a.workspaceDir, a.configPath)
			if err != nil {
				return err
			}
			if strings.EqualFold(strings.TrimSpace(cfg.Store.Driver), config.StoreDriverPostgres) {
				return errcode.ErrConfigInvalid.
					WithMsg("local store restore is only supported for SQLite workspaces").
					WithHint("use pg_dump / pg_restore for PostgreSQL workspaces")
			}

			restoredPath, err := store.RestoreSQLiteDatabaseFile(ctx, cfg.Workspace.DataDir, args[0])
			if err != nil {
				return err
			}

			st, err := store.Open(ctx, cfg.Workspace.DataDir, cfg.Workspace.TaskIDPrefix, cfg.Gate.Mode, cfg.Executor.Type)
			if err != nil {
				return err
			}
			defer func() { _ = st.Close() }()

			if err := st.VerifyIntegrity(ctx); err != nil {
				return err
			}
			_ = st.RecordAudit(ctx, store.AuditEntry{
				RequestID: logger.RequestIDFromContext(ctx),
				Actor:     actor,
				Action:    "store.restore",
				Target:    restoredPath,
				Status:    "ok",
				Summary:   fmt.Sprintf("restored sqlite store from %s", args[0]),
			})
			return response.OK(ctx, map[string]any{
				"restored_path": restoredPath,
				"source":        args[0],
			})
		},
	}

	storeCmd.AddCommand(backupCmd, restoreCmd)
	return storeCmd
}
