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

	"github.com/double12gzh/xtwin/internal/store/sqlcgen"
	"github.com/double12gzh/xtwin/pkg/errcode"
)

const (
	defaultSQLiteReadPoolConns        = 4
	defaultSQLiteControlReadPoolConns = 2
)

// Store wraps an embedded SQLite database serving as XTwin's local source of truth.
// Write transactions serialize on db (MaxOpenConns=1, _txlock=immediate), heavy KB/analytics
// snapshots run on readDB (mode=ro, query_only=ON, 4 conns), and lightweight control-plane
// reads run on an isolated controlReadDB pool (mode=ro, query_only=ON, 2 conns).
type Store struct {
	dbMu               sync.RWMutex
	db                 *sql.DB
	queries            *sqlcgen.Queries
	readDB             *sql.DB
	readQueries        *sqlcgen.Queries
	controlReadDB      *sql.DB
	controlReadQueries *sqlcgen.Queries
	dbPath             string
	taskIDPrefix       string
	taskNumRe          *regexp.Regexp
}

type corruptDetectingDBTX struct {
	db     *sql.DB
	dbPath string
}

func (d *corruptDetectingDBTX) wrap(err error) error {
	if err != nil && IsSQLiteCorruptError(err) {
		_, _ = snapshotCorruptSQLiteFile(d.dbPath)
		return errcode.ErrStoreCorrupt.WithMsg(fmt.Sprintf("sqlite database corrupt at %s", d.dbPath)).Wrap(err)
	}
	return err
}

func (d *corruptDetectingDBTX) ExecContext(ctx context.Context, query string, args ...any) (sql.Result, error) {
	if d == nil || d.db == nil {
		return nil, errcode.ErrConfigInvalid.WithMsg("sqlite store is closed")
	}
	res, err := d.db.ExecContext(ctx, query, args...)
	return res, d.wrap(err)
}

func (d *corruptDetectingDBTX) PrepareContext(ctx context.Context, query string) (*sql.Stmt, error) {
	if d == nil || d.db == nil {
		return nil, errcode.ErrConfigInvalid.WithMsg("sqlite store is closed")
	}
	stmt, err := d.db.PrepareContext(ctx, query)
	return stmt, d.wrap(err)
}

func (d *corruptDetectingDBTX) QueryContext(ctx context.Context, query string, args ...any) (*sql.Rows, error) {
	if d == nil || d.db == nil {
		return nil, errcode.ErrConfigInvalid.WithMsg("sqlite store is closed")
	}
	rows, err := d.db.QueryContext(ctx, query, args...)
	return rows, d.wrap(err)
}

func (d *corruptDetectingDBTX) QueryRowContext(ctx context.Context, query string, args ...any) *sql.Row {
	return d.db.QueryRowContext(ctx, query, args...)
}

func (s *Store) dbConn() *sql.DB {
	if s == nil {
		return nil
	}
	s.dbMu.RLock()
	db := s.db
	s.dbMu.RUnlock()
	return db
}

func (s *Store) openDB() (*sql.DB, error) {
	db := s.dbConn()
	if db == nil {
		return nil, errcode.ErrConfigInvalid.WithMsg("sqlite store is closed")
	}
	return db, nil
}

func (s *Store) openReadDB() (*sql.DB, error) {
	if s == nil {
		return nil, errcode.ErrConfigInvalid.WithMsg("sqlite store is closed")
	}
	s.dbMu.RLock()
	rdb := s.readDB
	db := s.db
	s.dbMu.RUnlock()
	if rdb != nil {
		return rdb, nil
	}
	if db == nil {
		return nil, errcode.ErrConfigInvalid.WithMsg("sqlite store is closed")
	}
	return db, nil
}

func (s *Store) beginReadTx(ctx context.Context) (*sql.Tx, error) {
	db, err := s.openReadDB()
	if err != nil {
		return nil, err
	}
	return db.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
}

func (s *Store) rq() *sqlcgen.Queries {
	s.dbMu.RLock()
	rq := s.readQueries
	rdb := s.readDB
	dbPath := s.dbPath
	s.dbMu.RUnlock()
	if rq != nil {
		return rq
	}
	if rdb != nil {
		return sqlcgen.New(&corruptDetectingDBTX{db: rdb, dbPath: dbPath})
	}
	return s.q()
}

