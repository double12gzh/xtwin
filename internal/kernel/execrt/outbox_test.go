package execrt

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	_ "modernc.org/sqlite"

	"github.com/double12gzh/xtwin/internal/config"
	"github.com/double12gzh/xtwin/internal/store"
	"github.com/double12gzh/xtwin/pkg/errcode"
)

type outboxConformanceSuite struct {
	Version string               `json:"version"`
	Suite   string               `json:"suite"`
	Cases   []outboxLifecycleDef `json:"cases"`
}

type outboxLifecycleDef struct {
	Name                    string               `json:"name"`
	EffectKind              string               `json:"effect_kind"`
	IdempotencyKey          string               `json:"idempotency_key"`
	Payload                 any                  `json:"payload"`
	MaxAttempts             int                  `json:"max_attempts"`
	AllowRetryDropped       bool                 `json:"allow_retry_dropped"`
	Steps                   []outboxLifecycleStp `json:"steps"`
	Op                      string               `json:"op"`
	OlderThanHours          int                  `json:"older_than_hours"`
	SeedAgeHours            int                  `json:"seed_age_hours"`
	SeedStatuses            []string             `json:"seed_statuses"`
	ExpectSurvivingStatuses []string             `json:"expect_surviving_statuses"`
}

type outboxLifecycleStp struct {
	Op                        string `json:"op"`
	FnOutcome                 string `json:"fn_outcome"`
	FnResultJSON              string `json:"fn_result_json"`
	FnError                   string `json:"fn_error"`
	AllowRetryDroppedOverride *bool  `json:"allow_retry_dropped_override"`
	ToStatus                  string `json:"to_status"`
	Evidence                  string `json:"evidence"`
	ReconciledBy              string `json:"reconciled_by"`
	ExpectErrorCode           int    `json:"expect_error_code"`
	ExpectCached              *bool  `json:"expect_cached"`
	ExpectFnCalls             *int   `json:"expect_fn_calls"`
	ExpectStatus              string `json:"expect_status"`
	ExpectAttemptCount        int    `json:"expect_attempt_count"`
	ExpectPriorDroppedCount   *int   `json:"expect_prior_dropped_count"`
	ExpectResultJSON          string `json:"expect_result_json"`
	ExpectNotContains         string `json:"expect_not_contains"`
}

func assertErrCodeMatches(t *testing.T, err error, wantCode int) {
	t.Helper()
	if wantCode == 0 {
		if err != nil {
			t.Fatalf("expected nil error, got %v", err)
		}
		return
	}
	if err == nil {
		t.Fatalf("expected error code %d, got nil", wantCode)
	}
	var ec *errcode.ErrCode
	if !errors.As(err, &ec) || ec == nil {
		t.Fatalf("expected *errcode.ErrCode(%d), got %T (%v)", wantCode, err, err)
	}
	if ec.Code != wantCode {
		t.Fatalf("expected error code %d, got %d (%v)", wantCode, ec.Code, err)
	}
}

