package scheduler

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"time"

	"go.uber.org/zap"

	"github.com/double12gzh/xtwin/internal/config"
	"github.com/double12gzh/xtwin/internal/store"
	"github.com/double12gzh/xtwin/pkg/logger"
	"github.com/double12gzh/xtwin/pkg/sdk"
)

// TrackerEventSink handles canonical events emitted by TrackerWatcherJob.
type TrackerEventSink func(ctx context.Context, ev sdk.Event) error

// WatcherStore defines the persistence contract required by TrackerWatcherJob.
type WatcherStore interface {
	store.CursorStore
	store.AuditStore
}

// TrackerWatcherJob polls WatchableTrackers (e.g. Feishu Base) and emits deduplicated events.
type TrackerWatcherJob struct {
	cfg      *config.Config
	store    WatcherStore
	trackers []sdk.WatchableTracker
	sink     TrackerEventSink
	interval time.Duration
}

// NewTrackerWatcherJob constructs a generic 0-Token tracker polling job.
func NewTrackerWatcherJob(cfg *config.Config, st WatcherStore, trackers []sdk.WatchableTracker, sink TrackerEventSink) *TrackerWatcherJob {
	if store.IsNil(st) {
		st = nil
	}
	return &TrackerWatcherJob{
		cfg:      cfg,
		store:    st,
		trackers: trackers,
		sink:     sink,
		interval: config.ParseDurationOr(cfg.Scheduler.TrackerWatchInterval, 2*time.Minute),
	}
}

// Name returns "tracker_watcher".
func (j *TrackerWatcherJob) Name() string { return "tracker_watcher" }

// Interval returns the polling period.
func (j *TrackerWatcherJob) Interval() time.Duration { return j.interval }