func (s *Store) crq() *sqlcgen.Queries {
	s.dbMu.RLock()
	crq := s.controlReadQueries
	crdb := s.controlReadDB
	dbPath := s.dbPath
	s.dbMu.RUnlock()
	if crq != nil {
		return crq
	}
	if crdb != nil {
		return sqlcgen.New(&corruptDetectingDBTX{db: crdb, dbPath: dbPath})
	}
	return s.rq()
}

func sqliteWriteDSN(dbPath string) string {
	return fmt.Sprintf("file:%s?_pragma=journal_mode(WAL)&_pragma=synchronous(FULL)&_pragma=busy_timeout(5000)&_pragma=foreign_keys(ON)&_txlock=immediate", dbPath)
}

func openSQLiteReadPool(dbPath string) (*sql.DB, error) {
	return openSQLiteReadPoolWithSize(dbPath, defaultSQLiteReadPoolConns)
}

func openSQLiteControlReadPool(dbPath string) (*sql.DB, error) {
	return openSQLiteReadPoolWithSize(dbPath, defaultSQLiteControlReadPoolConns)
}

func openSQLiteReadPoolWithSize(dbPath string, maxConns int) (*sql.DB, error) {
	if maxConns <= 0 {
		maxConns = defaultSQLiteReadPoolConns
	}
	dsn := fmt.Sprintf("file:%s?mode=ro&_pragma=busy_timeout(5000)&_pragma=query_only(ON)&_pragma=foreign_keys(ON)", dbPath)
	rdb, err := sql.Open("sqlite", dsn)
	if err != nil {
		return nil, errcode.ErrInternal.Wrap(err)
	}
	rdb.SetMaxOpenConns(maxConns)
	rdb.SetMaxIdleConns(maxConns)
	return rdb, nil
}

func (s *Store) openDBAndQueries() (*sql.DB, *sqlcgen.Queries, error) {
	if s == nil {
		return nil, nil, errcode.ErrConfigInvalid.WithMsg("sqlite store is closed")
	}
	s.dbMu.RLock()
	db := s.db
	q := s.queries
	dbPath := s.dbPath
	s.dbMu.RUnlock()
	if db == nil {
		return nil, nil, errcode.ErrConfigInvalid.WithMsg("sqlite store is closed")
	}
	if q == nil {
		q = sqlcgen.New(&corruptDetectingDBTX{db: db, dbPath: dbPath})
	}
	return db, q, nil
}

func (s *Store) beginTx(ctx context.Context, opts *sql.TxOptions) (*sql.Tx, error) {
	db, err := s.openDB()
	if err != nil {
		return nil, err
	}
	return db.BeginTx(ctx, opts)
}

func (s *Store) q() *sqlcgen.Queries {
	s.dbMu.RLock()
	q := s.queries
	db := s.db
	dbPath := s.dbPath
	s.dbMu.RUnlock()
	if q != nil {
		return q
	}
	return sqlcgen.New(&corruptDetectingDBTX{db: db, dbPath: dbPath})
}

func (s *Store) wrapSQLiteErr(err error) error {
	if err == nil {
		return nil
	}
	if IsSQLiteCorruptError(err) {
		_, _ = snapshotCorruptSQLiteFile(s.dbPath)
		return errcode.ErrStoreCorrupt.WithMsg(fmt.Sprintf("sqlite database corrupt at %s", s.dbPath)).Wrap(err)
	}
	var ec *errcode.ErrCode
	if errors.As(err, &ec) {
		return err
	}
	return errcode.ErrInternal.Wrap(err)
}

// GateState holds the persisted approval gate, radar policy, and pause switch state.
type GateState struct {
	Mode         string `json:"mode"`
	Paused       bool   `json:"paused"`
	PausedAt     string `json:"paused_at,omitempty"`
	ExecutorType string `json:"executor_type"`
	RadarMode    string `json:"radar_mode,omitempty"`
	UpdatedAt    string `json:"updated_at"`
	UpdatedBy    string `json:"updated_by"`
}