func TestOutboxLifecycleConformance(t *testing.T) {
	raw, err := os.ReadFile(filepath.Join("..", "..", "..", "conformance", "outbox_lifecycle.json"))
	if err != nil {
		t.Fatalf("read conformance fixture: %v", err)
	}
	var suite outboxConformanceSuite
	if err := json.Unmarshal(raw, &suite); err != nil {
		t.Fatalf("parse conformance fixture: %v", err)
	}
	if len(suite.Cases) == 0 {
		t.Fatal("expected non-empty outbox conformance cases")
	}

	ctx := context.Background()
	for _, tc := range suite.Cases {
		t.Run(tc.Name, func(t *testing.T) {
			dataDir := t.TempDir()
			st, err := store.Open(ctx, dataDir, "T", config.GateAuto, "echo")
			if err != nil {
				t.Fatalf("store.Open: %v", err)
			}
			defer st.Close()
			runner := NewEffectRunner(st)

			if tc.Op == "prune_check" {
				runPruneCheckCase(ctx, t, st, dataDir, tc)
				return
			}

			var lastEffectID string
			for idx, step := range tc.Steps {
				switch step.Op {
				case "run":
					allowRetry := tc.AllowRetryDropped
					if step.AllowRetryDroppedOverride != nil {
						allowRetry = *step.AllowRetryDroppedOverride
					}
					fnCalls := 0
					out, runErr := runner.RunWithOptions(ctx, tc.EffectKind, tc.IdempotencyKey, tc.Payload, EffectRunOptions{
						MaxAttempts:       tc.MaxAttempts,
						AllowRetryDropped: allowRetry,
					}, func(_ context.Context) (string, error) {
						fnCalls++
						switch step.FnOutcome {
						case "succeed":
							return step.FnResultJSON, nil
						case "reject":
							return "", errcode.ErrEffectRejected.WithMsg(step.FnError)
						case "error":
							return "", errors.New(step.FnError)
						case "panic":
							panic(step.FnError)
						default:
							return "", errors.New("unknown outcome")
						}
					})
					if out.Effect.ID != "" {
						lastEffectID = out.Effect.ID
					}
					assertErrCodeMatches(t, runErr, step.ExpectErrorCode)
					if step.ExpectCached != nil && out.Cached != *step.ExpectCached {
						t.Fatalf("step %d: cached=%v want=%v", idx, out.Cached, *step.ExpectCached)
					}
					if step.ExpectFnCalls != nil && fnCalls != *step.ExpectFnCalls {
						t.Fatalf("step %d: fnCalls=%d want=%d", idx, fnCalls, *step.ExpectFnCalls)
					}
					got, getErr := st.GetEffect(ctx, lastEffectID)
					if getErr != nil {
						t.Fatalf("step %d: GetEffect(%s): %v", idx, lastEffectID, getErr)
					}
					if step.ExpectStatus != "" && got.Status != step.ExpectStatus {
						t.Fatalf("step %d: status=%q want=%q", idx, got.Status, step.ExpectStatus)
					}
					if step.ExpectAttemptCount > 0 && got.AttemptCount != step.ExpectAttemptCount {
						t.Fatalf("step %d: attempt_count=%d want=%d", idx, got.AttemptCount, step.ExpectAttemptCount)
					}
					if step.ExpectResultJSON != "" && got.ResultJSON != step.ExpectResultJSON {
						t.Fatalf("step %d: result_json=%q want=%q", idx, got.ResultJSON, step.ExpectResultJSON)
					}
					if step.ExpectNotContains != "" && strings.Contains(got.ResultJSON, step.ExpectNotContains) {
						t.Fatalf("step %d: result_json leaked unredacted secret %q: %s", idx, step.ExpectNotContains, got.ResultJSON)
					}
					if step.ExpectPriorDroppedCount != nil {
						var audit []store.PriorDroppedEntry
						if uErr := json.Unmarshal([]byte(got.PriorDroppedAudit), &audit); uErr != nil {
							t.Fatalf("step %d: invalid prior_dropped_audit %q: %v", idx, got.PriorDroppedAudit, uErr)
						}
						if len(audit) != *step.ExpectPriorDroppedCount {
							t.Fatalf("step %d: prior_dropped_audit len=%d want=%d (%#v)", idx, len(audit), *step.ExpectPriorDroppedCount, audit)
						}
					}

				case "reconcile":
					if lastEffectID == "" {
						t.Fatalf("step %d: no effect recorded prior to reconcile", idx)
					}
					rec, recErr := st.ReconcileEffect(ctx, lastEffectID, step.ToStatus, step.Evidence, step.ReconciledBy)
					assertErrCodeMatches(t, recErr, step.ExpectErrorCode)
					if step.ExpectStatus != "" && rec.Status != step.ExpectStatus {
						t.Fatalf("step %d: reconciled status=%q want=%q", idx, rec.Status, step.ExpectStatus)
					}

				default:
					t.Fatalf("step %d: unsupported op %q", idx, step.Op)
				}
			}
		})
	}
}