// Run polls all WatchableTrackers and emits new/updated matching rows, async completion reports,
// and external orchestrator failure alerts.
func (j *TrackerWatcherJob) Run(ctx context.Context, dryRun bool) (sdk.JobResult, error) {
	res := sdk.JobResult{}
	triggerSet := make(map[string]struct{})
	if j.cfg != nil && j.cfg.Trackers.FeishuBase != nil {
		for _, s := range j.cfg.Trackers.FeishuBase.TriggerStatuses {
			if trimmed := strings.TrimSpace(s); trimmed != "" {
				triggerSet[strings.ToLower(trimmed)] = struct{}{}
			}
		}
	}

	activeExternalIDs := collectActiveExternalIDs(ctx, j.store)
	for _, tr := range j.trackers {
		var (
			records []sdk.TrackerRecord
			err     error
		)
		if targeted, ok := tr.(sdk.TargetedWatchableTracker); ok {
			records, err = targeted.PollTrackedRecords(ctx, activeExternalIDs, 50)
		} else {
			records, err = tr.PollRecords(ctx, 50)
		}
		if err != nil {
			res.Alerts = append(res.Alerts, sdk.AlertNotice{
				Key:      "tracker_poll:" + tr.Name(),
				Severity: sdk.HealthWarning,
				Title:    fmt.Sprintf("Tracker %s poll failed", tr.Name()),
				Body:     logger.RedactSecrets(err.Error()),
			})
			continue
		}
		for _, rec := range records {
			res.Checked++
			taskID := strings.TrimSpace(nonEmptyStr(rec.TaskID, trackerFieldString(rec.Fields, "task_id")))
			externalID := strings.TrimSpace(nonEmptyStr(rec.ExternalID, trackerFieldString(rec.Fields, "external_id")))
			report := extractTrackerCompletionReport(rec)
			alert := extractTrackerAlertNotice(tr.Name(), rec, taskID, externalID)
			isCancelled := store.IsCancelledStatus(rec.Status)
			isProgress := isTrackerProgressRecord(rec)
			isAsync := report != nil || alert != nil || isCancelled || isProgress || externalID != "" || taskID != ""

			if !isAsync {
				if len(triggerSet) > 0 {
					if _, ok := triggerSet[strings.ToLower(strings.TrimSpace(rec.Status))]; !ok {
						continue
					}
				}
			} else if alert == nil && report == nil && !isCancelled && !isProgress {
				if isTrackerCompletionStatus(rec.Status) {
					report = &sdk.TrackerCompletionReport{
						Summary:     nonEmptyStr(trackerFieldString(rec.Fields, "summary"), rec.Title),
						DraftReply:  trackerFieldString(rec.Fields, "draft_reply"),
						AgentName:   trackerFieldString(rec.Fields, "agent_name"),
						ArtifactURL: rec.URL,
					}
				} else {
					continue
				}
			}

			recKey := nonEmptyStr(strings.TrimSpace(rec.RecordID), externalID, taskID)
			if recKey == "" {
				continue
			}
			cursorKey := fmt.Sprintf("tracker_row:%s:%s", tr.Name(), recKey)
			cursorVal := nonEmptyStr(strings.TrimSpace(rec.Hash), fmt.Sprintf("%s:%s", rec.Status, recKey))
			dedupKey := cursorKey + ":" + cursorVal
			if dryRun {
				res.Changed++
				continue
			}
			if j.store != nil {
				// Dedup key already embeds the state/content hash; keep a fixed cursorTime so unordered
				// SHA-256 hashes never reject legitimate status transitions when sorting lower.
				advanced, advErr := j.store.AdvanceCursor(ctx, dedupKey, "1", recKey)
				if advErr != nil || !advanced {
					continue
				}
			}
			res.Changed++

			if alert != nil {
				res.Alerts = append(res.Alerts, *alert)
				if j.store != nil {
					_ = j.store.RecordAudit(ctx, store.AuditEntry{
						RequestID: logger.RequestIDFromContext(ctx),
						Actor:     "tracker_watcher",
						Action:    "tracker.alert",
						Target:    nonEmptyStr(taskID, externalID, recKey),
						Status:    string(alert.Severity),
						Summary:   logger.RedactSecrets(alert.Title + ": " + alert.Body),
					})
				}
				if report == nil {
					continue
				}
			}

			if isCancelled || isProgress {
				if j.sink != nil {
					ev := buildTrackerStatusEvent(tr.Name(), cursorKey, cursorVal, rec, taskID, externalID)
					if sinkErr := j.sink(ctx, ev); sinkErr != nil {
						logger.Warn(ctx, "failed handling tracker status update",
							zap.String("tracker", tr.Name()),
							zap.String("record_id", recKey),
							zap.String("status", rec.Status),
							zap.String("error", logger.RedactSecrets(sinkErr.Error())),
						)
					}
				}
				continue
			}

			if report != nil {
				if j.sink != nil {
					ev := buildTrackerReportEvent(tr.Name(), cursorKey, cursorVal, rec, taskID, externalID, report)
					if sinkErr := j.sink(ctx, ev); sinkErr != nil {
						redacted := logger.RedactSecrets(sinkErr.Error())
						logger.Warn(ctx, "failed handling tracker completion report",
							zap.String("tracker", tr.Name()),
							zap.String("record_id", recKey),
							zap.String("error", redacted),
						)
						res.Alerts = append(res.Alerts, sdk.AlertNotice{
							Key:      fmt.Sprintf("tracker_report:%s:%s", tr.Name(), recKey),
							Severity: sdk.HealthWarning,
							Title:    fmt.Sprintf("Failed ingesting completion report from %s", tr.Name()),
							Body:     redacted,
						})
					}
				}
				continue
			}

			if j.sink != nil {
				_ = j.sink(ctx, sdk.Event{
					ID:        cursorKey + ":" + cursorVal,
					Channel:   tr.Name(),
					ActorID:   "tracker_watcher",
					Kind:      "tracker_row",
					Text:      fmt.Sprintf("%s (status=%s)", rec.Title, rec.Status),
					Metadata:  map[string]string{"record_id": rec.RecordID, sdk.MetaKeySourceURL: rec.URL, "status": rec.Status},
					Timestamp: time.Now().UTC(),
				})
			}
		}
	}
	res.Summary = fmt.Sprintf("checked %d tracker record(s), triggered %d", res.Checked, res.Changed)
	return res, nil
}

func buildTrackerStatusEvent(
	trackerName, cursorKey, cursorVal string,
	rec sdk.TrackerRecord,
	taskID, externalID string,
) sdk.Event {
	normRec := rec
	normRec.TaskID = taskID
	normRec.ExternalID = externalID
	rawPayload, _ := json.Marshal(normRec)

	meta := map[string]string{
		"record_id":          rec.RecordID,
		"tracker_name":       trackerName,
		"status":             rec.Status,
		sdk.MetaKeySourceURL: rec.URL,
	}
	if taskID != "" {
		meta[sdk.MetaKeyTaskID] = taskID
	}
	if externalID != "" {
		meta[sdk.MetaKeyExternalID] = externalID
	}
	if lastAct := trackerFieldString(rec.Fields, "last_activity_at"); lastAct != "" {
		meta["last_activity_at"] = lastAct
	}
	return sdk.Event{
		ID:               cursorKey + ":" + cursorVal,
		Channel:          trackerName,
		ActorID:          "tracker_watcher",
		Kind:             sdk.EventKindTrackerStatus,
		Text:             nonEmptyStr(rec.Title, externalID, rec.RecordID),
		UntrustedPayload: string(rawPayload),
		Metadata:         meta,
		Timestamp:        time.Now().UTC(),
	}
}

