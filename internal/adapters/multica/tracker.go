package multica

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"sort"
	"strconv"
	"strings"
	"time"
	"unicode"

	"go.uber.org/zap"

	"github.com/double12gzh/xtwin/internal/store"
	"github.com/double12gzh/xtwin/pkg/errcode"
	"github.com/double12gzh/xtwin/pkg/logger"
	"github.com/double12gzh/xtwin/pkg/sdk"
)

const (
	defaultPollLimit       = 50
	maxPollLimit           = 200
	defaultAutopilotRunLim = "10"
	staleDoneIssueMaxAge   = 24 * time.Hour
)

// PollRecords incrementally polls active Multica issues for latest agent completion comments
// and non-paused Autopilot execution failures, emitting normalized sdk.TrackerRecords.
func (e *Executor) PollRecords(ctx context.Context, limit int) ([]sdk.TrackerRecord, error) {
	return e.PollTrackedRecords(ctx, nil, limit)
}

// PollTrackedRecords performs targeted point-lookups for tracked non-terminal externalIDs
// before scanning recent issues and active Autopilot failures.
func (e *Executor) PollTrackedRecords(ctx context.Context, externalIDs []string, limit int) ([]sdk.TrackerRecord, error) {
	if limit <= 0 || limit > maxPollLimit {
		limit = defaultPollLimit
	}

	records := make([]sdk.TrackerRecord, 0, len(externalIDs)+limit)
	seen := make(map[string]struct{}, len(externalIDs)*2)

	// Step A: Direct point-lookup for locally tracked non-terminal external IDs.
	for _, extID := range uniqueTrimmedStrings(externalIDs) {
		if _, dup := seen[extID]; dup {
			continue
		}
		getArgs := []string{cmdIssue, "get", extID}
		getArgs = e.appendScopeFlags(getArgs)
		getArgs = append(getArgs, flagOutput, outputJSON)
		stdout, stderr, err := e.runCLI(ctx, getArgs)
		if err != nil {
			detail := cliErrorDetail(stdout, stderr, err)
			if isMulticaNotFoundError(detail) {
				seen[extID] = struct{}{}
				records = append(records, sdk.TrackerRecord{
					RecordID:   extID,
					Title:      extID,
					Status:     store.TaskStatusCancelled,
					URL:        e.buildIssueURL(extID),
					ExternalID: extID,
					Fields: map[string]any{
						"reason":       "external_issue_not_found",
						"issue_status": statusCancelled,
					},
					Hash: hashFields("issue_not_found", extID),
				})
				continue
			}
			logger.Warn(ctx, "failed point-lookup of tracked multica issue during poll",
				zap.String("external_id", extID),
				zap.String("error", detail),
			)
			continue
		}

		iss, ok, parseErr := parseSingleIssueJSON(stdout)
		if parseErr != nil {
			logger.Warn(ctx, "failed parsing multica issue get JSON",
				zap.String("external_id", extID),
				zap.String("error", logger.RedactSecrets(parseErr.Error())),
			)
			continue
		}
		if !ok {
			continue
		}
		markIssueSeen(seen, extID, iss)
		if rec, emit := e.evaluateTrackedIssue(ctx, iss, true); emit {
			records = append(records, rec)
		}
	}

	// Step B: Bounded recent issue list scan (newest-created first) for untracked items & autopilots.
	issueArgs := []string{cmdIssue, "list", "--sort", "created_at", "--direction", "desc", "--limit", fmt.Sprintf("%d", limit)}
	issueArgs = e.appendScopeFlags(issueArgs)
	issueArgs = append(issueArgs, flagOutput, outputJSON)
	stdout, stderr, err := e.runCLI(ctx, issueArgs)
	if err != nil {
		detail := cliErrorDetail(stdout, stderr, err)
		if len(records) == 0 {
			return nil, errcode.ErrExecutorFailed.
				WithMsg(fmt.Sprintf("multica issue list failed: %s", detail)).
				Wrap(err)
		}
		logger.Warn(ctx, "multica issue list failed after targeted point-lookup; keeping tracked updates",
			zap.String("error", detail),
		)
	} else {
		issues, parseErr := parseIssueListJSON(stdout)
		if parseErr != nil {
			if len(records) == 0 {
				return nil, errcode.ErrExecutorFailed.WithMsg("failed parsing multica issue list JSON").Wrap(parseErr)
			}
			logger.Warn(ctx, "failed parsing multica issue list JSON after targeted point-lookup",
				zap.String("error", logger.RedactSecrets(parseErr.Error())),
			)
		} else {
			now := time.Now().UTC()
			for _, iss := range issues {
				if isIssueSeen(seen, iss) {
					continue
				}
				markIssueSeen(seen, "", iss)
				st := strings.ToLower(strings.TrimSpace(iss.Status))
				if store.IsCancelledStatus(st) {
					continue
				}
				if st == statusDone && (e.isSilentlyClosed(iss.ID, iss.Identifier) || isIssueStaleDone(iss, now, staleDoneIssueMaxAge)) {
					continue
				}
				if !isMulticaCompletionStatus(st) && !isMulticaFailureStatus(st) {
					continue
				}
				if rec, emit := e.evaluateTrackedIssue(ctx, iss, false); emit {
					records = append(records, rec)
				}
			}
		}
	}

	apRecords := e.pollAutopilotFailures(ctx, limit)
	records = append(records, apRecords...)
	return records, nil
}

