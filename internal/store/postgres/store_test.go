package postgres

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/double12gzh/xtwin/internal/store"
	"github.com/double12gzh/xtwin/internal/store/storetest"
)

func TestRedactDSN(t *testing.T) {
	cases := []struct {
		name      string
		input     string
		wantSub   string
		forbidSub string
	}{
		{
			name:      "url with password",
			input:     "postgres://xtwin_user:superSecret123@db.internal:5432/xtwin?sslmode=require",
			wantSub:   "REDACTED",
			forbidSub: "superSecret123",
		},
		{
			name:      "url with query password",
			input:     "postgresql://db.internal:5432/xtwin?user=xtwin&password=querySecret456",
			wantSub:   "REDACTED",
			forbidSub: "querySecret456",
		},
		{
			name:      "kv dsn with unquoted password",
			input:     "host=db.internal port=5432 user=xtwin password=kvSecret789 dbname=xtwin",
			wantSub:   "password=REDACTED",
			forbidSub: "kvSecret789",
		},
		{
			name:      "kv dsn with single quoted password",
			input:     "host=db.internal user=xtwin password='quoted secret!' dbname=xtwin",
			wantSub:   "password=REDACTED",
			forbidSub: "quoted secret!",
		},
		{
			name:      "empty",
			input:     "   ",
			wantSub:   "",
			forbidSub: "REDACTED",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := RedactDSN(tc.input)
			if tc.wantSub != "" && !strings.Contains(got, tc.wantSub) {
				t.Fatalf("expected %q to contain %q", got, tc.wantSub)
			}
			if tc.forbidSub != "" && strings.Contains(got, tc.forbidSub) {
				t.Fatalf("expected %q NOT to leak %q", got, tc.forbidSub)
			}
		})
	}
}

func TestEmbeddedMigrationsAndOpenValidation(t *testing.T) {
	files, err := EmbeddedMigrationFiles()
	if err != nil {
		t.Fatalf("EmbeddedMigrationFiles failed: %v", err)
	}
	if len(files) < 2 || files[0] != "001_schema.sql" || files[1] != "002_deferred_lease.sql" {
		t.Fatalf("unexpected embedded postgres migrations: %v", files)
	}
	if files[len(files)-2] != "019_scheduled_actions_exec.sql" {
		t.Fatalf("expected 019_scheduled_actions_exec.sql before 020, got %v", files)
	}
	if files[len(files)-1] != "020_approval_allow_rules.sql" {
		t.Fatalf("expected latest postgres migration 020_approval_allow_rules.sql, got %v", files)
	}
	rawAllowMig, allowErr := embeddedMigrationsFS.ReadFile("sql/migrations/020_approval_allow_rules.sql")
	if allowErr != nil {
		t.Fatalf("read 020_approval_allow_rules.sql: %v", allowErr)
	}
	if !strings.Contains(string(rawAllowMig), "CREATE TABLE IF NOT EXISTS approval_allow_rules") {
		t.Fatalf("expected idempotent approval_allow_rules migration, got %q", string(rawAllowMig))
	}
	rawCoordMig, coordErr := embeddedMigrationsFS.ReadFile("sql/migrations/014_distributed_coordination.sql")
	if coordErr != nil {
		t.Fatalf("read 014_distributed_coordination.sql: %v", coordErr)
	}
	if !strings.Contains(string(rawCoordMig), "coordination_leases") || !strings.Contains(string(rawCoordMig), "coordination_storm_flights") {
		t.Fatalf("expected idempotent distributed coordination migration, got %q", string(rawCoordMig))
	}
	rawMig, readErr := embeddedMigrationsFS.ReadFile("sql/migrations/015_deferred_not_before.sql")
	if readErr != nil {
		t.Fatalf("read 015_deferred_not_before.sql: %v", readErr)
	}
	if !strings.Contains(string(rawMig), "ADD COLUMN IF NOT EXISTS not_before_at") {
		t.Fatalf("expected idempotent deferred not_before migration, got %q", string(rawMig))
	}

	ctx := context.Background()
	if _, err := Open(ctx, Options{}); err == nil {
		t.Fatal("expected Open with empty DSN to fail")
	}
	if _, err := Open(ctx, Options{
		DSN:           "postgres://localhost:5432/xtwin",
		NotifyChannel: "xtwin_events; DROP TABLE tasks;--",
	}); err == nil {
		t.Fatal("expected Open with invalid notify_channel to fail")
	}
}

