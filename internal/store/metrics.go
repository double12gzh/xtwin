package store

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"database/sql"
	"encoding/base64"
	"encoding/hex"
	"strings"
	"time"

	"github.com/double12gzh/xtwin/pkg/errcode"
)

// AuditMetricCount captures low-cardinality audit_logs aggregates without PII.
type AuditMetricCount struct {
	Action string
	Status string
	Count  int64
}

// WebMetricsSnapshot captures zero-PII store metrics for Prometheus exposition.
type WebMetricsSnapshot struct {
	EffectsByStatus           map[string]int64
	OutboxUnknownCount        int64
	OutboxRunningCount        int64
	OutboxUnknownOldestAgeSec float64
	DeferredPending           int64
	DeferredOldestAgeSec      float64
	AuditCounts               []AuditMetricCount
	KBNotesTotal              int64
	KBSearchQueriesTotal      int64
	KBSearchHitsTotal         int64
}

// CreateWebLoginTicket mints a single-use web console login ticket, storing only its SHA-256 hash.
func (s *Store) CreateWebLoginTicket(ctx context.Context, ttl time.Duration) (rawTicket, expiresAt string, err error) {
	return s.createWebLoginTicketAt(ctx, ttl, time.Now().UTC())
}

func (s *Store) createWebLoginTicketAt(ctx context.Context, ttl time.Duration, now time.Time) (rawTicket, expiresAt string, err error) {
	if ttl <= 0 {
		ttl = defaultWebTicketTTL
	}
	var buf [32]byte
	if _, randErr := rand.Read(buf[:]); randErr != nil {
		return "", "", errcode.ErrInternal.Wrap(randErr)
	}
	rawTicket = base64.RawURLEncoding.EncodeToString(buf[:])
	ticketHash := sha256HexString(rawTicket)
	nowUTC := now.UTC()
	nowStr := nowUTC.Format(time.RFC3339)
	expiresAt = nowUTC.Add(ttl).Format(time.RFC3339)

	tx, err := s.beginTx(ctx, nil)
	if err != nil {
		return "", "", errcode.ErrInternal.Wrap(err)
	}
	defer func() { _ = tx.Rollback() }()

	if _, delErr := tx.ExecContext(
		ctx,
		`DELETE FROM web_login_tickets WHERE expires_at <= ?`,
		nowStr,
	); delErr != nil {
		return "", "", errcode.ErrInternal.Wrap(delErr)
	}

	if _, insErr := tx.ExecContext(
		ctx,
		`INSERT INTO web_login_tickets (ticket_hash, expires_at, consumed_at) VALUES (?, ?, '')`,
		ticketHash,
		expiresAt,
	); insErr != nil {
		return "", "", errcode.ErrInternal.Wrap(insErr)
	}

	if err := tx.Commit(); err != nil {
		return "", "", errcode.ErrInternal.Wrap(err)
	}
	return rawTicket, expiresAt, nil
}

// ConsumeWebLoginTicket atomically consumes a single-use unexpired login ticket.
func (s *Store) ConsumeWebLoginTicket(ctx context.Context, rawTicket string) (bool, error) {
	return s.consumeWebLoginTicketAt(ctx, rawTicket, time.Now().UTC())
}

func (s *Store) consumeWebLoginTicketAt(ctx context.Context, rawTicket string, now time.Time) (bool, error) {
	trimmed := strings.TrimSpace(rawTicket)
	if trimmed == "" {
		return false, nil
	}
	ticketHash := sha256HexString(trimmed)
	nowStr := now.UTC().Format(time.RFC3339)

	tx, err := s.beginTx(ctx, nil)
	if err != nil {
		return false, errcode.ErrInternal.Wrap(err)
	}
	defer func() { _ = tx.Rollback() }()

	res, err := tx.ExecContext(
		ctx,
		`UPDATE web_login_tickets
		 SET consumed_at = ?
		 WHERE ticket_hash = ? AND consumed_at = '' AND expires_at > ?`,
		nowStr,
		ticketHash,
		nowStr,
	)
	if err != nil {
		return false, errcode.ErrInternal.Wrap(err)
	}
	affected, err := res.RowsAffected()
	if err != nil {
		return false, errcode.ErrInternal.Wrap(err)
	}
	if err := tx.Commit(); err != nil {
		return false, errcode.ErrInternal.Wrap(err)
	}
	return affected == 1, nil
}

// ReadWebMetrics gathers zero-PII aggregate counts and ages for Prometheus /metrics exposition.
func (s *Store) ReadWebMetrics(ctx context.Context) (WebMetricsSnapshot, error) {
	return s.readWebMetricsAt(ctx, time.Now().UTC())
}