// SyncTask synchronizes XTwin task state back to Multica. When fields["no_wake"] == true,
// it runs `multica issue status <id> done --no-start` to close silently without waking agents.
func (e *Executor) SyncTask(ctx context.Context, taskID, status string, fields map[string]any) error {
	noWake := fieldBool(fields, sdk.TrackerSyncFieldNoWake)
	issueRef := firstNonEmpty(
		fieldString(fields, sdk.MetaKeyExternalID),
		fieldString(fields, "issue_id"),
		strings.TrimSpace(taskID),
	)
	if issueRef == "" {
		return nil
	}
	// Skip non-Multica local Forge PR reconciliations that have no external Multica reference.
	if fieldString(fields, sdk.MetaKeyExternalID) == "" && fieldString(fields, "issue_id") == "" &&
		fields != nil && fields["pr_number"] != nil {
		return nil
	}

	mcStatus := mapKernelToMulticaStatus(status)
	args := []string{cmdIssue, cmdStatus, issueRef, mcStatus}
	if noWake {
		args = append(args, "--no-start")
	}
	args = e.appendScopeFlags(args)
	args = append(args, flagOutput, outputJSON)

	stdout, stderr, err := e.runCLI(ctx, args)
	if err != nil {
		detail := cliErrorDetail(stdout, stderr, err)
		return errcode.ErrExecutorFailed.
			WithMsg(fmt.Sprintf("multica issue status failed: %s", detail)).
			Wrap(err)
	}
	if noWake && mcStatus == statusDone {
		e.markSilentlyClosed(issueRef, taskID)
	}
	return nil
}

func (e *Executor) markSilentlyClosed(refs ...string) {
	e.closedMu.Lock()
	defer e.closedMu.Unlock()
	if e.closedIDs == nil {
		e.closedIDs = make(map[string]struct{})
	}
	for _, ref := range refs {
		if clean := strings.TrimSpace(ref); clean != "" {
			e.closedIDs[clean] = struct{}{}
		}
	}
}

func (e *Executor) isSilentlyClosed(id, identifier string) bool {
	e.closedMu.RLock()
	defer e.closedMu.RUnlock()
	if len(e.closedIDs) == 0 {
		return false
	}
	if clean := strings.TrimSpace(id); clean != "" {
		if _, ok := e.closedIDs[clean]; ok {
			return true
		}
	}
	if clean := strings.TrimSpace(identifier); clean != "" {
		if _, ok := e.closedIDs[clean]; ok {
			return true
		}
	}
	return false
}

type multicaIssue struct {
	ID             string
	Identifier     string
	Title          string
	Status         string
	URL            string
	AssigneeID     string
	AssigneeName   string
	UpdatedAt      string
	LastActivityAt string
	Revision       string
	Metadata       map[string]string
}

type multicaComment struct {
	ID         string
	AuthorType string
	AuthorID   string
	AuthorName string
	Body       string
	CreatedAt  string
	UpdatedAt  string
}

type multicaAutopilot struct {
	ID         string
	Title      string
	Status     string
	Paused     bool
	Archived   bool
	AssigneeID string
}

type multicaAutopilotRun struct {
	ID        string
	Status    string
	Error     string
	IssueID   string
	CreatedAt string
}