func runPruneCheckCase(ctx context.Context, t *testing.T, st *store.Store, dataDir string, tc outboxLifecycleDef) {
	t.Helper()
	dbPath := filepath.Join(dataDir, "xtwin.db")
	db, err := sql.Open("sqlite", dbPath)
	if err != nil {
		t.Fatalf("open sqlite directly: %v", err)
	}
	defer db.Close()

	oldTS := time.Now().UTC().Add(-time.Duration(tc.SeedAgeHours) * time.Hour).Format(time.RFC3339)
	for i, status := range tc.SeedStatuses {
		id := "EFF-prune-" + status
		key := "prune-key-" + string(rune('a'+i))
		if _, err := db.ExecContext(ctx,
			`INSERT INTO effects (id, effect_kind, idempotency_key, status, max_attempts, attempt_count, payload_json, result_json, prior_dropped_audit, reconcile_evidence, reconciled_by, request_id, created_at, updated_at)
			 VALUES (?, 'channel.send', ?, ?, 1, 1, '{}', '{}', '[]', '', '', 'req-prune', ?, ?)`,
			id, key, status, oldTS, oldTS,
		); err != nil {
			t.Fatalf("seed effect %s: %v", status, err)
		}
	}

	deleted, err := st.PruneTerminalEffects(ctx, time.Duration(tc.OlderThanHours)*time.Hour)
	if err != nil {
		t.Fatalf("PruneTerminalEffects: %v", err)
	}
	if deleted != int64(len(tc.SeedStatuses)-len(tc.ExpectSurvivingStatuses)) {
		t.Fatalf("unexpected deleted count %d", deleted)
	}

	items, err := st.ListEffects(ctx, store.EffectFilterAll, 50)
	if err != nil {
		t.Fatalf("ListEffects: %v", err)
	}
	gotStatuses := make(map[string]bool, len(items))
	for _, it := range items {
		gotStatuses[it.Status] = true
	}
	if len(items) != len(tc.ExpectSurvivingStatuses) {
		t.Fatalf("expected %d surviving effects, got %d (%#v)", len(tc.ExpectSurvivingStatuses), len(items), items)
	}
	for _, want := range tc.ExpectSurvivingStatuses {
		if !gotStatuses[want] {
			t.Fatalf("expected surviving status %q, got %#v", want, items)
		}
	}
}

func TestOutboxExternalIODoesNotBlockConcurrentSQLiteWrites(t *testing.T) {
	ctx := context.Background()
	st, err := store.Open(ctx, t.TempDir(), "C", config.GateAuto, "echo")
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	runner := NewEffectRunner(st)

	enteredIO := make(chan struct{})
	releaseIO := make(chan struct{})
	doneCh := make(chan error, 1)

	go func() {
		_, runErr := runner.Run(ctx, "channel.send", "slow-io-1", map[string]string{"k": "v"}, func(_ context.Context) (string, error) {
			close(enteredIO)
			<-releaseIO
			return `{"ok":true}`, nil
		})
		doneCh <- runErr
	}()

	<-enteredIO
	start := time.Now()
	if _, taskErr := st.CreateTask(ctx, "Concurrent write", "assistant", store.TaskStatusOpen, "cli", "", "req-conc"); taskErr != nil {
		close(releaseIO)
		t.Fatalf("concurrent CreateTask failed while external I/O active: %v", taskErr)
	}
	if isDup, dedupErr := st.RecordInboundDedup(ctx, "cli", "ev-conc", "accepted", time.Hour); dedupErr != nil || isDup {
		close(releaseIO)
		t.Fatalf("concurrent RecordInboundDedup failed: isDup=%v err=%v", isDup, dedupErr)
	}
	if elapsed := time.Since(start); elapsed > 200*time.Millisecond {
		close(releaseIO)
		t.Fatalf("concurrent SQLite write took %v; TX may be held across external I/O", elapsed)
	}

	close(releaseIO)
	if runErr := <-doneCh; runErr != nil {
		t.Fatalf("slow Run failed: %v", runErr)
	}
}

func TestOutboxCanceledContextStillFinalizesUnknownAndGuardsNil(t *testing.T) {
	ctx := context.Background()
	st, err := store.Open(ctx, t.TempDir(), "X", config.GateAuto, "echo")
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	runner := NewEffectRunner(st)

	if _, err := (*EffectRunner)(nil).Run(ctx, "k", "id", nil, func(context.Context) (string, error) { return "", nil }); !errors.Is(err, errcode.ErrInternal) {
		t.Fatalf("expected ErrInternal on nil runner, got %v", err)
	}
	if _, err := runner.Run(ctx, "k", "id", nil, nil); !errors.Is(err, errcode.ErrParamMissing) {
		t.Fatalf("expected ErrParamMissing on nil fn, got %v", err)
	}

	reqCtx, cancel := context.WithCancel(ctx)
	out, runErr := runner.Run(reqCtx, "channel.send", "cancel-mid-flight", "plain payload", func(_ context.Context) (string, error) {
		cancel()
		return "", context.Canceled
	})
	if !errors.Is(runErr, errcode.ErrEffectUncertain) {
		t.Fatalf("expected ErrEffectUncertain on canceled fn, got %v", runErr)
	}
	got, getErr := st.GetEffect(ctx, out.Effect.ID)
	if getErr != nil || got.Status != store.EffectStatusUnknown {
		t.Fatalf("expected effect finalized as unknown despite canceled ctx, got %#v err=%v", got, getErr)
	}
}

