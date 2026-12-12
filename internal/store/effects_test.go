package store

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/double12gzh/xtwin/pkg/errcode"
)

func TestMigrateReliabilityIdempotentAndTables(t *testing.T) {
	ctx := context.Background()
	st, err := Open(ctx, t.TempDir(), "T", "AUTO", "echo")
	if err != nil {
		t.Fatalf("Open failed: %v", err)
	}
	defer func() { _ = st.Close() }()

	if err := st.migrateControlLoop(ctx); err != nil {
		t.Fatalf("idempotent migrateControlLoop failed: %v", err)
	}
	if err := st.migrateUsage(ctx); err != nil {
		t.Fatalf("idempotent migrateUsage failed: %v", err)
	}
	if err := st.migrateSessions(ctx); err != nil {
		t.Fatalf("idempotent migrateSessions failed: %v", err)
	}
	if err := st.ensureColumn(ctx, "tasks", "repo", "TEXT NOT NULL DEFAULT ''"); err != nil {
		t.Fatalf("idempotent ensureColumn failed: %v", err)
	}
	if err := st.migrateReliability(ctx); err != nil {
		t.Fatalf("idempotent migrateReliability failed: %v", err)
	}

	for _, table := range []string{"inbound_dedup", "effects", "deferred_events", "web_login_tickets"} {
		var name string
		err := st.db.QueryRowContext(
			ctx,
			`SELECT name FROM sqlite_master WHERE type = 'table' AND name = ?`,
			table,
		).Scan(&name)
		if err != nil || name != table {
			t.Fatalf("expected table %s to exist, got %q err=%v", table, name, err)
		}
	}
}

func TestInboundDedupAndExpiry(t *testing.T) {
	ctx := context.Background()
	st, err := Open(ctx, t.TempDir(), "T", "AUTO", "echo")
	if err != nil {
		t.Fatalf("Open failed: %v", err)
	}
	defer func() { _ = st.Close() }()

	t0 := mustParseTime(t, "2026-11-29T10:00:00Z")
	if _, err := st.recordInboundDedupAt(ctx, "feishu", "   ", "dispatched", time.Hour, t0); !errors.Is(err, errcode.ErrParamMissing) {
		t.Fatalf("expected ErrParamMissing for empty eventID, got %v", err)
	}

	dup, err := st.recordInboundDedupAt(ctx, "", "evt-1", "dispatched", time.Hour, t0)
	if err != nil || dup {
		t.Fatalf("expected initial insert dup=false, got dup=%v err=%v", dup, err)
	}

	hasByChannel, err := st.hasInboundDedupAt(ctx, defaultDedupChannel, "evt-1", t0.Add(30*time.Minute))
	if err != nil || !hasByChannel {
		t.Fatalf("expected HasInboundDedup by normalized channel=true, got %v err=%v", hasByChannel, err)
	}
	hasAnyChannel, err := st.hasInboundDedupAt(ctx, "", "evt-1", t0.Add(30*time.Minute))
	if err != nil || !hasAnyChannel {
		t.Fatalf("expected HasInboundDedup with empty channel=true, got %v err=%v", hasAnyChannel, err)
	}

	dup2, err := st.recordInboundDedupAt(ctx, defaultDedupChannel, "evt-1", "dispatched", time.Hour, t0.Add(30*time.Minute))
	if err != nil || !dup2 {
		t.Fatalf("expected duplicate within TTL dup=true, got dup=%v err=%v", dup2, err)
	}

	// Keep another active entry to verify selective pruning.
	if dupOther, err := st.recordInboundDedupAt(ctx, "telegram", "evt-2", "dispatched", 3*time.Hour, t0); err != nil || dupOther {
		t.Fatalf("expected evt-2 insert dup=false, got %v err=%v", dupOther, err)
	}

	// After evt-1 TTL expires (1h), HasInboundDedup reports false and RecordInboundDedup accepts re-arrival.
	tExpired := t0.Add(time.Hour)
	hasAfterExp, err := st.hasInboundDedupAt(ctx, defaultDedupChannel, "evt-1", tExpired)
	if err != nil || hasAfterExp {
		t.Fatalf("expected HasInboundDedup=false at expiry, got %v err=%v", hasAfterExp, err)
	}
	dup3, err := st.recordInboundDedupAt(ctx, "", "evt-1", "re-dispatched", time.Hour, tExpired)
	if err != nil || dup3 {
		t.Fatalf("expected expired dedup key to allow fresh insert dup=false, got dup=%v err=%v", dup3, err)
	}

	// Prune at t0+2h removes evt-1 (expires t0+2h) while retaining evt-2 (expires t0+3h).
	pruned, err := st.pruneExpiredDedupAt(ctx, t0.Add(2*time.Hour))
	if err != nil || pruned != 1 {
		t.Fatalf("expected 1 pruned dedup row, got %d err=%v", pruned, err)
	}
	if ok, err := st.hasInboundDedupAt(ctx, "telegram", "evt-2", t0.Add(2*time.Hour)); err != nil || !ok {
		t.Fatalf("expected evt-2 to survive prune, got %v err=%v", ok, err)
	}

	// DeleteInboundDedup releases evt-2 while leaving other records untouched.
	if err := st.DeleteInboundDedup(ctx, "telegram", "evt-2"); err != nil {
		t.Fatalf("DeleteInboundDedup failed: %v", err)
	}
	if ok, err := st.HasInboundDedup(ctx, "telegram", "evt-2"); err != nil || ok {
		t.Fatalf("expected evt-2 removed after DeleteInboundDedup, got %v err=%v", ok, err)
	}

	// ClaimInboundDedup distinguishes in_flight vs accepted and PromoteInboundDedup transitions cleanly.
	dupClaim, prevDec, err := st.ClaimInboundDedup(ctx, "cli", "evt-claim-1", InboundDedupInFlight, time.Hour)
	if err != nil || dupClaim || prevDec != "" {
		t.Fatalf("expected fresh in_flight claim, got dup=%v prevDec=%q err=%v", dupClaim, prevDec, err)
	}
	dupCollision, prevDec2, err := st.ClaimInboundDedup(ctx, "cli", "evt-claim-1", InboundDedupInFlight, time.Hour)
	if err != nil || !dupCollision || prevDec2 != InboundDedupInFlight {
		t.Fatalf("expected in_flight collision, got dup=%v prevDec=%q err=%v", dupCollision, prevDec2, err)
	}
	if err := st.PromoteInboundDedup(ctx, "cli", "evt-claim-1", InboundDedupAccepted, 2*time.Hour); err != nil {
		t.Fatalf("PromoteInboundDedup failed: %v", err)
	}
	dupAccepted, prevDec3, err := st.ClaimInboundDedup(ctx, "cli", "evt-claim-1", InboundDedupInFlight, time.Hour)
	if err != nil || !dupAccepted || prevDec3 != InboundDedupAccepted {
		t.Fatalf("expected accepted collision after promote, got dup=%v prevDec=%q err=%v", dupAccepted, prevDec3, err)
	}
}