func (e *Executor) pollIssueCompletionCached(ctx context.Context, iss multicaIssue) (sdk.TrackerRecord, bool, bool) {
	issueRef := firstNonEmpty(iss.ID, iss.Identifier)
	extID := firstNonEmpty(iss.Identifier, iss.ID)
	if issueRef == "" {
		return sdk.TrackerRecord{}, false, false
	}
	issueURL := firstNonEmpty(iss.URL, e.buildIssueURL(iss.ID))

	cmtArgs := []string{cmdIssue, cmdComment, "list", issueRef}
	cmtArgs = e.appendScopeFlags(cmtArgs)
	cmtArgs = append(cmtArgs, flagOutput, outputJSON)
	stdout, stderr, err := e.runCLI(ctx, cmtArgs)
	if err != nil {
		logger.Warn(ctx, "failed listing multica issue comments during poll",
			zap.String("issue", extID),
			zap.String("error", cliErrorDetail(stdout, stderr, err)),
		)
		return sdk.TrackerRecord{}, false, false
	}

	comments, parseErr := parseCommentListJSON(stdout)
	if parseErr != nil {
		logger.Warn(ctx, "failed parsing multica issue comments JSON",
			zap.String("issue", extID),
			zap.String("error", logger.RedactSecrets(parseErr.Error())),
		)
		return sdk.TrackerRecord{}, false, false
	}

	latest, found := pickLatestAgentCompletionComment(comments)
	if !found {
		if isMulticaFailureStatus(iss.Status) {
			return sdk.TrackerRecord{
				RecordID:   issueRef,
				Title:      firstNonEmpty(iss.Title, extID),
				Status:     "failed",
				URL:        issueURL,
				ExternalID: extID,
				Alert: &sdk.AlertNotice{
					Key:      "multica_issue:" + extID,
					Severity: sdk.HealthDanger,
					Title:    fmt.Sprintf("Multica issue %s failed", extID),
					Body:     firstNonEmpty(iss.Title, issueURL, iss.Status),
				},
				Fields: map[string]any{
					"issue_id":     iss.ID,
					"identifier":   iss.Identifier,
					"issue_status": iss.Status,
				},
				Hash: hashFields("issue_fail", issueRef, iss.Status, iss.Title),
			}, true, true
		}
		return sdk.TrackerRecord{}, false, true
	}

	agentName := firstNonEmpty(
		latest.AuthorName,
		iss.AssigneeName,
		e.ensureDirectory().lookupNameByID(latest.AuthorID),
		e.ensureDirectory().lookupNameByID(iss.AssigneeID),
		latest.AuthorID,
	)
	completedAt := firstNonEmpty(latest.UpdatedAt, latest.CreatedAt)
	handoffTarget := firstNonEmpty(iss.Metadata[sdk.MetaKeyHandoffTarget], iss.Metadata["next_agent"])
	draftReply := extractDraftReplyFromComment(latest.Body)
	summary := TruncateTitle(latest.Body, 360)

	return sdk.TrackerRecord{
		RecordID:   issueRef,
		Title:      firstNonEmpty(iss.Title, extID),
		Status:     statusCompleted,
		URL:        issueURL,
		ExternalID: extID,
		Report: &sdk.TrackerCompletionReport{
			Summary:       summary,
			DraftReply:    draftReply,
			FullBody:      strings.TrimSpace(latest.Body),
			AgentName:     agentName,
			HandoffTarget: handoffTarget,
			ArtifactURL:   issueURL,
			CompletedAt:   completedAt,
		},
		Fields: map[string]any{
			"issue_id":     iss.ID,
			"identifier":   iss.Identifier,
			"comment_id":   latest.ID,
			"issue_status": iss.Status,
		},
		Hash: hashFields("issue_comment", issueRef, latest.ID, completedAt, latest.Body),
	}, true, true
}