func collectActiveExternalIDs(ctx context.Context, st WatcherStore) []string {
	taskStore, ok := st.(store.TaskStore)
	if !ok || taskStore == nil {
		return nil
	}
	tasks, err := taskStore.ListTasks(ctx, 200)
	if err != nil || len(tasks) == 0 {
		return nil
	}
	seen := make(map[string]struct{}, len(tasks))
	out := make([]string, 0, len(tasks))
	for _, t := range tasks {
		if store.IsTerminalTaskStatus(t.Status) {
			continue
		}
		extID := strings.TrimSpace(t.ExternalID)
		if extID == "" {
			continue
		}
		if _, dup := seen[extID]; dup {
			continue
		}
		seen[extID] = struct{}{}
		out = append(out, extID)
	}
	return out
}

func isTrackerProgressRecord(rec sdk.TrackerRecord) bool {
	if rec.Fields == nil {
		return false
	}
	v, ok := rec.Fields["progress_only"]
	if !ok || v == nil {
		return false
	}
	switch b := v.(type) {
	case bool:
		return b
	case string:
		low := strings.ToLower(strings.TrimSpace(b))
		return low == "true" || low == "1" || low == "yes"
	default:
		return false
	}
}

func buildTrackerReportEvent(
	trackerName, cursorKey, cursorVal string,
	rec sdk.TrackerRecord,
	taskID, externalID string,
	report *sdk.TrackerCompletionReport,
) sdk.Event {
	normRec := rec
	normRec.TaskID = taskID
	normRec.ExternalID = externalID
	normRec.Report = report
	rawPayload, _ := json.Marshal(normRec)

	meta := map[string]string{
		"record_id":          rec.RecordID,
		"tracker_name":       trackerName,
		"status":             rec.Status,
		sdk.MetaKeySourceURL: nonEmptyStr(report.ArtifactURL, rec.URL),
	}
	if taskID != "" {
		meta["task_id"] = taskID
	}
	if externalID != "" {
		meta["external_id"] = externalID
	}
	if strings.TrimSpace(report.AgentName) != "" {
		meta["agent_name"] = strings.TrimSpace(report.AgentName)
	}
	if strings.TrimSpace(report.HandoffTarget) != "" {
		meta["handoff_target"] = strings.TrimSpace(report.HandoffTarget)
	}
	return sdk.Event{
		ID:               cursorKey + ":" + cursorVal,
		Channel:          trackerName,
		ActorID:          "tracker_watcher",
		Kind:             sdk.EventKindTrackerReport,
		Text:             nonEmptyStr(report.DraftReply, report.Summary, rec.Title),
		UntrustedPayload: string(rawPayload),
		Metadata:         meta,
		Timestamp:        time.Now().UTC(),
	}
}

func extractTrackerCompletionReport(rec sdk.TrackerRecord) *sdk.TrackerCompletionReport {
	if rec.Report != nil {
		cp := *rec.Report
		cp.Options = append([]string(nil), rec.Report.Options...)
		return &cp
	}
	if rec.Fields == nil {
		return nil
	}
	raw, exists := rec.Fields["report"]
	if !exists || raw == nil {
		return nil
	}
	switch v := raw.(type) {
	case *sdk.TrackerCompletionReport:
		if v == nil {
			return nil
		}
		cp := *v
		cp.Options = append([]string(nil), v.Options...)
		return &cp
	case sdk.TrackerCompletionReport:
		cp := v
		cp.Options = append([]string(nil), v.Options...)
		return &cp
	case map[string]any:
		rep := &sdk.TrackerCompletionReport{
			Summary:       trackerFieldString(v, "summary"),
			DraftReply:    trackerFieldString(v, "draft_reply"),
			AgentName:     trackerFieldString(v, "agent_name"),
			HandoffTarget: trackerFieldString(v, "handoff_target"),
			ArtifactURL:   nonEmptyStr(trackerFieldString(v, "artifact_url"), rec.URL),
			CompletedAt:   trackerFieldString(v, "completed_at"),
			Options:       trackerFieldStringSlice(v, "options"),
		}
		if rep.Summary == "" && rep.DraftReply == "" && len(rep.Options) == 0 && rep.HandoffTarget == "" {
			return nil
		}
		return rep
	case string:
		if trimmed := strings.TrimSpace(v); trimmed != "" {
			return &sdk.TrackerCompletionReport{
				Summary:     trimmed,
				DraftReply:  trimmed,
				ArtifactURL: rec.URL,
			}
		}
	}
	return nil
}