func TestOutboxReserveFinalizeRetryAndConcurrent(t *testing.T) {
	ctx := context.Background()
	st, err := Open(ctx, t.TempDir(), "T", "AUTO", "echo")
	if err != nil {
		t.Fatalf("Open failed: %v", err)
	}
	defer func() { _ = st.Close() }()

	// Concurrent reservations for the same (effect_kind, idempotency_key) under -race & MaxOpenConns(1).
	const workers = 8
	var wg sync.WaitGroup
	wg.Add(workers)
	reservedCh := make(chan Effect, workers)
	uncertainCh := make(chan error, workers)
	unexpectedCh := make(chan error, workers)

	for i := range workers {
		go func(idx int) {
			defer wg.Done()
			eff, cached, rErr := st.ReserveEffect(ctx, "channel.send", "msg-concurrent-1", fmt.Sprintf(`{"n":%d}`, idx), 1, false)
			if rErr == nil && !cached {
				reservedCh <- eff
				return
			}
			if errors.Is(rErr, errcode.ErrEffectUncertain) {
				uncertainCh <- rErr
				return
			}
			unexpectedCh <- fmt.Errorf("cached=%v err=%w", cached, rErr)
		}(i)
	}
	wg.Wait()
	close(reservedCh)
	close(uncertainCh)
	close(unexpectedCh)

	for uErr := range unexpectedCh {
		t.Fatalf("unexpected concurrent ReserveEffect result: %v", uErr)
	}
	if len(reservedCh) != 1 || len(uncertainCh) != workers-1 {
		t.Fatalf("expected 1 reservation and %d uncertain, got reserved=%d uncertain=%d", workers-1, len(reservedCh), len(uncertainCh))
	}
	reserved := <-reservedCh

	// Finalize as succeeded with secret redaction.
	fin, err := st.FinalizeEffect(ctx, reserved.ID, EffectStatusSucceeded, `{"ok":true,"note":"Bearer super_secret_tok"}`)
	if err != nil {
		t.Fatalf("FinalizeEffect succeeded failed: %v", err)
	}
	if fin.Status != EffectStatusSucceeded || strings.Contains(fin.ResultJSON, "super_secret_tok") {
		t.Fatalf("unexpected finalized effect: %+v", fin)
	}
	if !json.Valid([]byte(fin.ResultJSON)) {
		t.Fatalf("expected valid JSON in ResultJSON, got %q", fin.ResultJSON)
	}

	// Finalize as dropped with nested escaped JSON secrets preserves valid JSON.
	dropJSONEff, _, err := st.ReserveEffect(ctx, "channel.send", "msg-dropped-json-1", `{}`, 1, false)
	if err != nil {
		t.Fatalf("ReserveEffect for dropped JSON test failed: %v", err)
	}
	droppedJSON, err := st.FinalizeEffect(ctx, dropJSONEff.ID, EffectStatusDropped, `{"error":"Bearer sk-secret123","nested":"{\"token\":\"tok_abc\"}"}`)
	if err != nil {
		t.Fatalf("FinalizeEffect dropped JSON failed: %v", err)
	}
	if droppedJSON.Status != EffectStatusDropped || !json.Valid([]byte(droppedJSON.ResultJSON)) {
		t.Fatalf("expected dropped effect with valid JSON, got %+v", droppedJSON)
	}
	if strings.Contains(droppedJSON.ResultJSON, "sk-secret123") || strings.Contains(droppedJSON.ResultJSON, "tok_abc") {
		t.Fatalf("expected secrets redacted in dropped ResultJSON, got %q", droppedJSON.ResultJSON)
	}

	// Subsequent ReserveEffect returns cached=true with stored result.
	cachedEff, cached, err := st.ReserveEffect(ctx, "channel.send", "msg-concurrent-1", `{}`, 1, false)
	if err != nil || !cached || cachedEff.ID != reserved.ID || cachedEff.ResultJSON != fin.ResultJSON {
		t.Fatalf("expected cached hit, got eff=%+v cached=%v err=%v", cachedEff, cached, err)
	}

	// FinalizeEffect on non-running or invalid status fails cleanly.
	if _, err := st.FinalizeEffect(ctx, reserved.ID, EffectStatusDropped, `{}`); !errors.Is(err, errcode.ErrParamInvalid) {
		t.Fatalf("expected ErrParamInvalid finalizing terminal effect, got %v", err)
	}
	if _, err := st.FinalizeEffect(ctx, reserved.ID, "bogus", `{}`); !errors.Is(err, errcode.ErrParamInvalid) {
		t.Fatalf("expected ErrParamInvalid for invalid finalize status, got %v", err)
	}
	if _, err := st.FinalizeEffect(ctx, "EFF-missing", EffectStatusDropped, `{}`); !errors.Is(err, errcode.ErrTaskNotFound) {
		t.Fatalf("expected ErrTaskNotFound for missing effect, got %v", err)
	}

	// Dropped retry flow with max_attempts = 2 and prior_dropped_audit.
	r1, cached, err := st.ReserveEffect(ctx, "forge.create_pr", "pr-retry-1", `{"repo":"api"}`, 2, true)
	if err != nil || cached || r1.AttemptCount != 1 {
		t.Fatalf("unexpected first reserve: %+v cached=%v err=%v", r1, cached, err)
	}
	if _, err := st.FinalizeEffect(ctx, r1.ID, EffectStatusDropped, `http 400 token=abc123`); err != nil {
		t.Fatalf("FinalizeEffect dropped 1 failed: %v", err)
	}

	// Disallowing dropped retry rejects immediately even when attempt_count < max_attempts.
	if _, _, err := st.ReserveEffect(ctx, "forge.create_pr", "pr-retry-1", `{}`, 2, false); !errors.Is(err, errcode.ErrEffectRejected) {
		t.Fatalf("expected ErrEffectRejected when allowRetryDropped=false, got %v", err)
	}

	// Allowing dropped retry increments attempt_count and appends prior_dropped_audit.
	r2, cached, err := st.ReserveEffect(ctx, "forge.create_pr", "pr-retry-1", `{"repo":"api","v":2}`, 2, true)
	if err != nil || cached || r2.AttemptCount != 2 || r2.Status != EffectStatusRunning {
		t.Fatalf("unexpected retry reserve: %+v cached=%v err=%v", r2, cached, err)
	}
	var auditEntries []PriorDroppedEntry
	if uErr := json.Unmarshal([]byte(r2.PriorDroppedAudit), &auditEntries); uErr != nil || len(auditEntries) != 1 {
		t.Fatalf("expected 1 prior_dropped_audit entry, got %q err=%v", r2.PriorDroppedAudit, uErr)
	}
	if auditEntries[0].Attempt != 1 || strings.Contains(auditEntries[0].Reason, "abc123") {
		t.Fatalf("unexpected prior_dropped_audit entry: %+v", auditEntries[0])
	}

	if _, err := st.FinalizeEffect(ctx, r2.ID, EffectStatusDropped, `http 422`); err != nil {
		t.Fatalf("FinalizeEffect dropped 2 failed: %v", err)
	}
	if _, _, err := st.ReserveEffect(ctx, "forge.create_pr", "pr-retry-1", `{}`, 2, true); !errors.Is(err, errcode.ErrEffectRejected) {
		t.Fatalf("expected ErrEffectRejected once max_attempts exhausted, got %v", err)
	}

	// Unknown status blocks auto-retry with ErrEffectUncertain.
	u1, _, err := st.ReserveEffect(ctx, "tracker.sync", "trk-1", `{}`, 3, true)
	if err != nil {
		t.Fatalf("ReserveEffect tracker.sync failed: %v", err)
	}
	if _, err := st.FinalizeEffect(ctx, u1.ID, EffectStatusUnknown, `dial tcp timeout`); err != nil {
		t.Fatalf("FinalizeEffect unknown failed: %v", err)
	}
	if _, _, err := st.ReserveEffect(ctx, "tracker.sync", "trk-1", `{}`, 3, true); !errors.Is(err, errcode.ErrEffectUncertain) {
		t.Fatalf("expected ErrEffectUncertain for unknown effect, got %v", err)
	}
}

