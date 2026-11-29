// Package store implements XTwin's pure-Go SQLite source-of-truth store for
// gate policies, tasks, concurrency slots, immutable audit logs, and composite sync cursors.
package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"

	_ "modernc.org/sqlite" // Pure-Go SQLite driver (CGO_ENABLED=0).

	"github.com/double12gzh/xtwin/pkg/errcode"
	"github.com/double12gzh/xtwin/pkg/logger"
)

// Store wraps an embedded SQLite database serving as XTwin's local source of truth.
type Store struct {
	db           *sql.DB
	dbPath       string
	taskIDPrefix string
	taskNumRe    *regexp.Regexp
}

// GateState holds the persisted approval gate, radar policy, and pause switch state.
type GateState struct {
	Mode         string `json:"mode"`
	Paused       bool   `json:"paused"`
	ExecutorType string `json:"executor_type"`
	RadarMode    string `json:"radar_mode,omitempty"`
	UpdatedAt    string `json:"updated_at"`
	UpdatedBy    string `json:"updated_by"`
}

// Task represents a tracked work item in the local store.
type Task struct {
	ID         string `json:"id"`
	Title      string `json:"title"`
	AgentName  string `json:"agent_name"`
	Status     string `json:"status"`
	Channel    string `json:"channel,omitempty"`
	ExternalID string `json:"external_id,omitempty"`
	RequestID  string `json:"request_id,omitempty"`
	Repo       string `json:"repo,omitempty"`
	PRNumber   int    `json:"pr_number,omitempty"`
	PRURL      string `json:"pr_url,omitempty"`
	Worktree   string `json:"worktree,omitempty"`
	SourceRef  string `json:"source_ref,omitempty"`
	CreatedAt  string `json:"created_at"`
	UpdatedAt  string `json:"updated_at"`
}

// AuditEntry records a single write operation or execution event for enterprise traceability.
type AuditEntry struct {
	ID         int64  `json:"id"`
	RequestID  string `json:"request_id"`
	Actor      string `json:"actor"`
	Action     string `json:"action"`
	Target     string `json:"target"`
	Status     string `json:"status"`
	Summary    string `json:"summary"`
	DurationMS int64  `json:"duration_ms"`
	CreatedAt  string `json:"created_at"`
}

// SyncCursor tracks a monotonic composite watermark (cursor_time, cursor_id) to prevent
// long-running async event loss during incremental polling.
type SyncCursor struct {
	Key        string `json:"key"`
	CursorTime string `json:"cursor_time"`
	CursorID   string `json:"cursor_id"`
	UpdatedAt  string `json:"updated_at"`
}

type openLockEntry struct {
	mu   sync.Mutex
	refs int
}

var (
	openLocksMu sync.Mutex
	openLocks   = make(map[string]*openLockEntry)
)

func acquireOpenLock(dbPath string) func() {
	key := filepath.Clean(dbPath)
	if abs, err := filepath.Abs(key); err == nil {
		key = abs
	}

	openLocksMu.Lock()
	entry, ok := openLocks[key]
	if !ok {
		entry = &openLockEntry{}
		openLocks[key] = entry
	}
	entry.refs++
	openLocksMu.Unlock()

	entry.mu.Lock()
	return func() {
		entry.mu.Unlock()
		openLocksMu.Lock()
		entry.refs--
		if entry.refs == 0 {
			delete(openLocks, key)
		}
		openLocksMu.Unlock()
	}
}

func isSQLiteBusy(err error) bool {
	if err == nil {
		return false
	}
	var sqlErr interface{ Code() int }
	if errors.As(err, &sqlErr) {
		// SQLITE_BUSY (5) and SQLITE_LOCKED (6), including extended codes (e.g. 517).
		code := sqlErr.Code() & 0xff
		if code == 5 || code == 6 {
			return true
		}
	}
	msg := strings.ToLower(err.Error())
	return strings.Contains(msg, "database is locked") ||
		strings.Contains(msg, "database table is locked") ||
		strings.Contains(msg, "sqlite_busy") ||
		strings.Contains(msg, "sqlite_locked")
}

