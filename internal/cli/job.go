package cli

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"strings"
	"time"

	"github.com/spf13/cobra"

	"github.com/double12gzh/xtwin/internal/kernel"
	"github.com/double12gzh/xtwin/internal/scheduler"
	"github.com/double12gzh/xtwin/internal/store"
	"github.com/double12gzh/xtwin/pkg/errcode"
	"github.com/double12gzh/xtwin/pkg/logger"
	"github.com/double12gzh/xtwin/pkg/response"
	"github.com/double12gzh/xtwin/pkg/sdk"
)

func buildScheduler(deps *runtimeDeps, eng *kernel.Engine) *scheduler.Runner {
	if deps == nil || deps.Container == nil {
		return nil
	}
	return deps.Container.BuildScheduler(eng)
}

func (a *app) newJobCmd() *cobra.Command {
	jobCmd := &cobra.Command{
		Use:   "job",
		Short: "Inspect and run 0-Token background jobs (reconciler, watcher, watchdog, and SDK jobs)",
	}

	jobCmd.AddCommand(&cobra.Command{
		Use:   "list",
		Short: "List all registered 0-Token background jobs and intervals",
		RunE: func(cmd *cobra.Command, _ []string) error {
			ctx := cmd.Context()
			deps, err := a.loadRuntime(ctx)
			if err != nil {
				return err
			}
			defer deps.close()

			runner := buildScheduler(deps, nil)
			items := runner.List()
			return response.OK(ctx, map[string]any{
				"scheduler_enabled": deps.cfg.Scheduler.Enabled,
				"count":             len(items),
				"jobs":              items,
			})
		},
	})

	var dryRun bool
	runCmd := &cobra.Command{
		Use:   "run <job_name>",
		Short: "Run one 0-Token background job immediately (supports --dry-run)",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			ctx := cmd.Context()
			deps, err := a.loadRuntime(ctx)
			if err != nil {
				return err
			}
			defer deps.close()

			eng := deps.newEngine()
			runner := buildScheduler(deps, eng)
			res, err := runner.RunOnce(ctx, args[0], dryRun)
			if err != nil {
				return err
			}
			return response.OK(ctx, map[string]any{"result": res})
		},
	}
	runCmd.Flags().BoolVar(&dryRun, "dry-run", false, "Preview job behavior without mutating state or sending notifications")

	var (
		schedAt          string
		schedExpiresAt   string
		schedAgent       string
		schedPrompt      string
		schedKind        string
		schedChannel     string
		schedThreadID    string
		schedCardRef     string
		schedPostAfter   string
		schedPayloadJSON string
		schedPayloadFile string
		schedIdemKey     string
		schedActor       string
		schedListStatus  string
		schedListLimit   int
		cancelActor      string
		cancelReason     string
		cancelFlipCard   bool
	)
	scheduleCmd := &cobra.Command{
		Use:   "schedule",
		Short: "Schedule a one-shot future agent action (and optional delayed post-check)",
		RunE: func(cmd *cobra.Command, _ []string) error {
			ctx := cmd.Context()
			deps, err := a.loadRuntime(ctx)
			if err != nil {
				return err
			}
			defer deps.close()

			runAt, err := store.ParseScheduleTime(schedAt, time.Now().UTC())
			if err != nil {
				return err
			}
			expiresAtStr := ""
			if rawExp := strings.TrimSpace(schedExpiresAt); rawExp != "" {
				expTime, expErr := store.ParseScheduleTime(rawExp, time.Now().UTC())
				if expErr != nil {
					return expErr
				}
				if !expTime.After(runAt) {
					return errcode.ErrParamInvalid.WithMsg("--expires-at must be strictly after --at")
				}
				expiresAtStr = expTime.Format(time.RFC3339)
			}
			agentName := strings.TrimSpace(schedAgent)
			if agentName == "" {
				agentName = deps.cfg.Roles.Default
			}
			if resolvedAgent, _, ok := deps.newEngine().Router().ResolveAgent(agentName); ok {
				agentName = resolvedAgent
			} else {
				return errcode.ErrParamInvalid.WithMsg(fmt.Sprintf("unknown target agent %q", agentName))
			}
			if strings.TrimSpace(schedPrompt) == "" {
				return errcode.ErrParamMissing.WithMsg("--prompt is required")
			}
			postDelaySec := 0
			if rawAfter := strings.TrimSpace(schedPostAfter); rawAfter != "" {
				dur, dErr := time.ParseDuration(strings.TrimPrefix(rawAfter, "+"))
				if dErr != nil || dur <= 0 {
					return errcode.ErrParamInvalid.WithMsg(fmt.Sprintf("invalid --post-check-after duration %q (expected e.g. 5m)", schedPostAfter))
				}
				postDelaySec = int(dur.Seconds())
			}

			payloadJSON, err := readOptionalJSONArg(schedPayloadJSON, schedPayloadFile, "--payload-json", "--payload-file")
			if err != nil {
				return err
			}
			idemKey := strings.TrimSpace(schedIdemKey)
			alreadyExists := false
			if idemKey != "" {
				if execStore, ok := deps.store.(store.ScheduledActionExecutionStore); ok && !store.IsNil(execStore) {
					_, alreadyExists, _ = execStore.GetScheduledActionByIdempotencyKey(ctx, idemKey)
				}
			}

			created, err := deps.store.CreateScheduledAction(ctx, store.ScheduledAction{
				Kind:              schedKind,
				TargetAgent:       agentName,
				Channel:           schedChannel,
				ThreadID:          schedThreadID,
				Prompt:            schedPrompt,
				PayloadJSON:       payloadJSON,
				IdempotencyKey:    idemKey,
				RunAt:             runAt.Format(time.RFC3339),
				ExpiresAt:         expiresAtStr,
				PostCheckDelaySec: postDelaySec,
				CardRef:           schedCardRef,
				CreatedBy:         schedActor,
			})
			if err != nil {
				return err
			}
			if !alreadyExists {
				_ = deps.store.RecordAudit(ctx, store.AuditEntry{
					RequestID: logger.RequestIDFromContext(ctx),
					Actor:     schedActor,
					Action:    "job.schedule",
					Target:    created.ID,
					Status:    "ok",
					Summary:   fmt.Sprintf("scheduled %s for %s at %s", created.Kind, created.TargetAgent, created.RunAt),
				})
			}
			return response.OK(ctx, map[string]any{"action": created, "reused": alreadyExists})
		},
	}
	scheduleCmd.Flags().StringVar(&schedAt, "at", "", "Execution time: +15m, +2h, HH:MM, or RFC3339")
	scheduleCmd.Flags().StringVar(&schedExpiresAt, "expires-at", "", "Optional expiration fence (+1h, HH:MM, or RFC3339; must follow --at)")
	scheduleCmd.Flags().StringVar(&schedAgent, "agent", "", "Target agent name (defaults to workspace default role)")
	scheduleCmd.Flags().StringVar(&schedPrompt, "prompt", "", "Instruction prompt to dispatch at run_at")
	scheduleCmd.Flags().StringVar(&schedKind, "kind", "agent_dispatch", "Scheduled action kind")
	scheduleCmd.Flags().StringVar(&schedChannel, "channel", "", "Optional channel name for replies / card updates")
	scheduleCmd.Flags().StringVar(&schedThreadID, "thread", "", "Optional channel thread/chat ID")
	scheduleCmd.Flags().StringVar(&schedCardRef, "card-ref", "", "Optional progress/interactive card ref to flip on post-check or cancel")
	scheduleCmd.Flags().StringVar(&schedPostAfter, "post-check-after", "", "Optional delayed read-only post-verification delay (e.g. 5m)")
	scheduleCmd.Flags().StringVar(&schedPayloadJSON, "payload-json", "", "Optional frozen JSON payload (SHA-256 fingerprint auto-computed)")
	scheduleCmd.Flags().StringVar(&schedPayloadFile, "payload-file", "", "Optional JSON file path for frozen payload")
	scheduleCmd.Flags().StringVar(&schedIdemKey, "idempotency-key", "", "Optional idempotency key for deduplicating scheduled actions")
	scheduleCmd.Flags().StringVar(&schedActor, "actor", "cli-operator", "Operator ID recorded in audit logs")
	_ = scheduleCmd.MarkFlagRequired("at")
	_ = scheduleCmd.MarkFlagRequired("prompt")

	scheduledCmd := &cobra.Command{
		Use:   "scheduled",
		Short: "List one-shot scheduled actions",
		RunE: func(cmd *cobra.Command, _ []string) error {
			ctx := cmd.Context()
			deps, err := a.loadRuntime(ctx)
			if err != nil {
				return err
			}
			defer deps.close()

			items, err := deps.store.ListScheduledActions(ctx, schedListStatus, schedListLimit)
			if err != nil {
				return err
			}
			return response.OK(ctx, map[string]any{
				"count": len(items),
				"items": items,
			})
		},
	}
	scheduledCmd.Flags().StringVar(&schedListStatus, "status", "", "Optional status filter: pending | consumed | cancelled | failed")
	scheduledCmd.Flags().IntVar(&schedListLimit, "limit", 50, "Maximum number of scheduled actions to list")

	cancelCmd := &cobra.Command{
		Use:   "cancel <SCH-ID>",
		Short: "Cancel a pending one-shot scheduled action before execution",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			ctx := cmd.Context()
			deps, err := a.loadRuntime(ctx)
			if err != nil {
				return err
			}
			defer deps.close()

			cancelled, err := deps.store.CancelScheduledAction(ctx, args[0], cancelActor)
			if err != nil {
				return err
			}
			cardFlipped, flipErr := maybeFlipCancelledActionCard(ctx, deps, cancelled, cancelFlipCard, cancelReason)
			_ = deps.store.RecordAudit(ctx, store.AuditEntry{
				RequestID: logger.RequestIDFromContext(ctx),
				Actor:     cancelActor,
				Action:    "job.cancel_scheduled",
				Target:    cancelled.ID,
				Status:    "ok",
				Summary:   "cancelled pending scheduled action via CLI",
			})
			resp := map[string]any{
				"action":       cancelled,
				"card_flipped": cardFlipped,
			}
			if flipErr != "" {
				resp["card_flip_error"] = flipErr
			}
			return response.OK(ctx, resp)
		},
	}
	cancelCmd.Flags().StringVar(&cancelActor, "actor", "cli-operator", "Operator ID recorded in audit logs")
	cancelCmd.Flags().StringVar(&cancelReason, "reason", "", "Optional cancellation reason written to linked card")
	cancelCmd.Flags().BoolVar(&cancelFlipCard, "flip-card", true, "Update linked card_ref to terminal error status when cancelling")

	jobCmd.AddCommand(
		runCmd,
		scheduleCmd,
		scheduledCmd,
		a.newJobGetCmd(),
		a.newJobExecuteCmd(),
		a.newJobRecordResultCmd(),
		a.newJobPostCheckCmd(),
		cancelCmd,
	)
	return jobCmd
}