func TestReconcileEffectValidationListAndPruneRedline(t *testing.T) {
	ctx := context.Background()
	st, err := Open(ctx, t.TempDir(), "T", "AUTO", "echo")
	if err != nil {
		t.Fatalf("Open failed: %v", err)
	}
	defer func() { _ = st.Close() }()

	tOld := mustParseTime(t, "2025-11-01T00:00:00Z")
	tNew := mustParseTime(t, "2026-11-29T10:00:00Z")

	// Seed 5 effects: old running, old unknown, old succeeded, old dropped, recent succeeded.
	effRunning, _, err := st.reserveEffectAt(ctx, "channel.send", "k-run", `{}`, 1, false, tOld)
	if err != nil {
		t.Fatal(err)
	}
	effUnknown, _, err := st.reserveEffectAt(ctx, "channel.send", "k-unk", `{}`, 1, false, tOld)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := st.finalizeEffectAt(ctx, effUnknown.ID, EffectStatusUnknown, `timeout`, tOld); err != nil {
		t.Fatal(err)
	}
	effOldSucc, _, err := st.reserveEffectAt(ctx, "channel.send", "k-old-succ", `{}`, 1, false, tOld)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := st.finalizeEffectAt(ctx, effOldSucc.ID, EffectStatusSucceeded, `ok`, tOld); err != nil {
		t.Fatal(err)
	}
	effOldDrop, _, err := st.reserveEffectAt(ctx, "channel.send", "k-old-drop", `{}`, 1, false, tOld)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := st.finalizeEffectAt(ctx, effOldDrop.ID, EffectStatusDropped, `400`, tOld); err != nil {
		t.Fatal(err)
	}
	effNewSucc, _, err := st.reserveEffectAt(ctx, "channel.send", "k-new-succ", `{}`, 1, false, tNew)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := st.finalizeEffectAt(ctx, effNewSucc.ID, EffectStatusSucceeded, `ok`, tNew); err != nil {
		t.Fatal(err)
	}

	// ListEffects filters: uncertain vs all vs invalid.
	uncertain, err := st.ListEffects(ctx, EffectFilterUncertain, 50)
	if err != nil || len(uncertain) != 2 {
		t.Fatalf("expected 2 uncertain effects, got %d err=%v", len(uncertain), err)
	}
	all, err := st.ListEffects(ctx, EffectFilterAll, 50)
	if err != nil || len(all) != 5 {
		t.Fatalf("expected 5 total effects, got %d err=%v", len(all), err)
	}
	if all[0].Status != EffectStatusRunning && all[0].Status != EffectStatusUnknown {
		t.Fatalf("expected uncertain effects prioritized first, got %+v", all[0])
	}
	if _, err := st.ListEffects(ctx, "bogus", 50); !errors.Is(err, errcode.ErrParamInvalid) {
		t.Fatalf("expected ErrParamInvalid for invalid list filter, got %v", err)
	}

	// PruneTerminalEffects rejects olderThan <= 0.
	if _, err := st.PruneTerminalEffects(ctx, 0); !errors.Is(err, errcode.ErrParamInvalid) {
		t.Fatalf("expected ErrParamInvalid for olderThan=0, got %v", err)
	}
	if _, err := st.PruneTerminalEffects(ctx, -time.Second); !errors.Is(err, errcode.ErrParamInvalid) {
		t.Fatalf("expected ErrParamInvalid for olderThan<0, got %v", err)
	}

	// Redline: pruning 30-day retention removes ONLY old succeeded & dropped; running & unknown survive.
	pruned, err := st.pruneTerminalEffectsAt(ctx, 30*24*time.Hour, tNew)
	if err != nil || pruned != 2 {
		t.Fatalf("expected 2 pruned terminal effects, got %d err=%v", pruned, err)
	}
	if _, err := st.GetEffect(ctx, effRunning.ID); err != nil {
		t.Fatalf("running effect must NEVER be pruned: %v", err)
	}
	if _, err := st.GetEffect(ctx, effUnknown.ID); err != nil {
		t.Fatalf("unknown effect must NEVER be pruned: %v", err)
	}
	if _, err := st.GetEffect(ctx, effNewSucc.ID); err != nil {
		t.Fatalf("recent succeeded effect should survive prune: %v", err)
	}
	if _, err := st.GetEffect(ctx, effOldSucc.ID); !errors.Is(err, errcode.ErrTaskNotFound) {
		t.Fatalf("expected old succeeded effect to be pruned, got err=%v", err)
	}

	// Reconcile validation.
	if _, err := st.ReconcileEffect(ctx, effUnknown.ID, EffectStatusSucceeded, "   ", "alice"); !errors.Is(err, errcode.ErrParamMissing) {
		t.Fatalf("expected ErrParamMissing for empty evidence, got %v", err)
	}
	if _, err := st.ReconcileEffect(ctx, effUnknown.ID, EffectStatusSucceeded, "verified in dashboard", " "); !errors.Is(err, errcode.ErrParamMissing) {
		t.Fatalf("expected ErrParamMissing for empty actor, got %v", err)
	}
	if _, err := st.ReconcileEffect(ctx, effUnknown.ID, EffectStatusUnknown, "evidence", "alice"); !errors.Is(err, errcode.ErrParamInvalid) {
		t.Fatalf("expected ErrParamInvalid reconciling to unknown, got %v", err)
	}

	rec, err := st.ReconcileEffect(ctx, effUnknown.ID, EffectStatusSucceeded, "confirmed delivered token=xyz123", "alice")
	if err != nil {
		t.Fatalf("ReconcileEffect failed: %v", err)
	}
	if rec.Status != EffectStatusSucceeded || rec.ReconciledBy != "alice" || strings.Contains(rec.ReconcileEvidence, "xyz123") {
		t.Fatalf("unexpected reconciled effect: %+v", rec)
	}
	if _, err := st.ReconcileEffect(ctx, effUnknown.ID, EffectStatusDropped, "retry", "alice"); !errors.Is(err, errcode.ErrParamInvalid) {
		t.Fatalf("expected ErrParamInvalid reconciling already terminal effect, got %v", err)
	}
}

