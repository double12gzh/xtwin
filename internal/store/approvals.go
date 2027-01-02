package store

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/double12gzh/xtwin/internal/store/sqlcgen"
	"github.com/double12gzh/xtwin/pkg/errcode"
	"github.com/double12gzh/xtwin/pkg/logger"
	"github.com/double12gzh/xtwin/pkg/sdk"
)

// Canonical kernel task status constants (English-only; external tracker views map via config.yaml).
const (
	TaskStatusOpen       = "open"
	TaskStatusPending    = "pending_approval"
	TaskStatusInProgress = "in_progress"
	TaskStatusPROpen     = "pr_open"
	TaskStatusMerged     = "merged"
	TaskStatusClosed     = "closed"
	TaskStatusCancelled  = "cancelled"
	TaskStatusExpired    = "expired"
)

// IsCancelledStatus reports whether status matches either spelling of cancelled
// ("cancelled" or "canceled"), case-insensitively after trimming whitespace.
func IsCancelledStatus(status string) bool {
	switch strings.ToLower(strings.TrimSpace(status)) {
	case ScheduledActionStatusCancelled, "canceled":
		return true
	default:
		return false
	}
}

// IsTerminalTaskStatus reports whether status represents a terminal task lifecycle state,
// matching closed, merged, expired, cancelled/canceled, done, and failed case-insensitively.
func IsTerminalTaskStatus(status string) bool {
	switch strings.ToLower(strings.TrimSpace(status)) {
	case TaskStatusClosed, TaskStatusMerged, TaskStatusExpired,
		ScheduledActionStatusCancelled, "canceled", "done", ScheduledActionStatusFailed:
		return true
	default:
		return false
	}
}

// Canonical kernel approval status constants.
const (
	ApprovalPending         = "pending"
	ApprovalApproved        = "approved"
	ApprovalDeferred        = "deferred"
	ApprovalRejected        = "rejected"
	ApprovalUncertain       = "uncertain"
	ApprovalResolvedByOwner = "resolved_by_owner"
	ApprovalExpired         = "expired"
)

// Canonical approval kind constants (mirrored from pkg/sdk).
const (
	ApprovalKindTaskDispatch = sdk.ApprovalKindTaskDispatch
	ApprovalKindDraftReply   = sdk.ApprovalKindDraftReply
	ApprovalKindKBPromote    = sdk.ApprovalKindKBPromote
	ApprovalKindKBGraduate   = sdk.ApprovalKindKBGraduate
	ApprovalKindToolApproval = sdk.ApprovalKindToolApproval
	ApprovalKindDecisionGate = sdk.ApprovalKindDecisionGate
)

// Canonical mention-radar policy mode constants.
const (
	RadarModeDMDraft     = "DM_DRAFT"
	RadarModeAutoLowRisk = "AUTO_LOW_RISK"
	RadarModeOff         = "OFF"
)

// Canonical ApprovalPayload.Metadata keys shared across kernel, knowledge, store, and CLI.
const (
	ApprovalMetaVaultID              = "vault_id"
	ApprovalMetaDraftID              = "draft_id"
	ApprovalMetaDraftRelPath         = "draft_rel_path"
	ApprovalMetaTargetRelPath        = "target_rel_path"
	ApprovalMetaDraftSHA256          = "draft_sha256"
	ApprovalMetaNoteID               = "note_id"
	ApprovalMetaNoteRelPath          = "note_rel_path"
	ApprovalMetaNoteSHA256           = "note_sha256"
	ApprovalMetaPackSlug             = "pack_slug"
	ApprovalMetaRepo                 = "repo"
	ApprovalMetaBranch               = "branch"
	ApprovalMetaToolName             = "tool_name"
	ApprovalMetaToolArgsJSON         = "tool_args_json"
	ApprovalMetaToolCallID           = "tool_call_id"
	ApprovalMetaToolChannel          = "tool_channel"
	ApprovalMetaToolThreadID         = "tool_thread_id"
	ApprovalMetaToolExecutor         = "tool_executor"
	ApprovalMetaToolContinuationJSON = "tool_continuation_json"
)

var reApprovalNum = regexp.MustCompile(`^APR-(\d+)$`)