func (s *Store) readWebMetricsAt(ctx context.Context, now time.Time) (WebMetricsSnapshot, error) {
	nowUTC := now.UTC()
	nowStr := nowUTC.Format(time.RFC3339)

	snap := WebMetricsSnapshot{
		EffectsByStatus: map[string]int64{
			EffectStatusPending:   0,
			EffectStatusRunning:   0,
			EffectStatusSucceeded: 0,
			EffectStatusUnknown:   0,
			EffectStatusDropped:   0,
		},
	}

	tx, err := s.beginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return WebMetricsSnapshot{}, errcode.ErrInternal.Wrap(err)
	}
	defer func() { _ = tx.Rollback() }()

	effRows, err := tx.QueryContext(ctx, `SELECT status, COUNT(*) FROM effects GROUP BY status`)
	if err != nil {
		return WebMetricsSnapshot{}, errcode.ErrInternal.Wrap(err)
	}
	for effRows.Next() {
		var status string
		var cnt int64
		if scanErr := effRows.Scan(&status, &cnt); scanErr != nil {
			_ = effRows.Close()
			return WebMetricsSnapshot{}, errcode.ErrInternal.Wrap(scanErr)
		}
		snap.EffectsByStatus[status] = cnt
		switch status {
		case EffectStatusUnknown:
			snap.OutboxUnknownCount = cnt
		case EffectStatusRunning:
			snap.OutboxRunningCount = cnt
		}
	}
	if err := effRows.Err(); err != nil {
		_ = effRows.Close()
		return WebMetricsSnapshot{}, errcode.ErrInternal.Wrap(err)
	}
	_ = effRows.Close()

	var oldestUnknownRaw string
	if err := tx.QueryRowContext(
		ctx,
		`SELECT COALESCE(MIN(updated_at), '') FROM effects WHERE status = ?`,
		EffectStatusUnknown,
	).Scan(&oldestUnknownRaw); err != nil {
		return WebMetricsSnapshot{}, errcode.ErrInternal.Wrap(err)
	}
	if snap.OutboxUnknownCount > 0 {
		snap.OutboxUnknownOldestAgeSec = ageSecondsSinceRFC3339(nowUTC, oldestUnknownRaw)
	}

	var oldestDeferredRaw string
	if err := tx.QueryRowContext(
		ctx,
		`SELECT COUNT(*), COALESCE(MIN(created_at), '') FROM deferred_events WHERE status = ? AND replayed_at = '' AND expires_at > ?`,
		DeferredStatusPending,
		nowStr,
	).Scan(&snap.DeferredPending, &oldestDeferredRaw); err != nil {
		return WebMetricsSnapshot{}, errcode.ErrInternal.Wrap(err)
	}
	if snap.DeferredPending > 0 {
		snap.DeferredOldestAgeSec = ageSecondsSinceRFC3339(nowUTC, oldestDeferredRaw)
	}

	auditRows, err := tx.QueryContext(
		ctx,
		`SELECT action, status, COUNT(*) FROM audit_logs GROUP BY action, status ORDER BY action ASC, status ASC`,
	)
	if err != nil {
		return WebMetricsSnapshot{}, errcode.ErrInternal.Wrap(err)
	}
	for auditRows.Next() {
		var item AuditMetricCount
		if scanErr := auditRows.Scan(&item.Action, &item.Status, &item.Count); scanErr != nil {
			_ = auditRows.Close()
			return WebMetricsSnapshot{}, errcode.ErrInternal.Wrap(scanErr)
		}
		snap.AuditCounts = append(snap.AuditCounts, item)
	}
	if err := auditRows.Err(); err != nil {
		_ = auditRows.Close()
		return WebMetricsSnapshot{}, errcode.ErrInternal.Wrap(err)
	}
	_ = auditRows.Close()

	if hasKBNotes, tblErr := tableExistsTx(ctx, tx, "kb_notes"); tblErr != nil {
		return WebMetricsSnapshot{}, errcode.ErrInternal.Wrap(tblErr)
	} else if hasKBNotes {
		if qErr := tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM kb_notes`).Scan(&snap.KBNotesTotal); qErr != nil {
			return WebMetricsSnapshot{}, errcode.ErrInternal.Wrap(qErr)
		}
	}

	if hasKBTelemetry, tblErr := tableExistsTx(ctx, tx, "kb_telemetry"); tblErr != nil {
		return WebMetricsSnapshot{}, errcode.ErrInternal.Wrap(tblErr)
	} else if hasKBTelemetry {
		if qErr := tx.QueryRowContext(ctx, `SELECT COUNT(*), COUNT(DISTINCT request_id) FROM kb_telemetry`).Scan(&snap.KBSearchHitsTotal, &snap.KBSearchQueriesTotal); qErr != nil {
			return WebMetricsSnapshot{}, errcode.ErrInternal.Wrap(qErr)
		}
	}

	if err := tx.Commit(); err != nil {
		return WebMetricsSnapshot{}, errcode.ErrInternal.Wrap(err)
	}
	return snap, nil
}

func tableExistsTx(ctx context.Context, tx *sql.Tx, tableName string) (bool, error) {
	var count int
	if err := tx.QueryRowContext(
		ctx,
		`SELECT COUNT(*) FROM sqlite_master WHERE type = 'table' AND name = ?`,
		tableName,
	).Scan(&count); err != nil {
		return false, err
	}
	return count > 0, nil
}

func ageSecondsSinceRFC3339(nowUTC time.Time, raw string) float64 {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return 0
	}
	parsed, err := time.Parse(time.RFC3339, trimmed)
	if err != nil {
		return 0
	}
	sec := nowUTC.Sub(parsed.UTC()).Seconds()
	if sec < 0 {
		return 0
	}
	return sec
}

func sha256HexString(raw string) string {
	sum := sha256.Sum256([]byte(raw))
	return hex.EncodeToString(sum[:])
}