func retryOnSQLiteBusy(ctx context.Context, budget time.Duration, fn func() error) error {
	deadline := time.Now().Add(budget)
	backoff := 10 * time.Millisecond
	for {
		err := fn()
		if err == nil || !isSQLiteBusy(err) {
			return err
		}
		if ctx.Err() != nil || !time.Now().Before(deadline) {
			return err
		}
		wait := backoff
		if remaining := time.Until(deadline); wait > remaining {
			wait = remaining
		}
		timer := time.NewTimer(wait)
		select {
		case <-ctx.Done():
			timer.Stop()
			return ctx.Err()
		case <-timer.C:
		}
		if backoff < 100*time.Millisecond {
			backoff *= 2
			if backoff > 100*time.Millisecond {
				backoff = 100 * time.Millisecond
			}
		}
	}
}

// Open opens or initializes the workspace SQLite store under dataDir.
func Open(ctx context.Context, dataDir, taskIDPrefix, defaultGateMode, defaultExecutor string) (*Store, error) {
	if err := os.MkdirAll(dataDir, 0o750); err != nil {
		return nil, errcode.ErrInternal.Wrap(err)
	}
	prefix := strings.ToUpper(strings.TrimSpace(taskIDPrefix))
	if prefix == "" {
		prefix = "T"
	}
	dbPath := filepath.Join(dataDir, "xtwin.db")
	unlock := acquireOpenLock(dbPath)
	defer unlock()

	dsn := fmt.Sprintf("file:%s?_pragma=journal_mode(WAL)&_pragma=busy_timeout(5000)&_pragma=foreign_keys(ON)&_txlock=immediate", dbPath)
	db, err := sql.Open("sqlite", dsn)
	if err != nil {
		return nil, errcode.ErrInternal.Wrap(err)
	}
	db.SetMaxOpenConns(1)

	st := &Store{
		db:           db,
		dbPath:       dbPath,
		taskIDPrefix: prefix,
		taskNumRe:    regexp.MustCompile(`^` + regexp.QuoteMeta(prefix) + `-(\d+)$`),
	}
	if err := retryOnSQLiteBusy(ctx, 3*time.Second, func() error {
		if pingErr := db.PingContext(ctx); pingErr != nil {
			return errcode.ErrInternal.WithMsg("sqlite ping failed").Wrap(pingErr)
		}
		return st.migrate(ctx, defaultGateMode, defaultExecutor)
	}); err != nil {
		_ = db.Close()
		return nil, err
	}
	return st, nil
}

// Close releases the underlying SQLite connection.
func (s *Store) Close() error {
	if s == nil || s.db == nil {
		return nil
	}
	return s.db.Close()
}

// DBPath returns the absolute path of the SQLite file.
func (s *Store) DBPath() string {
	return s.dbPath
}

func (s *Store) migrate(ctx context.Context, defaultGateMode, defaultExecutor string) error {
	const ddl = `
CREATE TABLE IF NOT EXISTS gate_state (
	id INTEGER PRIMARY KEY CHECK (id = 1),
	mode TEXT NOT NULL,
	paused INTEGER NOT NULL DEFAULT 0,
	executor_type TEXT NOT NULL,
	updated_at TEXT NOT NULL,
	updated_by TEXT NOT NULL DEFAULT 'system'
);

CREATE TABLE IF NOT EXISTS tasks (
	id TEXT PRIMARY KEY,
	title TEXT NOT NULL,
	agent_name TEXT NOT NULL,
	status TEXT NOT NULL,
	channel TEXT NOT NULL DEFAULT '',
	external_id TEXT NOT NULL DEFAULT '',
	request_id TEXT NOT NULL DEFAULT '',
	created_at TEXT NOT NULL,
	updated_at TEXT NOT NULL
);

CREATE TABLE IF NOT EXISTS slots (
	resource TEXT PRIMARY KEY,
	holder TEXT NOT NULL,
	agent_name TEXT NOT NULL,
	stage TEXT NOT NULL DEFAULT '',
	updated_at TEXT NOT NULL
);

CREATE TABLE IF NOT EXISTS audit_logs (
	id INTEGER PRIMARY KEY AUTOINCREMENT,
	request_id TEXT NOT NULL,
	actor TEXT NOT NULL,
	action TEXT NOT NULL,
	target TEXT NOT NULL,
	status TEXT NOT NULL,
	summary TEXT NOT NULL,
	duration_ms INTEGER NOT NULL DEFAULT 0,
	created_at TEXT NOT NULL
);
CREATE INDEX IF NOT EXISTS idx_audit_logs_created_at ON audit_logs(created_at DESC);
CREATE INDEX IF NOT EXISTS idx_audit_logs_request_id ON audit_logs(request_id);

CREATE TABLE IF NOT EXISTS sync_cursors (
	key TEXT PRIMARY KEY,
	cursor_time TEXT NOT NULL,
	cursor_id TEXT NOT NULL,
	updated_at TEXT NOT NULL
);
`
	if defaultGateMode == "" {
		defaultGateMode = "AUTO"
	}
	if defaultExecutor == "" {
		defaultExecutor = "echo"
	}

	const sqliteMigrationErrMsg = "sqlite migration failed"

	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return errcode.ErrInternal.WithMsg(sqliteMigrationErrMsg).Wrap(err)
	}
	defer func() { _ = tx.Rollback() }()

	if _, err := tx.ExecContext(ctx, ddl); err != nil {
		return errcode.ErrInternal.WithMsg(sqliteMigrationErrMsg).Wrap(err)
	}
	if _, err := tx.ExecContext(
		ctx,
		`INSERT OR IGNORE INTO gate_state (id, mode, paused, executor_type, updated_at, updated_by) VALUES (1, ?, 0, ?, ?, 'init')`,
		defaultGateMode,
		defaultExecutor,
		nowRFC3339(),
	); err != nil {
		return errcode.ErrInternal.WithMsg(sqliteMigrationErrMsg).Wrap(err)
	}
	if err := migrateControlLoopTx(ctx, tx); err != nil {
		return err
	}
	if err := migrateReliabilityTx(ctx, tx); err != nil {
		return err
	}
	if err := migrateKnowledgeTx(ctx, tx); err != nil {
		return err
	}
	if err := tx.Commit(); err != nil {
		return errcode.ErrInternal.WithMsg(sqliteMigrationErrMsg).Wrap(err)
	}
	return nil
}