// Task represents a tracked work item in the local store.
type Task struct {
	ID                 string `json:"id"`
	Title              string `json:"title"`
	AgentName          string `json:"agent_name"`
	Status             string `json:"status"`
	Channel            string `json:"channel,omitempty"`
	ExternalID         string `json:"external_id,omitempty"`
	RequestID          string `json:"request_id,omitempty"`
	Repo               string `json:"repo,omitempty"`
	PRNumber           int    `json:"pr_number,omitempty"`
	PRURL              string `json:"pr_url,omitempty"`
	Worktree           string `json:"worktree,omitempty"`
	SourceRef          string `json:"source_ref,omitempty"`
	HopCount           int    `json:"hop_count"`
	CoderAgent         string `json:"coder_agent,omitempty"`
	ReviewedBy         string `json:"reviewed_by,omitempty"`
	ReviewSHA          string `json:"review_sha,omitempty"`
	ReviewVerdict      string `json:"review_verdict,omitempty"`
	PolicyVersion      string `json:"policy_version,omitempty"`
	MandateBasisJSON   string `json:"mandate_basis_json,omitempty"`
	PausedAt           string `json:"paused_at,omitempty"`
	PauseAccumulatedMS int64  `json:"pause_accumulated_ms,omitempty"`
	DeadlineAt         string `json:"deadline_at,omitempty"`
	CreatedAt          string `json:"created_at"`
	UpdatedAt          string `json:"updated_at"`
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

	if err := inspectExistingSQLiteHeader(dbPath); err != nil {
		return nil, err
	}

	dsn := sqliteWriteDSN(dbPath)
	db, err := sql.Open("sqlite", dsn)
	if err != nil {
		return nil, errcode.ErrInternal.Wrap(err)
	}
	db.SetMaxOpenConns(1)

	st := &Store{
		db:           db,
		queries:      sqlcgen.New(&corruptDetectingDBTX{db: db, dbPath: dbPath}),
		dbPath:       dbPath,
		taskIDPrefix: prefix,
		taskNumRe:    regexp.MustCompile(`^` + regexp.QuoteMeta(prefix) + `-(\d+)$`),
	}
	if err := retryOnSQLiteBusy(ctx, 3*time.Second, func() error {
		if pingErr := db.PingContext(ctx); pingErr != nil {
			if IsSQLiteCorruptError(pingErr) {
				_, _ = snapshotCorruptSQLiteFile(dbPath)
				return errcode.ErrStoreCorrupt.WithMsg(fmt.Sprintf("sqlite database corrupt at %s", dbPath)).Wrap(pingErr)
			}
			return errcode.ErrInternal.WithMsg("sqlite ping failed").Wrap(pingErr)
		}
		if migErr := st.migrate(ctx, defaultGateMode, defaultExecutor); migErr != nil {
			if IsSQLiteCorruptError(migErr) {
				_, _ = snapshotCorruptSQLiteFile(dbPath)
				return errcode.ErrStoreCorrupt.WithMsg(fmt.Sprintf("sqlite database corrupt at %s", dbPath)).Wrap(migErr)
			}
			return migErr
		}
		return nil
	}); err != nil {
		_ = db.Close()
		return nil, err
	}
	readDB, err := openSQLiteReadPool(dbPath)
	if err != nil {
		_ = db.Close()
		return nil, err
	}
	if err := retryOnSQLiteBusy(ctx, 3*time.Second, func() error {
		if pingErr := readDB.PingContext(ctx); pingErr != nil {
			return errcode.ErrInternal.WithMsg("sqlite read pool ping failed").Wrap(pingErr)
		}
		return nil
	}); err != nil {
		_ = readDB.Close()
		_ = db.Close()
		return nil, err
	}
	controlReadDB, err := openSQLiteControlReadPool(dbPath)
	if err != nil {
		_ = readDB.Close()
		_ = db.Close()
		return nil, err
	}
	if err := retryOnSQLiteBusy(ctx, 3*time.Second, func() error {
		if pingErr := controlReadDB.PingContext(ctx); pingErr != nil {
			return errcode.ErrInternal.WithMsg("sqlite control read pool ping failed").Wrap(pingErr)
		}
		return nil
	}); err != nil {
		_ = controlReadDB.Close()
		_ = readDB.Close()
		_ = db.Close()
		return nil, err
	}
	st.readDB = readDB
	st.readQueries = sqlcgen.New(&corruptDetectingDBTX{db: readDB, dbPath: dbPath})
	st.controlReadDB = controlReadDB
	st.controlReadQueries = sqlcgen.New(&corruptDetectingDBTX{db: controlReadDB, dbPath: dbPath})
	return st, nil
}