func TestLivePostgresConformance(t *testing.T) {
	dsn := strings.TrimSpace(os.Getenv("XTWIN_TEST_POSTGRES_DSN"))
	if dsn == "" {
		t.Skip("set XTWIN_TEST_POSTGRES_DSN to run live PostgreSQL conformance tests")
	}

	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()

	st, err := Open(ctx, Options{
		DSN:              dsn,
		TaskIDPrefix:     "PG",
		DefaultGateMode:  "AUTO",
		DefaultExecutor:  "echo",
		DeferredLeaseTTL: 30 * time.Second,
	})
	if err != nil {
		t.Fatalf("postgres.Open failed: %v", err)
	}
	defer func() { _ = st.Close() }()

	if st.BackendName() != "postgres" {
		t.Fatalf("expected BackendName postgres, got %q", st.BackendName())
	}
	if !strings.HasPrefix(st.BackendInfo(), "PostgreSQL ready at ") {
		t.Fatalf("unexpected BackendInfo: %q", st.BackendInfo())
	}
	applied, err := st.AppliedMigrations(ctx)
	if err != nil || len(applied) < 2 {
		t.Fatalf("expected applied migrations >= 2, got %v err=%v", applied, err)
	}

	storetest.RunRepositoryConformance(t, st)
}

func testPostgresDSN() string {
	if dsn := strings.TrimSpace(os.Getenv("XTWIN_TEST_POSTGRES_DSN")); dsn != "" {
		return dsn
	}
	return strings.TrimSpace(os.Getenv("TEST_POSTGRES_DSN"))
}

func TestChannelLockAndCoordinationValidation(t *testing.T) {
	ctx := context.Background()
	var nilStore *Store
	if _, _, err := nilStore.TryAcquireChannelLock(ctx, "feishu"); err == nil {
		t.Fatal("expected nil Store TryAcquireChannelLock to fail")
	}
	if err := nilStore.VerifyChannelLock(ctx, "feishu"); err == nil {
		t.Fatal("expected nil Store VerifyChannelLock to fail")
	}
	s := &Store{channelLocks: make(map[string]*channelLockEntry)}
	if _, _, err := s.TryAcquireChannelLock(ctx, "   "); err == nil {
		t.Fatal("expected empty channel name to fail")
	}
	if err := s.VerifyChannelLock(ctx, "feishu"); err == nil {
		t.Fatal("expected unheld VerifyChannelLock to fail")
	}
	if _, err := s.TryAcquireCoordinationLease(ctx, store.CoordinationLeaseRequest{}); err == nil {
		t.Fatal("expected nil db TryAcquireCoordinationLease to fail")
	}
}