// Approval represents a persisted human-in-the-loop approval record.
type Approval struct {
	ID                 string `json:"id"`
	Kind               string `json:"kind"` // task_dispatch | draft_reply | tool_approval | custom
	Status             string `json:"status"`
	TargetAgent        string `json:"target_agent"`
	Subject            string `json:"subject"`
	PayloadJSON        string `json:"payload_json"`
	TargetFingerprint  string `json:"target_fingerprint,omitempty"`
	Channel            string `json:"channel,omitempty"`
	ThreadID           string `json:"thread_id,omitempty"`
	ExternalRef        string `json:"external_ref,omitempty"`
	DecidedBy          string `json:"decided_by,omitempty"`
	DecidedAt          string `json:"decided_at,omitempty"`
	RequestID          string `json:"request_id,omitempty"`
	PolicyVersion      string `json:"policy_version,omitempty"`
	MandateBasisJSON   string `json:"mandate_basis_json,omitempty"`
	PausedAt           string `json:"paused_at,omitempty"`
	PauseAccumulatedMS int64  `json:"pause_accumulated_ms,omitempty"`
	ExpiresAt          string `json:"expires_at,omitempty"`
	CreatedAt          string `json:"created_at"`
	UpdatedAt          string `json:"updated_at"`
}

const (
	controlLoopMigrationErrMsg = "control-loop migration failed"
	defaultApprovalKind        = ApprovalKindTaskDispatch
)

// ApprovalPayload is the standard JSON body stored inside Approval.PayloadJSON.
type ApprovalPayload struct {
	TaskID              string            `json:"task_id,omitempty"`
	Prompt              string            `json:"prompt,omitempty"`
	Repo                string            `json:"repo,omitempty"`
	Branch              string            `json:"branch,omitempty"`
	Question            string            `json:"question,omitempty"`
	Options             []string          `json:"options,omitempty"`
	Metadata            map[string]string `json:"metadata,omitempty"`
	SourceKind          string            `json:"source_kind,omitempty"` // im_group | doc_comment | comment_mention
	SourceChatID        string            `json:"source_chat_id,omitempty"`
	SourceMessageID     string            `json:"source_message_id,omitempty"`
	FileToken           string            `json:"file_token,omitempty"`
	FileType            string            `json:"file_type,omitempty"`
	CommentID           string            `json:"comment_id,omitempty"`
	SourceURL           string            `json:"source_url,omitempty"`
	OriginalText        string            `json:"original_text,omitempty"`
	DraftReply          string            `json:"draft_reply,omitempty"`
	DecisionCodeAgent   string            `json:"decision_code_agent,omitempty"`
	DecisionTriageAgent string            `json:"decision_triage_agent,omitempty"`
}

// CanonicalToolArgsJSON normalizes raw JSON tool arguments into a deterministic compact JSON representation
// (or trimmed raw text when non-JSON) for fingerprint stability.
func CanonicalToolArgsJSON(raw string) string {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return "{}"
	}
	if json.Valid([]byte(trimmed)) {
		dec := json.NewDecoder(strings.NewReader(trimmed))
		dec.UseNumber()
		var v any
		if err := dec.Decode(&v); err == nil {
			if norm, mErr := json.Marshal(v); mErr == nil {
				return string(norm)
			}
		}
	}
	return trimmed
}

// ComputeToolApprovalTargetFingerprint computes the deterministic 32-char lowercase hex SHA-256
// target fingerprint for a tool_approval request over tool, args, agent, channel, and thread.
func ComputeToolApprovalTargetFingerprint(targetAgent, channel, threadID, toolName, argsJSON string) string {
	return ComputeApprovalTargetFingerprint(ApprovalKindToolApproval, targetAgent, ApprovalPayload{
		Metadata: map[string]string{
			ApprovalMetaToolChannel:  strings.TrimSpace(channel),
			ApprovalMetaToolThreadID: strings.TrimSpace(threadID),
			ApprovalMetaToolName:     strings.TrimSpace(toolName),
			ApprovalMetaToolArgsJSON: argsJSON,
		},
	})
}

