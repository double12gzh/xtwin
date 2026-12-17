// Package postgres implements XTwin's optional pure-Go PostgreSQL backend (CGO_ENABLED=0)
// for multi-node team / rd-team deployments using pgx/v5, sqlc, FOR UPDATE SKIP LOCKED, and LISTEN/NOTIFY.
package postgres

import (
	"context"
	"database/sql"
	"embed"
	"errors"
	"fmt"
	"io/fs"
	"net/url"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	_ "github.com/jackc/pgx/v5/stdlib" // Pure-Go PostgreSQL database/sql driver (CGO_ENABLED=0).

	"github.com/double12gzh/xtwin/internal/store"
	"github.com/double12gzh/xtwin/internal/store/postgres/sqlcgen"
	"github.com/double12gzh/xtwin/pkg/errcode"
)

//go:embed sql/migrations/*.sql
var embeddedMigrationsFS embed.FS

const (
	defaultTaskIDPrefix     = "T"
	defaultGateMode         = "AUTO"
	defaultExecutorType     = "echo"
	defaultSystemActor      = "system"
	defaultNotifyChannel    = "xtwin_events"
	defaultDeferredLeaseTTL = 2 * time.Minute
	pgMigrationErrMsg       = "postgres migration failed"
)

var (
	reSQLIdent    = regexp.MustCompile(`^[a-zA-Z_][a-zA-Z0-9_]*$`)
	reApprovalNum = regexp.MustCompile(`^APR-(\d+)$`)
	reKVPassword  = regexp.MustCompile(`(?i)(\bpassword\s*=\s*)('([^'\\]|\\.)*'|\S+)`)
)

// Options configures a PostgreSQL Repository connection pool and migrations.
type Options struct {
	DSN              string
	TaskIDPrefix     string
	DefaultGateMode  string
	DefaultExecutor  string
	MaxOpenConns     int
	MaxIdleConns     int
	NotifyChannel    string
	DeferredLeaseTTL time.Duration
}

type channelLockEntry struct {
	mu       sync.Mutex
	conn     *sql.Conn
	lockName string
	released bool
}

// Store implements store.Repository, store.ChangeNotifier, store.DistributedDeferredClaimer,
// store.DistributedJobLocker, store.DistributedChannelLocker, and store.CoordinationStore
// backed by PostgreSQL without CGO or external message brokers.
type Store struct {
	db               *sql.DB
	queries          *sqlcgen.Queries
	dsn              string
	redactedDSN      string
	notifyChannel    string
	deferredLeaseTTL time.Duration
	taskIDPrefix     string
	taskNumRe        *regexp.Regexp

	channelLocksMu sync.Mutex
	channelLocks   map[string]*channelLockEntry
}

var (
	_ store.Repository                     = (*Store)(nil)
	_ store.ChangeNotifier                 = (*Store)(nil)
	_ store.DistributedDeferredClaimer     = (*Store)(nil)
	_ store.DistributedJobLocker           = (*Store)(nil)
	_ store.DistributedChannelLocker       = (*Store)(nil)
	_ store.DistributedChannelLockVerifier = (*Store)(nil)
	_ store.CoordinationStore              = (*Store)(nil)
	_ store.TaskReviewStore                = (*Store)(nil)
	_ store.TaskAuditSearchStore           = (*Store)(nil)
	_ store.PauseLifecycleStore            = (*Store)(nil)
	_ store.DeadlineExpiryStore            = (*Store)(nil)
	_ store.DeferredBackoffStore           = (*Store)(nil)
	_ store.UsageWindowStore               = (*Store)(nil)
)