// GetGateState reads the current gate configuration from SQLite.
func (s *Store) GetGateState(ctx context.Context) (GateState, error) {
	var gs GateState
	var paused int
	err := s.db.QueryRowContext(
		ctx,
		`SELECT mode, paused, executor_type, radar_mode, updated_at, updated_by FROM gate_state WHERE id = 1`,
	).Scan(&gs.Mode, &paused, &gs.ExecutorType, &gs.RadarMode, &gs.UpdatedAt, &gs.UpdatedBy)
	if err != nil {
		return GateState{}, errcode.ErrInternal.Wrap(err)
	}
	gs.Paused = paused != 0
	if strings.TrimSpace(gs.RadarMode) == "" {
		gs.RadarMode = "DM_DRAFT"
	}
	return gs, nil
}

const defaultSystemActor = "system"

// SetGateMode updates the persisted approval gate mode.
func (s *Store) SetGateMode(ctx context.Context, mode, actor string) (GateState, error) {
	now := nowRFC3339()
	if actor == "" {
		actor = defaultSystemActor
	}
	if _, err := s.db.ExecContext(
		ctx,
		`UPDATE gate_state SET mode = ?, updated_at = ?, updated_by = ? WHERE id = 1`,
		strings.ToUpper(strings.TrimSpace(mode)),
		now,
		actor,
	); err != nil {
		return GateState{}, errcode.ErrInternal.Wrap(err)
	}
	return s.GetGateState(ctx)
}

// SetPaused toggles the global emergency pause flag.
func (s *Store) SetPaused(ctx context.Context, paused bool, actor string) (GateState, error) {
	p := 0
	if paused {
		p = 1
	}
	if actor == "" {
		actor = defaultSystemActor
	}
	if _, err := s.db.ExecContext(
		ctx,
		`UPDATE gate_state SET paused = ?, updated_at = ?, updated_by = ? WHERE id = 1`,
		p,
		nowRFC3339(),
		actor,
	); err != nil {
		return GateState{}, errcode.ErrInternal.Wrap(err)
	}
	return s.GetGateState(ctx)
}

// SetExecutorType updates the persisted active executor backend in SQLite.
func (s *Store) SetExecutorType(ctx context.Context, executorType, actor string) (GateState, error) {
	if actor == "" {
		actor = defaultSystemActor
	}
	if _, err := s.db.ExecContext(
		ctx,
		`UPDATE gate_state SET executor_type = ?, updated_at = ?, updated_by = ? WHERE id = 1`,
		strings.ToLower(strings.TrimSpace(executorType)),
		nowRFC3339(),
		actor,
	); err != nil {
		return GateState{}, errcode.ErrInternal.Wrap(err)
	}
	return s.GetGateState(ctx)
}

