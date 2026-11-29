package cli

import (
	"github.com/spf13/cobra"

	"github.com/double12gzh/xtwin/internal/store"
	"github.com/double12gzh/xtwin/pkg/logger"
	"github.com/double12gzh/xtwin/pkg/response"
)

func (a *app) newTaskCmd() *cobra.Command {
	taskCmd := &cobra.Command{
		Use:   "task",
		Short: "Manage local SQLite source-of-truth tasks and concurrency resource slots",
	}

	var listLimit int
	listCmd := &cobra.Command{
		Use:   "list",
		Short: "List tracked workspace tasks",
		RunE: func(cmd *cobra.Command, _ []string) error {
			ctx := cmd.Context()
			deps, err := a.loadRuntime(ctx)
			if err != nil {
				return err
			}
			defer deps.close()

			items, err := deps.store.ListTasks(ctx, listLimit)
			if err != nil {
				return err
			}
			return response.OK(ctx, map[string]any{
				"count": len(items),
				"tasks": items,
			})
		},
	}
	listCmd.Flags().IntVar(&listLimit, "limit", 50, "Maximum number of tasks to return")

	var (
		title  string
		agent  string
		status string
	)
	createCmd := &cobra.Command{
		Use:   "create",
		Short: "Create a new task using the workspace's configured task_id_prefix",
		RunE: func(cmd *cobra.Command, _ []string) error {
			ctx := cmd.Context()
			deps, err := a.loadRuntime(ctx)
			if err != nil {
				return err
			}
			defer deps.close()

			if agent == "" {
				agent = deps.cfg.Roles.Default
			}
			task, err := deps.store.CreateTask(ctx, title, agent, status, "cli", "", logger.RequestIDFromContext(ctx))
			if err != nil {
				return err
			}
			_ = deps.store.RecordAudit(ctx, store.AuditEntry{
				RequestID: logger.RequestIDFromContext(ctx),
				Actor:     "cli",
				Action:    "task.create",
				Target:    task.ID,
				Status:    "ok",
				Summary:   task.Title,
			})
			return response.OK(ctx, map[string]any{"task": task})
		},
	}
	createCmd.Flags().StringVar(&title, "title", "", "Task title")
	createCmd.Flags().StringVar(&agent, "agent", "", "Target agent (defaults to roles.default)")
	createCmd.Flags().StringVar(&status, "status", "open", "Initial task status")
	_ = createCmd.MarkFlagRequired("title")

	var (
		slotResource string
		slotHolder   string
		slotAgent    string
		slotStage    string
	)
	acqCmd := &cobra.Command{
		Use:   "slot-acquire",
		Short: "Acquire an exclusive concurrency lock for a resource",
		RunE: func(cmd *cobra.Command, _ []string) error {
			ctx := cmd.Context()
			deps, err := a.loadRuntime(ctx)
			if err != nil {
				return err
			}
			defer deps.close()

			if err := deps.store.AcquireSlot(ctx, slotResource, slotHolder, slotAgent, slotStage); err != nil {
				return err
			}
			return response.OK(ctx, map[string]any{
				"resource": slotResource,
				"holder":   slotHolder,
				"locked":   true,
			})
		},
	}
	acqCmd.Flags().StringVar(&slotResource, "resource", "", "Resource identifier (e.g. repo name)")
	acqCmd.Flags().StringVar(&slotHolder, "holder", "", "Lock holder task/subtask ID")
	acqCmd.Flags().StringVar(&slotAgent, "agent", "", "Agent acquiring the lock")
	acqCmd.Flags().StringVar(&slotStage, "stage", "work", "Execution stage label")
	_ = acqCmd.MarkFlagRequired("resource")
	_ = acqCmd.MarkFlagRequired("holder")

	var (
		relResource string
		relHolder   string
	)
	relCmd := &cobra.Command{
		Use:   "slot-release",
		Short: "Release a resource concurrency lock held by holder",
		RunE: func(cmd *cobra.Command, _ []string) error {
			ctx := cmd.Context()
			deps, err := a.loadRuntime(ctx)
			if err != nil {
				return err
			}
			defer deps.close()

			if err := deps.store.ReleaseSlot(ctx, relResource, relHolder); err != nil {
				return err
			}
			return response.OK(ctx, map[string]any{
				"resource": relResource,
				"holder":   relHolder,
				"locked":   false,
			})
		},
	}
	relCmd.Flags().StringVar(&relResource, "resource", "", "Resource identifier")
	relCmd.Flags().StringVar(&relHolder, "holder", "", "Lock holder task/subtask ID")
	_ = relCmd.MarkFlagRequired("resource")
	_ = relCmd.MarkFlagRequired("holder")

	taskCmd.AddCommand(listCmd, createCmd, acqCmd, relCmd)
	return taskCmd
}