// Close releases the underlying SQLite writer and WAL read-pool connections.
// Leaving the closed *sql.DB handles in place ensures subsequent queries return
// sql.ErrConnDone rather than dereferencing a nil handle during shutdown races.
func (s *Store) Close() error {
	if s == nil {
		return nil
	}
	s.dbMu.Lock()
	crdb := s.controlReadDB
	rdb := s.readDB
	db := s.db
	s.dbMu.Unlock()
	var firstErr error
	if crdb != nil {
		if err := crdb.Close(); err != nil {
			firstErr = err
		}
	}
	if rdb != nil {
		if err := rdb.Close(); err != nil && firstErr == nil {
			firstErr = err
		}
	}
	if db != nil {
		if err := db.Close(); err != nil && firstErr == nil {
			firstErr = err
		}
	}
	return firstErr
}

// DBPath returns the absolute path of the SQLite file.
func (s *Store) DBPath() string {
	return s.dbPath
}

// BackendName returns the logical storage engine identifier ("sqlite").
func (s *Store) BackendName() string {
	return "sqlite"
}

// BackendInfo returns a human-readable, secret-free backend status prefix for health diagnostics.
func (s *Store) BackendInfo() string {
	return fmt.Sprintf("SQLite ready at %s", s.dbPath)
}

func (s *Store) migrate(ctx context.Context, defaultGateMode, defaultExecutor string) error {
	db, q, err := s.openDBAndQueries()
	if err != nil {
		return err
	}
	return migrateDB(ctx, db, q, defaultGateMode, defaultExecutor)
}

func migrateDB(ctx context.Context, db *sql.DB, q *sqlcgen.Queries, defaultGateMode, defaultExecutor string) error {
	if defaultGateMode == "" {
		defaultGateMode = "AUTO"
	}
	if defaultExecutor == "" {
		defaultExecutor = "echo"
	}

	const sqliteMigrationErrMsg = "sqlite migration failed"

	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return errcode.ErrInternal.WithMsg(sqliteMigrationErrMsg).Wrap(err)
	}
	defer func() { _ = tx.Rollback() }()

	if err := execEmbeddedMigrationTx(ctx, tx, migrationCore, sqliteMigrationErrMsg); err != nil {
		return err
	}
	if err := q.WithTx(tx).SeedGateState(ctx, sqlcgen.SeedGateStateParams{
		Mode:         defaultGateMode,
		ExecutorType: defaultExecutor,
		UpdatedAt:    nowRFC3339(),
	}); err != nil {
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
	if err := migrateAwaitingCluesTx(ctx, tx); err != nil {
		return err
	}
	if err := migrateReviewVerdictTx(ctx, tx); err != nil {
		return err
	}
	if err := migrateScheduledActionExpiryTx(ctx, tx); err != nil {
		return err
	}
	if err := migrateTasksAuditFTS5Tx(ctx, tx); err != nil {
		return err
	}
	if err := migrateThreadSubscriptionsTx(ctx, tx); err != nil {
		return err
	}
	if err := migrateMandatePauseTx(ctx, tx); err != nil {
		return err
	}
	if err := migrateDeferredNotBeforeTx(ctx, tx); err != nil {
		return err
	}
	if err := migrateAgentRuntimeOverridesTx(ctx, tx); err != nil {
		return err
	}
	if err := migrateForgeIssueLinksTx(ctx, tx); err != nil {
		return err
	}
	if err := migrateCardSessionsTx(ctx, tx); err != nil {
		return err
	}
	if err := migrateScheduledActionExecTx(ctx, tx); err != nil {
		return err
	}
	if err := migrateApprovalAllowRulesTx(ctx, tx); err != nil {
		return err
	}
	if err := tx.Commit(); err != nil {
		return errcode.ErrInternal.WithMsg(sqliteMigrationErrMsg).Wrap(err)
	}
	return nil
}

func taskFromSQLC(row sqlcgen.Task) Task {
	return Task{
		ID:                 row.ID,
		Title:              row.Title,
		AgentName:          row.AgentName,
		Status:             row.Status,
		Channel:            row.Channel,
		ExternalID:         row.ExternalID,
		RequestID:          row.RequestID,
		Repo:               row.Repo,
		PRNumber:           int(row.PrNumber),
		PRURL:              row.PrUrl,
		Worktree:           row.Worktree,
		SourceRef:          row.SourceRef,
		HopCount:           int(row.HopCount),
		CoderAgent:         row.CoderAgent,
		ReviewedBy:         row.ReviewedBy,
		ReviewSHA:          row.ReviewSha,
		ReviewVerdict:      row.ReviewVerdict,
		PolicyVersion:      row.PolicyVersion,
		MandateBasisJSON:   row.MandateBasisJson,
		PausedAt:           row.PausedAt,
		PauseAccumulatedMS: row.PauseAccumulatedMs,
		DeadlineAt:         row.DeadlineAt,
		CreatedAt:          row.CreatedAt,
		UpdatedAt:          row.UpdatedAt,
	}
}