// SetRadarMode updates the persisted mention-radar action policy (DM_DRAFT | AUTO_LOW_RISK | OFF).
func (s *Store) SetRadarMode(ctx context.Context, radarMode, actor string) (GateState, error) {
	if actor == "" {
		actor = defaultSystemActor
	}
	if _, err := s.db.ExecContext(
		ctx,
		`UPDATE gate_state SET radar_mode = ?, updated_at = ?, updated_by = ? WHERE id = 1`,
		strings.ToUpper(strings.TrimSpace(radarMode)),
		nowRFC3339(),
		actor,
	); err != nil {
		return GateState{}, errcode.ErrInternal.Wrap(err)
	}
	return s.GetGateState(ctx)
}

// CreateTask allocates the next configurable-prefix task ID (e.g. T-001) and persists the task.
func (s *Store) CreateTask(ctx context.Context, title, agentName, status, channel, externalID, requestID string) (Task, error) {
	nextID, err := s.nextTaskID(ctx)
	if err != nil {
		return Task{}, err
	}
	if status == "" {
		status = "open"
	}
	now := nowRFC3339()
	t := Task{
		ID:         nextID,
		Title:      strings.TrimSpace(title),
		AgentName:  strings.TrimSpace(agentName),
		Status:     status,
		Channel:    channel,
		ExternalID: externalID,
		RequestID:  requestID,
		CreatedAt:  now,
		UpdatedAt:  now,
	}
	_, err = s.db.ExecContext(
		ctx,
		`INSERT INTO tasks (id, title, agent_name, status, channel, external_id, request_id, created_at, updated_at)
		 VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		t.ID, t.Title, t.AgentName, t.Status, t.Channel, t.ExternalID, t.RequestID, t.CreatedAt, t.UpdatedAt,
	)
	if err != nil {
		return Task{}, errcode.ErrInternal.Wrap(err)
	}
	return t, nil
}

// ListTasks returns up to limit recent tasks from SQLite.
func (s *Store) ListTasks(ctx context.Context, limit int) ([]Task, error) {
	if limit <= 0 || limit > 200 {
		limit = 50
	}
	rows, err := s.db.QueryContext(
		ctx,
		`SELECT id, title, agent_name, status, channel, external_id, request_id, repo, pr_number, pr_url, worktree, source_ref, created_at, updated_at
		 FROM tasks ORDER BY created_at DESC, id DESC LIMIT ?`,
		limit,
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

func (s *Store) nextTaskID(ctx context.Context) (string, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT id FROM tasks`)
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
		if m := s.taskNumRe.FindStringSubmatch(id); len(m) == 2 {
			if n, convErr := strconv.Atoi(m[1]); convErr == nil && n > maxNum {
				maxNum = n
			}
		}
	}
	if err := rows.Err(); err != nil {
		return "", errcode.ErrInternal.Wrap(err)
	}
	return fmt.Sprintf("%s-%03d", s.taskIDPrefix, maxNum+1), nil
}

// AcquireSlot takes an exclusive concurrency lock on resource for holder.
func (s *Store) AcquireSlot(ctx context.Context, resource, holder, agentName, stage string) error {
	var existing string
	err := s.db.QueryRowContext(ctx, `SELECT holder FROM slots WHERE resource = ?`, resource).Scan(&existing)
	if err == nil {
		if existing == holder {
			_, updErr := s.db.ExecContext(
				ctx,
				`UPDATE slots SET agent_name = ?, stage = ?, updated_at = ? WHERE resource = ?`,
				agentName, stage, nowRFC3339(), resource,
			)
			return updErr
		}
		return errcode.ErrSlotLocked.WithMsg(fmt.Sprintf("resource %q locked by %q", resource, existing))
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return errcode.ErrInternal.Wrap(err)
	}
	_, err = s.db.ExecContext(
		ctx,
		`INSERT INTO slots (resource, holder, agent_name, stage, updated_at) VALUES (?, ?, ?, ?, ?)`,
		resource, holder, agentName, stage, nowRFC3339(),
	)
	if err != nil {
		return errcode.ErrInternal.Wrap(err)
	}
	return nil
}