func (e *Executor) evaluateTrackedIssue(ctx context.Context, iss multicaIssue, isTracked bool) (sdk.TrackerRecord, bool) {
	st := strings.ToLower(strings.TrimSpace(iss.Status))
	issueRef := firstNonEmpty(iss.ID, iss.Identifier)
	extID := firstNonEmpty(iss.Identifier, iss.ID)
	if issueRef == "" {
		return sdk.TrackerRecord{}, false
	}
	issueURL := firstNonEmpty(iss.URL, e.buildIssueURL(iss.ID))

	if store.IsCancelledStatus(st) {
		if !isTracked {
			return sdk.TrackerRecord{}, false
		}
		return sdk.TrackerRecord{
			RecordID:   issueRef,
			Title:      firstNonEmpty(iss.Title, extID),
			Status:     store.TaskStatusCancelled,
			URL:        issueURL,
			ExternalID: extID,
			Fields: map[string]any{
				"issue_id":     iss.ID,
				"identifier":   iss.Identifier,
				"issue_status": iss.Status,
			},
			Hash: hashFields("issue_cancelled", issueRef, iss.Status),
		}, true
	}

	if st == statusDone && e.isSilentlyClosed(iss.ID, iss.Identifier) {
		return sdk.TrackerRecord{}, false
	}

	if isMulticaCompletionStatus(st) || isMulticaFailureStatus(st) {
		fp := multicaIssueFingerprint(iss)
		if fp != "" && e.isCachedFingerprint(issueRef, fp) {
			return sdk.TrackerRecord{}, false
		}
		rec, ok, cacheable := e.pollIssueCompletionCached(ctx, iss)
		if cacheable && fp != "" {
			e.setCachedFingerprint(issueRef, fp)
		}
		return rec, ok
	}

	if !isTracked {
		return sdk.TrackerRecord{}, false
	}

	activityAt := firstNonEmpty(iss.LastActivityAt, iss.UpdatedAt)
	if activityAt == "" {
		return sdk.TrackerRecord{}, false
	}
	return sdk.TrackerRecord{
		RecordID:   issueRef,
		Title:      firstNonEmpty(iss.Title, extID),
		Status:     store.TaskStatusInProgress,
		URL:        issueURL,
		ExternalID: extID,
		Fields: map[string]any{
			"issue_id":         iss.ID,
			"identifier":       iss.Identifier,
			"issue_status":     iss.Status,
			"last_activity_at": activityAt,
			"progress_only":    true,
		},
		Hash: hashFields("issue_progress", issueRef, iss.Status, activityAt),
	}, true
}

func (e *Executor) isCachedFingerprint(issueRef, fp string) bool {
	if e == nil || issueRef == "" || fp == "" {
		return false
	}
	e.pollCacheMu.Lock()
	defer e.pollCacheMu.Unlock()
	if e.polledFingerprints == nil {
		return false
	}
	return e.polledFingerprints[issueRef] == fp
}

func (e *Executor) setCachedFingerprint(issueRef, fp string) {
	if e == nil || issueRef == "" || fp == "" {
		return
	}
	e.pollCacheMu.Lock()
	defer e.pollCacheMu.Unlock()
	if e.polledFingerprints == nil {
		e.polledFingerprints = make(map[string]string)
	}
	e.polledFingerprints[issueRef] = fp
}

func multicaIssueFingerprint(iss multicaIssue) string {
	if iss.Revision == "" && iss.UpdatedAt == "" && iss.LastActivityAt == "" {
		return ""
	}
	return strings.Join([]string{iss.Status, iss.Revision, iss.UpdatedAt, iss.LastActivityAt}, "\x00")
}

func isMulticaCompletionStatus(status string) bool {
	switch strings.ToLower(strings.TrimSpace(status)) {
	case statusDone, statusInReview, statusCompleted, "resolved":
		return true
	default:
		return false
	}
}

func isMulticaNotFoundError(detail string) bool {
	low := strings.ToLower(strings.TrimSpace(detail))
	if low == "" {
		return false
	}
	return strings.Contains(low, "not found") ||
		strings.Contains(low, "404") ||
		strings.Contains(low, "does not exist")
}

func isIssueStaleDone(iss multicaIssue, now time.Time, maxAge time.Duration) bool {
	if maxAge <= 0 {
		return false
	}
	raw := firstNonEmpty(iss.LastActivityAt, iss.UpdatedAt)
	if raw == "" {
		return false
	}
	ts, err := store.ParseTimestampFlexible(raw)
	if err != nil {
		return false
	}
	return now.Sub(ts) > maxAge
}

func uniqueTrimmedStrings(values []string) []string {
	out := make([]string, 0, len(values))
	seen := make(map[string]struct{}, len(values))
	for _, v := range values {
		clean := strings.TrimSpace(v)
		if clean == "" {
			continue
		}
		if _, ok := seen[clean]; ok {
			continue
		}
		seen[clean] = struct{}{}
		out = append(out, clean)
	}
	return out
}

func markIssueSeen(seen map[string]struct{}, requestedRef string, iss multicaIssue) {
	if clean := strings.TrimSpace(requestedRef); clean != "" {
		seen[clean] = struct{}{}
	}
	if clean := strings.TrimSpace(iss.ID); clean != "" {
		seen[clean] = struct{}{}
	}
	if clean := strings.TrimSpace(iss.Identifier); clean != "" {
		seen[clean] = struct{}{}
	}
}