func TestDeferredEventsLifecycleConcurrencyAndMaxItems(t *testing.T) {
	ctx := context.Background()
	st, err := Open(ctx, t.TempDir(), "T", "AUTO", "echo")
	if err != nil {
		t.Fatalf("Open failed: %v", err)
	}
	defer func() { _ = st.Close() }()

	t0 := mustParseTime(t, "2026-11-29T10:00:00Z")

	if _, _, err := st.enqueueDeferredEventAt(ctx, "", "e1", `{}`, "timeout", time.Hour, 2, t0); !errors.Is(err, errcode.ErrParamMissing) {
		t.Fatalf("expected ErrParamMissing for empty source, got %v", err)
	}

	d1, created1, err := st.enqueueDeferredEventAt(ctx, "feishu", "e1", `{"id":"e1"}`, "503 unavailable", time.Hour, 2, t0)
	if err != nil || !created1 {
		t.Fatalf("enqueue d1 failed: %+v created=%v err=%v", d1, created1, err)
	}
	// Duplicate (source, external_event_id) is idempotent and does not consume cap.
	d1Dup, createdDup, err := st.enqueueDeferredEventAt(ctx, "feishu", "e1", `{"id":"e1"}`, "503", time.Hour, 2, t0.Add(time.Second))
	if err != nil || createdDup || d1Dup.ID != d1.ID {
		t.Fatalf("expected idempotent hit for duplicate deferred event, got %+v created=%v err=%v", d1Dup, createdDup, err)
	}

	d2, created2, err := st.enqueueDeferredEventAt(ctx, "feishu", "e2", `{"id":"e2"}`, "503", time.Hour, 2, t0.Add(2*time.Second))
	if err != nil || !created2 {
		t.Fatalf("enqueue d2 failed: %+v created=%v err=%v", d2, created2, err)
	}

	// Queue cap = 2 blocks 3rd distinct active event.
	if _, _, err := st.enqueueDeferredEventAt(ctx, "feishu", "e3", `{"id":"e3"}`, "503", time.Hour, 2, t0.Add(3*time.Second)); !errors.Is(err, errcode.ErrGateBlocked) {
		t.Fatalf("expected ErrGateBlocked when queue full, got %v", err)
	}

	// FIFO order verification.
	pending, err := st.listPendingDeferredEventsAt(ctx, 10, t0.Add(10*time.Second))
	if err != nil || len(pending) != 2 || pending[0].ID != d1.ID || pending[1].ID != d2.ID {
		t.Fatalf("expected FIFO [d1, d2], got %+v err=%v", pending, err)
	}

	// IncrementDeferredAttempt redacts reason and bumps attempts.
	if err := st.IncrementDeferredAttempt(ctx, d1.ID, "retry failed Bearer secret_abc"); err != nil {
		t.Fatalf("IncrementDeferredAttempt failed: %v", err)
	}
	if err := st.markDeferredReplayedAt(ctx, d1.ID, t0.Add(20*time.Second)); err != nil {
		t.Fatalf("MarkDeferredReplayed failed: %v", err)
	}
	// Idempotent repeat mark.
	if err := st.markDeferredReplayedAt(ctx, d1.ID, t0.Add(21*time.Second)); err != nil {
		t.Fatalf("idempotent MarkDeferredReplayed failed: %v", err)
	}
	if err := st.MarkDeferredReplayed(ctx, "DEF-missing"); !errors.Is(err, errcode.ErrTaskNotFound) {
		t.Fatalf("expected ErrTaskNotFound for missing deferred ID, got %v", err)
	}

	pendingAfterReplay, err := st.listPendingDeferredEventsAt(ctx, 10, t0.Add(25*time.Second))
	if err != nil || len(pendingAfterReplay) != 1 || pendingAfterReplay[0].ID != d2.ID {
		t.Fatalf("expected only [d2] pending after d1 replay, got %+v err=%v", pendingAfterReplay, err)
	}

	// Expiry pruning clears expired rows.
	pruned, err := st.pruneExpiredDeferredEventsAt(ctx, t0.Add(2*time.Hour))
	if err != nil || pruned != 2 {
		t.Fatalf("expected 2 pruned deferred events, got %d err=%v", pruned, err)
	}

	// Concurrent enqueue of same external event under -race.
	const concurrent = 6
	var wg sync.WaitGroup
	wg.Add(concurrent)
	createdCount := 0
	var mu sync.Mutex
	for range concurrent {
		go func() {
			defer wg.Done()
			_, created, cErr := st.EnqueueDeferredEvent(ctx, "gitlab", "gl-evt-1", `{"id":"gl-evt-1"}`, "502", time.Hour, 200)
			if cErr != nil {
				t.Errorf("concurrent EnqueueDeferredEvent failed: %v", cErr)
				return
			}
			if created {
				mu.Lock()
				createdCount++
				mu.Unlock()
			}
		}()
	}
	wg.Wait()
	if createdCount != 1 {
		t.Fatalf("expected exactly 1 created deferred event under concurrency, got %d", createdCount)
	}
}