// ComputeApprovalTargetFingerprint computes a deterministic 32-char lowercase hex SHA-256 digest
// over the canonical approval target fields (excluding volatile metadata like request_id).
func ComputeApprovalTargetFingerprint(kind, targetAgent string, payload ApprovalPayload) string {
	normKind := strings.ToLower(strings.TrimSpace(firstNonEmpty(kind, defaultApprovalKind)))
	normAgent := strings.TrimSpace(targetAgent)
	if normKind == ApprovalKindToolApproval {
		parts := []string{
			normKind,
			normAgent,
			strings.TrimSpace(firstNonEmpty(payload.Metadata[ApprovalMetaToolChannel], payload.SourceKind)),
			strings.TrimSpace(firstNonEmpty(payload.Metadata[ApprovalMetaToolThreadID], payload.SourceChatID)),
			strings.TrimSpace(payload.Metadata[ApprovalMetaToolName]),
			CanonicalToolArgsJSON(payload.Metadata[ApprovalMetaToolArgsJSON]),
		}
		sum := sha256.Sum256([]byte(strings.Join(parts, "\x00")))
		return hex.EncodeToString(sum[:16])
	}
	normRepo := strings.TrimSpace(firstNonEmpty(payload.Repo, payload.Metadata[ApprovalMetaRepo]))
	normBranch := strings.TrimSpace(firstNonEmpty(payload.Branch, payload.Metadata[ApprovalMetaBranch]))
	normDraftPath := strings.TrimSpace(payload.Metadata[ApprovalMetaDraftRelPath])
	normTargetPath := strings.TrimSpace(payload.Metadata[ApprovalMetaTargetRelPath])

	bodyMaterial := strings.TrimSpace(payload.Prompt) + "\x00" + strings.TrimSpace(payload.DraftReply)
	bodySum := sha256.Sum256([]byte(bodyMaterial))
	bodyHex := hex.EncodeToString(bodySum[:])

	parts := []string{
		normKind,
		normAgent,
		strings.TrimSpace(payload.TaskID),
		strings.TrimSpace(payload.SourceKind),
		strings.TrimSpace(payload.SourceChatID),
		strings.TrimSpace(payload.SourceMessageID),
		strings.TrimSpace(payload.FileToken),
		strings.TrimSpace(payload.FileType),
		strings.TrimSpace(payload.CommentID),
		strings.TrimSpace(payload.SourceURL),
		normRepo,
		normBranch,
		normDraftPath,
		normTargetPath,
		bodyHex,
	}
	if draftSHA := strings.TrimSpace(payload.Metadata[ApprovalMetaDraftSHA256]); draftSHA != "" {
		parts = append(parts, "draft_sha256:"+draftSHA)
	}
	if draftID := strings.TrimSpace(payload.Metadata[ApprovalMetaDraftID]); draftID != "" {
		parts = append(parts, "draft_id:"+draftID)
	}
	if noteID := strings.TrimSpace(payload.Metadata[ApprovalMetaNoteID]); noteID != "" {
		parts = append(parts, "note_id:"+noteID)
	}
	if noteSHA := strings.TrimSpace(payload.Metadata[ApprovalMetaNoteSHA256]); noteSHA != "" {
		parts = append(parts, "content_sha256:"+noteSHA)
	}
	if packSlug := strings.TrimSpace(payload.Metadata[ApprovalMetaPackSlug]); packSlug != "" {
		parts = append(parts, "pack_slug:"+packSlug)
	}
	canonical := strings.Join(parts, "\x00")

	sum := sha256.Sum256([]byte(canonical))
	return hex.EncodeToString(sum[:16])
}

// ComputeApprovalTargetFingerprintFromJSON parses payloadJSON as ApprovalPayload and computes
// its canonical 32-char lowercase hex target fingerprint.
func ComputeApprovalTargetFingerprintFromJSON(kind, targetAgent, payloadJSON string) (string, error) {
	var payload ApprovalPayload
	if raw := strings.TrimSpace(payloadJSON); raw != "" {
		if err := json.Unmarshal([]byte(raw), &payload); err != nil {
			return "", err
		}
	}
	return ComputeApprovalTargetFingerprint(kind, targetAgent, payload), nil
}

func (s *Store) migrateControlLoop(ctx context.Context) error {
	tx, err := s.beginTx(ctx, nil)
	if err != nil {
		return errcode.ErrInternal.WithMsg(controlLoopMigrationErrMsg).Wrap(err)
	}
	defer func() { _ = tx.Rollback() }()
	if err := migrateControlLoopTx(ctx, tx); err != nil {
		return err
	}
	if err := tx.Commit(); err != nil {
		return errcode.ErrInternal.WithMsg(controlLoopMigrationErrMsg).Wrap(err)
	}
	return nil
}