func isIssueSeen(seen map[string]struct{}, iss multicaIssue) bool {
	if clean := strings.TrimSpace(iss.ID); clean != "" {
		if _, ok := seen[clean]; ok {
			return true
		}
	}
	if clean := strings.TrimSpace(iss.Identifier); clean != "" {
		if _, ok := seen[clean]; ok {
			return true
		}
	}
	return false
}

func (e *Executor) pollAutopilotFailures(ctx context.Context, limit int) []sdk.TrackerRecord {
	listArgs := e.appendScopeFlags([]string{"autopilot", "list"})
	listArgs = append(listArgs, flagOutput, outputJSON)
	stdout, stderr, err := e.runCLI(ctx, listArgs)
	if err != nil {
		logger.Warn(ctx, "failed listing multica autopilots during poll",
			zap.String("error", cliErrorDetail(stdout, stderr, err)),
		)
		return nil
	}

	autopilots, parseErr := parseAutopilotListJSON(stdout)
	if parseErr != nil {
		logger.Warn(ctx, "failed parsing multica autopilot list JSON",
			zap.String("error", logger.RedactSecrets(parseErr.Error())),
		)
		return nil
	}

	alerts := make([]sdk.TrackerRecord, 0, len(autopilots))
	checked := 0
	for _, ap := range autopilots {
		if checked >= limit {
			break
		}
		if !isAutopilotActive(ap) {
			continue
		}
		checked++

		runsArgs := []string{"autopilot", "runs", ap.ID, "--limit", defaultAutopilotRunLim}
		runsArgs = e.appendScopeFlags(runsArgs)
		runsArgs = append(runsArgs, flagOutput, outputJSON)
		rOut, rErrOut, rErr := e.runCLI(ctx, runsArgs)
		if rErr != nil {
			logger.Warn(ctx, "failed listing multica autopilot runs",
				zap.String("autopilot_id", ap.ID),
				zap.String("error", cliErrorDetail(rOut, rErrOut, rErr)),
			)
			continue
		}
		runs, rParseErr := parseAutopilotRunsJSON(rOut)
		if rParseErr != nil {
			logger.Warn(ctx, "failed parsing multica autopilot runs JSON",
				zap.String("autopilot_id", ap.ID),
				zap.String("error", logger.RedactSecrets(rParseErr.Error())),
			)
			continue
		}

		latestFail, streak := computeFailureStreak(runs)
		if streak == 0 {
			continue
		}

		apTitle := firstNonEmpty(ap.Title, ap.ID)
		reason := logger.RedactSecrets(firstNonEmpty(latestFail.Error, "autopilot execution failed"))
		alerts = append(alerts, sdk.TrackerRecord{
			RecordID:   "autopilot:" + ap.ID,
			Title:      apTitle,
			Status:     "failed",
			ExternalID: firstNonEmpty(latestFail.IssueID, ap.ID),
			Alert: &sdk.AlertNotice{
				Key:        "multica_autopilot:" + ap.ID,
				Severity:   sdk.HealthDanger,
				Title:      fmt.Sprintf("Multica Autopilot %q failed (%d consecutive)", apTitle, streak),
				Body:       reason,
				ActionHint: "inspect autopilot run logs in Multica or pause the failing autopilot",
			},
			Fields: map[string]any{
				"autopilot_id":   ap.ID,
				"run_id":         latestFail.ID,
				"failure_streak": streak,
			},
			Hash: hashFields("autopilot", ap.ID, latestFail.ID, latestFail.Status, reason),
		})
	}
	return alerts
}

func (e *Executor) buildIssueURL(issueID string) string {
	if strings.TrimSpace(e.cfg.WorkspaceSlug) == "" || strings.TrimSpace(issueID) == "" {
		return ""
	}
	return fmt.Sprintf("https://multica.ai/%s/issues/%s", strings.TrimSpace(e.cfg.WorkspaceSlug), strings.TrimSpace(issueID))
}

func parseIssueMap(item map[string]any) (multicaIssue, bool) {
	if item == nil {
		return multicaIssue{}, false
	}
	iss := multicaIssue{
		ID:             mapString(item, "id", "issue_id"),
		Identifier:     mapString(item, "identifier"),
		Title:          mapString(item, "title"),
		Status:         strings.ToLower(mapString(item, "status")),
		URL:            mapString(item, "url", "issue_url"),
		AssigneeID:     mapString(item, "assignee_id"),
		AssigneeName:   mapString(item, "assignee_name"),
		UpdatedAt:      mapString(item, "updated_at"),
		LastActivityAt: mapString(item, "last_activity_at"),
		Revision:       mapScalarString(item, "revision"),
		Metadata:       make(map[string]string),
	}
	if iss.AssigneeName == "" {
		if assignee, ok := item["assignee"].(map[string]any); ok {
			iss.AssigneeName = mapString(assignee, "name", "display_name")
			if iss.AssigneeID == "" {
				iss.AssigneeID = mapString(assignee, "id")
			}
		}
	}
	if md, ok := item["metadata"].(map[string]any); ok {
		for k, v := range md {
			if s, ok := v.(string); ok {
				iss.Metadata[k] = strings.TrimSpace(s)
			}
		}
	}
	if iss.ID == "" && iss.Identifier == "" {
		return multicaIssue{}, false
	}
	return iss, true
}