// Open connects to PostgreSQL, configures the pool, applies embedded idempotent migrations,
// and returns a ready Store implementing store.Repository.
func Open(ctx context.Context, opts Options) (*Store, error) {
	dsn := strings.TrimSpace(opts.DSN)
	if dsn == "" {
		return nil, errcode.ErrConfigInvalid.WithMsg("postgres DSN is required")
	}
	notifyCh := strings.TrimSpace(opts.NotifyChannel)
	if notifyCh == "" {
		notifyCh = defaultNotifyChannel
	}
	if !reSQLIdent.MatchString(notifyCh) {
		return nil, errcode.ErrConfigInvalid.WithMsg(fmt.Sprintf("invalid postgres notify channel %q", notifyCh))
	}

	prefix := strings.ToUpper(strings.TrimSpace(opts.TaskIDPrefix))
	if prefix == "" {
		prefix = defaultTaskIDPrefix
	}
	gateMode := strings.TrimSpace(opts.DefaultGateMode)
	if gateMode == "" {
		gateMode = defaultGateMode
	}
	executorType := strings.TrimSpace(opts.DefaultExecutor)
	if executorType == "" {
		executorType = defaultExecutorType
	}

	db, err := sql.Open("pgx", dsn)
	if err != nil {
		return nil, errcode.ErrInternal.WithMsg("postgres open failed").Wrap(err)
	}
	maxOpen := opts.MaxOpenConns
	if maxOpen <= 0 {
		maxOpen = 25
	}
	maxIdle := opts.MaxIdleConns
	if maxIdle <= 0 {
		maxIdle = 5
	}
	if maxIdle > maxOpen {
		maxIdle = maxOpen
	}
	db.SetMaxOpenConns(maxOpen)
	db.SetMaxIdleConns(maxIdle)
	db.SetConnMaxLifetime(30 * time.Minute)

	leaseTTL := opts.DeferredLeaseTTL
	if leaseTTL <= 0 {
		leaseTTL = defaultDeferredLeaseTTL
	}

	st := &Store{
		db:               db,
		queries:          sqlcgen.New(db),
		dsn:              dsn,
		redactedDSN:      RedactDSN(dsn),
		notifyChannel:    notifyCh,
		deferredLeaseTTL: leaseTTL,
		taskIDPrefix:     prefix,
		taskNumRe:        regexp.MustCompile(`^` + regexp.QuoteMeta(prefix) + `-(\d+)$`),
		channelLocks:     make(map[string]*channelLockEntry),
	}
	if err := db.PingContext(ctx); err != nil {
		_ = db.Close()
		return nil, errcode.ErrInternal.WithMsg("postgres ping failed").Wrap(err)
	}
	if err := st.migrate(ctx, gateMode, executorType); err != nil {
		_ = db.Close()
		return nil, err
	}
	return st, nil
}

// RedactDSN masks credentials in PostgreSQL URL or key=value DSN strings before logging or health display.
func RedactDSN(rawDSN string) string {
	trimmed := strings.TrimSpace(rawDSN)
	if trimmed == "" {
		return ""
	}
	if strings.Contains(trimmed, "://") {
		if u, err := url.Parse(trimmed); err == nil {
			if u.User != nil {
				username := u.User.Username()
				if _, hasPass := u.User.Password(); hasPass {
					u.User = url.UserPassword(username, "REDACTED")
				}
			}
			q := u.Query()
			if q.Has("password") {
				q.Set("password", "REDACTED")
				u.RawQuery = q.Encode()
			}
			return u.String()
		}
	}
	return reKVPassword.ReplaceAllString(trimmed, "${1}REDACTED")
}

// EmbeddedMigrationFiles returns the sorted filenames of all embedded PostgreSQL migration scripts.
func EmbeddedMigrationFiles() ([]string, error) {
	entries, err := fs.ReadDir(embeddedMigrationsFS, "sql/migrations")
	if err != nil {
		return nil, errcode.ErrInternal.WithMsg("read embedded postgres migrations failed").Wrap(err)
	}
	names := make([]string, 0, len(entries))
	for _, e := range entries {
		if e.IsDir() {
			continue
		}
		names = append(names, e.Name())
	}
	sort.Strings(names)
	return names, nil
}