func TestDeferredNotBeforeBackoffWindow(t *testing.T) {
	ctx := context.Background()
	st, err := Open(ctx, t.TempDir(), "T", "AUTO", "echo")
	if err != nil {
		t.Fatalf("Open failed: %v", err)
	}
	defer func() { _ = st.Close() }()

	t0 := mustParseTime(t, "2026-12-12T10:00:00Z")
	ev, created, err := st.enqueueDeferredEventAt(ctx, "openai", "rl-ev-1", `{"id":"rl-ev-1"}`, "HTTP 429", time.Hour, 10, t0)
	if err != nil || !created {
		t.Fatalf("enqueueDeferredEventAt failed: ev=%+v created=%v err=%v", ev, created, err)
	}

	// Schedule retry 60s in the future via ScheduleDeferredRetry.
	notBefore := t0.Add(60 * time.Second)
	if err := st.ScheduleDeferredRetry(ctx, ev.ID, "HTTP 429 Retry-After=60", notBefore); err != nil {
		t.Fatalf("ScheduleDeferredRetry failed: %v", err)
	}

	// Before not_before_at (t0+30s): must NOT appear in pending list.
	earlyPending, err := st.listPendingDeferredEventsAt(ctx, 10, t0.Add(30*time.Second))
	if err != nil || len(earlyPending) != 0 {
		t.Fatalf("expected 0 pending deferred events before not_before_at, got %+v err=%v", earlyPending, err)
	}

	// At/after not_before_at (t0+60s): MUST appear with attempts=1 and preserved not_before_at.
	duePending, err := st.listPendingDeferredEventsAt(ctx, 10, t0.Add(60*time.Second))
	if err != nil || len(duePending) != 1 {
		t.Fatalf("expected 1 due deferred event at not_before_at, got %+v err=%v", duePending, err)
	}
	if duePending[0].ID != ev.ID || duePending[0].Attempts != 1 || duePending[0].NotBeforeAt != notBefore.Format(time.RFC3339) {
		t.Fatalf("unexpected due deferred event metadata: %+v", duePending[0])
	}

	// SetDeferredNotBefore can push the retry window again without bumping attempts.
	later := t0.Add(120 * time.Second)
	if err := st.SetDeferredNotBefore(ctx, ev.ID, later); err != nil {
		t.Fatalf("SetDeferredNotBefore failed: %v", err)
	}
	stillWaiting, err := st.listPendingDeferredEventsAt(ctx, 10, t0.Add(90*time.Second))
	if err != nil || len(stillWaiting) != 0 {
		t.Fatalf("expected 0 pending before updated not_before_at, got %+v err=%v", stillWaiting, err)
	}
	readyLater, err := st.listPendingDeferredEventsAt(ctx, 10, later)
	if err != nil || len(readyLater) != 1 || readyLater[0].Attempts != 1 {
		t.Fatalf("expected 1 ready deferred event at %s with attempts=1, got %+v err=%v", later, readyLater, err)
	}
}

func TestMultiStoreHandleContention(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()

	st1, err := Open(ctx, dir, "T", "AUTO", "echo")
	if err != nil {
		t.Fatalf("Open st1 failed: %v", err)
	}
	defer func() { _ = st1.Close() }()

	st2, err := Open(ctx, dir, "T", "AUTO", "echo")
	if err != nil {
		t.Fatalf("Open st2 failed: %v", err)
	}
	defer func() { _ = st2.Close() }()

	// Distinct-key contention across two independent Store handles (simulating daemon + CLI).
	const perHandle = 8
	const rounds = 4
	var wg sync.WaitGroup
	errCh := make(chan error, perHandle*2*rounds)

	runWorker := func(handleName string, st *Store, workerID int) {
		defer wg.Done()
		for r := range rounds {
			tag := fmt.Sprintf("%s-w%d-r%d", handleName, workerID, r)

			eff, cached, rErr := st.ReserveEffect(ctx, "channel.send", "key-"+tag, `{"ok":true}`, 1, false)
			if rErr != nil || cached {
				errCh <- fmt.Errorf("%s reserve: cached=%v err=%w", tag, cached, rErr)
				return
			}
			if _, fErr := st.FinalizeEffect(ctx, eff.ID, EffectStatusSucceeded, `{"ok":true}`); fErr != nil {
				errCh <- fmt.Errorf("%s finalize: %w", tag, fErr)
				return
			}

			dup, dErr := st.RecordInboundDedup(ctx, "feishu", "evt-"+tag, "dispatched", time.Hour)
			if dErr != nil || dup {
				errCh <- fmt.Errorf("%s dedup: dup=%v err=%w", tag, dup, dErr)
				return
			}

			def, created, eErr := st.EnqueueDeferredEvent(ctx, "feishu", "def-"+tag, `{"id":"1"}`, "503", time.Hour, 500)
			if eErr != nil || !created {
				errCh <- fmt.Errorf("%s enqueue deferred: created=%v err=%w", tag, created, eErr)
				return
			}
			if mErr := st.MarkDeferredReplayed(ctx, def.ID); mErr != nil {
				errCh <- fmt.Errorf("%s mark replayed: %w", tag, mErr)
				return
			}
		}
	}

	for i := range perHandle {
		wg.Add(2)
		go runWorker("st1", st1, i)
		go runWorker("st2", st2, i)
	}
	wg.Wait()
	close(errCh)

	for wErr := range errCh {
		t.Fatalf("multi-handle contention error: %v", wErr)
	}

	// Same-key cross-handle race on ReserveEffect: exact 1 winner, N-1 ErrEffectUncertain, 0 SQLITE_BUSY.
	const raceWorkers = 10
	var raceWG sync.WaitGroup
	raceWG.Add(raceWorkers)
	winners := make(chan string, raceWorkers)
	uncertain := make(chan error, raceWorkers)
	unexpected := make(chan error, raceWorkers)

	for i := range raceWorkers {
		st := st1
		if i%2 == 1 {
			st = st2
		}
		go func(handle *Store, idx int) {
			defer raceWG.Done()
			eff, cached, rErr := handle.ReserveEffect(ctx, "forge.create_pr", "shared-cross-handle-key", fmt.Sprintf(`{"w":%d}`, idx), 1, false)
			if rErr == nil && !cached {
				winners <- eff.ID
				return
			}
			if errors.Is(rErr, errcode.ErrEffectUncertain) {
				uncertain <- rErr
				return
			}
			unexpected <- fmt.Errorf("worker %d cached=%v err=%w", idx, cached, rErr)
		}(st, i)
	}
	raceWG.Wait()
	close(winners)
	close(uncertain)
	close(unexpected)

	for uErr := range unexpected {
		t.Fatalf("unexpected same-key cross-handle race error: %v", uErr)
	}
	if len(winners) != 1 || len(uncertain) != raceWorkers-1 {
		t.Fatalf("expected 1 winner and %d uncertain, got winners=%d uncertain=%d", raceWorkers-1, len(winners), len(uncertain))
	}
}

