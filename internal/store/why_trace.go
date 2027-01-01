package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"sort"
	"strings"

	"github.com/double12gzh/xtwin/pkg/errcode"
	"github.com/double12gzh/xtwin/pkg/logger"
)

// InboundDedupEntry represents a persisted inbound deduplication claim row correlated in a WhyTrace.
type InboundDedupEntry struct {
	DedupKey  string `json:"dedup_key"`
	Channel   string `json:"channel"`
	EventID   string `json:"event_id"`
	Decision  string `json:"decision"`
	ExpiresAt string `json:"expires_at"`
	CreatedAt string `json:"created_at"`
}

// WhyEvent represents one chronological step in a full causal trace timeline.
type WhyEvent struct {
	Timestamp string `json:"timestamp"`
	Kind      string `json:"kind"` // dedup | deferred | task | approval | kb_hit | usage | effect | audit
	RefID     string `json:"ref_id,omitempty"`
	RequestID string `json:"request_id,omitempty"`
	Actor     string `json:"actor,omitempty"`
	Action    string `json:"action"`
	Status    string `json:"status,omitempty"`
	Summary   string `json:"summary"`
	seq       int
}

// WhySummary aggregates counts and token/cost totals for a causal trace.
type WhySummary struct {
	PrimaryRequestID string  `json:"primary_request_id,omitempty"`
	TaskCount        int     `json:"task_count"`
	ApprovalCount    int     `json:"approval_count"`
	EffectCount      int     `json:"effect_count"`
	KBHitCount       int     `json:"kb_hit_count"`
	UsageCalls       int     `json:"usage_calls"`
	TotalTokens      int     `json:"total_tokens"`
	TotalCostUSD     float64 `json:"total_cost_usd"`
	AuditCount       int     `json:"audit_count"`
	TimelineCount    int     `json:"timeline_count"`
}

// WhyTrace captures the complete correlated causal graph and chronological timeline for any reference ID.
type WhyTrace struct {
	Ref            string              `json:"ref"`
	RequestIDs     []string            `json:"request_ids"`
	Tasks          []Task              `json:"tasks"`
	Approvals      []Approval          `json:"approvals"`
	Effects        []Effect            `json:"effects"`
	KBHits         []KBTelemetryEntry  `json:"kb_hits"`
	Usage          []UsageEntry        `json:"usage"`
	InboundDedup   []InboundDedupEntry `json:"inbound_dedup"`
	DeferredEvents []DeferredEvent     `json:"deferred_events"`
	Audits         []AuditEntry        `json:"audits"`
	Timeline       []WhyEvent          `json:"timeline"`
	Summary        WhySummary          `json:"summary"`
}

type sqlParamBuilder struct {
	isPG bool
	args []any
}

func (b *sqlParamBuilder) add(v any) string {
	b.args = append(b.args, v)
	if b.isPG {
		return fmt.Sprintf("$%d", len(b.args))
	}
	return "?"
}

func (b *sqlParamBuilder) inStrings(col string, vals []string) string {
	if len(vals) == 0 {
		return "1=0"
	}
	ph := make([]string, len(vals))
	for i, v := range vals {
		ph[i] = b.add(v)
	}
	return col + " IN (" + strings.Join(ph, ", ") + ")"
}