// GetGateState reads the current gate configuration from SQLite.
func (s *Store) GetGateState(ctx context.Context) (GateState, error) {
	row, err := s.crq().GetGateState(ctx)
	if err != nil {
		return GateState{}, s.wrapSQLiteErr(err)
	}
	gs := GateState{
		Mode:         row.Mode,
		Paused:       row.Paused != 0,
		PausedAt:     row.PausedAt,
		ExecutorType: row.ExecutorType,
		RadarMode:    row.RadarMode,
		UpdatedAt:    row.UpdatedAt,
		UpdatedBy:    row.UpdatedBy,
	}
	if strings.TrimSpace(gs.RadarMode) == "" {
		gs.RadarMode = RadarModeDMDraft
	}
	return gs, nil
}

const defaultSystemActor = "system"

// SetGateMode updates the persisted approval gate mode.
func (s *Store) SetGateMode(ctx context.Context, mode, actor string) (GateState, error) {
	if actor == "" {
		actor = defaultSystemActor
	}
	if err := s.q().UpdateGateMode(ctx, sqlcgen.UpdateGateModeParams{
		Mode:      strings.ToUpper(strings.TrimSpace(mode)),
		UpdatedAt: nowRFC3339(),
		UpdatedBy: actor,
	}); err != nil {
		return GateState{}, errcode.ErrInternal.Wrap(err)
	}
	return s.GetGateState(ctx)
}

// SetPaused toggles the global emergency pause flag.
func (s *Store) SetPaused(ctx context.Context, paused bool, actor string) (GateState, error) {
	return s.SetPausedAt(ctx, paused, actor, time.Now().UTC())
}

// SetExecutorType updates the persisted active executor backend in SQLite.
func (s *Store) SetExecutorType(ctx context.Context, executorType, actor string) (GateState, error) {
	if actor == "" {
		actor = defaultSystemActor
	}
	if err := s.q().UpdateGateExecutorType(ctx, sqlcgen.UpdateGateExecutorTypeParams{
		ExecutorType: strings.ToLower(strings.TrimSpace(executorType)),
		UpdatedAt:    nowRFC3339(),
		UpdatedBy:    actor,
	}); err != nil {
		return GateState{}, errcode.ErrInternal.Wrap(err)
	}
	return s.GetGateState(ctx)
}

// SetRadarMode updates the persisted mention-radar action policy (DM_DRAFT | AUTO_LOW_RISK | OFF).
func (s *Store) SetRadarMode(ctx context.Context, radarMode, actor string) (GateState, error) {
	if actor == "" {
		actor = defaultSystemActor
	}
	if err := s.q().UpdateGateRadarMode(ctx, sqlcgen.UpdateGateRadarModeParams{
		RadarMode: strings.ToUpper(strings.TrimSpace(radarMode)),
		UpdatedAt: nowRFC3339(),
		UpdatedBy: actor,
	}); err != nil {
		return GateState{}, errcode.ErrInternal.Wrap(err)
	}
	return s.GetGateState(ctx)
}

// withWriteTx runs fn inside one write transaction. SQLite uses _txlock=immediate,
// so read-then-write invariants (slot ownership, cursor monotonicity, ID allocation)
// stay atomic under concurrent writers.
func (s *Store) withWriteTx(ctx context.Context, fn func(q *sqlcgen.Queries) error) error {
	return s.withWriteTxHandle(ctx, func(_ *sql.Tx, q *sqlcgen.Queries) error {
		return fn(q)
	})
}

func (s *Store) withWriteTxHandle(ctx context.Context, fn func(tx *sql.Tx, q *sqlcgen.Queries) error) error {
	db, q, err := s.openDBAndQueries()
	if err != nil {
		return err
	}
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return s.wrapSQLiteErr(err)
	}
	if fnErr := fn(tx, q.WithTx(tx)); fnErr != nil {
		_ = tx.Rollback()
		return fnErr
	}
	if err := tx.Commit(); err != nil {
		return s.wrapSQLiteErr(err)
	}
	return nil
}