func TestReadOnlyTxDoesNotBlockUnderTxlockImmediate(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()

	st1, err := Open(ctx, dir, "T", "AUTO", "echo")
	if err != nil {
		t.Fatalf("Open st1 failed: %v", err)
	}
	defer func() { _ = st1.Close() }()

	st2, err := Open(ctx, dir, "T", "AUTO", "echo")
	if err != nil {
		t.Fatalf("Open st2 failed: %v", err)
	}
	defer func() { _ = st2.Close() }()

	// Hold an uncommitted write transaction (BEGIN IMMEDIATE via _txlock=immediate) on st1.
	wTx, err := st1.db.BeginTx(ctx, nil)
	if err != nil {
		t.Fatalf("st1 BeginTx write failed: %v", err)
	}
	defer func() { _ = wTx.Rollback() }()

	if _, err := wTx.ExecContext(ctx, `INSERT INTO inbound_dedup (dedup_key, channel, event_id, decision, expires_at, created_at) VALUES ('ro:1', 'ro', '1', 'ok', '2099-01-01T00:00:00Z', '2026-01-01T00:00:00Z')`); err != nil {
		t.Fatalf("uncommitted insert failed: %v", err)
	}

	// Read-only transaction on st2 must NOT block on st1's immediate write lock and sees pre-commit count=0.
	roCtx, cancel := context.WithTimeout(ctx, 200*time.Millisecond)
	defer cancel()

	roTx, err := st2.db.BeginTx(roCtx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		t.Fatalf("st2 BeginTx ReadOnly failed: %v", err)
	}
	defer func() { _ = roTx.Rollback() }()

	var count int
	if err := roTx.QueryRowContext(roCtx, `SELECT COUNT(*) FROM inbound_dedup WHERE dedup_key = 'ro:1'`).Scan(&count); err != nil {
		t.Fatalf("ReadOnly query failed: %v", err)
	}
	if count != 0 {
		t.Fatalf("expected pre-commit snapshot count=0, got %d", count)
	}
	if err := roTx.Commit(); err != nil {
		t.Fatalf("ReadOnly commit failed: %v", err)
	}

	if err := wTx.Commit(); err != nil {
		t.Fatalf("write commit failed: %v", err)
	}

	var committed int
	if err := st2.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM inbound_dedup WHERE dedup_key = 'ro:1'`).Scan(&committed); err != nil {
		t.Fatalf("post-commit query failed: %v", err)
	}
	if committed != 1 {
		t.Fatalf("expected post-commit count=1, got %d", committed)
	}
}

type fakeSQLiteBusyError struct {
	code int
	msg  string
}

func (e fakeSQLiteBusyError) Error() string { return e.msg }
func (e fakeSQLiteBusyError) Code() int     { return e.code }

func TestConcurrentColdStartOpen(t *testing.T) {
	ctx := context.Background()
	const workers = 8

	// Repeat across multiple fresh directories to maximize cold-start contention under -race.
	for round := range 3 {
		dir := t.TempDir()
		start := make(chan struct{})
		var wg sync.WaitGroup
		wg.Add(workers)

		handles := make(chan *Store, workers)
		errCh := make(chan error, workers)

		for i := range workers {
			go func(idx int) {
				defer wg.Done()
				<-start
				st, err := Open(ctx, dir, "T", "AUTO", "echo")
				if err != nil {
					errCh <- fmt.Errorf("round %d worker %d open: %w", round, idx, err)
					return
				}
				handles <- st
			}(i)
		}
		close(start)
		wg.Wait()
		close(handles)
		close(errCh)

		for openErr := range errCh {
			t.Fatalf("concurrent cold-start Open failed: %v", openErr)
		}

		idx := 0
		for st := range handles {
			if _, err := st.GetGateState(ctx); err != nil {
				_ = st.Close()
				t.Fatalf("handle %d GetGateState failed: %v", idx, err)
			}
			key := fmt.Sprintf("cold-r%d-h%d", round, idx)
			eff, cached, err := st.ReserveEffect(ctx, "channel.send", key, `{"ok":true}`, 1, false)
			if err != nil || cached {
				_ = st.Close()
				t.Fatalf("handle %d ReserveEffect failed: cached=%v err=%v", idx, cached, err)
			}
			if _, err := st.FinalizeEffect(ctx, eff.ID, EffectStatusSucceeded, `{"ok":true}`); err != nil {
				_ = st.Close()
				t.Fatalf("handle %d FinalizeEffect failed: %v", idx, err)
			}
			if err := st.Close(); err != nil {
				t.Fatalf("handle %d Close failed: %v", idx, err)
			}
			idx++
		}
		if idx != workers {
			t.Fatalf("expected %d handles, got %d", workers, idx)
		}
	}
}

func TestRetryOnSQLiteBusy(t *testing.T) {
	ctx := context.Background()
	attempts := 0
	err := retryOnSQLiteBusy(ctx, time.Second, func() error {
		attempts++
		if attempts < 3 {
			return fmt.Errorf("wrapped: %w", fakeSQLiteBusyError{code: 517, msg: "database is locked"})
		}
		return nil
	})
	if err != nil || attempts != 3 {
		t.Fatalf("expected success on attempt 3, got attempts=%d err=%v", attempts, err)
	}

	nonBusyAttempts := 0
	sentinel := errors.New("permission denied")
	err = retryOnSQLiteBusy(ctx, time.Second, func() error {
		nonBusyAttempts++
		return sentinel
	})
	if !errors.Is(err, sentinel) || nonBusyAttempts != 1 {
		t.Fatalf("expected immediate failure for non-busy error, got attempts=%d err=%v", nonBusyAttempts, err)
	}
}

func TestMultiProcessColdStartOpen(t *testing.T) {
	const (
		rounds = 2
		procs  = 4
	)
	exe, err := os.Executable()
	if err != nil {
		t.Fatalf("os.Executable failed: %v", err)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	for round := range rounds {
		dbDir := t.TempDir()
		barrierDir := t.TempDir()

		type childProc struct {
			cmd *exec.Cmd
			out bytes.Buffer
		}
		children := make([]*childProc, procs)
		for idx := range procs {
			cmd := exec.CommandContext(ctx, exe, "-test.run=^TestMultiProcessColdStartOpenHelper$")
			cmd.Env = append(
				os.Environ(),
				"XTWIN_TEST_COLDSTART_DB_DIR="+dbDir,
				"XTWIN_TEST_COLDSTART_BARRIER_DIR="+barrierDir,
				fmt.Sprintf("XTWIN_TEST_COLDSTART_PROC_ID=%d", idx),
			)
			cp := &childProc{cmd: cmd}
			cmd.Stdout = &cp.out
			cmd.Stderr = &cp.out
			if err := cmd.Start(); err != nil {
				t.Fatalf("round %d proc %d start failed: %v", round, idx, err)
			}
			children[idx] = cp
		}

		// Wait until all child processes have finished runtime/SQLite driver init.
		readyDeadline := time.Now().Add(10 * time.Second)
		for {
			allReady := true
			for idx := range procs {
				if _, statErr := os.Stat(filepath.Join(barrierDir, fmt.Sprintf("ready-%d", idx))); statErr != nil {
					allReady = false
					break
				}
			}
			if allReady {
				break
			}
			if !time.Now().Before(readyDeadline) {
				for idx, cp := range children {
					_ = cp.cmd.Process.Kill()
					_ = cp.cmd.Wait()
					t.Logf("round %d proc %d output before timeout:\n%s", round, idx, cp.out.String())
				}
				t.Fatalf("round %d timed out waiting for child ready barriers", round)
			}
			time.Sleep(5 * time.Millisecond)
		}

		if err := os.WriteFile(filepath.Join(barrierDir, "go"), []byte("go"), 0o600); err != nil {
			t.Fatalf("round %d write go barrier failed: %v", round, err)
		}

		for idx, cp := range children {
			if err := cp.cmd.Wait(); err != nil {
				t.Fatalf("round %d proc %d failed (%v):\n%s", round, idx, err, cp.out.String())
			}
		}

		st, err := Open(ctx, dbDir, "T", "AUTO", "echo")
		if err != nil {
			t.Fatalf("round %d parent Open failed: %v", round, err)
		}
		if _, err := st.GetGateState(ctx); err != nil {
			_ = st.Close()
			t.Fatalf("round %d parent GetGateState failed: %v", round, err)
		}
		effects, err := st.ListEffects(ctx, EffectFilterAll, 50)
		if err != nil || len(effects) != procs {
			_ = st.Close()
			t.Fatalf("round %d expected %d effects from child processes, got %d err=%v", round, procs, len(effects), err)
		}
		if err := st.Close(); err != nil {
			t.Fatalf("round %d parent Close failed: %v", round, err)
		}
	}
}

func TestMultiProcessColdStartOpenHelper(t *testing.T) {
	dbDir := os.Getenv("XTWIN_TEST_COLDSTART_DB_DIR")
	if dbDir == "" {
		return
	}
	barrierDir := os.Getenv("XTWIN_TEST_COLDSTART_BARRIER_DIR")
	procID := os.Getenv("XTWIN_TEST_COLDSTART_PROC_ID")

	if err := os.WriteFile(filepath.Join(barrierDir, "ready-"+procID), []byte("ready"), 0o600); err != nil {
		t.Fatalf("proc %s write ready file failed: %v", procID, err)
	}
	goDeadline := time.Now().Add(10 * time.Second)
	for {
		if _, err := os.Stat(filepath.Join(barrierDir, "go")); err == nil {
			break
		}
		if !time.Now().Before(goDeadline) {
			t.Fatalf("proc %s timed out waiting for go barrier", procID)
		}
		time.Sleep(2 * time.Millisecond)
	}

	ctx := context.Background()
	st, err := Open(ctx, dbDir, "T", "AUTO", "echo")
	if err != nil {
		t.Fatalf("child proc %s Open failed: %v", procID, err)
	}
	defer func() {
		if cErr := st.Close(); cErr != nil {
			t.Errorf("child proc %s Close failed: %v", procID, cErr)
		}
	}()

	if _, err := st.GetGateState(ctx); err != nil {
		t.Fatalf("child proc %s GetGateState failed: %v", procID, err)
	}
	if _, err := st.ListTasks(ctx, 10); err != nil {
		t.Fatalf("child proc %s ListTasks failed: %v", procID, err)
	}
	eff, cached, err := st.ReserveEffect(ctx, "channel.send", "mp-cold-"+procID, `{"ok":true}`, 1, false)
	if err != nil || cached {
		t.Fatalf("child proc %s ReserveEffect failed: cached=%v err=%v", procID, cached, err)
	}
	if _, err := st.FinalizeEffect(ctx, eff.ID, EffectStatusSucceeded, `{"ok":true}`); err != nil {
		t.Fatalf("child proc %s FinalizeEffect failed: %v", procID, err)
	}
}

func TestWebLoginTicketsLifecycleConcurrencyAndExpiry(t *testing.T) {
	ctx := context.Background()
	st, err := Open(ctx, t.TempDir(), "T", "AUTO", "echo")
	if err != nil {
		t.Fatalf("Open failed: %v", err)
	}
	defer func() { _ = st.Close() }()

	t0 := mustParseTime(t, "2026-11-29T12:00:00Z")
	raw1, exp1, err := st.createWebLoginTicketAt(ctx, 30*time.Second, t0)
	if err != nil {
		t.Fatalf("createWebLoginTicketAt failed: %v", err)
	}
	if len(raw1) < 32 || exp1 != "2026-11-29T12:00:30Z" {
		t.Fatalf("unexpected ticket raw=%q exp=%q", raw1, exp1)
	}

	// Verify only SHA-256 hex hash is stored, never plaintext rawTicket.
	var storedHash string
	if err := st.db.QueryRowContext(ctx, `SELECT ticket_hash FROM web_login_tickets`).Scan(&storedHash); err != nil {
		t.Fatalf("query ticket_hash failed: %v", err)
	}
	if storedHash == raw1 || len(storedHash) != 64 {
		t.Fatalf("expected 64-char SHA-256 hash != rawTicket, got %q", storedHash)
	}

	// Empty / unknown tickets are rejected.
	if ok, err := st.consumeWebLoginTicketAt(ctx, "  ", t0); err != nil || ok {
		t.Fatalf("expected empty ticket rejected, got ok=%v err=%v", ok, err)
	}
	if ok, err := st.consumeWebLoginTicketAt(ctx, "bogus-ticket", t0); err != nil || ok {
		t.Fatalf("expected unknown ticket rejected, got ok=%v err=%v", ok, err)
	}

	// Single-use consume succeeds once, replay fails.
	if ok, err := st.consumeWebLoginTicketAt(ctx, raw1, t0.Add(10*time.Second)); err != nil || !ok {
		t.Fatalf("expected first consume to succeed, got ok=%v err=%v", ok, err)
	}
	if ok, err := st.consumeWebLoginTicketAt(ctx, raw1, t0.Add(11*time.Second)); err != nil || ok {
		t.Fatalf("expected replay consume to fail, got ok=%v err=%v", ok, err)
	}

	// Expiry rejection.
	rawExp, _, err := st.createWebLoginTicketAt(ctx, 30*time.Second, t0)
	if err != nil {
		t.Fatal(err)
	}
	if ok, err := st.consumeWebLoginTicketAt(ctx, rawExp, t0.Add(30*time.Second)); err != nil || ok {
		t.Fatalf("expected expired ticket at exact boundary to fail, got ok=%v err=%v", ok, err)
	}

	// Creating a new ticket at t0+60s prunes expired tickets.
	rawRace, _, err := st.createWebLoginTicketAt(ctx, 0, t0.Add(60*time.Second))
	if err != nil {
		t.Fatal(err)
	}
	var count int
	if err := st.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM web_login_tickets`).Scan(&count); err != nil {
		t.Fatal(err)
	}
	if count != 1 {
		t.Fatalf("expected expired tickets pruned on CreateWebLoginTicket, got count=%d", count)
	}

	// Concurrent double-consume safety under -race.
	const workers = 12
	var wg sync.WaitGroup
	wg.Add(workers)
	wins := make(chan bool, workers)
	for range workers {
		go func() {
			defer wg.Done()
			ok, cErr := st.consumeWebLoginTicketAt(ctx, rawRace, t0.Add(65*time.Second))
			if cErr != nil {
				t.Errorf("concurrent consume failed: %v", cErr)
				return
			}
			if ok {
				wins <- true
			}
		}()
	}
	wg.Wait()
	close(wins)
	if len(wins) != 1 {
		t.Fatalf("expected exactly 1 winner for concurrent ticket consume, got %d", len(wins))
	}
}