func readOptionalJSONArg(inlineJSON, filePath, inlineFlag, fileFlag string) (string, error) {
	hasInline := strings.TrimSpace(inlineJSON) != ""
	hasFile := strings.TrimSpace(filePath) != ""
	if hasInline && hasFile {
		return "", errcode.ErrParamInvalid.WithMsg(fmt.Sprintf("cannot specify both %s and %s", inlineFlag, fileFlag))
	}
	if !hasInline && !hasFile {
		return "{}", nil
	}
	raw := inlineJSON
	if hasFile {
		bytes, err := os.ReadFile(strings.TrimSpace(filePath)) // #nosec G304 -- explicit operator CLI input path
		if err != nil {
			return "", errcode.ErrParamInvalid.WithMsg(fmt.Sprintf("failed reading %s: %v", fileFlag, err)).Wrap(err)
		}
		raw = string(bytes)
	}
	trimmed := strings.TrimSpace(raw)
	if !json.Valid([]byte(trimmed)) {
		return "", errcode.ErrParamInvalid.WithMsg(fmt.Sprintf("%s must contain valid JSON", inlineFlag))
	}
	return trimmed, nil
}

const defaultCardChannel = "dingtalk"

func maybeFlipCancelledActionCard(ctx context.Context, deps *runtimeDeps, cancelled store.ScheduledAction, flipCard bool, reason string) (bool, string) {
	if !flipCard || strings.TrimSpace(cancelled.CardRef) == "" {
		return false, ""
	}
	chName := strings.ToLower(strings.TrimSpace(cancelled.Channel))
	if chName == "" {
		chName = defaultCardChannel
	}
	var (
		surfaceID string
		title     = fmt.Sprintf("Scheduled action %s cancelled", cancelled.ID)
	)
	if csStore, ok := deps.store.(store.CardSessionStore); ok && !store.IsNil(csStore) {
		if sess, found, _ := csStore.GetCardSessionByCardID(ctx, chName, cancelled.CardRef); found {
			surfaceID = sess.SurfaceID
			if strings.TrimSpace(sess.Title) != "" {
				title = sess.Title
			}
		}
	}
	body := fmt.Sprintf("Scheduled action `%s` (`%s`) has been cancelled before execution.", cancelled.ID, cancelled.TargetAgent)
	if cleanReason := strings.TrimSpace(reason); cleanReason != "" {
		body += "\n\nReason: " + cleanReason
	}
	cardCh, chErr := findCardLifecycleChannel(deps, chName)
	if chErr != nil {
		return false, chErr.Error()
	}
	if updErr := cardCh.UpdateStatusCard(ctx, cancelled.CardRef, sdk.StatusCardSpec{
		CardID:    cancelled.CardRef,
		SurfaceID: surfaceID,
		Title:     title,
		Body:      body,
		Status:    "error",
	}); updErr != nil {
		return false, updErr.Error()
	}
	if csStore, ok := deps.store.(store.CardSessionStore); ok && !store.IsNil(csStore) {
		_, _, _ = csStore.UpdateCardSessionStatus(ctx, chName, cancelled.CardRef, "cancelled", title, "")
	}
	return true, ""
}