func parseSingleIssueJSON(raw string) (multicaIssue, bool, error) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return multicaIssue{}, false, nil
	}
	var parsed map[string]any
	if err := json.Unmarshal([]byte(trimmed), &parsed); err != nil {
		return multicaIssue{}, false, err
	}
	if inner, ok := parsed["issue"].(map[string]any); ok {
		parsed = inner
	} else if inner, ok := parsed["data"].(map[string]any); ok {
		parsed = inner
	}
	iss, ok := parseIssueMap(parsed)
	return iss, ok, nil
}

func parseIssueListJSON(raw string) ([]multicaIssue, error) {
	items, err := parseEnvelopeSlice(raw, "issues", "items", "data")
	if err != nil {
		return nil, err
	}
	out := make([]multicaIssue, 0, len(items))
	for _, item := range items {
		if iss, ok := parseIssueMap(item); ok {
			out = append(out, iss)
		}
	}
	return out, nil
}

func mapScalarString(m map[string]any, keys ...string) string {
	if m == nil {
		return ""
	}
	for _, k := range keys {
		v, ok := m[k]
		if !ok || v == nil {
			continue
		}
		switch t := v.(type) {
		case string:
			if clean := strings.TrimSpace(t); clean != "" {
				return clean
			}
		case float64:
			if t == float64(int64(t)) {
				return strconv.FormatInt(int64(t), 10)
			}
			return strconv.FormatFloat(t, 'f', -1, 64)
		case int64:
			return strconv.FormatInt(t, 10)
		case int:
			return strconv.Itoa(t)
		}
	}
	return ""
}

func parseCommentListJSON(raw string) ([]multicaComment, error) {
	items, err := parseEnvelopeSlice(raw, "comments", "items", "data")
	if err != nil {
		return nil, err
	}
	out := make([]multicaComment, 0, len(items))
	for _, item := range items {
		if item == nil {
			continue
		}
		authorType := strings.ToLower(mapString(item, "author_type", "sender_type"))
		authorID := mapString(item, "author_id")
		authorName := mapString(item, "author_name")
		if author, ok := item["author"].(map[string]any); ok {
			if authorType == "" {
				authorType = strings.ToLower(mapString(author, "type"))
			}
			if authorID == "" {
				authorID = mapString(author, "id")
			}
			if authorName == "" {
				authorName = mapString(author, "name", "display_name")
			}
		}
		out = append(out, multicaComment{
			ID:         mapString(item, "id"),
			AuthorType: authorType,
			AuthorID:   authorID,
			AuthorName: authorName,
			Body:       mapString(item, "content", "body"),
			CreatedAt:  mapString(item, "created_at"),
			UpdatedAt:  mapString(item, "updated_at"),
		})
	}
	return out, nil
}

func pickLatestAgentCompletionComment(comments []multicaComment) (multicaComment, bool) {
	var (
		best    multicaComment
		bestTS  time.Time
		hasBest bool
	)
	for i, c := range comments {
		if c.AuthorType != cmdAgent {
			continue
		}
		body := strings.TrimSpace(c.Body)
		if body == "" || isNoiseComment(body) {
			continue
		}
		ts, hasTS := parseCommentTimestamp(firstNonEmpty(c.UpdatedAt, c.CreatedAt))
		if !hasBest {
			best = c
			bestTS = ts
			hasBest = true
			continue
		}
		if hasTS && (!bestTS.IsZero() && ts.After(bestTS) || bestTS.IsZero()) {
			best = c
			bestTS = ts
			continue
		}
		if !hasTS && bestTS.IsZero() && i > 0 {
			best = c
		}
	}
	return best, hasBest
}

func isNoiseComment(body string) bool {
	trimmed := strings.TrimSpace(body)
	return strings.HasPrefix(trimmed, "## Handoff") ||
		strings.HasPrefix(trimmed, "## 🤝") ||
		strings.HasPrefix(trimmed, "## Untrusted Input")
}