func TestReadWebMetricsZeroPIIAndOptionalKB(t *testing.T) {
	ctx := context.Background()
	st, err := Open(ctx, t.TempDir(), "T", "AUTO", "echo")
	if err != nil {
		t.Fatalf("Open failed: %v", err)
	}
	defer func() { _ = st.Close() }()

	t0 := mustParseTime(t, "2026-11-29T12:00:00Z")
	eff, _, err := st.reserveEffectAt(ctx, "channel.send", "m-unk-1", `{"secret":"PII_PAYLOAD"}`, 1, false, t0)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := st.finalizeEffectAt(ctx, eff.ID, EffectStatusUnknown, `timeout`, t0); err != nil {
		t.Fatal(err)
	}
	if _, _, err := st.enqueueDeferredEventAt(ctx, "cli", "m-def-1", `{"text":"PII_DEF"}`, "outage", time.Hour, 50, t0.Add(5*time.Second)); err != nil {
		t.Fatal(err)
	}
	if err := st.RecordAudit(ctx, AuditEntry{
		Actor:   "secret-actor-pii",
		Action:  "event.execute",
		Target:  "secret-target-pii",
		Status:  "ok",
		Summary: "secret summary text",
	}); err != nil {
		t.Fatal(err)
	}

	snap, err := st.readWebMetricsAt(ctx, t0.Add(20*time.Second))
	if err != nil {
		t.Fatalf("readWebMetricsAt failed: %v", err)
	}
	if snap.OutboxUnknownCount != 1 || snap.OutboxUnknownOldestAgeSec != 20 {
		t.Fatalf("expected 1 unknown effect age 20s, got count=%d age=%v", snap.OutboxUnknownCount, snap.OutboxUnknownOldestAgeSec)
	}
	if snap.DeferredPending != 1 || snap.DeferredOldestAgeSec != 15 {
		t.Fatalf("expected 1 pending deferred age 15s, got count=%d age=%v", snap.DeferredPending, snap.DeferredOldestAgeSec)
	}
	if snap.KBNotesTotal != 0 || snap.KBSearchHitsTotal != 0 || snap.KBSearchQueriesTotal != 0 {
		t.Fatalf("expected 0 KB metrics when M4 tables absent, got %+v", snap)
	}
	if len(snap.AuditCounts) != 1 || snap.AuditCounts[0].Action != "event.execute" || snap.AuditCounts[0].Status != "ok" || snap.AuditCounts[0].Count != 1 {
		t.Fatalf("unexpected audit counts: %+v", snap.AuditCounts)
	}

	// Reconciling clears unknown count and oldest age.
	if _, err := st.ReconcileEffect(ctx, eff.ID, EffectStatusSucceeded, "verified", "op-1"); err != nil {
		t.Fatal(err)
	}
	snapAfter, err := st.readWebMetricsAt(ctx, t0.Add(25*time.Second))
	if err != nil {
		t.Fatal(err)
	}
	if snapAfter.OutboxUnknownCount != 0 || snapAfter.OutboxUnknownOldestAgeSec != 0 {
		t.Fatalf("expected 0 unknown after reconcile, got count=%d age=%v", snapAfter.OutboxUnknownCount, snapAfter.OutboxUnknownOldestAgeSec)
	}

	// Migrated M4 KB tables are queried cleanly via UpsertKBNote / RecordKBTelemetry.
	if _, err := st.UpsertKBNote(ctx, KBNote{
		VaultID:       "default",
		RelPath:       "01-Notes/n1.md",
		ContentSHA256: "sha1",
		Title:         "Note 1",
	}, KBNoteFTSTokens{TitleTok: "note 1"}); err != nil {
		t.Fatal(err)
	}
	if _, err := st.UpsertKBNote(ctx, KBNote{
		VaultID:       "default",
		RelPath:       "01-Notes/n2.md",
		ContentSHA256: "sha2",
		Title:         "Note 2",
	}, KBNoteFTSTokens{TitleTok: "note 2"}); err != nil {
		t.Fatal(err)
	}
	if err := st.RecordKBTelemetry(ctx,
		KBTelemetryEntry{RequestID: "r1", VaultID: "default", RelPath: "01-Notes/n1.md", Score: 0.9, Source: KBTelemetrySourceInject},
		KBTelemetryEntry{RequestID: "r1", VaultID: "default", RelPath: "01-Notes/n2.md", Score: 0.8, Source: KBTelemetrySourceInject},
		KBTelemetryEntry{RequestID: "r2", VaultID: "default", RelPath: "01-Notes/n1.md", Score: 0.7, Source: KBTelemetrySourceTool},
	); err != nil {
		t.Fatal(err)
	}
	snapKB, err := st.readWebMetricsAt(ctx, t0.Add(30*time.Second))
	if err != nil {
		t.Fatal(err)
	}
	if snapKB.KBNotesTotal != 2 || snapKB.KBSearchHitsTotal != 3 || snapKB.KBSearchQueriesTotal != 2 {
		t.Fatalf("unexpected KB metrics: %+v", snapKB)
	}

	// Pre-migration fallback: a raw DB without kb_notes/kb_telemetry reports 0 KB metrics without error.
	rawDBPath := filepath.Join(t.TempDir(), "pre_m4.db")
	rawDB, err := sql.Open("sqlite", "file:"+rawDBPath+"?_pragma=journal_mode(WAL)")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = rawDB.Close() }()
	rawDB.SetMaxOpenConns(1)
	if _, err := rawDB.ExecContext(ctx, `CREATE TABLE audit_logs (id INTEGER PRIMARY KEY AUTOINCREMENT, request_id TEXT NOT NULL, actor TEXT NOT NULL, action TEXT NOT NULL, target TEXT NOT NULL, status TEXT NOT NULL, summary TEXT NOT NULL, duration_ms INTEGER NOT NULL DEFAULT 0, created_at TEXT NOT NULL);`); err != nil {
		t.Fatal(err)
	}
	rawStore := &Store{db: rawDB}
	if err := rawStore.migrateReliability(ctx); err != nil {
		t.Fatal(err)
	}
	snapPreM4, err := rawStore.readWebMetricsAt(ctx, t0.Add(35*time.Second))
	if err != nil {
		t.Fatalf("readWebMetricsAt on pre-M4 DB failed: %v", err)
	}
	if snapPreM4.KBNotesTotal != 0 || snapPreM4.KBSearchHitsTotal != 0 || snapPreM4.KBSearchQueriesTotal != 0 {
		t.Fatalf("expected 0 KB metrics on pre-M4 DB, got %+v", snapPreM4)
	}
}