func (a *app) newJobGetCmd() *cobra.Command {
	return &cobra.Command{
		Use:   "get <SCH-ID>",
		Short: "Inspect a single scheduled action, its frozen payload hash, and execution receipt",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			ctx := cmd.Context()
			deps, err := a.loadRuntime(ctx)
			if err != nil {
				return err
			}
			defer deps.close()

			act, err := deps.store.GetScheduledAction(ctx, args[0])
			if err != nil {
				return err
			}
			return response.OK(ctx, map[string]any{"action": act})
		},
	}
}

func (a *app) newJobExecuteCmd() *cobra.Command {
	var (
		expectedSHA       string
		claimOnly         bool
		allowTimerClaimed bool
		actor             string
	)
	cmd := &cobra.Command{
		Use:   "execute <SCH-ID>",
		Short: "Atomically claim (and optionally dispatch) a pending scheduled action at-most-once",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			ctx := cmd.Context()
			deps, err := a.loadRuntime(ctx)
			if err != nil {
				return err
			}
			defer deps.close()

			execStore, ok := deps.store.(store.ScheduledActionExecutionStore)
			if !ok || store.IsNil(execStore) {
				return errcode.ErrInternal.WithMsg("store does not support scheduled action execution")
			}
			id := strings.TrimSpace(args[0])
			wantSHA := strings.ToLower(strings.TrimSpace(expectedSHA))
			if wantSHA != "" {
				existing, gErr := deps.store.GetScheduledAction(ctx, id)
				if gErr != nil {
					return gErr
				}
				if !strings.EqualFold(existing.PayloadSHA256, wantSHA) {
					return errcode.ErrFingerprintMismatch.WithMsg(fmt.Sprintf("scheduled action %s payload_sha256 %s != expected %s", id, existing.PayloadSHA256, wantSHA))
				}
			}
			claimed, claimErr := execStore.ClaimScheduledActionForExecution(ctx, id, time.Now().UTC(), allowTimerClaimed)
			if claimErr != nil {
				return claimErr
			}
			if wantSHA != "" && !strings.EqualFold(claimed.PayloadSHA256, wantSHA) {
				return errcode.ErrFingerprintMismatch.WithMsg(fmt.Sprintf("scheduled action %s payload_sha256 changed before claim", id))
			}

			if claimOnly {
				_ = deps.store.RecordAudit(ctx, store.AuditEntry{
					RequestID: logger.RequestIDFromContext(ctx),
					Actor:     actor,
					Action:    "job.claim_scheduled",
					Target:    claimed.ID,
					Status:    "ok",
					Summary:   fmt.Sprintf("claimed frozen scheduled action (%s)", claimed.PayloadSHA256),
				})
				return response.OK(ctx, map[string]any{
					"claimed":  true,
					"executed": false,
					"action":   claimed,
				})
			}

			text := strings.TrimSpace(claimed.Prompt)
			if deps.cfg != nil {
				if ag, ok := deps.cfg.Agents[claimed.TargetAgent]; ok && strings.TrimSpace(ag.RoutePrefix) != "" && !strings.HasPrefix(text, strings.TrimSpace(ag.RoutePrefix)) {
					text = strings.TrimSpace(ag.RoutePrefix) + " " + text
				}
			}
			chVal := strings.TrimSpace(claimed.Channel)
			if chVal == "" {
				chVal = "scheduler"
			}
			actorID := strings.TrimSpace(actor)
			if actorID == "" {
				actorID = strings.TrimSpace(claimed.CreatedBy)
			}
			if actorID == "" {
				actorID = "scheduler"
			}
			ev := sdk.Event{
				ID:        "sch:" + claimed.ID,
				RequestID: logger.NewRequestID("sch"),
				Channel:   chVal,
				ThreadID:  claimed.ThreadID,
				ActorID:   actorID,
				Kind:      "trigger",
				Text:      text,
				Timestamp: time.Now().UTC(),
				Metadata: map[string]string{
					"scheduled_action_id": claimed.ID,
					"target_agent":        claimed.TargetAgent,
					"payload_json":        claimed.PayloadJSON,
					"payload_sha256":      claimed.PayloadSHA256,
				},
			}
			_, dispErr := deps.newEngine().HandleEvent(ctx, ev)
			if dispErr != nil {
				errPayload, _ := json.Marshal(map[string]any{"ok": false, "error": logger.RedactSecrets(dispErr.Error())})
				_, _ = execStore.RecordScheduledActionResult(ctx, claimed.ID, store.ScheduledActionStatusFailed, string(errPayload))
				_ = deps.store.RecordAudit(ctx, store.AuditEntry{
					RequestID: logger.RequestIDFromContext(ctx),
					Actor:     actor,
					Action:    "job.execute_scheduled",
					Target:    claimed.ID,
					Status:    "error",
					Summary:   logger.RedactSecrets(dispErr.Error()),
				})
				return dispErr
			}

			okPayload, _ := json.Marshal(map[string]any{"ok": true, "dispatched": true})
			updated, recErr := execStore.RecordScheduledActionResult(ctx, claimed.ID, store.ScheduledActionStatusConsumed, string(okPayload))
			if recErr != nil {
				updated = claimed
			}
			_ = deps.store.RecordAudit(ctx, store.AuditEntry{
				RequestID: logger.RequestIDFromContext(ctx),
				Actor:     actor,
				Action:    "job.execute_scheduled",
				Target:    claimed.ID,
				Status:    "ok",
				Summary:   fmt.Sprintf("executed scheduled action for %s", claimed.TargetAgent),
			})
			return response.OK(ctx, map[string]any{
				"claimed":  true,
				"executed": true,
				"action":   updated,
			})
		},
	}
	cmd.Flags().StringVar(&expectedSHA, "expected-sha256", "", "Optional expected payload_sha256 fingerprint verified before claiming")
	cmd.Flags().BoolVar(&claimOnly, "claim-only", false, "Atomically claim the frozen plan and return payload without running engine dispatch")
	cmd.Flags().BoolVar(&allowTimerClaimed, "allow-timer-claimed", false, "Allow claiming a scheduler-woken consumed action once while result_json is still empty")
	cmd.Flags().StringVar(&actor, "actor", "cli-operator", "Operator ID recorded in audit logs")
	return cmd
}