func migrateControlLoopTx(ctx context.Context, tx *sql.Tx) error {
	if err := execEmbeddedMigrationTx(ctx, tx, migrationControlLoop, controlLoopMigrationErrMsg); err != nil {
		return err
	}
	// Additive task columns for 0-Token Forge PR reconciliation & worktree tracking (legacy DB upgrades).
	for _, col := range []struct {
		name string
		def  string
	}{
		{"repo", "TEXT NOT NULL DEFAULT ''"},
		{"pr_number", "INTEGER NOT NULL DEFAULT 0"},
		{"pr_url", "TEXT NOT NULL DEFAULT ''"},
		{"worktree", "TEXT NOT NULL DEFAULT ''"},
		{"source_ref", "TEXT NOT NULL DEFAULT ''"},
		{"hop_count", "INTEGER NOT NULL DEFAULT 0"},
		{"coder_agent", "TEXT NOT NULL DEFAULT ''"},
		{"reviewed_by", "TEXT NOT NULL DEFAULT ''"},
		{"review_sha", "TEXT NOT NULL DEFAULT ''"},
	} {
		if err := ensureColumnTx(ctx, tx, "tasks", col.name, col.def); err != nil {
			return err
		}
	}
	if err := ensureColumnTx(ctx, tx, "gate_state", "radar_mode", "TEXT NOT NULL DEFAULT 'DM_DRAFT'"); err != nil {
		return err
	}
	if err := ensureColumnTx(ctx, tx, "audit_logs", "request_id", "TEXT NOT NULL DEFAULT ''"); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `CREATE INDEX IF NOT EXISTS idx_audit_logs_request_id ON audit_logs(request_id)`); err != nil {
		return errcode.ErrInternal.WithMsg(controlLoopMigrationErrMsg).Wrap(err)
	}
	hadTargetFingerprint, err := hasColumnTx(ctx, tx, "approvals", "target_fingerprint")
	if err != nil {
		return err
	}
	if err := ensureColumnTx(ctx, tx, "approvals", "target_fingerprint", "TEXT NOT NULL DEFAULT ''"); err != nil {
		return err
	}
	if !hadTargetFingerprint {
		if err := backfillApprovalTargetFingerprintsTx(ctx, tx); err != nil {
			return err
		}
	}
	return migrateUsageTx(ctx, tx)
}

func backfillApprovalTargetFingerprintsTx(ctx context.Context, tx *sql.Tx) error {
	qtx := sqlcgen.New(tx)
	rows, err := qtx.ListLegacyApprovalsWithoutFingerprint(ctx)
	if err != nil {
		return errcode.ErrInternal.WithMsg(controlLoopMigrationErrMsg).Wrap(err)
	}
	for _, r := range rows {
		fp, fpErr := ComputeApprovalTargetFingerprintFromJSON(r.Kind, r.TargetAgent, r.PayloadJson)
		if fpErr != nil {
			continue
		}
		if updErr := qtx.BackfillApprovalTargetFingerprint(ctx, sqlcgen.BackfillApprovalTargetFingerprintParams{
			TargetFingerprint: fp,
			ID:                r.ID,
		}); updErr != nil {
			return errcode.ErrInternal.WithMsg(controlLoopMigrationErrMsg).Wrap(updErr)
		}
	}
	return nil
}

func (s *Store) ensureColumn(ctx context.Context, table, column, definition string) error {
	tx, err := s.beginTx(ctx, nil)
	if err != nil {
		return errcode.ErrInternal.Wrap(err)
	}
	defer func() { _ = tx.Rollback() }()
	if err := ensureColumnTx(ctx, tx, table, column, definition); err != nil {
		return err
	}
	if err := tx.Commit(); err != nil {
		return errcode.ErrInternal.Wrap(err)
	}
	return nil
}

func hasColumnTx(ctx context.Context, tx *sql.Tx, table, column string) (bool, error) {
	rows, err := tx.QueryContext(ctx, fmt.Sprintf("PRAGMA table_info(%s)", table))
	if err != nil {
		return false, errcode.ErrInternal.Wrap(err)
	}
	found := false
	for rows.Next() {
		var (
			cid       int
			name      string
			colType   string
			notNull   int
			dfltValue sql.NullString
			pk        int
		)
		if scanErr := rows.Scan(&cid, &name, &colType, &notNull, &dfltValue, &pk); scanErr != nil {
			_ = rows.Close()
			return false, errcode.ErrInternal.Wrap(scanErr)
		}
		if strings.EqualFold(name, column) {
			found = true
			break
		}
	}
	rowsErr := rows.Err()
	if closeErr := rows.Close(); closeErr != nil && rowsErr == nil {
		rowsErr = closeErr
	}
	if rowsErr != nil {
		return false, errcode.ErrInternal.Wrap(rowsErr)
	}
	return found, nil
}