func TestLivePostgresChannelLockAndCoordination(t *testing.T) {
	dsn := testPostgresDSN()
	if dsn == "" {
		t.Skip("set XTWIN_TEST_POSTGRES_DSN or TEST_POSTGRES_DSN to run live PostgreSQL HA coordination tests")
	}

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	stA, err := Open(ctx, Options{DSN: dsn})
	if err != nil {
		t.Fatalf("open replica A store: %v", err)
	}
	defer func() { _ = stA.Close() }()

	stB, err := Open(ctx, Options{DSN: dsn})
	if err != nil {
		t.Fatalf("open replica B store: %v", err)
	}
	defer func() { _ = stB.Close() }()

	chName := "test-ha-" + time.Now().UTC().Format("20060102150405.000000000")
	relA, acqA, err := stA.TryAcquireChannelLock(ctx, chName)
	if err != nil || !acqA {
		t.Fatalf("replica A expected channel lock, acq=%v err=%v", acqA, err)
	}
	if err := stA.VerifyChannelLock(ctx, chName); err != nil {
		t.Fatalf("replica A expected healthy channel lock: %v", err)
	}
	if _, acqB, err := stB.TryAcquireChannelLock(ctx, chName); err != nil || acqB {
		t.Fatalf("replica B must not acquire held channel lock, acq=%v err=%v", acqB, err)
	}
	if err := relA(ctx); err != nil {
		t.Fatalf("replica A release failed: %v", err)
	}
	relB, acqB2, err := stB.TryAcquireChannelLock(ctx, chName)
	if err != nil || !acqB2 {
		t.Fatalf("replica B expected channel lock after release, acq=%v err=%v", acqB2, err)
	}
	_ = relB(ctx)

	// Coordination lease enforcement across replicas.
	scope := "test-budget-" + chName
	acq1, err := stA.TryAcquireCoordinationLease(ctx, store.CoordinationLeaseRequest{
		Scope:             scope,
		LeaseKey:          "lease-1",
		HolderID:          "replica-a",
		Tier:              "background",
		Total:             2,
		MaxBackground:     1,
		MaxBackgroundPoll: 1,
		TTL:               10 * time.Second,
	})
	if err != nil || !acq1 {
		t.Fatalf("expected lease-1 acquire, acq=%v err=%v", acq1, err)
	}
	acq2, err := stB.TryAcquireCoordinationLease(ctx, store.CoordinationLeaseRequest{
		Scope:             scope,
		LeaseKey:          "lease-2",
		HolderID:          "replica-b",
		Tier:              "background",
		Total:             2,
		MaxBackground:     1,
		MaxBackgroundPoll: 1,
		TTL:               10 * time.Second,
	})
	if err != nil || acq2 {
		t.Fatalf("expected second background lease rejected at MaxBackground=1, acq=%v err=%v", acq2, err)
	}
	acq3, err := stB.TryAcquireCoordinationLease(ctx, store.CoordinationLeaseRequest{
		Scope:             scope,
		LeaseKey:          "lease-3",
		HolderID:          "replica-b",
		Tier:              "interactive",
		Total:             2,
		MaxBackground:     1,
		MaxBackgroundPoll: 1,
		TTL:               10 * time.Second,
	})
	if err != nil || !acq3 {
		t.Fatalf("expected interactive lease allowed using reserved slot, acq=%v err=%v", acq3, err)
	}
	_ = stA.ReleaseCoordinationLease(ctx, scope, "lease-1")
	_ = stB.ReleaseCoordinationLease(ctx, scope, "lease-3")

	// Storm flight cross-replica join + completion.
	now := time.Now().UTC()
	bucket := "test-bucket-" + chName
	cand := store.StormFlightRecord{
		FlightID:         "fl-" + chName,
		BucketKey:        bucket,
		LeaderJSON:       `{"actor_id":"u1","thread_id":"th1"}`,
		SignatureJSON:    `{"tokens":["err:502","svc:api"],"has_error_signal":true}`,
		ParticipantsJSON: `[{"actor_id":"u1","thread_id":"th1"}]`,
		StartedAt:        now,
		ExpiresAt:        now.Add(time.Minute),
	}
	rec1, leader1, coal1, err := stA.AcquireOrJoinStormFlight(ctx, bucket, now, cand, `{"actor_id":"u1","thread_id":"th1"}`, func(string) bool { return true })
	if err != nil || !leader1 || coal1 {
		t.Fatalf("expected leader flight creation, rec=%+v leader=%v coal=%v err=%v", rec1, leader1, coal1, err)
	}
	rec2, leader2, coal2, err := stB.AcquireOrJoinStormFlight(ctx, bucket, now, cand, `{"actor_id":"u2","thread_id":"th1"}`, func(string) bool { return true })
	if err != nil || leader2 || !coal2 || rec2.FlightID != rec1.FlightID {
		t.Fatalf("expected replica B to join leader flight, rec=%+v leader=%v coal=%v err=%v", rec2, leader2, coal2, err)
	}
	completed, err := stA.CompleteStormFlight(ctx, rec1.FlightID, bucket, func(participantsJSON string) (string, string, string, error) {
		var parts []map[string]string
		if unmErr := json.Unmarshal([]byte(participantsJSON), &parts); unmErr != nil {
			return "", "", "", unmErr
		}
		if len(parts) != 2 {
			return "", "", "", fmt.Errorf("expected 2 participants, got %d", len(parts))
		}
		return `{"output":"done"}`, "done", "", nil
	})
	if err != nil || !completed.Completed {
		t.Fatalf("expected completed storm flight, got %+v err=%v", completed, err)
	}
}