func (a *app) newJobRecordResultCmd() *cobra.Command {
	var (
		status     string
		resultJSON string
		resultFile string
		actor      string
	)
	cmd := &cobra.Command{
		Use:   "record-result <SCH-ID>",
		Short: "Persist a JSON execution receipt and final status on a consumed scheduled action",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			ctx := cmd.Context()
			deps, err := a.loadRuntime(ctx)
			if err != nil {
				return err
			}
			defer deps.close()

			execStore, ok := deps.store.(store.ScheduledActionExecutionStore)
			if !ok || store.IsNil(execStore) {
				return errcode.ErrInternal.WithMsg("store does not support scheduled action result recording")
			}
			payload, err := readOptionalJSONArg(resultJSON, resultFile, "--result-json", "--result-file")
			if err != nil {
				return err
			}
			updated, err := execStore.RecordScheduledActionResult(ctx, args[0], status, payload)
			if err != nil {
				return err
			}
			_ = deps.store.RecordAudit(ctx, store.AuditEntry{
				RequestID: logger.RequestIDFromContext(ctx),
				Actor:     actor,
				Action:    "job.record_result",
				Target:    updated.ID,
				Status:    updated.Status,
				Summary:   fmt.Sprintf("recorded scheduled action execution result (%s)", updated.Status),
			})
			return response.OK(ctx, map[string]any{"action": updated})
		},
	}
	cmd.Flags().StringVar(&status, "status", store.ScheduledActionStatusConsumed, "Result status: consumed | ok | failed")
	cmd.Flags().StringVar(&resultJSON, "result-json", "", "JSON receipt payload")
	cmd.Flags().StringVar(&resultFile, "result-file", "", "Path to JSON receipt file")
	cmd.Flags().StringVar(&actor, "actor", "cli-operator", "Operator ID recorded in audit logs")
	return cmd
}