func ensureColumnTx(ctx context.Context, tx *sql.Tx, table, column, definition string) error {
	exists, err := hasColumnTx(ctx, tx, table, column)
	if err != nil {
		return err
	}
	if exists {
		return nil
	}
	if _, err := tx.ExecContext(ctx, fmt.Sprintf("ALTER TABLE %s ADD COLUMN %s %s", table, column, definition)); err != nil {
		if strings.Contains(strings.ToLower(err.Error()), "duplicate column name") {
			if existsNow, chkErr := hasColumnTx(ctx, tx, table, column); chkErr == nil && existsNow {
				return nil
			}
		}
		return errcode.ErrInternal.Wrap(err)
	}
	return nil
}

func approvalFromSQLC(row sqlcgen.Approval) Approval {
	return Approval{
		ID:                 row.ID,
		Kind:               row.Kind,
		Status:             row.Status,
		TargetAgent:        row.TargetAgent,
		Subject:            row.Subject,
		PayloadJSON:        row.PayloadJson,
		TargetFingerprint:  row.TargetFingerprint,
		Channel:            row.Channel,
		ThreadID:           row.ThreadID,
		ExternalRef:        row.ExternalRef,
		DecidedBy:          row.DecidedBy,
		DecidedAt:          row.DecidedAt,
		RequestID:          row.RequestID,
		PolicyVersion:      row.PolicyVersion,
		MandateBasisJSON:   row.MandateBasisJson,
		PausedAt:           row.PausedAt,
		PauseAccumulatedMS: row.PauseAccumulatedMs,
		ExpiresAt:          row.ExpiresAt,
		CreatedAt:          row.CreatedAt,
		UpdatedAt:          row.UpdatedAt,
	}
}

// GetTask retrieves a single task by ID from SQLite.
func (s *Store) GetTask(ctx context.Context, taskID string) (Task, error) {
	id := strings.TrimSpace(taskID)
	if id == "" {
		return Task{}, errcode.ErrParamMissing.WithMsg("task id is required")
	}
	row, err := s.crq().GetTask(ctx, id)
	if errors.Is(err, sql.ErrNoRows) {
		return Task{}, errcode.ErrTaskNotFound.WithMsg(fmt.Sprintf("task %q not found", id))
	}
	if err != nil {
		return Task{}, errcode.ErrInternal.Wrap(err)
	}
	return taskFromSQLC(row), nil
}

// UpdateTaskStatus transitions a task's canonical status and optionally updates PR metadata.
func (s *Store) UpdateTaskStatus(ctx context.Context, taskID, status, repo string, prNumber int, prURL, worktree string) error {
	return s.withWriteTxHandle(ctx, func(tx *sql.Tx, q *sqlcgen.Queries) error {
		n, err := q.UpdateTaskStatus(ctx, sqlcgen.UpdateTaskStatusParams{
			Status:    status,
			Repo:      repo,
			PrNumber:  int64(prNumber),
			PrUrl:     prURL,
			Worktree:  worktree,
			UpdatedAt: nowRFC3339(),
			ID:        taskID,
		})
		if err != nil {
			return s.wrapSQLiteErr(err)
		}
		if n == 0 {
			return errcode.ErrTaskNotFound.WithMsg(fmt.Sprintf("task %q not found", taskID))
		}
		row, getErr := q.GetTask(ctx, taskID)
		if getErr != nil {
			return s.wrapSQLiteErr(getErr)
		}
		return upsertTaskFTSTx(ctx, tx, taskFromSQLC(row))
	})
}