func extractTrackerAlertNotice(trackerName string, rec sdk.TrackerRecord, taskID, externalID string) *sdk.AlertNotice {
	defaultKey := fmt.Sprintf("tracker_alert:%s:%s", trackerName, nonEmptyStr(externalID, taskID, rec.RecordID))
	if rec.Alert != nil {
		cp := *rec.Alert
		cp.Key = nonEmptyStr(strings.TrimSpace(cp.Key), defaultKey)
		if cp.Severity == "" {
			if isTrackerFailureStatus(rec.Status) {
				cp.Severity = sdk.HealthDanger
			} else {
				cp.Severity = sdk.HealthWarning
			}
		}
		cp.Title = nonEmptyStr(strings.TrimSpace(cp.Title), rec.Title, "External task alert")
		cp.Body = nonEmptyStr(strings.TrimSpace(cp.Body), rec.URL, rec.Status)
		return &cp
	}
	if rec.Fields != nil {
		if raw, exists := rec.Fields["alert"]; exists && raw != nil {
			switch v := raw.(type) {
			case *sdk.AlertNotice:
				if v != nil {
					cp := *v
					cp.Key = nonEmptyStr(strings.TrimSpace(cp.Key), defaultKey)
					if cp.Severity == "" {
						cp.Severity = sdk.HealthWarning
					}
					cp.Title = nonEmptyStr(strings.TrimSpace(cp.Title), rec.Title, "External task alert")
					return &cp
				}
			case sdk.AlertNotice:
				cp := v
				cp.Key = nonEmptyStr(strings.TrimSpace(cp.Key), defaultKey)
				if cp.Severity == "" {
					cp.Severity = sdk.HealthWarning
				}
				cp.Title = nonEmptyStr(strings.TrimSpace(cp.Title), rec.Title, "External task alert")
				return &cp
			case map[string]any:
				sev := sdk.HealthState(strings.ToLower(strings.TrimSpace(trackerFieldString(v, "severity"))))
				if sev == "" {
					sev = sdk.HealthWarning
				}
				return &sdk.AlertNotice{
					Key:        nonEmptyStr(trackerFieldString(v, "key"), defaultKey),
					Severity:   sev,
					Title:      nonEmptyStr(trackerFieldString(v, "title"), rec.Title, "External task alert"),
					Body:       nonEmptyStr(trackerFieldString(v, "body"), rec.URL, rec.Status),
					ActionHint: trackerFieldString(v, "action_hint"),
				}
			case string:
				if trimmed := strings.TrimSpace(v); trimmed != "" {
					return &sdk.AlertNotice{
						Key:      defaultKey,
						Severity: sdk.HealthWarning,
						Title:    nonEmptyStr(rec.Title, "External task alert"),
						Body:     trimmed,
					}
				}
			}
		}
	}
	if isTrackerFailureStatus(rec.Status) && (externalID != "" || taskID != "") {
		return &sdk.AlertNotice{
			Key:      defaultKey,
			Severity: sdk.HealthDanger,
			Title:    nonEmptyStr(rec.Title, fmt.Sprintf("External task %s failed", nonEmptyStr(externalID, taskID))),
			Body:     nonEmptyStr(trackerFieldString(rec.Fields, "error"), trackerFieldString(rec.Fields, "detail"), rec.URL, rec.Status),
		}
	}
	return nil
}

func isTrackerCompletionStatus(status string) bool {
	switch strings.ToLower(strings.TrimSpace(status)) {
	case "completed", "complete", "done", "finished", "resolved":
		return true
	default:
		return false
	}
}

func isTrackerFailureStatus(status string) bool {
	switch strings.ToLower(strings.TrimSpace(status)) {
	case "failed", "fail", "error", "errored", "crashed", "timed_out", "timeout":
		return true
	default:
		return false
	}
}

func trackerFieldString(fields map[string]any, key string) string {
	if fields == nil {
		return ""
	}
	v, ok := fields[key]
	if !ok || v == nil {
		return ""
	}
	if s, ok := v.(string); ok {
		return strings.TrimSpace(s)
	}
	return ""
}

func trackerFieldStringSlice(fields map[string]any, key string) []string {
	if fields == nil {
		return nil
	}
	v, ok := fields[key]
	if !ok || v == nil {
		return nil
	}
	switch s := v.(type) {
	case []string:
		out := make([]string, 0, len(s))
		for _, item := range s {
			if clean := strings.TrimSpace(item); clean != "" {
				out = append(out, clean)
			}
		}
		return out
	case []any:
		out := make([]string, 0, len(s))
		for _, item := range s {
			if str, ok := item.(string); ok {
				if clean := strings.TrimSpace(str); clean != "" {
					out = append(out, clean)
				}
			}
		}
		return out
	}
	return nil
}