func TestOutboxErrorsUnwrapRedactsSecretsAndPreservesSentinels(t *testing.T) {
	ctx := context.Background()
	st, err := store.Open(ctx, t.TempDir(), "R", config.GateAuto, "echo")
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	runner := NewEffectRunner(st)

	secrets := []string{"tok_supersecret_bearer_999", "sk-proj-secret1234567890abcdef", "my_db_pass_999"}
	assertNoSecrets := func(t *testing.T, label, s string) {
		t.Helper()
		for _, sec := range secrets {
			if strings.Contains(s, sec) {
				t.Fatalf("%s leaked unredacted secret %q: %s", label, sec, s)
			}
		}
	}

	// 1. Panic with secrets -> ErrEffectUncertain, both Error() and errors.Unwrap(err) are redacted.
	pOut, pErr := runner.Run(ctx, "channel.send", "panic-secrets", nil, func(context.Context) (string, error) {
		panic("boom with Bearer tok_supersecret_bearer_999 and sk-proj-secret1234567890abcdef and api_key=my_db_pass_999")
	})
	if !errors.Is(pErr, errcode.ErrEffectUncertain) {
		t.Fatalf("expected ErrEffectUncertain on panic, got %v", pErr)
	}
	assertNoSecrets(t, "panic err.Error()", pErr.Error())
	unwrappedPanic := errors.Unwrap(pErr)
	if unwrappedPanic == nil {
		t.Fatalf("expected non-nil errors.Unwrap(pErr)")
	}
	assertNoSecrets(t, "panic errors.Unwrap(err)", unwrappedPanic.Error())
	if errors.Unwrap(unwrappedPanic) != nil {
		t.Fatalf("expected redacted unwrap leaf to have nil further Unwrap, got %v", errors.Unwrap(unwrappedPanic))
	}
	pEff, getErr := st.GetEffect(ctx, pOut.Effect.ID)
	if getErr != nil {
		t.Fatal(getErr)
	}
	assertNoSecrets(t, "panic effect.ResultJSON", pEff.ResultJSON)

	// 2. Plain error with secrets -> ErrEffectUncertain, errors.Unwrap(err) is redacted.
	_, eErr := runner.Run(ctx, "channel.send", "plain-err-secrets", nil, func(context.Context) (string, error) {
		return "", errors.New("upstream rejected Bearer tok_supersecret_bearer_999 and api_key=my_db_pass_999")
	})
	if !errors.Is(eErr, errcode.ErrEffectUncertain) {
		t.Fatalf("expected ErrEffectUncertain on plain error, got %v", eErr)
	}
	assertNoSecrets(t, "plain err.Error()", eErr.Error())
	if u := errors.Unwrap(eErr); u == nil {
		t.Fatalf("expected non-nil errors.Unwrap(eErr)")
	} else {
		assertNoSecrets(t, "plain errors.Unwrap(err)", u.Error())
	}

	// 3. Wrapped context.Canceled with secrets -> preserves errors.Is(..., context.Canceled) while redacting Unwrap.
	_, cErr := runner.Run(ctx, "channel.send", "canceled-with-secrets", nil, func(context.Context) (string, error) {
		return "", fmt.Errorf("aborted with sk-proj-secret1234567890abcdef: %w", context.Canceled)
	})
	if !errors.Is(cErr, errcode.ErrEffectUncertain) {
		t.Fatalf("expected ErrEffectUncertain, got %v", cErr)
	}
	if !errors.Is(cErr, context.Canceled) {
		t.Fatalf("expected errors.Is(cErr, context.Canceled) to hold, got err=%v", cErr)
	}
	assertNoSecrets(t, "canceled err.Error()", cErr.Error())
	if u := errors.Unwrap(cErr); u == nil {
		t.Fatalf("expected non-nil errors.Unwrap(cErr)")
	} else {
		assertNoSecrets(t, "canceled errors.Unwrap(err)", u.Error())
	}

	// 4. Wrapped *errcode.ErrCode with secrets -> preserves errors.Is(..., errcode.ErrExecutorFailed) while redacting Unwrap.
	_, codeErr := runner.Run(ctx, "channel.send", "errcode-with-secrets", nil, func(context.Context) (string, error) {
		return "", errcode.ErrExecutorFailed.WithMsg("auth failed Bearer tok_supersecret_bearer_999")
	})
	if !errors.Is(codeErr, errcode.ErrEffectUncertain) || !errors.Is(codeErr, errcode.ErrExecutorFailed) {
		t.Fatalf("expected both ErrEffectUncertain and ErrExecutorFailed to match, got %v", codeErr)
	}
	if u := errors.Unwrap(codeErr); u == nil {
		t.Fatalf("expected non-nil errors.Unwrap(codeErr)")
	} else {
		assertNoSecrets(t, "errcode errors.Unwrap(err)", u.Error())
	}
}