// isSQLiteConstraintError reports SQLITE_CONSTRAINT (19) including extended unique codes.
func isSQLiteConstraintError(err error) bool {
	if err == nil {
		return false
	}
	var coded interface{ Code() int }
	if errors.As(err, &coded) {
		return coded.Code()&0xff == 19
	}
	msg := strings.ToLower(err.Error())
	return strings.Contains(msg, "constraint failed") || strings.Contains(msg, "unique constraint")
}

// CreateTask allocates the next configurable-prefix task ID (e.g. T-001) and persists the task.
func (s *Store) CreateTask(ctx context.Context, title, agentName, status, channel, externalID, requestID string) (Task, error) {
	if status == "" {
		status = "open"
	}
	now := nowRFC3339()
	t := Task{
		Title:      strings.TrimSpace(title),
		AgentName:  strings.TrimSpace(agentName),
		Status:     status,
		Channel:    channel,
		ExternalID: externalID,
		RequestID:  requestID,
		CreatedAt:  now,
		UpdatedAt:  now,
	}
	err := s.withWriteTxHandle(ctx, func(tx *sql.Tx, q *sqlcgen.Queries) error {
		nextID, idErr := s.nextTaskID(ctx, q)
		if idErr != nil {
			return idErr
		}
		t.ID = nextID
		if err := q.CreateTask(ctx, sqlcgen.CreateTaskParams{
			ID:         t.ID,
			Title:      t.Title,
			AgentName:  t.AgentName,
			Status:     t.Status,
			Channel:    t.Channel,
			ExternalID: t.ExternalID,
			RequestID:  t.RequestID,
			CreatedAt:  t.CreatedAt,
			UpdatedAt:  t.UpdatedAt,
		}); err != nil {
			return s.wrapSQLiteErr(err)
		}
		if gs, gsErr := q.GetGateState(ctx); gsErr == nil && gs.Paused != 0 && !isTerminalPauseTaskStatus(t.Status) {
			pausedAt := strings.TrimSpace(gs.PausedAt)
			if pausedAt == "" {
				pausedAt = FormatTimestampFlexible(time.Now().UTC())
			}
			if _, pErr := tx.ExecContext(ctx, `UPDATE tasks SET paused_at = ? WHERE id = ?`, pausedAt, t.ID); pErr != nil {
				return s.wrapSQLiteErr(pErr)
			}
			t.PausedAt = pausedAt
		}
		return upsertTaskFTSTx(ctx, tx, t)
	})
	if err != nil {
		return Task{}, err
	}
	return t, nil
}

// ListTasks returns up to limit recent tasks from SQLite.
func (s *Store) ListTasks(ctx context.Context, limit int) ([]Task, error) {
	if limit <= 0 || limit > 200 {
		limit = 50
	}
	rows, err := s.crq().ListTasks(ctx, int64(limit))
	if err != nil {
		return nil, s.wrapSQLiteErr(err)
	}
	out := make([]Task, 0, len(rows))
	for _, row := range rows {
		out = append(out, taskFromSQLC(row))
	}
	return out, nil
}

func (s *Store) nextTaskID(ctx context.Context, q *sqlcgen.Queries) (string, error) {
	ids, err := q.ListTaskIDs(ctx)
	if err != nil {
		return "", s.wrapSQLiteErr(err)
	}
	maxNum := 0
	for _, id := range ids {
		if m := s.taskNumRe.FindStringSubmatch(id); len(m) == 2 {
			if n, convErr := strconv.Atoi(m[1]); convErr == nil && n > maxNum {
				maxNum = n
			}
		}
	}
	return fmt.Sprintf("%s-%03d", s.taskIDPrefix, maxNum+1), nil
}

