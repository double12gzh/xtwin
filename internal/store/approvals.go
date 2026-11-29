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

	"github.com/double12gzh/xtwin/pkg/errcode"
	"github.com/double12gzh/xtwin/pkg/logger"
)

// Canonical kernel task status constants (English-only; external tracker views map via config.yaml).
const (
	TaskStatusOpen       = "open"
	TaskStatusPending    = "pending_approval"
	TaskStatusInProgress = "in_progress"
	TaskStatusPROpen     = "pr_open"
	TaskStatusMerged     = "merged"
	TaskStatusClosed     = "closed"
)

// Canonical kernel approval status constants.
const (
	ApprovalPending  = "pending"
	ApprovalApproved = "approved"
	ApprovalDeferred = "deferred"
	ApprovalRejected = "rejected"
)

var reApprovalNum = regexp.MustCompile(`^APR-(\d+)$`)

// Approval represents a persisted human-in-the-loop approval record.
type Approval struct {
	ID                string `json:"id"`
	Kind              string `json:"kind"` // task_dispatch | draft_reply | tool_approval | custom
	Status            string `json:"status"`
	TargetAgent       string `json:"target_agent"`
	Subject           string `json:"subject"`
	PayloadJSON       string `json:"payload_json"`
	TargetFingerprint string `json:"target_fingerprint,omitempty"`
	Channel           string `json:"channel,omitempty"`
	ThreadID          string `json:"thread_id,omitempty"`
	ExternalRef       string `json:"external_ref,omitempty"`
	DecidedBy         string `json:"decided_by,omitempty"`
	DecidedAt         string `json:"decided_at,omitempty"`
	RequestID         string `json:"request_id,omitempty"`
	CreatedAt         string `json:"created_at"`
	UpdatedAt         string `json:"updated_at"`
}

const approvalSelectColumns = `id, kind, status, target_agent, subject, payload_json, target_fingerprint, channel, thread_id, external_ref, decided_by, decided_at, request_id, created_at, updated_at`

const (
	controlLoopMigrationErrMsg = "control-loop migration failed"
	defaultApprovalKind        = "task_dispatch"
)

// ApprovalPayload is the standard JSON body stored inside Approval.PayloadJSON.
type ApprovalPayload struct {
	TaskID          string            `json:"task_id,omitempty"`
	Prompt          string            `json:"prompt,omitempty"`
	Repo            string            `json:"repo,omitempty"`
	Branch          string            `json:"branch,omitempty"`
	Metadata        map[string]string `json:"metadata,omitempty"`
	SourceKind      string            `json:"source_kind,omitempty"` // im_group | doc_comment | comment_mention
	SourceChatID    string            `json:"source_chat_id,omitempty"`
	SourceMessageID string            `json:"source_message_id,omitempty"`
	FileToken       string            `json:"file_token,omitempty"`
	FileType        string            `json:"file_type,omitempty"`
	CommentID       string            `json:"comment_id,omitempty"`
	SourceURL       string            `json:"source_url,omitempty"`
	OriginalText    string            `json:"original_text,omitempty"`
	DraftReply      string            `json:"draft_reply,omitempty"`
}