// UpdateTask updates non-empty status, repo, PR, worktree, source_ref, external_id, and handoff fields on a task and returns the updated record.
func (s *Store) UpdateTask(ctx context.Context, taskID string, patch TaskPatch) (Task, error) {
	id := strings.TrimSpace(taskID)
	if id == "" {
		return Task{}, errcode.ErrParamMissing.WithMsg("task id is required")
	}
	var setHop, hopVal int64
	if patch.HopCount != nil {
		setHop = 1
		hopVal = int64(*patch.HopCount)
	}
	reviewVerdict := ""
	if strings.TrimSpace(patch.ReviewVerdict) != "" {
		var vErr error
		reviewVerdict, vErr = NormalizeReviewVerdict(patch.ReviewVerdict)
		if vErr != nil {
			return Task{}, vErr
		}
	}
	var (
		setPausedAt, setPauseAccum, setDeadline int64
		pausedAtVal, deadlineAtVal              string
		pauseAccumVal                           int64
	)
	if patch.PausedAt != nil {
		setPausedAt = 1
		pausedAtVal = strings.TrimSpace(*patch.PausedAt)
	}
	if patch.PauseAccumulatedMS != nil {
		setPauseAccum = 1
		pauseAccumVal = *patch.PauseAccumulatedMS
	}
	if patch.DeadlineAt != nil {
		setDeadline = 1
		deadlineAtVal = strings.TrimSpace(*patch.DeadlineAt)
	}
	var updated Task
	err := s.withWriteTxHandle(ctx, func(tx *sql.Tx, q *sqlcgen.Queries) error {
		n, err := q.UpdateTaskMetadata(ctx, sqlcgen.UpdateTaskMetadataParams{
			AgentName:             strings.TrimSpace(patch.AgentName),
			Status:                strings.TrimSpace(patch.Status),
			Repo:                  strings.TrimSpace(patch.Repo),
			PrNumber:              int64(patch.PRNumber),
			PrUrl:                 strings.TrimSpace(patch.PRURL),
			Worktree:              strings.TrimSpace(patch.Worktree),
			SourceRef:             strings.TrimSpace(patch.SourceRef),
			ExternalID:            strings.TrimSpace(patch.ExternalID),
			SetHopCount:           setHop,
			HopCount:              hopVal,
			CoderAgent:            strings.TrimSpace(patch.CoderAgent),
			ReviewedBy:            strings.TrimSpace(patch.ReviewedBy),
			ReviewSha:             strings.TrimSpace(patch.ReviewSHA),
			ReviewVerdict:         reviewVerdict,
			PolicyVersion:         strings.TrimSpace(patch.PolicyVersion),
			MandateBasisJson:      strings.TrimSpace(patch.MandateBasisJSON),
			SetPausedAt:           setPausedAt,
			PausedAt:              pausedAtVal,
			SetPauseAccumulatedMs: setPauseAccum,
			PauseAccumulatedMs:    pauseAccumVal,
			SetDeadlineAt:         setDeadline,
			DeadlineAt:            deadlineAtVal,
			UpdatedAt:             nowRFC3339(),
			ID:                    id,
		})
		if err != nil {
			return s.wrapSQLiteErr(err)
		}
		if n == 0 {
			return errcode.ErrTaskNotFound.WithMsg(fmt.Sprintf("task %q not found", id))
		}
		row, getErr := q.GetTask(ctx, id)
		if getErr != nil {
			return s.wrapSQLiteErr(getErr)
		}
		updated = taskFromSQLC(row)
		return upsertTaskFTSTx(ctx, tx, updated)
	})
	if err != nil {
		return Task{}, err
	}
	return updated, nil
}

// ListTasksByStatus returns tasks matching canonical status (e.g. "pr_open").
func (s *Store) ListTasksByStatus(ctx context.Context, status string, limit int) ([]Task, error) {
	if limit <= 0 || limit > 200 {
		limit = 50
	}
	rows, err := s.crq().ListTasksByStatus(ctx, sqlcgen.ListTasksByStatusParams{
		Status: status,
		Limit:  int64(limit),
	})
	if err != nil {
		return nil, errcode.ErrInternal.Wrap(err)
	}
	out := make([]Task, 0, len(rows))
	for _, row := range rows {
		out = append(out, taskFromSQLC(row))
	}
	return out, nil
}