// AppliedMigrations returns the sorted list of migration versions recorded in schema_migrations.
func (s *Store) AppliedMigrations(ctx context.Context) ([]string, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT version FROM schema_migrations ORDER BY version ASC`)
	if err != nil {
		return nil, errcode.ErrInternal.Wrap(err)
	}
	defer rows.Close()

	var versions []string
	for rows.Next() {
		var v string
		if scanErr := rows.Scan(&v); scanErr != nil {
			return nil, errcode.ErrInternal.Wrap(scanErr)
		}
		versions = append(versions, v)
	}
	return versions, rows.Err()
}

func (s *Store) migrate(ctx context.Context, gateMode, executorType string) error {
	files, err := EmbeddedMigrationFiles()
	if err != nil {
		return err
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return errcode.ErrInternal.WithMsg(pgMigrationErrMsg).Wrap(err)
	}
	defer func() { _ = tx.Rollback() }()

	// Serialize schema migrations across simultaneously cold-starting multi-node instances.
	if _, lockErr := tx.ExecContext(ctx, `SELECT pg_advisory_xact_lock(hashtext('xtwin_schema_migrations'))`); lockErr != nil {
		return errcode.ErrInternal.WithMsg(pgMigrationErrMsg).Wrap(lockErr)
	}

	for _, name := range files {
		raw, readErr := embeddedMigrationsFS.ReadFile("sql/migrations/" + name)
		if readErr != nil {
			return errcode.ErrInternal.WithMsg(fmt.Sprintf("%s: read %s", pgMigrationErrMsg, name)).Wrap(readErr)
		}
		if _, execErr := tx.ExecContext(ctx, string(raw)); execErr != nil {
			return errcode.ErrInternal.WithMsg(pgMigrationErrMsg).Wrap(execErr)
		}
		if _, recErr := tx.ExecContext(
			ctx,
			`INSERT INTO schema_migrations (version, applied_at) VALUES ($1, $2) ON CONFLICT (version) DO NOTHING`,
			name,
			nowRFC3339(),
		); recErr != nil {
			return errcode.ErrInternal.WithMsg(pgMigrationErrMsg).Wrap(recErr)
		}
	}
	if err := s.queries.WithTx(tx).SeedGateState(ctx, sqlcgen.SeedGateStateParams{
		Mode:         gateMode,
		ExecutorType: executorType,
		UpdatedAt:    nowRFC3339(),
	}); err != nil {
		return errcode.ErrInternal.WithMsg(pgMigrationErrMsg).Wrap(err)
	}
	if err := backfillTasksAuditFTSTx(ctx, tx); err != nil {
		return err
	}
	if err := tx.Commit(); err != nil {
		return errcode.ErrInternal.WithMsg(pgMigrationErrMsg).Wrap(err)
	}
	return nil
}

// Close releases the PostgreSQL connection pool.
func (s *Store) Close() error {
	if s == nil || s.db == nil {
		return nil
	}
	return s.db.Close()
}

// BackendName returns "postgres".
func (s *Store) BackendName() string { return "postgres" }

// BackendInfo returns a credential-redacted PostgreSQL status description for doctor diagnostics.
func (s *Store) BackendInfo() string {
	return fmt.Sprintf("PostgreSQL ready at %s", s.redactedDSN)
}

func taskFromSQLC(row sqlcgen.Task) store.Task {
	return store.Task{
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

// GetGateState reads the persisted approval gate, pause, executor, and radar policy state.
func (s *Store) GetGateState(ctx context.Context) (store.GateState, error) {
	row, err := s.queries.GetGateState(ctx)
	if err != nil {
		return store.GateState{}, errcode.ErrInternal.Wrap(err)
	}
	gs := store.GateState{
		Mode:         row.Mode,
		Paused:       row.Paused != 0,
		PausedAt:     row.PausedAt,
		ExecutorType: row.ExecutorType,
		RadarMode:    row.RadarMode,
		UpdatedAt:    row.UpdatedAt,
		UpdatedBy:    row.UpdatedBy,
	}
	if strings.TrimSpace(gs.RadarMode) == "" {
		gs.RadarMode = store.RadarModeDMDraft
	}
	return gs, nil
}

// SetGateMode updates the persisted approval gate mode and broadcasts a LISTEN/NOTIFY update.
func (s *Store) SetGateMode(ctx context.Context, mode, actor string) (store.GateState, error) {
	if actor == "" {
		actor = defaultSystemActor
	}
	norm := strings.ToUpper(strings.TrimSpace(mode))
	if err := s.queries.UpdateGateMode(ctx, sqlcgen.UpdateGateModeParams{
		Mode:      norm,
		UpdatedAt: nowRFC3339(),
		UpdatedBy: actor,
	}); err != nil {
		return store.GateState{}, errcode.ErrInternal.Wrap(err)
	}
	_ = s.NotifyChange(ctx, store.ChangeEventGateModeChanged, norm, actor)
	return s.GetGateState(ctx)
}

// SetPaused toggles the global emergency pause flag and broadcasts a LISTEN/NOTIFY update.
func (s *Store) SetPaused(ctx context.Context, paused bool, actor string) (store.GateState, error) {
	return s.SetPausedAt(ctx, paused, actor, time.Now().UTC())
}

// SetExecutorType updates the persisted active executor backend.
func (s *Store) SetExecutorType(ctx context.Context, executorType, actor string) (store.GateState, error) {
	if actor == "" {
		actor = defaultSystemActor
	}
	norm := strings.ToLower(strings.TrimSpace(executorType))
	if err := s.queries.UpdateGateExecutorType(ctx, sqlcgen.UpdateGateExecutorTypeParams{
		ExecutorType: norm,
		UpdatedAt:    nowRFC3339(),
		UpdatedBy:    actor,
	}); err != nil {
		return store.GateState{}, errcode.ErrInternal.Wrap(err)
	}
	_ = s.NotifyChange(ctx, store.ChangeEventGateExecutorChanged, norm, actor)
	return s.GetGateState(ctx)
}

// SetRadarMode updates the persisted mention-radar action policy.
func (s *Store) SetRadarMode(ctx context.Context, radarMode, actor string) (store.GateState, error) {
	if actor == "" {
		actor = defaultSystemActor
	}
	norm := strings.ToUpper(strings.TrimSpace(radarMode))
	if err := s.queries.UpdateGateRadarMode(ctx, sqlcgen.UpdateGateRadarModeParams{
		RadarMode: norm,
		UpdatedAt: nowRFC3339(),
		UpdatedBy: actor,
	}); err != nil {
		return store.GateState{}, errcode.ErrInternal.Wrap(err)
	}
	_ = s.NotifyChange(ctx, store.ChangeEventGateRadarChanged, norm, actor)
	return s.GetGateState(ctx)
}

// CreateTask allocates the next monotonic task ID under a transaction and persists the task.
func (s *Store) CreateTask(ctx context.Context, title, agentName, status, channel, externalID, requestID string) (store.Task, error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return store.Task{}, errcode.ErrInternal.Wrap(err)
	}
	defer func() { _ = tx.Rollback() }()

	// Serialize task ID allocation across horizontally scaled control-plane instances.
	if _, lockErr := tx.ExecContext(ctx, `SELECT pg_advisory_xact_lock(hashtext('xtwin_tasks_id_seq'))`); lockErr != nil {
		return store.Task{}, errcode.ErrInternal.Wrap(lockErr)
	}

	qtx := s.queries.WithTx(tx)
	ids, err := qtx.ListTaskIDs(ctx)
	if err != nil {
		return store.Task{}, errcode.ErrInternal.Wrap(err)
	}
	maxNum := 0
	for _, id := range ids {
		if m := s.taskNumRe.FindStringSubmatch(id); len(m) == 2 {
			if n, convErr := strconv.Atoi(m[1]); convErr == nil && n > maxNum {
				maxNum = n
			}
		}
	}
	if status == "" {
		status = store.TaskStatusOpen
	}
	now := nowRFC3339()
	t := store.Task{
		ID:         fmt.Sprintf("%s-%03d", s.taskIDPrefix, maxNum+1),
		Title:      strings.TrimSpace(title),
		AgentName:  strings.TrimSpace(agentName),
		Status:     status,
		Channel:    channel,
		ExternalID: externalID,
		RequestID:  requestID,
		CreatedAt:  now,
		UpdatedAt:  now,
	}
	if err := qtx.CreateTask(ctx, sqlcgen.CreateTaskParams{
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
		return store.Task{}, errcode.ErrInternal.Wrap(err)
	}
	if gs, gsErr := qtx.GetGateState(ctx); gsErr == nil && gs.Paused != 0 && !isTerminalPauseTaskStatusPG(t.Status) {
		pausedAt := strings.TrimSpace(gs.PausedAt)
		if pausedAt == "" {
			pausedAt = store.FormatTimestampFlexible(time.Now().UTC())
		}
		if _, pErr := tx.ExecContext(ctx, `UPDATE tasks SET paused_at = $1 WHERE id = $2`, pausedAt, t.ID); pErr != nil {
			return store.Task{}, errcode.ErrInternal.Wrap(pErr)
		}
		t.PausedAt = pausedAt
	}
	if err := upsertTaskFTSTx(ctx, tx, t); err != nil {
		return store.Task{}, err
	}
	if err := tx.Commit(); err != nil {
		return store.Task{}, errcode.ErrInternal.Wrap(err)
	}
	return t, nil
}

// ListTasks returns up to limit recent tasks ordered newest first.
func (s *Store) ListTasks(ctx context.Context, limit int) ([]store.Task, error) {
	if limit <= 0 || limit > 200 {
		limit = 50
	}
	rows, err := s.queries.ListTasks(ctx, int32(limit))
	if err != nil {
		return nil, errcode.ErrInternal.Wrap(err)
	}
	out := make([]store.Task, 0, len(rows))
	for _, row := range rows {
		out = append(out, taskFromSQLC(row))
	}
	return out, nil
}

// AcquireSlot atomically acquires or renews an exclusive concurrency lock using PostgreSQL row-level FOR UPDATE locking.
func (s *Store) AcquireSlot(ctx context.Context, resource, holder, agentName, stage string) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return errcode.ErrInternal.Wrap(err)
	}
	defer func() { _ = tx.Rollback() }()

	qtx := s.queries.WithTx(tx)
	existing, err := qtx.GetSlotHolderForUpdate(ctx, resource)
	if err == nil {
		if existing != holder {
			return errcode.ErrSlotLocked.WithMsg(fmt.Sprintf("resource %q locked by %q", resource, existing))
		}
		if updErr := qtx.UpdateSlot(ctx, sqlcgen.UpdateSlotParams{
			AgentName: agentName,
			Stage:     stage,
			UpdatedAt: nowRFC3339(),
			Resource:  resource,
		}); updErr != nil {
			return errcode.ErrInternal.Wrap(updErr)
		}
		return tx.Commit()
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return errcode.ErrInternal.Wrap(err)
	}
	if err := qtx.InsertSlot(ctx, sqlcgen.InsertSlotParams{
		Resource:  resource,
		Holder:    holder,
		AgentName: agentName,
		Stage:     stage,
		UpdatedAt: nowRFC3339(),
	}); err != nil {
		if isPGUniqueViolation(err) {
			return errcode.ErrSlotLocked.WithMsg(fmt.Sprintf("resource %q locked concurrently", resource)).Wrap(err)
		}
		return errcode.ErrInternal.Wrap(err)
	}
	return tx.Commit()
}

// ReleaseSlot frees resource if it is currently held by holder under a row-level lock.
func (s *Store) ReleaseSlot(ctx context.Context, resource, holder string) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return errcode.ErrInternal.Wrap(err)
	}
	defer func() { _ = tx.Rollback() }()

	qtx := s.queries.WithTx(tx)
	existing, err := qtx.GetSlotHolderForUpdate(ctx, resource)
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil {
		return errcode.ErrInternal.Wrap(err)
	}
	if existing != holder {
		return errcode.ErrSlotMismatch.WithMsg(fmt.Sprintf("resource %q held by %q, not %q", resource, existing, holder))
	}
	if err := qtx.DeleteSlot(ctx, resource); err != nil {
		return errcode.ErrInternal.Wrap(err)
	}
	return tx.Commit()
}

// RecordAudit inserts a redacted immutable audit record and indexes it in audit_logs_fts.
func (s *Store) RecordAudit(ctx context.Context, entry store.AuditEntry) error {
	return s.recordAuditWithFTSTx(ctx, entry)
}

// ListAudits returns the most recent limit audit entries.
func (s *Store) ListAudits(ctx context.Context, limit int) ([]store.AuditEntry, error) {
	if limit <= 0 || limit > 200 {
		limit = 20
	}
	rows, err := s.queries.ListAuditLogs(ctx, int32(limit))
	if err != nil {
		return nil, errcode.ErrInternal.Wrap(err)
	}
	out := make([]store.AuditEntry, 0, len(rows))
	for _, row := range rows {
		out = append(out, store.AuditEntry{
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

// QueryAudits filters audit_logs in PostgreSQL using conjunctive exact and case-insensitive substring predicates.
func (s *Store) QueryAudits(ctx context.Context, filter store.AuditFilter) ([]store.AuditEntry, error) {
	return store.QueryAuditsWithDB(ctx, s.db, true, filter)
}

// CountAudits returns the total number of audit_logs matching filter in PostgreSQL.
func (s *Store) CountAudits(ctx context.Context, filter store.AuditFilter) (int, error) {
	return store.CountAuditsWithDB(ctx, s.db, true, filter)
}

// TraceWhy resolves the full correlated causal timeline for ref in PostgreSQL.
func (s *Store) TraceWhy(ctx context.Context, ref string) (store.WhyTrace, error) {
	return store.TraceWhyWithDB(ctx, s.db, true, ref)
}

// AdvanceCursor atomically advances a composite cursor under row-level FOR UPDATE locking.
func (s *Store) AdvanceCursor(ctx context.Context, key, cursorTime, cursorID string) (bool, error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return false, errcode.ErrInternal.Wrap(err)
	}
	defer func() { _ = tx.Rollback() }()

	qtx := s.queries.WithTx(tx)
	prev, err := qtx.GetSyncCursorForUpdate(ctx, key)
	if err == nil {
		if cursorTime < prev.CursorTime || (cursorTime == prev.CursorTime && cursorID <= prev.CursorID) {
			return false, nil
		}
	} else if !errors.Is(err, sql.ErrNoRows) {
		return false, errcode.ErrInternal.Wrap(err)
	}
	if err := qtx.UpsertSyncCursor(ctx, sqlcgen.UpsertSyncCursorParams{
		Key:        key,
		CursorTime: cursorTime,
		CursorID:   cursorID,
		UpdatedAt:  nowRFC3339(),
	}); err != nil {
		return false, errcode.ErrInternal.Wrap(err)
	}
	if err := tx.Commit(); err != nil {
		return false, errcode.ErrInternal.Wrap(err)
	}
	return true, nil
}

// ListCursors returns all persisted sync cursors sorted by key.
func (s *Store) ListCursors(ctx context.Context) ([]store.SyncCursor, error) {
	rows, err := s.queries.ListSyncCursors(ctx)
	if err != nil {
		return nil, errcode.ErrInternal.Wrap(err)
	}
	out := make([]store.SyncCursor, 0, len(rows))
	for _, row := range rows {
		out = append(out, store.SyncCursor{
			Key:        row.Key,
			CursorTime: row.CursorTime,
			CursorID:   row.CursorID,
			UpdatedAt:  row.UpdatedAt,
		})
	}
	return out, nil
}

// TryAcquireJobLock attempts a non-blocking cluster-wide PostgreSQL session advisory lock
// for jobName. If acquired, the lock stays held on a dedicated pooled connection until
// release is called (or automatically released by PostgreSQL if the holding process terminates).
func (s *Store) TryAcquireJobLock(ctx context.Context, jobName string) (func(context.Context) error, bool, error) {
	name := strings.ToLower(strings.TrimSpace(jobName))
	if name == "" {
		return nil, false, errcode.ErrParamMissing.WithMsg("job name is required for distributed lock")
	}
	conn, err := s.db.Conn(ctx)
	if err != nil {
		return nil, false, errcode.ErrInternal.Wrap(err)
	}
	lockKey := "xtwin_job:" + name
	var acquired bool
	if err := conn.QueryRowContext(ctx, `SELECT pg_try_advisory_lock(hashtext($1))`, lockKey).Scan(&acquired); err != nil {
		_ = conn.Close()
		return nil, false, errcode.ErrInternal.Wrap(err)
	}
	if !acquired {
		_ = conn.Close()
		return nil, false, nil
	}
	var once sync.Once
	release := func(relCtx context.Context) error {
		var relErr error
		once.Do(func() {
			unlockCtx, cancel := context.WithTimeout(context.WithoutCancel(relCtx), 3*time.Second)
			defer cancel()
			_, unlockErr := conn.ExecContext(unlockCtx, `SELECT pg_advisory_unlock(hashtext($1))`, lockKey)
			closeErr := conn.Close()
			if unlockErr != nil {
				relErr = unlockErr
			} else {
				relErr = closeErr
			}
		})
		return relErr
	}
	return release, true, nil
}

// TryAcquireChannelLock attempts a non-blocking cluster-wide PostgreSQL session advisory lock
// for channelName so only one daemon replica actively runs a single-connection ServeableChannel
// listener at a time. The lock stays held on a dedicated session until release is called or
// PostgreSQL detects that the holding session disconnected.
func (s *Store) TryAcquireChannelLock(ctx context.Context, channelName string) (func(context.Context) error, bool, error) {
	if s == nil || s.db == nil {
		return nil, false, errcode.ErrConfigInvalid.WithMsg("postgres store is not initialized")
	}
	name := strings.ToLower(strings.TrimSpace(channelName))
	if name == "" {
		return nil, false, errcode.ErrParamMissing.WithMsg("channel name is required for distributed lock")
	}
	conn, err := s.db.Conn(ctx)
	if err != nil {
		return nil, false, errcode.ErrInternal.Wrap(err)
	}
	var acquired bool
	if err := conn.QueryRowContext(
		ctx,
		`SELECT pg_try_advisory_lock(hashtext('xtwin_channel'), hashtext($1))`,
		name,
	).Scan(&acquired); err != nil {
		_ = conn.Close()
		return nil, false, errcode.ErrInternal.Wrap(err)
	}
	if !acquired {
		_ = conn.Close()
		return nil, false, nil
	}

	entry := &channelLockEntry{
		conn:     conn,
		lockName: name,
	}
	s.channelLocksMu.Lock()
	if s.channelLocks == nil {
		s.channelLocks = make(map[string]*channelLockEntry)
	}
	s.channelLocks[name] = entry
	s.channelLocksMu.Unlock()

	var once sync.Once
	release := func(relCtx context.Context) error {
		var relErr error
		once.Do(func() {
			entry.mu.Lock()
			entry.released = true
			unlockCtx, cancel := context.WithTimeout(context.WithoutCancel(relCtx), 3*time.Second)
			defer cancel()
			_, unlockErr := conn.ExecContext(
				unlockCtx,
				`SELECT pg_advisory_unlock(hashtext('xtwin_channel'), hashtext($1))`,
				name,
			)
			closeErr := conn.Close()
			entry.mu.Unlock()

			s.channelLocksMu.Lock()
			if s.channelLocks[name] == entry {
				delete(s.channelLocks, name)
			}
			s.channelLocksMu.Unlock()

			if unlockErr != nil {
				relErr = unlockErr
			} else {
				relErr = closeErr
			}
		})
		return relErr
	}
	return release, true, nil
}

// VerifyChannelLock verifies that the dedicated PostgreSQL session holding the advisory lock
// for channelName is still alive so the active replica can step down promptly if disconnected.
func (s *Store) VerifyChannelLock(ctx context.Context, channelName string) error {
	if s == nil || s.db == nil {
		return errcode.ErrConfigInvalid.WithMsg("postgres store is not initialized")
	}
	name := strings.ToLower(strings.TrimSpace(channelName))
	if name == "" {
		return errcode.ErrParamMissing.WithMsg("channel name is required")
	}
	s.channelLocksMu.Lock()
	var entry *channelLockEntry
	if s.channelLocks != nil {
		entry = s.channelLocks[name]
	}
	s.channelLocksMu.Unlock()
	if entry == nil {
		return errcode.ErrInternal.WithMsg(fmt.Sprintf("channel lock %q is not held", name))
	}

	entry.mu.Lock()
	defer entry.mu.Unlock()
	if entry.released || entry.conn == nil {
		return errcode.ErrInternal.WithMsg(fmt.Sprintf("channel lock %q has been released", name))
	}
	pingCtx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	var one int
	if err := entry.conn.QueryRowContext(pingCtx, `SELECT 1`).Scan(&one); err != nil {
		return errcode.ErrInternal.WithMsg(fmt.Sprintf("channel lock %q session check failed", name)).Wrap(err)
	}
	return nil
}

func nowRFC3339() string {
	return time.Now().UTC().Format(time.RFC3339)
}

func isPGUniqueViolation(err error) bool {
	if err == nil {
		return false
	}
	var sqlState interface{ SQLState() string }
	if errors.As(err, &sqlState) && sqlState.SQLState() == "23505" {
		return true
	}
	return strings.Contains(strings.ToLower(err.Error()), "duplicate key value violates unique constraint")
}