// ComputeApprovalTargetFingerprint computes a deterministic 32-char lowercase hex SHA-256 digest
// over the canonical approval target fields (excluding volatile metadata like request_id).
func ComputeApprovalTargetFingerprint(kind, targetAgent string, payload ApprovalPayload) string {
	normKind := strings.ToLower(strings.TrimSpace(firstNonEmpty(kind, defaultApprovalKind)))
	normAgent := strings.TrimSpace(targetAgent)
	normRepo := strings.TrimSpace(firstNonEmpty(payload.Repo, payload.Metadata["repo"]))
	normBranch := strings.TrimSpace(firstNonEmpty(payload.Branch, payload.Metadata["branch"]))
	normDraftPath := strings.TrimSpace(payload.Metadata["draft_rel_path"])
	normTargetPath := strings.TrimSpace(payload.Metadata["target_rel_path"])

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
	if draftSHA := strings.TrimSpace(payload.Metadata["draft_sha256"]); draftSHA != "" {
		parts = append(parts, "draft_sha256:"+draftSHA)
	}
	if draftID := strings.TrimSpace(payload.Metadata["draft_id"]); draftID != "" {
		parts = append(parts, "draft_id:"+draftID)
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
	tx, err := s.db.BeginTx(ctx, nil)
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
	const ddl = `
CREATE TABLE IF NOT EXISTS approvals (
	id TEXT PRIMARY KEY,
	kind TEXT NOT NULL,
	status TEXT NOT NULL,
	target_agent TEXT NOT NULL,
	subject TEXT NOT NULL,
	payload_json TEXT NOT NULL DEFAULT '{}',
	channel TEXT NOT NULL DEFAULT '',
	thread_id TEXT NOT NULL DEFAULT '',
	external_ref TEXT NOT NULL DEFAULT '',
	decided_by TEXT NOT NULL DEFAULT '',
	decided_at TEXT NOT NULL DEFAULT '',
	request_id TEXT NOT NULL DEFAULT '',
	created_at TEXT NOT NULL,
	updated_at TEXT NOT NULL
);
CREATE INDEX IF NOT EXISTS idx_approvals_status ON approvals(status, created_at DESC);

CREATE TABLE IF NOT EXISTS alert_cooldowns (
	alert_key TEXT PRIMARY KEY,
	last_sent_at TEXT NOT NULL,
	last_summary TEXT NOT NULL DEFAULT ''
);
`
	if _, err := tx.ExecContext(ctx, ddl); err != nil {
		return errcode.ErrInternal.WithMsg(controlLoopMigrationErrMsg).Wrap(err)
	}
	// Additive task columns for 0-Token Forge PR reconciliation & worktree tracking.
	for _, col := range []struct {
		name string
		def  string
	}{
		{"repo", "TEXT NOT NULL DEFAULT ''"},
		{"pr_number", "INTEGER NOT NULL DEFAULT 0"},
		{"pr_url", "TEXT NOT NULL DEFAULT ''"},
		{"worktree", "TEXT NOT NULL DEFAULT ''"},
		{"source_ref", "TEXT NOT NULL DEFAULT ''"},
	} {
		if err := ensureColumnTx(ctx, tx, "tasks", col.name, col.def); err != nil {
			return err
		}
	}
	if err := ensureColumnTx(ctx, tx, "gate_state", "radar_mode", "TEXT NOT NULL DEFAULT 'DM_DRAFT'"); err != nil {
		return err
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
	rows, err := tx.QueryContext(
		ctx,
		`SELECT id, kind, target_agent, payload_json FROM approvals WHERE TRIM(target_fingerprint) = ''`,
	)
	if err != nil {
		return errcode.ErrInternal.WithMsg(controlLoopMigrationErrMsg).Wrap(err)
	}
	type legacyRow struct {
		id          string
		kind        string
		targetAgent string
		payloadJSON string
	}
	var toUpdate []legacyRow
	for rows.Next() {
		var r legacyRow
		if scanErr := rows.Scan(&r.id, &r.kind, &r.targetAgent, &r.payloadJSON); scanErr != nil {
			_ = rows.Close()
			return errcode.ErrInternal.WithMsg(controlLoopMigrationErrMsg).Wrap(scanErr)
		}
		toUpdate = append(toUpdate, r)
	}
	rowsErr := rows.Err()
	if closeErr := rows.Close(); closeErr != nil && rowsErr == nil {
		rowsErr = closeErr
	}
	if rowsErr != nil {
		return errcode.ErrInternal.WithMsg(controlLoopMigrationErrMsg).Wrap(rowsErr)
	}
	for _, r := range toUpdate {
		fp, fpErr := ComputeApprovalTargetFingerprintFromJSON(r.kind, r.targetAgent, r.payloadJSON)
		if fpErr != nil {
			continue
		}
		if _, updErr := tx.ExecContext(
			ctx,
			`UPDATE approvals SET target_fingerprint = ? WHERE id = ? AND TRIM(target_fingerprint) = ''`,
			fp,
			r.id,
		); updErr != nil {
			return errcode.ErrInternal.WithMsg(controlLoopMigrationErrMsg).Wrap(updErr)
		}
	}
	return nil
}

func (s *Store) ensureColumn(ctx context.Context, table, column, definition string) error {
	tx, err := s.db.BeginTx(ctx, nil)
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

// UpdateTaskStatus transitions a task's canonical status and optionally updates PR metadata.
func (s *Store) UpdateTaskStatus(ctx context.Context, taskID, status, repo string, prNumber int, prURL, worktree string) error {
	now := nowRFC3339()
	res, err := s.db.ExecContext(
		ctx,
		`UPDATE tasks
		 SET status = CASE WHEN ? != '' THEN ? ELSE status END,
		     repo = CASE WHEN ? != '' THEN ? ELSE repo END,
		     pr_number = CASE WHEN ? > 0 THEN ? ELSE pr_number END,
		     pr_url = CASE WHEN ? != '' THEN ? ELSE pr_url END,
		     worktree = CASE WHEN ? != '' THEN ? ELSE worktree END,
		     updated_at = ?
		 WHERE id = ?`,
		status, status,
		repo, repo,
		prNumber, prNumber,
		prURL, prURL,
		worktree, worktree,
		now, taskID,
	)
	if err != nil {
		return errcode.ErrInternal.Wrap(err)
	}
	n, _ := res.RowsAffected()
	if n == 0 {
		return errcode.ErrTaskNotFound.WithMsg(fmt.Sprintf("task %q not found", taskID))
	}
	return nil
}

// ListTasksByStatus returns tasks matching canonical status (e.g. "pr_open").
func (s *Store) ListTasksByStatus(ctx context.Context, status string, limit int) ([]Task, error) {
	if limit <= 0 || limit > 200 {
		limit = 50
	}
	rows, err := s.db.QueryContext(
		ctx,
		`SELECT id, title, agent_name, status, channel, external_id, request_id, repo, pr_number, pr_url, worktree, source_ref, created_at, updated_at
		 FROM tasks WHERE status = ? ORDER BY updated_at ASC LIMIT ?`,
		status, limit,
	)
	if err != nil {
		return nil, errcode.ErrInternal.Wrap(err)
	}
	defer rows.Close()

	out := make([]Task, 0, limit)
	for rows.Next() {
		var t Task
		if scanErr := rows.Scan(
			&t.ID, &t.Title, &t.AgentName, &t.Status, &t.Channel, &t.ExternalID, &t.RequestID,
			&t.Repo, &t.PRNumber, &t.PRURL, &t.Worktree, &t.SourceRef, &t.CreatedAt, &t.UpdatedAt,
		); scanErr != nil {
			return nil, errcode.ErrInternal.Wrap(scanErr)
		}
		out = append(out, t)
	}
	return out, rows.Err()
}

// CreateApproval inserts a new pending ApprovalRequest with a monotonic APR-NNN ID.
func (s *Store) CreateApproval(ctx context.Context, req Approval) (Approval, error) {
	nextID, err := s.nextApprovalID(ctx)
	if err != nil {
		return Approval{}, err
	}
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
	req.ID = nextID
	req.Status = ApprovalPending
	req.CreatedAt = now
	req.UpdatedAt = now

	_, err = s.db.ExecContext(
		ctx,
		`INSERT INTO approvals (id, kind, status, target_agent, subject, payload_json, target_fingerprint, channel, thread_id, external_ref, decided_by, decided_at, request_id, created_at, updated_at)
		 VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, '', '', ?, ?, ?)`,
		req.ID, req.Kind, req.Status, req.TargetAgent, req.Subject, req.PayloadJSON, req.TargetFingerprint,
		req.Channel, req.ThreadID, req.ExternalRef, req.RequestID, req.CreatedAt, req.UpdatedAt,
	)
	if err != nil {
		return Approval{}, errcode.ErrInternal.Wrap(err)
	}
	return req, nil
}

func (s *Store) nextApprovalID(ctx context.Context) (string, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT id FROM approvals`)
	if err != nil {
		return "", errcode.ErrInternal.Wrap(err)
	}
	defer rows.Close()
	maxNum := 0
	for rows.Next() {
		var id string
		if scanErr := rows.Scan(&id); scanErr != nil {
			return "", errcode.ErrInternal.Wrap(scanErr)
		}
		if m := reApprovalNum.FindStringSubmatch(id); len(m) == 2 {
			if n, convErr := strconv.Atoi(m[1]); convErr == nil && n > maxNum {
				maxNum = n
			}
		}
	}
	if err := rows.Err(); err != nil {
		return "", errcode.ErrInternal.Wrap(err)
	}
	return fmt.Sprintf("APR-%03d", maxNum+1), nil
}

// GetApproval fetches one Approval by ID.
func (s *Store) GetApproval(ctx context.Context, id string) (Approval, error) {
	a, err := scanApprovalRow(s.db.QueryRowContext(
		ctx,
		`SELECT `+approvalSelectColumns+` FROM approvals WHERE id = ?`,
		id,
	))
	if errors.Is(err, sql.ErrNoRows) {
		return Approval{}, errcode.ErrTaskNotFound.WithMsg(fmt.Sprintf("approval %q not found", id))
	}
	if err != nil {
		return Approval{}, errcode.ErrInternal.Wrap(err)
	}
	return a, nil
}

// ListApprovals lists approvals optionally filtered by status ("" returns all).
func (s *Store) ListApprovals(ctx context.Context, status string, limit int) ([]Approval, error) {
	if limit <= 0 || limit > 200 {
		limit = 50
	}
	var (
		rows *sql.Rows
		err  error
	)
	if strings.TrimSpace(status) != "" {
		rows, err = s.db.QueryContext(
			ctx,
			`SELECT `+approvalSelectColumns+` FROM approvals WHERE status = ? ORDER BY created_at DESC, id DESC LIMIT ?`,
			status, limit,
		)
	} else {
		rows, err = s.db.QueryContext(
			ctx,
			`SELECT `+approvalSelectColumns+` FROM approvals ORDER BY created_at DESC, id DESC LIMIT ?`,
			limit,
		)
	}
	if err != nil {
		return nil, errcode.ErrInternal.Wrap(err)
	}
	defer rows.Close()

	out := make([]Approval, 0, limit)
	for rows.Next() {
		a, scanErr := scanApprovalRow(rows)
		if scanErr != nil {
			return nil, errcode.ErrInternal.Wrap(scanErr)
		}
		out = append(out, a)
	}
	return out, rows.Err()
}

type approvalRowScanner interface {
	Scan(dest ...any) error
}

func scanApprovalRow(s approvalRowScanner) (Approval, error) {
	var a Approval
	err := s.Scan(
		&a.ID, &a.Kind, &a.Status, &a.TargetAgent, &a.Subject, &a.PayloadJSON, &a.TargetFingerprint,
		&a.Channel, &a.ThreadID, &a.ExternalRef, &a.DecidedBy, &a.DecidedAt,
		&a.RequestID, &a.CreatedAt, &a.UpdatedAt,
	)
	return a, err
}

// TransitionApproval atomically moves an approval from pending to newStatus.
// Returns transitioned=false (idempotent no-op) if the approval was already decided.
func (s *Store) TransitionApproval(ctx context.Context, id, newStatus, actor string) (Approval, bool, error) {
	now := nowRFC3339()
	if actor == "" {
		actor = "operator"
	}
	res, err := s.db.ExecContext(
		ctx,
		`UPDATE approvals SET status = ?, decided_by = ?, decided_at = ?, updated_at = ?
		 WHERE id = ? AND status = ?`,
		newStatus, actor, now, now, id, ApprovalPending,
	)
	if err != nil {
		return Approval{}, false, errcode.ErrInternal.Wrap(err)
	}
	n, _ := res.RowsAffected()
	updated, getErr := s.GetApproval(ctx, id)
	if getErr != nil {
		return Approval{}, false, getErr
	}
	return updated, n > 0, nil
}

// SetApprovalExternalRef binds an external card/message ID to an approval record.
func (s *Store) SetApprovalExternalRef(ctx context.Context, id, externalRef string) error {
	_, err := s.db.ExecContext(
		ctx,
		`UPDATE approvals SET external_ref = ?, updated_at = ? WHERE id = ?`,
		externalRef, nowRFC3339(), id,
	)
	return err
}

// ReopenApproval reverts an approval back to pending if external delivery fails transiently,
// allowing the operator to safely retry the action.
func (s *Store) ReopenApproval(ctx context.Context, id string) error {
	_, err := s.db.ExecContext(
		ctx,
		`UPDATE approvals SET status = ?, decided_by = '', decided_at = '', updated_at = ? WHERE id = ?`,
		ApprovalPending, nowRFC3339(), id,
	)
	if err != nil {
		return errcode.ErrInternal.Wrap(err)
	}
	return nil
}

// ShouldSendAlert returns true if alertKey has not fired within cooldown.
func (s *Store) ShouldSendAlert(ctx context.Context, alertKey string, cooldown time.Duration) (bool, error) {
	if cooldown <= 0 {
		cooldown = 12 * time.Hour
	}
	var lastSent string
	err := s.db.QueryRowContext(ctx, `SELECT last_sent_at FROM alert_cooldowns WHERE alert_key = ?`, alertKey).Scan(&lastSent)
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
	_, err := s.db.ExecContext(
		ctx,
		`INSERT INTO alert_cooldowns (alert_key, last_sent_at, last_summary)
		 VALUES (?, ?, ?)
		 ON CONFLICT(alert_key) DO UPDATE SET last_sent_at = excluded.last_sent_at, last_summary = excluded.last_summary`,
		alertKey, nowRFC3339(), logger.RedactSecrets(summary),
	)
	if err != nil {
		return errcode.ErrInternal.Wrap(err)
	}
	return nil
}