// CreateApproval inserts a new pending ApprovalRequest with a monotonic APR-NNN ID.
func (s *Store) CreateApproval(ctx context.Context, req Approval) (Approval, error) {
	now := nowRFC3339()
	if req.Kind == "" {
		req.Kind = defaultApprovalKind
	}
	if req.PayloadJSON == "" {
		req.PayloadJSON = "{}"
	}
	if strings.TrimSpace(req.TargetFingerprint) == "" {
		if fp, fpErr := ComputeApprovalTargetFingerprintFromJSON(req.Kind, req.TargetAgent, req.PayloadJSON); fpErr == nil {
			req.TargetFingerprint = fp
		}
	}
	if req.RequestID == "" {
		req.RequestID = logger.RequestIDFromContext(ctx)
	}
	req.Status = ApprovalPending
	req.PolicyVersion = strings.TrimSpace(req.PolicyVersion)
	req.MandateBasisJSON = strings.TrimSpace(req.MandateBasisJSON)
	req.PausedAt = strings.TrimSpace(req.PausedAt)
	req.ExpiresAt = strings.TrimSpace(req.ExpiresAt)
	if req.ExpiresAt != "" {
		if parsedExp, expErr := ParseTimestampFlexible(req.ExpiresAt); expErr == nil {
			req.ExpiresAt = FormatTimestampFlexible(parsedExp)
		}
	}
	req.CreatedAt = now
	req.UpdatedAt = now

	err := s.withWriteTx(ctx, func(q *sqlcgen.Queries) error {
		nextID, idErr := s.nextApprovalID(ctx, q)
		if idErr != nil {
			return idErr
		}
		req.ID = nextID
		if req.PausedAt == "" {
			if gs, gsErr := q.GetGateState(ctx); gsErr == nil && gs.Paused != 0 {
				req.PausedAt = strings.TrimSpace(gs.PausedAt)
				if req.PausedAt == "" {
					req.PausedAt = FormatTimestampFlexible(time.Now().UTC())
				}
			}
		}
		if createErr := q.CreateApproval(ctx, sqlcgen.CreateApprovalParams{
			ID:                 req.ID,
			Kind:               req.Kind,
			Status:             req.Status,
			TargetAgent:        req.TargetAgent,
			Subject:            req.Subject,
			PayloadJson:        req.PayloadJSON,
			TargetFingerprint:  req.TargetFingerprint,
			Channel:            req.Channel,
			ThreadID:           req.ThreadID,
			ExternalRef:        req.ExternalRef,
			RequestID:          req.RequestID,
			PolicyVersion:      req.PolicyVersion,
			MandateBasisJson:   req.MandateBasisJSON,
			PausedAt:           req.PausedAt,
			PauseAccumulatedMs: req.PauseAccumulatedMS,
			ExpiresAt:          req.ExpiresAt,
			CreatedAt:          req.CreatedAt,
			UpdatedAt:          req.UpdatedAt,
		}); createErr != nil {
			return s.wrapSQLiteErr(createErr)
		}
		return nil
	})
	if err != nil {
		return Approval{}, err
	}
	return req, nil
}

func (s *Store) nextApprovalID(ctx context.Context, q *sqlcgen.Queries) (string, error) {
	ids, err := q.ListApprovalIDs(ctx)
	if err != nil {
		return "", errcode.ErrInternal.Wrap(err)
	}
	maxNum := 0
	for _, id := range ids {
		if m := reApprovalNum.FindStringSubmatch(id); len(m) == 2 {
			if n, convErr := strconv.Atoi(m[1]); convErr == nil && n > maxNum {
				maxNum = n
			}
		}
	}
	return fmt.Sprintf("APR-%03d", maxNum+1), nil
}

// GetApproval fetches one Approval by ID.
func (s *Store) GetApproval(ctx context.Context, id string) (Approval, error) {
	row, err := s.crq().GetApproval(ctx, id)
	if errors.Is(err, sql.ErrNoRows) {
		return Approval{}, errcode.ErrTaskNotFound.WithMsg(fmt.Sprintf("approval %q not found", id))
	}
	if err != nil {
		return Approval{}, errcode.ErrInternal.Wrap(err)
	}
	return approvalFromSQLC(row), nil
}

// ListApprovals lists approvals optionally filtered by status ("" returns all).
func (s *Store) ListApprovals(ctx context.Context, status string, limit int) ([]Approval, error) {
	if limit <= 0 || limit > 200 {
		limit = 50
	}
	var (
		rows []sqlcgen.Approval
		err  error
	)
	if strings.TrimSpace(status) != "" {
		rows, err = s.crq().ListApprovalsByStatus(ctx, sqlcgen.ListApprovalsByStatusParams{
			Status: status,
			Limit:  int64(limit),
		})
	} else {
		rows, err = s.crq().ListApprovals(ctx, int64(limit))
	}
	if err != nil {
		return nil, errcode.ErrInternal.Wrap(err)
	}
	out := make([]Approval, 0, len(rows))
	for _, row := range rows {
		out = append(out, approvalFromSQLC(row))
	}
	return out, nil
}