// AcquireSlot takes an exclusive concurrency lock on resource for holder.
func (s *Store) AcquireSlot(ctx context.Context, resource, holder, agentName, stage string) error {
	return s.withWriteTx(ctx, func(q *sqlcgen.Queries) error {
		existing, err := q.GetSlotHolder(ctx, resource)
		if err == nil {
			if existing == holder {
				if updErr := q.UpdateSlot(ctx, sqlcgen.UpdateSlotParams{
					AgentName: agentName,
					Stage:     stage,
					UpdatedAt: nowRFC3339(),
					Resource:  resource,
				}); updErr != nil {
					return s.wrapSQLiteErr(updErr)
				}
				return nil
			}
			return errcode.ErrSlotLocked.WithMsg(fmt.Sprintf("resource %q locked by %q", resource, existing))
		}
		if !errors.Is(err, sql.ErrNoRows) {
			return s.wrapSQLiteErr(err)
		}
		if insErr := q.InsertSlot(ctx, sqlcgen.InsertSlotParams{
			Resource:  resource,
			Holder:    holder,
			AgentName: agentName,
			Stage:     stage,
			UpdatedAt: nowRFC3339(),
		}); insErr != nil {
			if isSQLiteConstraintError(insErr) {
				return errcode.ErrSlotLocked.WithMsg(fmt.Sprintf("resource %q locked concurrently", resource))
			}
			return s.wrapSQLiteErr(insErr)
		}
		return nil
	})
}

// ReleaseSlot frees resource if it is currently held by holder.
func (s *Store) ReleaseSlot(ctx context.Context, resource, holder string) error {
	existing, err := s.q().GetSlotHolder(ctx, resource)
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil {
		return errcode.ErrInternal.Wrap(err)
	}
	if existing != holder {
		return errcode.ErrSlotMismatch.WithMsg(fmt.Sprintf("resource %q held by %q, not %q", resource, existing, holder))
	}
	return s.q().DeleteSlot(ctx, resource)
}

// RecordAudit inserts a redacted immutable audit record and indexes it in audit_logs_fts.
func (s *Store) RecordAudit(ctx context.Context, entry AuditEntry) error {
	return s.recordAuditWithFTSTx(ctx, entry)
}

// ListAudits returns the most recent limit audit entries.
func (s *Store) ListAudits(ctx context.Context, limit int) ([]AuditEntry, error) {
	if limit <= 0 || limit > 200 {
		limit = 20
	}
	rows, err := s.crq().ListAuditLogs(ctx, int64(limit))
	if err != nil {
		return nil, errcode.ErrInternal.Wrap(err)
	}
	out := make([]AuditEntry, 0, len(rows))
	for _, row := range rows {
		out = append(out, AuditEntry{
			ID:         row.ID,
			RequestID:  row.RequestID,
			Actor:      row.Actor,
			Action:     row.Action,
			Target:     row.Target,
			Status:     row.Status,
			Summary:    row.Summary,
			DurationMS: row.DurationMs,
			CreatedAt:  row.CreatedAt,
		})
	}
	return out, nil
}

// AdvanceCursor atomically advances a composite cursor only when (cursorTime, cursorID) strictly moves forward.
func (s *Store) AdvanceCursor(ctx context.Context, key, cursorTime, cursorID string) (bool, error) {
	advanced := false
	err := s.withWriteTx(ctx, func(q *sqlcgen.Queries) error {
		prev, err := q.GetSyncCursor(ctx, key)
		if err == nil {
			if cursorTime < prev.CursorTime || (cursorTime == prev.CursorTime && cursorID <= prev.CursorID) {
				return nil
			}
		} else if !errors.Is(err, sql.ErrNoRows) {
			return s.wrapSQLiteErr(err)
		}
		if upsErr := q.UpsertSyncCursor(ctx, sqlcgen.UpsertSyncCursorParams{
			Key:        key,
			CursorTime: cursorTime,
			CursorID:   cursorID,
			UpdatedAt:  nowRFC3339(),
		}); upsErr != nil {
			return s.wrapSQLiteErr(upsErr)
		}
		advanced = true
		return nil
	})
	return advanced, err
}

// ListCursors returns all persisted sync cursors for freshness health reporting.
func (s *Store) ListCursors(ctx context.Context) ([]SyncCursor, error) {
	rows, err := s.crq().ListSyncCursors(ctx)
	if err != nil {
		return nil, errcode.ErrInternal.Wrap(err)
	}
	out := make([]SyncCursor, 0, len(rows))
	for _, row := range rows {
		out = append(out, SyncCursor{
			Key:        row.Key,
			CursorTime: row.CursorTime,
			CursorID:   row.CursorID,
			UpdatedAt:  row.UpdatedAt,
		})
	}
	return out, nil
}

func nowRFC3339() string {
	return time.Now().UTC().Format(time.RFC3339)
}