func TestOutboxPreFlightDeterministicErrorsFinalizeDroppedAndRedactSecrets(t *testing.T) {
	ctx := context.Background()
	st, err := store.Open(ctx, t.TempDir(), "T", config.GateAuto, "echo")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = st.Close() }()

	runner := NewEffectRunner(st)
	sentinels := []*errcode.ErrCode{
		errcode.ErrEffectRejected,
		errcode.ErrConfigInvalid,
		errcode.ErrParamMissing,
		errcode.ErrParamInvalid,
		errcode.ErrUnauthorized,
	}

	for i, sentinel := range sentinels {
		key := fmt.Sprintf("det-drop-%d", i)
		secretToken := "sk-proj-detsecret1234567890abcdef"
		out, runErr := runner.RunWithOptions(ctx, "channel.send", key, `{"n":1}`, EffectRunOptions{
			MaxAttempts:       2,
			AllowRetryDropped: true,
		}, func(context.Context) (string, error) {
			return "", sentinel.WithMsg("validation failed with " + secretToken)
		})
		if !errors.Is(runErr, sentinel) {
			t.Fatalf("case %d (%s): expected errors.Is(%v), got %v", i, sentinel.Category, sentinel, runErr)
		}
		if errors.Is(runErr, errcode.ErrEffectUncertain) {
			t.Fatalf("case %d (%s): deterministic error must NOT wrap as ErrEffectUncertain: %v", i, sentinel.Category, runErr)
		}
		if strings.Contains(runErr.Error(), secretToken) {
			t.Fatalf("case %d (%s): leaked secret in returned error: %q", i, sentinel.Category, runErr.Error())
		}
		if out.Effect.Status != store.EffectStatusDropped {
			t.Fatalf("case %d (%s): expected dropped status, got %q", i, sentinel.Category, out.Effect.Status)
		}
		if strings.Contains(out.Effect.ResultJSON, secretToken) {
			t.Fatalf("case %d (%s): leaked secret in ResultJSON: %q", i, sentinel.Category, out.Effect.ResultJSON)
		}

		// Verify retry immediately works without manual reconciliation because status is dropped!
		out2, retryErr := runner.RunWithOptions(ctx, "channel.send", key, `{"n":1}`, EffectRunOptions{
			MaxAttempts:       2,
			AllowRetryDropped: true,
		}, func(context.Context) (string, error) {
			return `{"recovered":true}`, nil
		})
		if retryErr != nil || out2.Effect.Status != store.EffectStatusSucceeded {
			t.Fatalf("case %d (%s): expected retry after deterministic drop to succeed, got %+v err=%v", i, sentinel.Category, out2, retryErr)
		}
	}

	// Wrapped deterministic error + secret in ActionHint must redact BOTH outer wrapper and ActionHint!
	hintSecret := "sk-proj-hintsecret1234567890abcdef"
	outerSecret := "tok_outer_bearer_999"
	_, wrapErr := runner.Run(ctx, "channel.send", "det-wrapped-hint", `{}`, func(context.Context) (string, error) {
		inner := errcode.ErrConfigInvalid.WithMsg("invalid token").WithHint("export KEY=" + hintSecret)
		return "", fmt.Errorf("preflight Bearer %s: %w", outerSecret, inner)
	})
	if !errors.Is(wrapErr, errcode.ErrConfigInvalid) {
		t.Fatalf("expected wrapped ErrConfigInvalid, got %v", wrapErr)
	}
	if strings.Contains(wrapErr.Error(), outerSecret) || !strings.Contains(wrapErr.Error(), "preflight") {
		t.Fatalf("expected outer context preserved and outer secret redacted, got %q", wrapErr.Error())
	}
	var gotEC *errcode.ErrCode
	if !errors.As(wrapErr, &gotEC) || strings.Contains(gotEC.ActionHint, hintSecret) {
		t.Fatalf("expected ActionHint redacted on returned *errcode.ErrCode, got %+v", gotEC)
	}
}