func escapeSQLLike(raw string) string {
	r := strings.NewReplacer(`\`, `\\`, `%`, `\%`, `_`, `\_`)
	return r.Replace(raw)
}

// QueryAudits filters audit_logs on SQLite using conjunctive exact and case-insensitive substring predicates.
func (s *Store) QueryAudits(ctx context.Context, filter AuditFilter) ([]AuditEntry, error) {
	db, err := s.openReadDB()
	if err != nil {
		return nil, err
	}
	items, err := QueryAuditsWithDB(ctx, db, false, filter)
	return items, s.wrapSQLiteErr(err)
}

// CountAudits returns the total number of audit_logs matching filter on SQLite.
func (s *Store) CountAudits(ctx context.Context, filter AuditFilter) (int, error) {
	db, err := s.openReadDB()
	if err != nil {
		return 0, err
	}
	total, err := CountAuditsWithDB(ctx, db, false, filter)
	return total, s.wrapSQLiteErr(err)
}

// TraceWhy resolves the full correlated causal timeline for ref on SQLite.
func (s *Store) TraceWhy(ctx context.Context, ref string) (WhyTrace, error) {
	db, err := s.openReadDB()
	if err != nil {
		return WhyTrace{}, err
	}
	trace, err := TraceWhyWithDB(ctx, db, false, ref)
	return trace, s.wrapSQLiteErr(err)
}

func buildAuditFilterWhere(b *sqlParamBuilder, filter AuditFilter) []string {
	conds := make([]string, 0, 6)
	if v := strings.TrimSpace(filter.RequestID); v != "" {
		conds = append(conds, "request_id = "+b.add(v))
	}
	if v := strings.TrimSpace(filter.Target); v != "" {
		conds = append(conds, "target = "+b.add(v))
	}
	if v := strings.TrimSpace(filter.Actor); v != "" {
		conds = append(conds, "actor = "+b.add(v))
	}
	if v := strings.TrimSpace(filter.Action); v != "" {
		conds = append(conds, "action = "+b.add(v))
	}
	if v := strings.TrimSpace(filter.Status); v != "" {
		conds = append(conds, "status = "+b.add(v))
	}
	if q := strings.ToLower(strings.TrimSpace(filter.Query)); q != "" {
		pat := "%" + escapeSQLLike(q) + "%"
		p1 := b.add(pat)
		p2 := b.add(pat)
		p3 := b.add(pat)
		p4 := b.add(pat)
		p5 := b.add(pat)
		conds = append(conds, fmt.Sprintf(
			"(LOWER(summary) LIKE %s ESCAPE '\\' OR LOWER(target) LIKE %s ESCAPE '\\' OR LOWER(action) LIKE %s ESCAPE '\\' OR LOWER(actor) LIKE %s ESCAPE '\\' OR LOWER(request_id) LIKE %s ESCAPE '\\')",
			p1, p2, p3, p4, p5,
		))
	}
	return conds
}

// CountAuditsWithDB counts rows matching an AuditFilter against SQLite or PostgreSQL.
func CountAuditsWithDB(ctx context.Context, db *sql.DB, isPG bool, filter AuditFilter) (int, error) {
	if db == nil {
		return 0, errcode.ErrConfigInvalid.WithMsg("store db is nil")
	}
	b := &sqlParamBuilder{isPG: isPG}
	conds := buildAuditFilterWhere(b, filter)
	// #nosec G202 -- static table name and static WHERE predicates; all values bound via ? / $N placeholders.
	sqlStr := `SELECT COUNT(*) FROM audit_logs`
	if len(conds) > 0 {
		sqlStr += ` WHERE ` + strings.Join(conds, ` AND `)
	}
	var total int
	if err := db.QueryRowContext(ctx, sqlStr, b.args...).Scan(&total); err != nil {
		return 0, errcode.ErrInternal.Wrap(err)
	}
	return total, nil
}

// QueryAuditsWithDB executes a parameterized AuditFilter query against SQLite or PostgreSQL.
func QueryAuditsWithDB(ctx context.Context, db *sql.DB, isPG bool, filter AuditFilter) ([]AuditEntry, error) {
	if db == nil {
		return nil, errcode.ErrConfigInvalid.WithMsg("store db is nil")
	}
	limit := filter.Limit
	if limit <= 0 || limit > 500 {
		limit = 50
	}

	b := &sqlParamBuilder{isPG: isPG}
	conds := buildAuditFilterWhere(b, filter)

	// #nosec G202 -- static column names and static SQL operators; all values bound via ? / $N placeholders.
	sqlStr := `SELECT id, request_id, actor, action, target, status, summary, duration_ms, created_at FROM audit_logs`
	if len(conds) > 0 {
		sqlStr += ` WHERE ` + strings.Join(conds, ` AND `)
	}
	sqlStr += ` ORDER BY created_at DESC, id DESC LIMIT ` + b.add(limit)
	if filter.Offset > 0 {
		sqlStr += ` OFFSET ` + b.add(filter.Offset)
	}

	rows, err := db.QueryContext(ctx, sqlStr, b.args...)
	if err != nil {
		return nil, errcode.ErrInternal.Wrap(err)
	}
	defer rows.Close()

	out := make([]AuditEntry, 0)
	for rows.Next() {
		var e AuditEntry
		if scanErr := rows.Scan(&e.ID, &e.RequestID, &e.Actor, &e.Action, &e.Target, &e.Status, &e.Summary, &e.DurationMS, &e.CreatedAt); scanErr != nil {
			return nil, errcode.ErrInternal.Wrap(scanErr)
		}
		out = append(out, e)
	}
	return out, rows.Err()
}

// TraceWhyWithDB resolves any request_id, task_id, approval_id, effect_id, or deferred_id across SQLite or PostgreSQL.
func TraceWhyWithDB(ctx context.Context, db *sql.DB, isPG bool, rawRef string) (WhyTrace, error) {
	ref := strings.TrimSpace(rawRef)
	if ref == "" {
		return WhyTrace{}, errcode.ErrParamMissing.WithMsg("causal reference ID is required")
	}
	if db == nil {
		return WhyTrace{}, errcode.ErrConfigInvalid.WithMsg("store db is nil")
	}

	reqIDSet := make(map[string]struct{})
	taskIDSet := make(map[string]struct{})
	aprIDSet := make(map[string]struct{})
	effIDSet := make(map[string]struct{})

	addNonEmpty := func(dst map[string]struct{}, v string) {
		if t := strings.TrimSpace(v); t != "" {
			dst[t] = struct{}{}
		}
	}

	addNonEmpty(reqIDSet, ref)
	addNonEmpty(taskIDSet, ref)
	addNonEmpty(aprIDSet, ref)
	addNonEmpty(effIDSet, ref)

	// Perform 3 iterative closure expansion passes so ref -> deferred/task -> approval -> action_request_id -> effect/usage all link.
	var (
		tasks        []Task
		approvals    []Approval
		effects      []Effect
		audits       []AuditEntry
		deferredRows []DeferredEvent
	)
	for pass := 0; pass < 3; pass++ {
		var err error
		deferredRows, err = queryTraceDeferred(ctx, db, isPG, mapKeysSorted(reqIDSet), ref)
		if err != nil {
			return WhyTrace{}, err
		}
		for _, df := range deferredRows {
			addNonEmpty(reqIDSet, df.ExternalEventID)
		}

		tasks, err = queryTraceTasks(ctx, db, isPG, mapKeysSorted(taskIDSet), mapKeysSorted(reqIDSet))
		if err != nil {
			return WhyTrace{}, err
		}
		for _, t := range tasks {
			addNonEmpty(taskIDSet, t.ID)
			addNonEmpty(reqIDSet, t.RequestID)
		}

		approvals, err = queryTraceApprovals(ctx, db, isPG, mapKeysSorted(aprIDSet), mapKeysSorted(reqIDSet), mapKeysSorted(taskIDSet))
		if err != nil {
			return WhyTrace{}, err
		}
		for _, a := range approvals {
			addNonEmpty(aprIDSet, a.ID)
			addNonEmpty(reqIDSet, a.RequestID)
			var pl ApprovalPayload
			if json.Unmarshal([]byte(a.PayloadJSON), &pl) == nil {
				addNonEmpty(taskIDSet, pl.TaskID)
			}
		}

		effects, err = queryTraceEffects(ctx, db, isPG, mapKeysSorted(effIDSet), mapKeysSorted(reqIDSet), mapKeysSorted(aprIDSet))
		if err != nil {
			return WhyTrace{}, err
		}
		for _, e := range effects {
			addNonEmpty(effIDSet, e.ID)
			addNonEmpty(reqIDSet, e.RequestID)
			if aprID := extractApprovalIDFromIdempotencyKey(e.IdempotencyKey); aprID != "" {
				addNonEmpty(aprIDSet, aprID)
			}
		}

		targets := mergeUniqueSorted(mapKeysSorted(taskIDSet), mapKeysSorted(aprIDSet), mapKeysSorted(effIDSet), []string{ref})
		audits, err = queryTraceAudits(ctx, db, isPG, mapKeysSorted(reqIDSet), targets)
		if err != nil {
			return WhyTrace{}, err
		}
		for _, au := range audits {
			addNonEmpty(reqIDSet, au.RequestID)
			switch {
			case strings.HasPrefix(au.Target, "APR-"):
				addNonEmpty(aprIDSet, au.Target)
			case strings.HasPrefix(au.Target, "EFF-"):
				addNonEmpty(effIDSet, au.Target)
			case strings.HasPrefix(au.Action, "task."), strings.HasPrefix(au.Action, "forge."):
				addNonEmpty(taskIDSet, au.Target)
			}
		}
	}

	// Query kb_telemetry, usage_logs, and inbound_dedup against all expanded candidate request IDs.
	candidateReqIDs := mapKeysSorted(reqIDSet)
	kbHits, err := queryTraceKBHits(ctx, db, isPG, candidateReqIDs)
	if err != nil {
		return WhyTrace{}, err
	}
	usageRows, err := queryTraceUsage(ctx, db, isPG, candidateReqIDs)
	if err != nil {
		return WhyTrace{}, err
	}
	dedupRows, err := queryTraceDedup(ctx, db, isPG, candidateReqIDs, ref)
	if err != nil {
		return WhyTrace{}, err
	}

	if len(tasks) == 0 && len(approvals) == 0 && len(effects) == 0 &&
		len(kbHits) == 0 && len(usageRows) == 0 && len(dedupRows) == 0 &&
		len(deferredRows) == 0 && len(audits) == 0 {
		return WhyTrace{}, errcode.ErrTaskNotFound.WithMsg(fmt.Sprintf("no causal trace records found for %q", ref))
	}

	realReqSet := make(map[string]struct{})
	for _, t := range tasks {
		addNonEmpty(realReqSet, t.RequestID)
	}
	for _, a := range approvals {
		addNonEmpty(realReqSet, a.RequestID)
	}
	for _, e := range effects {
		addNonEmpty(realReqSet, e.RequestID)
	}
	for _, h := range kbHits {
		addNonEmpty(realReqSet, h.RequestID)
	}
	for _, u := range usageRows {
		addNonEmpty(realReqSet, u.RequestID)
	}
	for _, au := range audits {
		addNonEmpty(realReqSet, au.RequestID)
	}
	for _, d := range dedupRows {
		addNonEmpty(realReqSet, d.EventID)
	}
	for _, df := range deferredRows {
		addNonEmpty(realReqSet, df.ExternalEventID)
	}
	realReqIDs := mapKeysSorted(realReqSet)
	if realReqIDs == nil {
		realReqIDs = []string{}
	}

	timeline := buildWhyTimeline(tasks, approvals, effects, kbHits, usageRows, dedupRows, deferredRows, audits)
	var totalTokens int
	var totalCost float64
	for _, u := range usageRows {
		totalTokens += u.TotalTokens
		totalCost += u.CostUSD
	}
	primaryReq := ""
	if len(realReqIDs) > 0 {
		primaryReq = realReqIDs[0]
	}

	return WhyTrace{
		Ref:            ref,
		RequestIDs:     realReqIDs,
		Tasks:          tasks,
		Approvals:      approvals,
		Effects:        effects,
		KBHits:         kbHits,
		Usage:          usageRows,
		InboundDedup:   dedupRows,
		DeferredEvents: deferredRows,
		Audits:         audits,
		Timeline:       timeline,
		Summary: WhySummary{
			PrimaryRequestID: primaryReq,
			TaskCount:        len(tasks),
			ApprovalCount:    len(approvals),
			EffectCount:      len(effects),
			KBHitCount:       len(kbHits),
			UsageCalls:       len(usageRows),
			TotalTokens:      totalTokens,
			TotalCostUSD:     round6(totalCost),
			AuditCount:       len(audits),
			TimelineCount:    len(timeline),
		},
	}, nil
}

func queryTraceTasks(ctx context.Context, db *sql.DB, isPG bool, taskIDs, reqIDs []string) ([]Task, error) {
	b := &sqlParamBuilder{isPG: isPG}
	var ors []string
	if len(taskIDs) > 0 {
		ors = append(ors, b.inStrings("id", taskIDs))
	}
	if len(reqIDs) > 0 {
		ors = append(ors, "("+b.inStrings("request_id", reqIDs)+" AND request_id != '')")
	}
	if len(ors) == 0 {
		return []Task{}, nil
	}
	// #nosec G202 -- static columns and parameterized IN clauses.
	q := `SELECT id, title, agent_name, status, channel, external_id, request_id, repo, pr_number, pr_url, worktree, source_ref, hop_count, coder_agent, reviewed_by, review_sha, review_verdict, policy_version, mandate_basis_json, paused_at, pause_accumulated_ms, deadline_at, created_at, updated_at
		FROM tasks WHERE ` + strings.Join(ors, " OR ") + ` ORDER BY created_at ASC, id ASC LIMIT 200`
	rows, err := db.QueryContext(ctx, q, b.args...)
	if err != nil {
		return nil, errcode.ErrInternal.Wrap(err)
	}
	defer rows.Close()

	out := make([]Task, 0)
	for rows.Next() {
		var t Task
		if scanErr := rows.Scan(
			&t.ID, &t.Title, &t.AgentName, &t.Status, &t.Channel, &t.ExternalID, &t.RequestID,
			&t.Repo, &t.PRNumber, &t.PRURL, &t.Worktree, &t.SourceRef,
			&t.HopCount, &t.CoderAgent, &t.ReviewedBy, &t.ReviewSHA, &t.ReviewVerdict,
			&t.PolicyVersion, &t.MandateBasisJSON, &t.PausedAt, &t.PauseAccumulatedMS, &t.DeadlineAt,
			&t.CreatedAt, &t.UpdatedAt,
		); scanErr != nil {
			return nil, errcode.ErrInternal.Wrap(scanErr)
		}
		out = append(out, t)
	}
	return out, rows.Err()
}

func queryTraceApprovals(ctx context.Context, db *sql.DB, isPG bool, aprIDs, reqIDs, taskIDs []string) ([]Approval, error) {
	b := &sqlParamBuilder{isPG: isPG}
	var ors []string
	if len(aprIDs) > 0 {
		ors = append(ors, b.inStrings("id", aprIDs))
	}
	if len(reqIDs) > 0 {
		ors = append(ors, "("+b.inStrings("request_id", reqIDs)+" AND request_id != '')")
	}
	for _, tid := range taskIDs {
		if strings.TrimSpace(tid) != "" {
			ors = append(ors, "payload_json LIKE "+b.add("%\""+escapeSQLLike(tid)+"\"%")+" ESCAPE '\\'")
		}
	}
	if len(ors) == 0 {
		return []Approval{}, nil
	}
	// #nosec G202 -- static columns and parameterized predicates.
	q := `SELECT id, kind, status, target_agent, subject, payload_json, target_fingerprint, channel, thread_id, external_ref, decided_by, decided_at, request_id, policy_version, mandate_basis_json, paused_at, pause_accumulated_ms, expires_at, created_at, updated_at
		FROM approvals WHERE ` + strings.Join(ors, " OR ") + ` ORDER BY created_at ASC, id ASC LIMIT 200`
	rows, err := db.QueryContext(ctx, q, b.args...)
	if err != nil {
		return nil, errcode.ErrInternal.Wrap(err)
	}
	defer rows.Close()

	out := make([]Approval, 0)
	for rows.Next() {
		var a Approval
		if scanErr := rows.Scan(
			&a.ID, &a.Kind, &a.Status, &a.TargetAgent, &a.Subject, &a.PayloadJSON, &a.TargetFingerprint,
			&a.Channel, &a.ThreadID, &a.ExternalRef, &a.DecidedBy, &a.DecidedAt, &a.RequestID,
			&a.PolicyVersion, &a.MandateBasisJSON, &a.PausedAt, &a.PauseAccumulatedMS, &a.ExpiresAt,
			&a.CreatedAt, &a.UpdatedAt,
		); scanErr != nil {
			return nil, errcode.ErrInternal.Wrap(scanErr)
		}
		out = append(out, a)
	}
	return out, rows.Err()
}

func queryTraceEffects(ctx context.Context, db *sql.DB, isPG bool, effIDs, reqIDs, aprIDs []string) ([]Effect, error) {
	b := &sqlParamBuilder{isPG: isPG}
	var ors []string
	if len(effIDs) > 0 {
		ors = append(ors, b.inStrings("id", effIDs))
	}
	if len(reqIDs) > 0 {
		ors = append(ors, "("+b.inStrings("request_id", reqIDs)+" AND request_id != '')")
	}
	for _, aid := range aprIDs {
		if strings.HasPrefix(aid, "APR-") {
			ors = append(ors, "idempotency_key LIKE "+b.add("approval:"+aid+":%"))
		}
	}
	if len(ors) == 0 {
		return []Effect{}, nil
	}
	// #nosec G202 -- static columns and parameterized predicates.
	q := `SELECT ` + effectSelectColumns + ` FROM effects WHERE ` + strings.Join(ors, " OR ") + ` ORDER BY created_at ASC, id ASC LIMIT 200`
	rows, err := db.QueryContext(ctx, q, b.args...)
	if err != nil {
		return nil, errcode.ErrInternal.Wrap(err)
	}
	defer rows.Close()

	out := make([]Effect, 0)
	for rows.Next() {
		var e Effect
		if scanErr := rows.Scan(
			&e.ID, &e.EffectKind, &e.IdempotencyKey, &e.Status, &e.MaxAttempts, &e.AttemptCount,
			&e.PayloadJSON, &e.ResultJSON, &e.PriorDroppedAudit, &e.ReconcileEvidence, &e.ReconciledBy,
			&e.RequestID, &e.CreatedAt, &e.UpdatedAt,
		); scanErr != nil {
			return nil, errcode.ErrInternal.Wrap(scanErr)
		}
		out = append(out, e)
	}
	return out, rows.Err()
}

func queryTraceAudits(ctx context.Context, db *sql.DB, isPG bool, reqIDs, targets []string) ([]AuditEntry, error) {
	b := &sqlParamBuilder{isPG: isPG}
	var ors []string
	if len(reqIDs) > 0 {
		ors = append(ors, "("+b.inStrings("request_id", reqIDs)+" AND request_id != '')")
	}
	if len(targets) > 0 {
		ors = append(ors, b.inStrings("target", targets))
	}
	if len(ors) == 0 {
		return []AuditEntry{}, nil
	}
	// #nosec G202 -- static columns and parameterized predicates.
	q := `SELECT id, request_id, actor, action, target, status, summary, duration_ms, created_at
		FROM audit_logs WHERE ` + strings.Join(ors, " OR ") + ` ORDER BY created_at ASC, id ASC LIMIT 500`
	rows, err := db.QueryContext(ctx, q, b.args...)
	if err != nil {
		return nil, errcode.ErrInternal.Wrap(err)
	}
	defer rows.Close()

	out := make([]AuditEntry, 0)
	for rows.Next() {
		var a AuditEntry
		if scanErr := rows.Scan(&a.ID, &a.RequestID, &a.Actor, &a.Action, &a.Target, &a.Status, &a.Summary, &a.DurationMS, &a.CreatedAt); scanErr != nil {
			return nil, errcode.ErrInternal.Wrap(scanErr)
		}
		out = append(out, a)
	}
	return out, rows.Err()
}

func queryTraceKBHits(ctx context.Context, db *sql.DB, isPG bool, reqIDs []string) ([]KBTelemetryEntry, error) {
	if len(reqIDs) == 0 {
		return []KBTelemetryEntry{}, nil
	}
	b := &sqlParamBuilder{isPG: isPG}
	// #nosec G202 -- static columns and parameterized IN clause.
	q := `SELECT id, request_id, vault_id, rel_path, score, source, created_at
		FROM kb_telemetry WHERE ` + b.inStrings("request_id", reqIDs) + ` AND request_id != '' ORDER BY created_at ASC, id ASC LIMIT 200`
	rows, err := db.QueryContext(ctx, q, b.args...)
	if err != nil {
		return nil, errcode.ErrInternal.Wrap(err)
	}
	defer rows.Close()

	out := make([]KBTelemetryEntry, 0)
	for rows.Next() {
		var h KBTelemetryEntry
		if scanErr := rows.Scan(&h.ID, &h.RequestID, &h.VaultID, &h.RelPath, &h.Score, &h.Source, &h.CreatedAt); scanErr != nil {
			return nil, errcode.ErrInternal.Wrap(scanErr)
		}
		out = append(out, h)
	}
	return out, rows.Err()
}

func queryTraceUsage(ctx context.Context, db *sql.DB, isPG bool, reqIDs []string) ([]UsageEntry, error) {
	if len(reqIDs) == 0 {
		return []UsageEntry{}, nil
	}
	b := &sqlParamBuilder{isPG: isPG}
	// #nosec G202 -- static columns and parameterized IN clause.
	q := `SELECT id, request_id, actor, agent_name, executor, model, prompt_tokens, completion_tokens, cache_read_tokens, cache_creation_tokens, total_tokens, cost_usd, created_at
		FROM usage_logs WHERE ` + b.inStrings("request_id", reqIDs) + ` AND request_id != '' ORDER BY created_at ASC, id ASC LIMIT 200`
	rows, err := db.QueryContext(ctx, q, b.args...)
	if err != nil {
		return nil, errcode.ErrInternal.Wrap(err)
	}
	defer rows.Close()

	out := make([]UsageEntry, 0)
	for rows.Next() {
		var u UsageEntry
		if scanErr := rows.Scan(
			&u.ID, &u.RequestID, &u.Actor, &u.AgentName, &u.Executor, &u.Model,
			&u.PromptTokens, &u.CompletionTokens, &u.CacheReadTokens, &u.CacheCreationTokens,
			&u.TotalTokens, &u.CostUSD, &u.CreatedAt,
		); scanErr != nil {
			return nil, errcode.ErrInternal.Wrap(scanErr)
		}
		out = append(out, u)
	}
	return out, rows.Err()
}

func queryTraceDedup(ctx context.Context, db *sql.DB, isPG bool, reqIDs []string, ref string) ([]InboundDedupEntry, error) {
	b := &sqlParamBuilder{isPG: isPG}
	var ors []string
	if len(reqIDs) > 0 {
		ors = append(ors, b.inStrings("event_id", reqIDs))
	}
	ors = append(ors, "dedup_key = "+b.add(ref))
	// #nosec G202 -- static columns and parameterized predicates.
	q := `SELECT dedup_key, channel, event_id, decision, expires_at, created_at
		FROM inbound_dedup WHERE ` + strings.Join(ors, " OR ") + ` ORDER BY created_at ASC LIMIT 100`
	rows, err := db.QueryContext(ctx, q, b.args...)
	if err != nil {
		return nil, errcode.ErrInternal.Wrap(err)
	}
	defer rows.Close()

	out := make([]InboundDedupEntry, 0)
	for rows.Next() {
		var d InboundDedupEntry
		if scanErr := rows.Scan(&d.DedupKey, &d.Channel, &d.EventID, &d.Decision, &d.ExpiresAt, &d.CreatedAt); scanErr != nil {
			return nil, errcode.ErrInternal.Wrap(scanErr)
		}
		out = append(out, d)
	}
	return out, rows.Err()
}

func queryTraceDeferred(ctx context.Context, db *sql.DB, isPG bool, reqIDs []string, ref string) ([]DeferredEvent, error) {
	b := &sqlParamBuilder{isPG: isPG}
	var ors []string
	ors = append(ors, "id = "+b.add(ref))
	if len(reqIDs) > 0 {
		ors = append(ors, b.inStrings("external_event_id", reqIDs))
	}
	// #nosec G202 -- static columns and parameterized predicates.
	q := `SELECT ` + deferredSelectColumns + ` FROM deferred_events WHERE ` + strings.Join(ors, " OR ") + ` ORDER BY created_at ASC, id ASC LIMIT 100`
	rows, err := db.QueryContext(ctx, q, b.args...)
	if err != nil {
		return nil, errcode.ErrInternal.Wrap(err)
	}
	defer rows.Close()

	out := make([]DeferredEvent, 0)
	for rows.Next() {
		var d DeferredEvent
		if scanErr := rows.Scan(
			&d.ID, &d.Source, &d.ExternalEventID, &d.EventJSON, &d.DeferReason,
			&d.Status, &d.MaxAttempts, &d.Attempts, &d.ExpiresAt, &d.NotBeforeAt, &d.ReplayedAt, &d.CreatedAt,
		); scanErr != nil {
			return nil, errcode.ErrInternal.Wrap(scanErr)
		}
		out = append(out, d)
	}
	return out, rows.Err()
}

func buildWhyTimeline(
	tasks []Task,
	approvals []Approval,
	effects []Effect,
	kbHits []KBTelemetryEntry,
	usageRows []UsageEntry,
	dedupRows []InboundDedupEntry,
	deferredRows []DeferredEvent,
	audits []AuditEntry,
) []WhyEvent {
	events := make([]WhyEvent, 0, len(tasks)+len(approvals)+len(effects)+len(kbHits)+len(usageRows)+len(dedupRows)+len(deferredRows)+len(audits))
	seq := 0
	push := func(ev WhyEvent) {
		seq++
		ev.seq = seq
		ev.Summary = logger.RedactSecrets(ev.Summary)
		events = append(events, ev)
	}

	for _, d := range dedupRows {
		push(WhyEvent{
			Timestamp: d.CreatedAt,
			Kind:      "dedup",
			RefID:     d.DedupKey,
			RequestID: d.EventID,
			Action:    "inbound.dedup",
			Status:    d.Decision,
			Summary:   fmt.Sprintf("channel=%s decision=%s", d.Channel, d.Decision),
		})
	}
	for _, df := range deferredRows {
		push(WhyEvent{
			Timestamp: df.CreatedAt,
			Kind:      "deferred",
			RefID:     df.ID,
			RequestID: df.ExternalEventID,
			Action:    "inbound.deferred",
			Status:    df.Status,
			Summary:   fmt.Sprintf("source=%s attempts=%d/%d reason=%s", df.Source, df.Attempts, df.MaxAttempts, df.DeferReason),
		})
	}
	for _, t := range tasks {
		push(WhyEvent{
			Timestamp: t.CreatedAt,
			Kind:      "task",
			RefID:     t.ID,
			RequestID: t.RequestID,
			Actor:     t.AgentName,
			Action:    "task.created",
			Status:    t.Status,
			Summary:   t.Title,
		})
	}
	for _, a := range approvals {
		push(WhyEvent{
			Timestamp: a.CreatedAt,
			Kind:      "approval",
			RefID:     a.ID,
			RequestID: a.RequestID,
			Actor:     a.DecidedBy,
			Action:    "approval." + a.Kind,
			Status:    a.Status,
			Summary:   a.Subject,
		})
	}
	for _, h := range kbHits {
		push(WhyEvent{
			Timestamp: h.CreatedAt,
			Kind:      "kb_hit",
			RefID:     fmt.Sprintf("%s:%s", h.VaultID, h.RelPath),
			RequestID: h.RequestID,
			Action:    "kb." + h.Source,
			Status:    "ok",
			Summary:   fmt.Sprintf("vault=%s path=%s score=%.4f", h.VaultID, h.RelPath, h.Score),
		})
	}
	for _, e := range effects {
		push(WhyEvent{
			Timestamp: e.CreatedAt,
			Kind:      "effect",
			RefID:     e.ID,
			RequestID: e.RequestID,
			Actor:     e.ReconciledBy,
			Action:    e.EffectKind,
			Status:    e.Status,
			Summary:   fmt.Sprintf("attempts=%d/%d key=%s", e.AttemptCount, e.MaxAttempts, e.IdempotencyKey),
		})
	}
	for _, u := range usageRows {
		push(WhyEvent{
			Timestamp: u.CreatedAt,
			Kind:      "usage",
			RefID:     fmt.Sprintf("USG-%d", u.ID),
			RequestID: u.RequestID,
			Actor:     u.Actor,
			Action:    "executor.usage",
			Status:    "ok",
			Summary:   fmt.Sprintf("agent=%s model=%s tokens=%d cost=$%.6f", u.AgentName, u.Model, u.TotalTokens, u.CostUSD),
		})
	}
	for _, au := range audits {
		push(WhyEvent{
			Timestamp: au.CreatedAt,
			Kind:      "audit",
			RefID:     au.Target,
			RequestID: au.RequestID,
			Actor:     au.Actor,
			Action:    au.Action,
			Status:    au.Status,
			Summary:   au.Summary,
		})
	}

	sort.Slice(events, func(i, j int) bool {
		if events[i].Timestamp != events[j].Timestamp {
			return events[i].Timestamp < events[j].Timestamp
		}
		return events[i].seq < events[j].seq
	})
	return events
}

func extractApprovalIDFromIdempotencyKey(key string) string {
	const pfx = "approval:"
	if !strings.HasPrefix(key, pfx) {
		return ""
	}
	rest := strings.TrimPrefix(key, pfx)
	if idx := strings.IndexByte(rest, ':'); idx > 0 {
		return rest[:idx]
	}
	return rest
}

func mapKeysSorted(m map[string]struct{}) []string {
	if len(m) == 0 {
		return nil
	}
	out := make([]string, 0, len(m))
	for k := range m {
		if k != "" {
			out = append(out, k)
		}
	}
	sort.Strings(out)
	return out
}

func mergeUniqueSorted(slices ...[]string) []string {
	set := make(map[string]struct{})
	for _, sl := range slices {
		for _, v := range sl {
			if t := strings.TrimSpace(v); t != "" {
				set[t] = struct{}{}
			}
		}
	}
	return mapKeysSorted(set)
}