// TransitionApproval atomically moves an approval from pending to newStatus.
// Returns transitioned=false (idempotent no-op) if the approval was already decided.
func (s *Store) TransitionApproval(ctx context.Context, id, newStatus, actor string) (Approval, bool, error) {
	now := nowRFC3339()
	if actor == "" {
		actor = "operator"
	}
	n, err := s.q().TransitionApproval(ctx, sqlcgen.TransitionApprovalParams{
		NewStatus:      newStatus,
		DecidedBy:      actor,
		DecidedAt:      now,
		UpdatedAt:      now,
		ID:             id,
		ExpectedStatus: ApprovalPending,
	})
	if err != nil {
		return Approval{}, false, errcode.ErrInternal.Wrap(err)
	}
	updated, getErr := s.GetApproval(ctx, id)
	if getErr != nil {
		return Approval{}, false, getErr
	}
	return updated, n > 0, nil
}

// SetApprovalExternalRef binds an external card/message ID to an approval record.
func (s *Store) SetApprovalExternalRef(ctx context.Context, id, externalRef string) error {
	return s.q().SetApprovalExternalRef(ctx, sqlcgen.SetApprovalExternalRefParams{
		ExternalRef: externalRef,
		UpdatedAt:   nowRFC3339(),
		ID:          id,
	})
}

// MarkApprovalUncertain moves an approval into uncertain status so duplicate operator clicks cannot
// re-execute an indeterminate external side effect before manual Outbox reconciliation.
func (s *Store) MarkApprovalUncertain(ctx context.Context, id, actor, externalRef string) (Approval, error) {
	aprID := strings.TrimSpace(id)
	if aprID == "" {
		return Approval{}, errcode.ErrParamMissing.WithMsg("approval id is required")
	}
	now := nowRFC3339()
	trimmedActor := strings.TrimSpace(actor)
	trimmedRef := strings.TrimSpace(externalRef)

	db, err := s.openDB()
	if err != nil {
		return Approval{}, err
	}
	res, err := db.ExecContext(
		ctx,
		`UPDATE approvals
		 SET status = ?,
		     decided_by = CASE WHEN ? != '' THEN ? ELSE decided_by END,
		     decided_at = CASE WHEN TRIM(decided_at) = '' THEN ? ELSE decided_at END,
		     external_ref = CASE WHEN ? != '' THEN ? ELSE external_ref END,
		     updated_at = ?
		 WHERE id = ?`,
		ApprovalUncertain,
		trimmedActor, trimmedActor,
		now,
		trimmedRef, trimmedRef,
		now,
		aprID,
	)
	if err != nil {
		return Approval{}, errcode.ErrInternal.Wrap(err)
	}
	affected, err := res.RowsAffected()
	if err != nil {
		return Approval{}, errcode.ErrInternal.Wrap(err)
	}
	if affected == 0 {
		return Approval{}, errcode.ErrTaskNotFound.WithMsg(fmt.Sprintf("approval %q not found", aprID))
	}
	return s.GetApproval(ctx, aprID)
}

// ReopenApproval reverts an approval back to pending if external delivery fails transiently,
// allowing the operator to safely retry the action.
func (s *Store) ReopenApproval(ctx context.Context, id string) error {
	if err := s.q().ReopenApproval(ctx, sqlcgen.ReopenApprovalParams{
		Status:    ApprovalPending,
		UpdatedAt: nowRFC3339(),
		ID:        id,
	}); err != nil {
		return errcode.ErrInternal.Wrap(err)
	}
	return nil
}

// ShouldSendAlert returns true if alertKey has not fired within cooldown.
func (s *Store) ShouldSendAlert(ctx context.Context, alertKey string, cooldown time.Duration) (bool, error) {
	if cooldown <= 0 {
		cooldown = 12 * time.Hour
	}
	lastSent, err := s.crq().GetAlertCooldownLastSent(ctx, alertKey)
	if errors.Is(err, sql.ErrNoRows) {
		return true, nil
	}
	if err != nil {
		return false, errcode.ErrInternal.Wrap(err)
	}
	if ts, parseErr := time.Parse(time.RFC3339, lastSent); parseErr == nil {
		return time.Since(ts) >= cooldown, nil
	}
	return true, nil
}

// MarkAlertSent records alertKey as sent right now.
func (s *Store) MarkAlertSent(ctx context.Context, alertKey, summary string) error {
	if err := s.q().UpsertAlertCooldown(ctx, sqlcgen.UpsertAlertCooldownParams{
		AlertKey:    alertKey,
		LastSentAt:  nowRFC3339(),
		LastSummary: logger.RedactSecrets(summary),
	}); err != nil {
		return errcode.ErrInternal.Wrap(err)
	}
	return nil
}