func parseCommentTimestamp(raw string) (time.Time, bool) {
	clean := strings.TrimSpace(raw)
	if clean == "" {
		return time.Time{}, false
	}
	for _, layout := range []string{time.RFC3339Nano, time.RFC3339} {
		if t, err := time.Parse(layout, clean); err == nil {
			return t.UTC(), true
		}
	}
	return time.Time{}, false
}

var draftReplyHeaderPrefixes = []string{
	"待审群回复草稿",
	"待审回复草稿",
	"建议回复草稿",
	"对外回复草稿",
	"群回复草稿",
	"草稿回复",
	"Draft Reply",
}

func parseDraftReplyHeaderLine(line string) (bool, string) {
	trimmed := strings.TrimLeftFunc(line, func(r rune) bool {
		if unicode.IsSpace(r) || unicode.IsSymbol(r) {
			return true
		}
		switch r {
		case '#', '*', '-', '_', '>', '\ufe0f', '\u200d':
			return true
		}
		return false
	})
	lowerTrimmed := strings.ToLower(trimmed)
	var rest string
	matchedPrefix := false
	for _, p := range draftReplyHeaderPrefixes {
		if strings.HasPrefix(lowerTrimmed, strings.ToLower(p)) {
			rest = trimmed[len(p):]
			matchedPrefix = true
			break
		}
	}
	if !matchedPrefix {
		return false, ""
	}

	stripDecor := func(s string) string {
		return strings.TrimLeftFunc(s, func(r rune) bool {
			return unicode.IsSpace(r) || r == '*' || r == '_' || r == '`' || r == '#'
		})
	}
	rest = stripDecor(rest)
	if strings.HasPrefix(rest, "(") {
		if closeIdx := strings.Index(rest, ")"); closeIdx >= 0 {
			rest = stripDecor(rest[closeIdx+1:])
		}
	} else if strings.HasPrefix(rest, "（") {
		if closeIdx := strings.Index(rest, "）"); closeIdx >= 0 {
			rest = stripDecor(rest[closeIdx+len("）"):])
		}
	}

	if strings.TrimRight(rest, " \t*#_`") == "" {
		return true, ""
	}
	if strings.HasPrefix(rest, ":") {
		return true, strings.TrimSpace(rest[1:])
	}
	if strings.HasPrefix(rest, "：") {
		return true, strings.TrimSpace(rest[len("："):])
	}
	return false, ""
}

func extractDraftReplyFromComment(body string) string {
	clean := strings.TrimSpace(body)
	if clean == "" {
		return ""
	}
	normalized := strings.ReplaceAll(clean, "\r\n", "\n")
	lines := strings.Split(normalized, "\n")
	for i, line := range lines {
		ok, inline := parseDraftReplyHeaderLine(line)
		if !ok {
			continue
		}
		var block []string
		if inline != "" {
			block = append(block, inline)
		}
		block = append(block, lines[i+1:]...)

		for len(block) > 0 && strings.TrimSpace(block[0]) == "" {
			block = block[1:]
		}
		for len(block) > 0 && strings.TrimSpace(block[len(block)-1]) == "" {
			block = block[:len(block)-1]
		}
		if len(block) == 0 {
			continue
		}

		allQuoted := true
		hasNonEmpty := false
		for _, bLine := range block {
			if strings.TrimSpace(bLine) == "" {
				continue
			}
			hasNonEmpty = true
			if !strings.HasPrefix(strings.TrimLeft(bLine, " \t"), ">") {
				allQuoted = false
				break
			}
		}
		if hasNonEmpty && allQuoted {
			for idx, bLine := range block {
				if strings.TrimSpace(bLine) == "" {
					block[idx] = ""
					continue
				}
				unquoted := strings.TrimPrefix(strings.TrimLeft(bLine, " \t"), ">")
				unquoted = strings.TrimPrefix(unquoted, " ")
				block[idx] = unquoted
			}
		}
		if extracted := strings.TrimSpace(strings.Join(block, "\n")); extracted != "" {
			return extracted
		}
	}

	for _, marker := range []string{"## 草稿回复", "## Draft Reply", "草稿回复：", "Draft Reply:"} {
		if idx := strings.Index(clean, marker); idx >= 0 {
			after := strings.TrimSpace(clean[idx+len(marker):])
			if after != "" {
				return after
			}
		}
	}
	return clean
}