// ReleaseSlot frees resource if it is currently held by holder.
func (s *Store) ReleaseSlot(ctx context.Context, resource, holder string) error {
	var existing string
	err := s.db.QueryRowContext(ctx, `SELECT holder FROM slots WHERE resource = ?`, resource).Scan(&existing)
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil {
		return errcode.ErrInternal.Wrap(err)
	}
	if existing != holder {
		return errcode.ErrSlotMismatch.WithMsg(fmt.Sprintf("resource %q held by %q, not %q", resource, existing, holder))
	}
	_, err = s.db.ExecContext(ctx, `DELETE FROM slots WHERE resource = ?`, resource)
	return err
}

// RecordAudit inserts a redacted immutable audit record.
func (s *Store) RecordAudit(ctx context.Context, entry AuditEntry) error {
	if entry.CreatedAt == "" {
		entry.CreatedAt = nowRFC3339()
	}
	if entry.RequestID == "" {
		entry.RequestID = logger.RequestIDFromContext(ctx)
	}
	_, err := s.db.ExecContext(
		ctx,
		`INSERT INTO audit_logs (request_id, actor, action, target, status, summary, duration_ms, created_at)
		 VALUES (?, ?, ?, ?, ?, ?, ?, ?)`,
		entry.RequestID,
		entry.Actor,
		entry.Action,
		entry.Target,
		entry.Status,
		logger.RedactSecrets(entry.Summary),
		entry.DurationMS,
		entry.CreatedAt,
	)
	if err != nil {
		return errcode.ErrInternal.Wrap(err)
	}
	return nil
}

// ListAudits returns the most recent limit audit entries.
func (s *Store) ListAudits(ctx context.Context, limit int) ([]AuditEntry, error) {
	if limit <= 0 || limit > 200 {
		limit = 20
	}
	rows, err := s.db.QueryContext(
		ctx,
		`SELECT id, request_id, actor, action, target, status, summary, duration_ms, created_at
		 FROM audit_logs ORDER BY id DESC LIMIT ?`,
		limit,
	)
	if err != nil {
		return nil, errcode.ErrInternal.Wrap(err)
	}
	defer rows.Close()

	out := make([]AuditEntry, 0, limit)
	for rows.Next() {
		var e AuditEntry
		if scanErr := rows.Scan(&e.ID, &e.RequestID, &e.Actor, &e.Action, &e.Target, &e.Status, &e.Summary, &e.DurationMS, &e.CreatedAt); scanErr != nil {
			return nil, errcode.ErrInternal.Wrap(scanErr)
		}
		out = append(out, e)
	}
	return out, rows.Err()
}

// AdvanceCursor atomically advances a composite cursor only when (cursorTime, cursorID) strictly moves forward.
func (s *Store) AdvanceCursor(ctx context.Context, key, cursorTime, cursorID string) (bool, error) {
	var prevTime, prevID string
	err := s.db.QueryRowContext(ctx, `SELECT cursor_time, cursor_id FROM sync_cursors WHERE key = ?`, key).Scan(&prevTime, &prevID)
	if err == nil {
		if cursorTime < prevTime || (cursorTime == prevTime && cursorID <= prevID) {
			return false, nil
		}
	} else if !errors.Is(err, sql.ErrNoRows) {
		return false, errcode.ErrInternal.Wrap(err)
	}

	_, err = s.db.ExecContext(
		ctx,
		`INSERT INTO sync_cursors (key, cursor_time, cursor_id, updated_at)
		 VALUES (?, ?, ?, ?)
		 ON CONFLICT(key) DO UPDATE SET cursor_time = excluded.cursor_time, cursor_id = excluded.cursor_id, updated_at = excluded.updated_at`,
		key, cursorTime, cursorID, nowRFC3339(),
	)
	if err != nil {
		return false, errcode.ErrInternal.Wrap(err)
	}
	return true, nil
}

// ListCursors returns all persisted sync cursors for freshness health reporting.
func (s *Store) ListCursors(ctx context.Context) ([]SyncCursor, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT key, cursor_time, cursor_id, updated_at FROM sync_cursors ORDER BY key ASC`)
	if err != nil {
		return nil, errcode.ErrInternal.Wrap(err)
	}
	defer rows.Close()

	var out []SyncCursor
	for rows.Next() {
		var c SyncCursor
		if scanErr := rows.Scan(&c.Key, &c.CursorTime, &c.CursorID, &c.UpdatedAt); scanErr != nil {
			return nil, errcode.ErrInternal.Wrap(scanErr)
		}
		out = append(out, c)
	}
	return out, rows.Err()
}

func nowRFC3339() string {
	return time.Now().UTC().Format(time.RFC3339)
}