func parseAutopilotListJSON(raw string) ([]multicaAutopilot, error) {
	items, err := parseEnvelopeSlice(raw, "autopilots", "items", "data")
	if err != nil {
		return nil, err
	}
	out := make([]multicaAutopilot, 0, len(items))
	for _, item := range items {
		if item == nil {
			continue
		}
		id := mapString(item, "id")
		if id == "" {
			continue
		}
		paused, _ := item["paused"].(bool)
		out = append(out, multicaAutopilot{
			ID:         id,
			Title:      mapString(item, "title", "name"),
			Status:     strings.ToLower(mapString(item, "status")),
			Paused:     paused,
			Archived:   isArchivedEntry(item),
			AssigneeID: mapString(item, "assignee_id"),
		})
	}
	return out, nil
}

func isAutopilotActive(ap multicaAutopilot) bool {
	if ap.Archived || ap.Paused {
		return false
	}
	switch strings.ToLower(strings.TrimSpace(ap.Status)) {
	case "", "active", "enabled", "running":
		return true
	default:
		return false
	}
}

func parseAutopilotRunsJSON(raw string) ([]multicaAutopilotRun, error) {
	items, err := parseEnvelopeSlice(raw, "runs", "items", "data")
	if err != nil {
		return nil, err
	}
	out := make([]multicaAutopilotRun, 0, len(items))
	for _, item := range items {
		if item == nil {
			continue
		}
		out = append(out, multicaAutopilotRun{
			ID:        mapString(item, "id", "run_id"),
			Status:    strings.ToLower(mapString(item, "status")),
			Error:     mapString(item, "error", "failure_reason", "message"),
			IssueID:   mapString(item, "issue_id", "task_id"),
			CreatedAt: mapString(item, "created_at", "finished_at"),
		})
	}
	return out, nil
}

func computeFailureStreak(runs []multicaAutopilotRun) (multicaAutopilotRun, int) {
	if len(runs) == 0 {
		return multicaAutopilotRun{}, 0
	}
	ordered := make([]multicaAutopilotRun, len(runs))
	copy(ordered, runs)
	sort.SliceStable(ordered, func(i, j int) bool {
		ti, okI := parseCommentTimestamp(ordered[i].CreatedAt)
		tj, okJ := parseCommentTimestamp(ordered[j].CreatedAt)
		if okI && okJ {
			return ti.After(tj)
		}
		return false
	})

	streak := 0
	var latestFail multicaAutopilotRun
	for _, run := range ordered {
		st := strings.ToLower(strings.TrimSpace(run.Status))
		if isMulticaFailureStatus(st) {
			if streak == 0 {
				latestFail = run
			}
			streak++
			continue
		}
		if st == statusCompleted || st == "succeeded" || st == "success" || st == statusDone {
			break
		}
	}
	return latestFail, streak
}

func isMulticaFailureStatus(status string) bool {
	switch strings.ToLower(strings.TrimSpace(status)) {
	case "failed", "fail", "error", "errored", "crashed", "timed_out", "timeout":
		return true
	default:
		return false
	}
}

func parseEnvelopeSlice(raw string, keys ...string) ([]map[string]any, error) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return nil, nil
	}
	if strings.HasPrefix(trimmed, "[") {
		var items []map[string]any
		if err := json.Unmarshal([]byte(trimmed), &items); err != nil {
			return nil, err
		}
		return items, nil
	}
	var envelope map[string]any
	if err := json.Unmarshal([]byte(trimmed), &envelope); err != nil {
		return nil, err
	}
	return extractObjectSlice(envelope, keys...), nil
}

func mapKernelToMulticaStatus(status string) string {
	if store.IsCancelledStatus(status) {
		return statusCancelled
	}
	switch strings.ToLower(strings.TrimSpace(status)) {
	case "", store.TaskStatusClosed, store.TaskStatusMerged, statusDone, statusCompleted, "resolved":
		return statusDone
	case statusTodo, store.TaskStatusOpen, store.ApprovalPending:
		return statusTodo
	case store.TaskStatusInProgress, "running":
		return store.TaskStatusInProgress
	case statusInReview:
		return statusInReview
	case "blocked":
		return "blocked"
	default:
		return strings.ToLower(strings.TrimSpace(status))
	}
}

func fieldString(fields map[string]any, key string) string {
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

func fieldBool(fields map[string]any, key string) bool {
	if fields == nil {
		return false
	}
	v, ok := fields[key]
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

func hashFields(parts ...string) string {
	sum := sha256.Sum256([]byte(strings.Join(parts, "\x00")))
	return hex.EncodeToString(sum[:16])
}
