//go:build e2e

package e2e_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

func setupOpenAISoloConfig(t *testing.T, env *xtwinEnv, openAIURL, extraYAML string) {
	t.Helper()
	gateBlock := "gate:\n  mode: AUTO\n"
	if strings.HasPrefix(extraYAML, "gate:") || strings.Contains(extraYAML, "\ngate:") {
		gateBlock = ""
	}
	cfg := fmt.Sprintf(`version: "1"
preset: solo
workspace:
  name: e2e-reliability
  task_id_prefix: T
  data_dir: ./data
  log_dir: ./logs
  plugins_dir: ./plugins
identity:
  display_name: XTwin E2E
  reply_prefix: "[XTwin]"
%sroles:
  default: assistant
agents:
  assistant:
    description: Assistant
    soul_file: ./agents/assistant/SOUL.md
    route_prefix: /ask
executor:
  type: openai
  model: gpt-4o-mini
  base_url: %s/v1
  timeout: 5s
%s`, gateBlock, openAIURL, extraYAML)
	env.writeConfig(t, cfg)
}

func runCLISafe(e *xtwinEnv, extraEnv map[string]string, args ...string) (cliResult, error) {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	fullArgs := make([]string, 0, len(args)+2)
	fullArgs = append(fullArgs, "-w", e.wsDir)
	fullArgs = append(fullArgs, args...)

	cmd := exec.CommandContext(ctx, e.binPath, fullArgs...)
	cmd.Env = e.buildEnv(extraEnv)

	var stdoutBuf, stderrBuf bytes.Buffer
	cmd.Stdout = &stdoutBuf
	cmd.Stderr = &stderrBuf

	err := cmd.Run()
	exitCode := 0
	if err != nil {
		var exitErr *exec.ExitError
		if errors.As(err, &exitErr) {
			exitCode = exitErr.ExitCode()
		} else {
			return cliResult{}, fmt.Errorf("execute %s %v failed: %w (stderr=%s)", e.binPath, fullArgs, err, stderrBuf.String())
		}
	}

	stdoutStr := stdoutBuf.String()
	var parsed map[string]any
	trimmed := strings.TrimSpace(stdoutStr)
	if strings.HasPrefix(trimmed, "{") {
		_ = json.Unmarshal([]byte(trimmed), &parsed)
	}

	return cliResult{
		ExitCode: exitCode,
		Stdout:   stdoutStr,
		Stderr:   stderrBuf.String(),
		RawJSON:  parsed,
	}, nil
}

func createApprovalViaCLI(t *testing.T, env *xtwinEnv, extraArgs ...string) (aprID, fingerprint string) {
	t.Helper()
	args := append([]string{"approval", "create"}, extraArgs...)
	res := env.runCLI(t, args...)
	assertJSONOK(t, res)

	aprObj, ok := res.RawJSON["approval"].(map[string]any)
	if !ok {
		t.Fatalf("expected approval object in response, got %#v", res.RawJSON)
	}
	id, _ := aprObj["id"].(string)
	if id == "" {
		t.Fatalf("expected non-empty approval id, got %#v", aprObj)
	}
	fp := env.queryScalarString(t, `SELECT target_fingerprint FROM approvals WHERE id = ?`, id)
	return id, fp
}

func discoverApprovalEffectKind(t *testing.T, env *xtwinEnv) string {
	t.Helper()
	aprID, fp := createApprovalViaCLI(t, env, "--kind", "task_dispatch", "--subject", "discover-kind", "--prompt", "discover")
	res := env.runCLI(t, "approval", "approve", aprID)
	assertJSONOK(t, res)
	key := "approval:" + aprID + ":" + fp
	kind := env.queryScalarString(t, `SELECT effect_kind FROM effects WHERE idempotency_key = ?`, key)
	if kind == "" {
		t.Fatalf("expected non-empty effect_kind for %s", key)
	}
	return kind
}

func extractJSONSlice(t *testing.T, raw map[string]any, keys ...string) []any {
	t.Helper()
	for _, k := range keys {
		if v, ok := raw[k]; ok && v != nil {
			if sl, isSlice := v.([]any); isSlice {
				return sl
			}
		}
	}
	t.Fatalf("expected slice under keys %v in %#v", keys, raw)
	return nil
}

func TestTier1_F1_InboundDedup(t *testing.T) {
	t.Parallel()

	t.Run("FirstEventInsertsInboundDedupRow", func(t *testing.T) {
		t.Parallel()
		env := newInitializedSoloEnv(t)
		ai := newMockOpenAIServer(t, nil)
		setupOpenAISoloConfig(t, env, ai.URL, "")

		res := env.runCLI(t, "chat", "--channel", "cli", "--event-id", "ev-f1-1", "hello dedup")
		assertJSONOK(t, res)
		if st, _ := res.RawJSON["status"].(string); st != "ok" {
			t.Fatalf("expected status=ok, got %q", st)
		}

		cnt := env.queryScalarInt(t, `SELECT COUNT(*) FROM inbound_dedup WHERE dedup_key = 'cli:ev-f1-1'`)
		if cnt != 1 {
			t.Fatalf("expected 1 row in inbound_dedup, got %d", cnt)
		}
		exp := env.queryScalarString(t, `SELECT expires_at FROM inbound_dedup WHERE dedup_key = 'cli:ev-f1-1'`)
		if exp == "" {
			t.Fatalf("expected non-empty expires_at")
		}
	})

	t.Run("ReplayAcrossProcessRestartReturnsDuplicate", func(t *testing.T) {
		t.Parallel()
		env := newInitializedSoloEnv(t)
		ai := newMockOpenAIServer(t, nil)
		setupOpenAISoloConfig(t, env, ai.URL, "")

		res1 := env.runCLI(t, "chat", "--channel", "cli", "--event-id", "ev-f1-2", "first invocation")
		assertJSONOK(t, res1)
		if st, _ := res1.RawJSON["status"].(string); st != "ok" {
			t.Fatalf("expected status=ok, got %q", st)
		}

		res2 := env.runCLI(t, "chat", "--channel", "cli", "--event-id", "ev-f1-2", "second invocation")
		assertJSONOK(t, res2)
		if st, _ := res2.RawJSON["status"].(string); st != "duplicate" {
			t.Fatalf("expected status=duplicate on replay, got %q", st)
		}
		if got := len(ai.Requests()); got != 1 {
			t.Fatalf("expected OpenAI mock called once across replay, got %d", got)
		}
	})

	t.Run("DifferentChannelSameEventIDIsDistinct", func(t *testing.T) {
		t.Parallel()
		env := newInitializedSoloEnv(t)
		ai := newMockOpenAIServer(t, nil)
		setupOpenAISoloConfig(t, env, ai.URL, "")

		res1 := env.runCLI(t, "chat", "--channel", "feishu", "--event-id", "shared-ev-1", "from feishu")
		assertJSONOK(t, res1)
		if st, _ := res1.RawJSON["status"].(string); st != "ok" {
			t.Fatalf("expected status=ok for feishu, got %q", st)
		}

		res2 := env.runCLI(t, "chat", "--channel", "telegram", "--event-id", "shared-ev-1", "from telegram")
		assertJSONOK(t, res2)
		if st, _ := res2.RawJSON["status"].(string); st != "ok" {
			t.Fatalf("expected status=ok for telegram, got %q", st)
		}

		if got := len(ai.Requests()); got != 2 {
			t.Fatalf("expected 2 OpenAI requests for distinct channels, got %d", got)
		}
		cnt := env.queryScalarInt(t, `SELECT COUNT(*) FROM inbound_dedup WHERE event_id = 'shared-ev-1'`)
		if cnt != 2 {
			t.Fatalf("expected 2 inbound_dedup rows, got %d", cnt)
		}
	})

	t.Run("EmptyEventIDDoesNotCollide", func(t *testing.T) {
		t.Parallel()
		env := newInitializedSoloEnv(t)
		ai := newMockOpenAIServer(t, nil)
		setupOpenAISoloConfig(t, env, ai.URL, "")

		res1 := env.runCLI(t, "chat", "message one without event id")
		assertJSONOK(t, res1)
		res2 := env.runCLI(t, "chat", "message two without event id")
		assertJSONOK(t, res2)
		if st1, _ := res1.RawJSON["status"].(string); st1 != "ok" {
			t.Fatalf("expected status=ok on first msg, got %q", st1)
		}
		if st2, _ := res2.RawJSON["status"].(string); st2 != "ok" {
			t.Fatalf("expected status=ok on second msg, got %q", st2)
		}
		if got := len(ai.Requests()); got != 2 {
			t.Fatalf("expected 2 OpenAI requests when event-id is empty, got %d", got)
		}
	})

	t.Run("OutboxDedupTTLPersistsExpiresAt", func(t *testing.T) {
		t.Parallel()
		env := newInitializedSoloEnv(t)
		ai := newMockOpenAIServer(t, nil)
		setupOpenAISoloConfig(t, env, ai.URL, "outbox:\n  dedup_ttl: \"48h\"\n")

		res := env.runCLI(t, "chat", "--channel", "cli", "--event-id", "ev-ttl-1", "check ttl")
		assertJSONOK(t, res)

		createdRaw := env.queryScalarString(t, `SELECT created_at FROM inbound_dedup WHERE dedup_key = 'cli:ev-ttl-1'`)
		expiresRaw := env.queryScalarString(t, `SELECT expires_at FROM inbound_dedup WHERE dedup_key = 'cli:ev-ttl-1'`)
		createdAt, err := time.Parse(time.RFC3339, createdRaw)
		if err != nil {
			t.Fatalf("parse created_at %q: %v", createdRaw, err)
		}
		expiresAt, err := time.Parse(time.RFC3339, expiresRaw)
		if err != nil {
			t.Fatalf("parse expires_at %q: %v", expiresRaw, err)
		}
		diff := expiresAt.Sub(createdAt)
		if diff < 47*time.Hour || diff > 49*time.Hour {
			t.Fatalf("expected ~48h TTL delta, got %v", diff)
		}
	})
}

func TestTier2_F1_InboundDedup_Boundaries(t *testing.T) {
	t.Parallel()

	t.Run("ExpiredDedupRowAllowsReinsertion", func(t *testing.T) {
		t.Parallel()
		env := newInitializedSoloEnv(t)
		ai := newMockOpenAIServer(t, nil)
		setupOpenAISoloConfig(t, env, ai.URL, "")

		res1 := env.runCLI(t, "chat", "--channel", "cli", "--event-id", "ev-exp-1", "first")
		assertJSONOK(t, res1)

		env.execSQL(t, `UPDATE inbound_dedup SET expires_at = '2020-01-01T00:00:00Z' WHERE dedup_key = 'cli:ev-exp-1'`)

		res2 := env.runCLI(t, "chat", "--channel", "cli", "--event-id", "ev-exp-1", "after expiry")
		assertJSONOK(t, res2)
		if st, _ := res2.RawJSON["status"].(string); st != "ok" {
			t.Fatalf("expected status=ok after TTL expiry, got %q", st)
		}
		if got := len(ai.Requests()); got != 2 {
			t.Fatalf("expected 2 OpenAI requests after expiry, got %d", got)
		}
	})

	t.Run("DataRetentionPrunerDeletesExpiredOnly", func(t *testing.T) {
		t.Parallel()
		env := newInitializedSoloEnv(t)
		ai := newMockOpenAIServer(t, nil)
		setupOpenAISoloConfig(t, env, ai.URL, "")

		assertJSONOK(t, env.runCLI(t, "chat", "--channel", "cli", "--event-id", "ev-prune-old", "old"))
		assertJSONOK(t, env.runCLI(t, "chat", "--channel", "cli", "--event-id", "ev-prune-fresh", "fresh"))

		env.execSQL(t, `UPDATE inbound_dedup SET expires_at = '2020-01-01T00:00:00Z' WHERE dedup_key = 'cli:ev-prune-old'`)

		pruneRes := env.runCLI(t, "job", "run", "data_retention_pruner")
		assertJSONOK(t, pruneRes)

		oldCnt := env.queryScalarInt(t, `SELECT COUNT(*) FROM inbound_dedup WHERE dedup_key = 'cli:ev-prune-old'`)
		freshCnt := env.queryScalarInt(t, `SELECT COUNT(*) FROM inbound_dedup WHERE dedup_key = 'cli:ev-prune-fresh'`)
		if oldCnt != 0 || freshCnt != 1 {
			t.Fatalf("expected old=0 fresh=1 after prune, got old=%d fresh=%d", oldCnt, freshCnt)
		}
	})

	t.Run("ParallelDuplicateInvocationsCallOpenAIOnce", func(t *testing.T) {
		t.Parallel()
		env := newInitializedSoloEnv(t)
		ai := newMockOpenAIServer(t, nil)
		setupOpenAISoloConfig(t, env, ai.URL, "")

		const workers = 5
		results := make([]cliResult, workers)
		errs := make([]error, workers)
		var wg sync.WaitGroup
		wg.Add(workers)
		for i := 0; i < workers; i++ {
			go func(idx int) {
				defer wg.Done()
				results[idx], errs[idx] = runCLISafe(env, nil, "chat", "--channel", "cli", "--event-id", "ev-race-1", "parallel msg")
			}(i)
		}
		wg.Wait()

		okCount := 0
		dupCount := 0
		for i := 0; i < workers; i++ {
			if errs[i] != nil {
				t.Fatalf("worker %d failed: %v", i, errs[i])
			}
			assertJSONOK(t, results[i])
			switch st, _ := results[i].RawJSON["status"].(string); st {
			case "ok":
				okCount++
			case "duplicate":
				dupCount++
			default:
				t.Fatalf("unexpected status %q in worker %d", st, i)
			}
		}
		if okCount != 1 || dupCount != workers-1 {
			t.Fatalf("expected 1 ok and %d duplicates, got ok=%d dup=%d", workers-1, okCount, dupCount)
		}
		if got := len(ai.Requests()); got != 1 {
			t.Fatalf("expected exactly 1 OpenAI invocation under race, got %d", got)
		}
	})

	t.Run("UnicodeAndSpecialCharsInEventIDAndChannel", func(t *testing.T) {
		t.Parallel()
		env := newInitializedSoloEnv(t)
		ai := newMockOpenAIServer(t, nil)
		setupOpenAISoloConfig(t, env, ai.URL, "")

		ch := "dingtalk-'\"测试"
		evID := "ev-🚀-中文-'\"--;DROP TABLE inbound_dedup;--" + strings.Repeat("x", 180)

		res1 := env.runCLI(t, "chat", "--channel", ch, "--event-id", evID, "unicode safety")
		assertJSONOK(t, res1)
		if st, _ := res1.RawJSON["status"].(string); st != "ok" {
			t.Fatalf("expected status=ok, got %q", st)
		}

		res2 := env.runCLI(t, "chat", "--channel", ch, "--event-id", evID, "unicode safety")
		assertJSONOK(t, res2)
		if st, _ := res2.RawJSON["status"].(string); st != "duplicate" {
			t.Fatalf("expected status=duplicate, got %q", st)
		}
		cnt := env.queryScalarInt(t, `SELECT COUNT(*) FROM inbound_dedup WHERE event_id = ?`, evID)
		if cnt != 1 {
			t.Fatalf("expected 1 persisted row for special event_id, got %d", cnt)
		}
	})

	t.Run("RestartAfterInitPreservesDedup", func(t *testing.T) {
		t.Parallel()
		env := newInitializedSoloEnv(t)
		ai := newMockOpenAIServer(t, nil)
		setupOpenAISoloConfig(t, env, ai.URL, "")

		assertJSONOK(t, env.runCLI(t, "chat", "--channel", "cli", "--event-id", "ev-persist-1", "first"))
		assertJSONOK(t, env.runCLI(t, "doctor"))
		res := env.runCLI(t, "chat", "--channel", "cli", "--event-id", "ev-persist-1", "second")
		assertJSONOK(t, res)
		if st, _ := res.RawJSON["status"].(string); st != "duplicate" {
			t.Fatalf("expected status=duplicate across restarts, got %q", st)
		}
	})
}

func TestTier1_F2_OutboxEffects(t *testing.T) {
	t.Parallel()

	t.Run("ApprovedActionCreatesAndCompletesOutboxEffect", func(t *testing.T) {
		t.Parallel()
		env := newInitializedSoloEnv(t)
		ai := newMockOpenAIServer(t, nil)
		setupOpenAISoloConfig(t, env, ai.URL, "")

		aprID, fp := createApprovalViaCLI(t, env, "--kind", "task_dispatch", "--subject", "Outbox test", "--prompt", "run task")
		res := env.runCLI(t, "approval", "approve", aprID)
		assertJSONOK(t, res)

		key := "approval:" + aprID + ":" + fp
		effID := env.queryScalarString(t, `SELECT id FROM effects WHERE idempotency_key = ?`, key)
		if !strings.HasPrefix(effID, "EFF-") {
			t.Fatalf("expected EFF- prefix on effect id, got %q", effID)
		}
		status := env.queryScalarString(t, `SELECT status FROM effects WHERE id = ?`, effID)
		if status != "succeeded" {
			t.Fatalf("expected status=succeeded, got %q", status)
		}
		resultJSON := env.queryScalarString(t, `SELECT result_json FROM effects WHERE id = ?`, effID)
		if strings.TrimSpace(resultJSON) == "" {
			t.Fatalf("expected non-empty result_json for succeeded effect %s", effID)
		}
	})

	t.Run("ExternalFailureReturnsErrEffectUncertainAndMarksUnknown", func(t *testing.T) {
		t.Parallel()
		env := newInitializedSoloEnv(t)
		ai := newMockOpenAIServer(t, nil)
		setupOpenAISoloConfig(t, env, ai.URL, "")
		ai.setStatus(http.StatusInternalServerError)

		aprID, fp := createApprovalViaCLI(t, env, "--kind", "task_dispatch", "--subject", "Failing approval", "--prompt", "fail 500")
		res := env.runCLI(t, "approval", "approve", aprID)
		assertJSONError(t, res, 4005, 2)

		key := "approval:" + aprID + ":" + fp
		status := env.queryScalarString(t, `SELECT status FROM effects WHERE idempotency_key = ?`, key)
		if status != "unknown" {
			t.Fatalf("expected status=unknown after external 500 failure, got %q", status)
		}
	})

	t.Run("ReinvokingUnknownOrRunningBlocksAutoRetryWith4005", func(t *testing.T) {
		t.Parallel()
		env := newInitializedSoloEnv(t)
		ai := newMockOpenAIServer(t, nil)
		setupOpenAISoloConfig(t, env, ai.URL, "")
		effKind := discoverApprovalEffectKind(t, env)

		for _, blockedStatus := range []string{"unknown", "running"} {
			aprID, fp := createApprovalViaCLI(t, env, "--kind", "task_dispatch", "--subject", "Blocked "+blockedStatus, "--prompt", "p-"+blockedStatus)
			key := "approval:" + aprID + ":" + fp
			now := time.Now().UTC().Format(time.RFC3339)
			env.execSQL(t,
				`INSERT INTO effects (id, effect_kind, idempotency_key, status, max_attempts, attempt_count, payload_json, result_json, prior_dropped_audit, reconcile_evidence, reconciled_by, request_id, created_at, updated_at)
				 VALUES (?, ?, ?, ?, 3, 1, '{}', '', '[]', '', '', 'req-seed', ?, ?)`,
				"EFF-seed-"+blockedStatus, effKind, key, blockedStatus, now, now,
			)

			reqsBefore := len(ai.Requests())
			res := env.runCLI(t, "approval", "approve", aprID)
			assertJSONError(t, res, 4005, 2)
			if len(ai.Requests()) != reqsBefore {
				t.Fatalf("expected 0 OpenAI calls when effect is %s", blockedStatus)
			}
		}
	})

	t.Run("ReinvokingSucceededReturnsCachedResultWithoutIO", func(t *testing.T) {
		t.Parallel()
		env := newInitializedSoloEnv(t)
		ai := newMockOpenAIServer(t, nil)
		setupOpenAISoloConfig(t, env, ai.URL, "")
		effKind := discoverApprovalEffectKind(t, env)

		aprID, fp := createApprovalViaCLI(t, env, "--kind", "task_dispatch", "--subject", "Cached success", "--prompt", "cached-p")
		key := "approval:" + aprID + ":" + fp
		now := time.Now().UTC().Format(time.RFC3339)
		cachedResult := `{"executor":"openai","agent_name":"assistant","output":"cached-outbox-reply"}`
		env.execSQL(t,
			`INSERT INTO effects (id, effect_kind, idempotency_key, status, max_attempts, attempt_count, payload_json, result_json, prior_dropped_audit, reconcile_evidence, reconciled_by, request_id, created_at, updated_at)
			 VALUES ('EFF-seed-ok', ?, ?, 'succeeded', 1, 1, '{}', ?, '[]', '', '', 'req-seed', ?, ?)`,
			effKind, key, cachedResult, now, now,
		)

		reqsBefore := len(ai.Requests())
		res := env.runCLI(t, "approval", "approve", aprID)
		assertJSONOK(t, res)
		if len(ai.Requests()) != reqsBefore {
			t.Fatalf("expected 0 new OpenAI requests for already-succeeded effect, got %d", len(ai.Requests())-reqsBefore)
		}
	})

	t.Run("DroppedEffectUnderMaxAttemptsRetriesAndAppendsAudit", func(t *testing.T) {
		t.Parallel()
		env := newInitializedSoloEnv(t)
		ai := newMockOpenAIServer(t, nil)
		setupOpenAISoloConfig(t, env, ai.URL, "")
		effKind := discoverApprovalEffectKind(t, env)

		aprID, fp := createApprovalViaCLI(t, env, "--kind", "task_dispatch", "--subject", "Retry dropped", "--prompt", "retry-p")
		key := "approval:" + aprID + ":" + fp
		now := time.Now().UTC().Format(time.RFC3339)
		env.execSQL(t,
			`INSERT INTO effects (id, effect_kind, idempotency_key, status, max_attempts, attempt_count, payload_json, result_json, prior_dropped_audit, reconcile_evidence, reconciled_by, request_id, created_at, updated_at)
			 VALUES ('EFF-seed-drop', ?, ?, 'dropped', 3, 1, '{}', 'rejected earlier', '[]', '', '', 'req-seed', ?, ?)`,
			effKind, key, now, now,
		)

		res := env.runCLI(t, "approval", "approve", aprID)
		assertJSONOK(t, res)

		status := env.queryScalarString(t, `SELECT status FROM effects WHERE id = 'EFF-seed-drop'`)
		if status != "succeeded" {
			t.Fatalf("expected status=succeeded after retry, got %q", status)
		}
		attempts := env.queryScalarInt(t, `SELECT attempt_count FROM effects WHERE id = 'EFF-seed-drop'`)
		if attempts != 2 {
			t.Fatalf("expected attempt_count=2, got %d", attempts)
		}
		priorAudit := env.queryScalarString(t, `SELECT prior_dropped_audit FROM effects WHERE id = 'EFF-seed-drop'`)
		if !strings.Contains(priorAudit, "rejected earlier") {
			t.Fatalf("expected prior_dropped_audit to record prior failure, got %q", priorAudit)
		}
	})
}

func TestTier2_F2_OutboxEffects_Boundaries(t *testing.T) {
	t.Parallel()

	t.Run("DroppedEffectAtMaxAttemptsRefusesRetry", func(t *testing.T) {
		t.Parallel()
		env := newInitializedSoloEnv(t)
		ai := newMockOpenAIServer(t, nil)
		setupOpenAISoloConfig(t, env, ai.URL, "")
		effKind := discoverApprovalEffectKind(t, env)

		aprID, fp := createApprovalViaCLI(t, env, "--kind", "task_dispatch", "--subject", "Exhausted dropped", "--prompt", "exhaust")
		key := "approval:" + aprID + ":" + fp
		now := time.Now().UTC().Format(time.RFC3339)
		env.execSQL(t,
			`INSERT INTO effects (id, effect_kind, idempotency_key, status, max_attempts, attempt_count, payload_json, result_json, prior_dropped_audit, reconcile_evidence, reconciled_by, request_id, created_at, updated_at)
			 VALUES ('EFF-exhaust', ?, ?, 'dropped', 2, 2, '{}', 'maxed out', '[]', '', '', 'req-seed', ?, ?)`,
			effKind, key, now, now,
		)

		reqsBefore := len(ai.Requests())
		res := env.runCLI(t, "approval", "approve", aprID)
		assertJSONError(t, res, 4004, 1)
		if len(ai.Requests()) != reqsBefore {
			t.Fatalf("expected 0 OpenAI calls when dropped effect is at max_attempts")
		}
	})

	t.Run("UniqueConstraintPreventsDuplicateEffectRecords", func(t *testing.T) {
		t.Parallel()
		env := newInitializedSoloEnv(t)
		ai := newMockOpenAIServer(t, nil)
		setupOpenAISoloConfig(t, env, ai.URL, "")
		effKind := discoverApprovalEffectKind(t, env)

		now := time.Now().UTC().Format(time.RFC3339)
		env.execSQL(t,
			`INSERT INTO effects (id, effect_kind, idempotency_key, status, max_attempts, attempt_count, payload_json, result_json, prior_dropped_audit, reconcile_evidence, reconciled_by, request_id, created_at, updated_at)
			 VALUES ('EFF-uniq-1', ?, 'dup-key-1', 'succeeded', 1, 1, '{}', '{}', '[]', '', '', 'r1', ?, ?)`,
			effKind, now, now,
		)

		db := env.openDB(t)
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_, err := db.ExecContext(ctx,
			`INSERT INTO effects (id, effect_kind, idempotency_key, status, max_attempts, attempt_count, payload_json, result_json, prior_dropped_audit, reconcile_evidence, reconciled_by, request_id, created_at, updated_at)
			 VALUES ('EFF-uniq-2', ?, 'dup-key-1', 'running', 1, 1, '{}', '', '[]', '', '', 'r2', ?, ?)`,
			effKind, now, now,
		)
		if err == nil {
			t.Fatalf("expected UNIQUE constraint error for duplicate (effect_kind, idempotency_key)")
		}
	})

	t.Run("ExternalIODelayDoesNotHoldSQLiteWriteLock", func(t *testing.T) {
		t.Parallel()
		env := newInitializedSoloEnv(t)
		ai := newMockOpenAIServer(t, nil)
		setupOpenAISoloConfig(t, env, ai.URL, "")
		ai.setDelay(2 * time.Second)

		aprID, _ := createApprovalViaCLI(t, env, "--kind", "task_dispatch", "--subject", "Slow IO", "--prompt", "slow")

		var wg sync.WaitGroup
		wg.Add(1)
		var slowRes cliResult
		var slowErr error
		go func() {
			defer wg.Done()
			slowRes, slowErr = runCLISafe(env, nil, "approval", "approve", aprID)
		}()

		deadline := time.Now().Add(5 * time.Second)
		for len(ai.Requests()) == 0 && time.Now().Before(deadline) {
			time.Sleep(25 * time.Millisecond)
		}
		if len(ai.Requests()) == 0 {
			wg.Wait()
			t.Fatalf("mock OpenAI never received slow request")
		}

		// Concurrent SQLite write via CLI must succeed quickly without SQLITE_BUSY.
		start := time.Now()
		concurrentRes := env.runCLI(t, "approval", "create", "--subject", "Concurrent write", "--prompt", "fast")
		assertJSONOK(t, concurrentRes)
		if elapsed := time.Since(start); elapsed > 1500*time.Millisecond {
			t.Fatalf("concurrent SQLite write took too long (%v), possible write-lock contention", elapsed)
		}

		wg.Wait()
		if slowErr != nil {
			t.Fatalf("slow approval errored: %v", slowErr)
		}
		assertJSONOK(t, slowRes)
	})

	t.Run("ErrorCodes4004And4005DistinctMetadataAndExitCodes", func(t *testing.T) {
		t.Parallel()
		env := newInitializedSoloEnv(t)
		ai := newMockOpenAIServer(t, nil)
		setupOpenAISoloConfig(t, env, ai.URL, "")
		effKind := discoverApprovalEffectKind(t, env)

		// Trigger 4004 (ErrEffectRejected, exit 1).
		apr4004, fp4004 := createApprovalViaCLI(t, env, "--kind", "task_dispatch", "--subject", "Reject 4004", "--prompt", "r4004")
		now := time.Now().UTC().Format(time.RFC3339)
		env.execSQL(t,
			`INSERT INTO effects (id, effect_kind, idempotency_key, status, max_attempts, attempt_count, payload_json, result_json, prior_dropped_audit, reconcile_evidence, reconciled_by, request_id, created_at, updated_at)
			 VALUES ('EFF-4004', ?, ?, 'dropped', 1, 1, '{}', 'rejected', '[]', '', '', 'r1', ?, ?)`,
			effKind, "approval:"+apr4004+":"+fp4004, now, now,
		)
		res4004 := env.runCLI(t, "approval", "approve", apr4004)
		assertJSONError(t, res4004, 4004, 1)
		if cat, _ := res4004.RawJSON["category"].(string); cat != "effect_rejected" {
			t.Fatalf("expected category=effect_rejected, got %q", cat)
		}

		// Trigger 4005 (ErrEffectUncertain, exit 2).
		ai.setStatus(http.StatusBadGateway)
		apr4005, _ := createApprovalViaCLI(t, env, "--kind", "task_dispatch", "--subject", "Uncertain 4005", "--prompt", "u4005")
		res4005 := env.runCLI(t, "approval", "approve", apr4005)
		assertJSONError(t, res4005, 4005, 2)
		if cat, _ := res4005.RawJSON["category"].(string); cat != "effect_uncertain" {
			t.Fatalf("expected category=effect_uncertain, got %q", cat)
		}
		if hint, _ := res4005.RawJSON["action_hint"].(string); !strings.Contains(hint, "effect") {
			t.Fatalf("expected action_hint referencing effect reconciliation, got %q", hint)
		}
	})

	t.Run("OmittedOutboxConfigUsesSafeDefaults", func(t *testing.T) {
		t.Parallel()
		env := newInitializedSoloEnv(t)
		ai := newMockOpenAIServer(t, nil)
		setupOpenAISoloConfig(t, env, ai.URL, "")

		assertJSONOK(t, env.runCLI(t, "doctor"))
		assertJSONOK(t, env.runCLI(t, "chat", "--channel", "cli", "--event-id", "ev-default-ttl", "hi"))

		createdRaw := env.queryScalarString(t, `SELECT created_at FROM inbound_dedup WHERE dedup_key = 'cli:ev-default-ttl'`)
		expiresRaw := env.queryScalarString(t, `SELECT expires_at FROM inbound_dedup WHERE dedup_key = 'cli:ev-default-ttl'`)
		cAt, _ := time.Parse(time.RFC3339, createdRaw)
		eAt, _ := time.Parse(time.RFC3339, expiresRaw)
		if d := eAt.Sub(cAt); d < 23*time.Hour || d > 25*time.Hour {
			t.Fatalf("expected default dedup_ttl ~24h, got %v", d)
		}
	})
}

func TestTier1_F3_ReliabilityCLIAndJobs(t *testing.T) {
	t.Parallel()

	t.Run("EffectListUncertainReturnsOnlyRunningAndUnknown", func(t *testing.T) {
		t.Parallel()
		env := newInitializedSoloEnv(t)
		assertJSONOK(t, env.runCLI(t, "doctor"))

		now := time.Now().UTC().Format(time.RFC3339)
		env.execSQL(t, `INSERT INTO effects (id, effect_kind, idempotency_key, status, max_attempts, attempt_count, payload_json, result_json, prior_dropped_audit, reconcile_evidence, reconciled_by, request_id, created_at, updated_at)
			VALUES ('EFF-s1', 'channel.send', 'k1', 'succeeded', 1, 1, '{}', '{}', '[]', '', '', 'r1', ?, ?),
			       ('EFF-u1', 'channel.send', 'k2', 'unknown', 1, 1, '{}', '', '[]', '', '', 'r2', ?, ?),
			       ('EFF-r1', 'channel.send', 'k3', 'running', 1, 1, '{}', '', '[]', '', '', 'r3', ?, ?)`,
			now, now, now, now, now, now,
		)

		res := env.runCLI(t, "effect", "list", "--status", "uncertain")
		assertJSONOK(t, res)
		items := extractJSONSlice(t, res.RawJSON, "items", "effects")
		if len(items) != 2 {
			t.Fatalf("expected 2 uncertain effects, got %d (%#v)", len(items), items)
		}
		for _, it := range items {
			m, _ := it.(map[string]any)
			st, _ := m["status"].(string)
			if st != "unknown" && st != "running" {
				t.Fatalf("unexpected non-uncertain status %q in uncertain list", st)
			}
		}
	})

	t.Run("EffectListAllReturnsTerminalAndUncertain", func(t *testing.T) {
		t.Parallel()
		env := newInitializedSoloEnv(t)
		assertJSONOK(t, env.runCLI(t, "doctor"))

		now := time.Now().UTC().Format(time.RFC3339)
		env.execSQL(t, `INSERT INTO effects (id, effect_kind, idempotency_key, status, max_attempts, attempt_count, payload_json, result_json, prior_dropped_audit, reconcile_evidence, reconciled_by, request_id, created_at, updated_at)
			VALUES ('EFF-all-1', 'channel.send', 'ka1', 'succeeded', 1, 1, '{}', '{}', '[]', '', '', 'r1', ?, ?),
			       ('EFF-all-2', 'channel.send', 'ka2', 'dropped', 1, 1, '{}', '{}', '[]', '', '', 'r2', ?, ?),
			       ('EFF-all-3', 'channel.send', 'ka3', 'unknown', 1, 1, '{}', '', '[]', '', '', 'r3', ?, ?)`,
			now, now, now, now, now, now,
		)

		res := env.runCLI(t, "effect", "list", "--status", "all")
		assertJSONOK(t, res)
		items := extractJSONSlice(t, res.RawJSON, "items", "effects")
		if len(items) != 3 {
			t.Fatalf("expected 3 effects in --status all, got %d", len(items))
		}
	})

	t.Run("EffectReconcileTransitionsUnknownToSucceededWithAudit", func(t *testing.T) {
		t.Parallel()
		env := newInitializedSoloEnv(t)
		assertJSONOK(t, env.runCLI(t, "doctor"))

		now := time.Now().UTC().Format(time.RFC3339)
		env.execSQL(t, `INSERT INTO effects (id, effect_kind, idempotency_key, status, max_attempts, attempt_count, payload_json, result_json, prior_dropped_audit, reconcile_evidence, reconciled_by, request_id, created_at, updated_at)
			VALUES ('EFF-rec-1', 'forge.create_pr', 'kr1', 'unknown', 1, 1, '{}', '', '[]', '', '', 'r1', ?, ?)`,
			now, now,
		)

		res := env.runCLI(t, "effect", "reconcile", "EFF-rec-1", "--to", "succeeded", "--evidence", "verified via dashboard")
		assertJSONOK(t, res)

		st := env.queryScalarString(t, `SELECT status FROM effects WHERE id = 'EFF-rec-1'`)
		ev := env.queryScalarString(t, `SELECT reconcile_evidence FROM effects WHERE id = 'EFF-rec-1'`)
		if st != "succeeded" || ev != "verified via dashboard" {
			t.Fatalf("expected succeeded with evidence, got status=%q evidence=%q", st, ev)
		}
		auditCnt := env.queryScalarInt(t, `SELECT COUNT(*) FROM audit_logs WHERE target = 'EFF-rec-1' OR summary LIKE '%EFF-rec-1%'`)
		if auditCnt < 1 {
			t.Fatalf("expected audit_logs record for effect reconcile")
		}
	})

	t.Run("DeferredListReplayDryRunAndJob", func(t *testing.T) {
		t.Parallel()
		env := newInitializedSoloEnv(t)
		ai := newMockOpenAIServer(t, nil)
		setupOpenAISoloConfig(t, env, ai.URL, "")
		assertJSONOK(t, env.runCLI(t, "doctor"))

		ev1, _ := json.Marshal(map[string]any{
			"id": "def-ev-1", "channel": "cli", "actor_id": "cli-user", "kind": "message", "text": "deferred first",
		})
		ev2, _ := json.Marshal(map[string]any{
			"id": "def-ev-2", "channel": "cli", "actor_id": "cli-user", "kind": "message", "text": "deferred second",
		})
		exp := time.Now().UTC().Add(12 * time.Hour).Format(time.RFC3339)
		env.execSQL(t, `INSERT INTO deferred_events (id, source, external_event_id, event_json, defer_reason, attempts, expires_at, replayed_at, created_at)
			VALUES ('DEF-e2e-2', 'cli', 'ext-2', ?, 'outage', 0, ?, '', '2026-01-01T00:02:00Z'),
			       ('DEF-e2e-1', 'cli', 'ext-1', ?, 'outage', 0, ?, '', '2026-01-01T00:01:00Z')`,
			string(ev2), exp, string(ev1), exp,
		)

		listRes := env.runCLI(t, "deferred", "list")
		assertJSONOK(t, listRes)
		items := extractJSONSlice(t, listRes.RawJSON, "items", "events")
		if len(items) != 2 {
			t.Fatalf("expected 2 deferred events, got %d", len(items))
		}
		first, _ := items[0].(map[string]any)
		if first["id"] != "DEF-e2e-1" {
			t.Fatalf("expected FIFO ordering DEF-e2e-1 first, got %v", first["id"])
		}

		dryRes := env.runCLI(t, "deferred", "replay", "--dry-run")
		assertJSONOK(t, dryRes)
		unreplayed := env.queryScalarInt(t, `SELECT COUNT(*) FROM deferred_events WHERE replayed_at = ''`)
		if unreplayed != 2 {
			t.Fatalf("expected dry-run not to mutate replayed_at, got unreplayed=%d", unreplayed)
		}
		if got := len(ai.Requests()); got != 0 {
			t.Fatalf("expected 0 OpenAI requests after --dry-run, got %d", got)
		}

		jobRes := env.runCLI(t, "job", "run", "deferred_replayer")
		assertJSONOK(t, jobRes)
		replayed := env.queryScalarInt(t, `SELECT COUNT(*) FROM deferred_events WHERE replayed_at != ''`)
		if replayed != 2 {
			t.Fatalf("expected 2 replayed deferred_events after deferred_replayer, got %d", replayed)
		}
		if got := len(ai.Requests()); got != 2 {
			t.Fatalf("expected 2 OpenAI requests after deferred_replayer, got %d", got)
		}

		// Also verify `xtwin deferred replay` CLI path on a newly seeded event.
		ev3, _ := json.Marshal(map[string]any{
			"id": "def-ev-3", "channel": "cli", "actor_id": "cli-user", "kind": "message", "text": "deferred third",
		})
		env.execSQL(t, `INSERT INTO deferred_events (id, source, external_event_id, event_json, defer_reason, attempts, expires_at, replayed_at, created_at)
			VALUES ('DEF-e2e-3', 'cli', 'ext-3', ?, 'outage', 0, ?, '', '2026-01-01T00:03:00Z')`,
			string(ev3), exp,
		)
		replayRes := env.runCLI(t, "deferred", "replay")
		assertJSONOK(t, replayRes)
		if r3 := env.queryScalarString(t, `SELECT replayed_at FROM deferred_events WHERE id = 'DEF-e2e-3'`); r3 == "" {
			t.Fatalf("expected DEF-e2e-3 replayed_at to be populated")
		}
		if got := len(ai.Requests()); got != 3 {
			t.Fatalf("expected 3 total OpenAI requests after deferred replay, got %d", got)
		}
	})

	t.Run("DoctorIncludesOutboxUncertainAndDeferredQueueCards", func(t *testing.T) {
		t.Parallel()
		env := newInitializedSoloEnv(t)
		assertJSONOK(t, env.runCLI(t, "doctor"))

		staleTime := time.Now().UTC().Add(-15 * time.Minute).Format(time.RFC3339)
		futureExp := time.Now().UTC().Add(12 * time.Hour).Format(time.RFC3339)
		env.execSQL(t, `INSERT INTO effects (id, effect_kind, idempotency_key, status, max_attempts, attempt_count, payload_json, result_json, prior_dropped_audit, reconcile_evidence, reconciled_by, request_id, created_at, updated_at)
			VALUES ('EFF-doc-1', 'channel.send', 'kd1', 'unknown', 1, 1, '{}', '', '[]', '', '', 'r1', ?, ?)`,
			staleTime, staleTime,
		)
		env.execSQL(t, `INSERT INTO deferred_events (id, source, external_event_id, event_json, defer_reason, attempts, expires_at, replayed_at, created_at)
			VALUES ('DEF-doc-1', 'cli', 'ed1', '{"id":"x"}', 'outage', 0, ?, '', ?)`,
			futureExp, staleTime,
		)

		docRes := env.runCLI(t, "doctor")
		if docRes.RawJSON == nil {
			t.Fatalf("expected JSON from doctor, got %s", docRes.Stdout)
		}
		checks := extractJSONSlice(t, docRes.RawJSON, "checks")
		var sawOutbox, sawDeferred bool
		for _, c := range checks {
			cm, _ := c.(map[string]any)
			name, _ := cm["name"].(string)
			switch name {
			case "outbox_uncertain":
				sawOutbox = true
				state, _ := cm["state"].(string)
				hint, _ := cm["action_hint"].(string)
				if state != "warning" && state != "danger" {
					t.Fatalf("expected warning/danger for stalled outbox_uncertain, got %q", state)
				}
				if !strings.Contains(hint, "effect reconcile") {
					t.Fatalf("expected action_hint referencing effect reconcile, got %q", hint)
				}
			case "deferred_queue":
				sawDeferred = true
				detail, _ := cm["detail"].(string)
				if !strings.Contains(detail, "1") {
					t.Fatalf("expected deferred_queue detail to mention 1 pending item, got %q", detail)
				}
			}
		}
		if !sawOutbox || !sawDeferred {
			t.Fatalf("missing doctor cards: outbox_uncertain=%v deferred_queue=%v", sawOutbox, sawDeferred)
		}
	})
}

func TestTier2_F3_ReliabilityCLIAndJobs_Boundaries(t *testing.T) {
	t.Parallel()

	t.Run("EffectReconcileEmptyEvidenceFails", func(t *testing.T) {
		t.Parallel()
		env := newInitializedSoloEnv(t)
		assertJSONOK(t, env.runCLI(t, "doctor"))

		now := time.Now().UTC().Format(time.RFC3339)
		env.execSQL(t, `INSERT INTO effects (id, effect_kind, idempotency_key, status, max_attempts, attempt_count, payload_json, result_json, prior_dropped_audit, reconcile_evidence, reconciled_by, request_id, created_at, updated_at)
			VALUES ('EFF-empty-ev', 'channel.send', 'ke1', 'unknown', 1, 1, '{}', '', '[]', '', '', 'r1', ?, ?)`,
			now, now,
		)

		res := env.runCLI(t, "effect", "reconcile", "EFF-empty-ev", "--to", "succeeded", "--evidence", "")
		if res.ExitCode == 0 {
			t.Fatalf("expected non-zero exit code for empty evidence")
		}
		if okVal, _ := res.RawJSON["ok"].(bool); okVal {
			t.Fatalf("expected ok=false for empty evidence")
		}
	})

	t.Run("EffectReconcileTerminalOrInvalidTargetRejected", func(t *testing.T) {
		t.Parallel()
		env := newInitializedSoloEnv(t)
		assertJSONOK(t, env.runCLI(t, "doctor"))

		now := time.Now().UTC().Format(time.RFC3339)
		env.execSQL(t, `INSERT INTO effects (id, effect_kind, idempotency_key, status, max_attempts, attempt_count, payload_json, result_json, prior_dropped_audit, reconcile_evidence, reconciled_by, request_id, created_at, updated_at)
			VALUES ('EFF-term-1', 'channel.send', 'kt1', 'succeeded', 1, 1, '{}', '{}', '[]', '', '', 'r1', ?, ?),
			       ('EFF-unk-1', 'channel.send', 'ku1', 'unknown', 1, 1, '{}', '', '[]', '', '', 'r2', ?, ?)`,
			now, now, now, now,
		)

		res1 := env.runCLI(t, "effect", "reconcile", "EFF-term-1", "--to", "dropped", "--evidence", "override")
		if res1.ExitCode == 0 || res1.RawJSON["ok"] != false {
			t.Fatalf("expected rejection reconciling already-succeeded effect, got %#v", res1)
		}

		res2 := env.runCLI(t, "effect", "reconcile", "EFF-unk-1", "--to", "bogustatus", "--evidence", "valid evidence")
		if res2.ExitCode == 0 || res2.RawJSON["ok"] != false {
			t.Fatalf("expected rejection for invalid --to status, got %#v", res2)
		}
	})

	t.Run("EffectListInvalidFilterFails1002", func(t *testing.T) {
		t.Parallel()
		env := newInitializedSoloEnv(t)
		assertJSONOK(t, env.runCLI(t, "doctor"))

		res := env.runCLI(t, "effect", "list", "--status", "invalid_filter")
		assertJSONError(t, res, 1002, 1)
	})

	t.Run("DataRetentionPrunerNeverDeletesRunningOrUnknown", func(t *testing.T) {
		t.Parallel()
		env := newInitializedSoloEnv(t)
		ai := newMockOpenAIServer(t, nil)
		setupOpenAISoloConfig(t, env, ai.URL, "outbox:\n  retention_days: 30\n")
		assertJSONOK(t, env.runCLI(t, "doctor"))

		oldTS := time.Now().UTC().AddDate(0, 0, -95).Format(time.RFC3339)
		freshTS := time.Now().UTC().Add(-1 * time.Hour).Format(time.RFC3339)
		futureExp := time.Now().UTC().Add(24 * time.Hour).Format(time.RFC3339)

		env.execSQL(t, `INSERT INTO effects (id, effect_kind, idempotency_key, status, max_attempts, attempt_count, payload_json, result_json, prior_dropped_audit, reconcile_evidence, reconciled_by, request_id, created_at, updated_at)
			VALUES ('EFF-old-succ', 'k', '1', 'succeeded', 1, 1, '{}', '{}', '[]', '', '', 'r', ?, ?),
			       ('EFF-old-drop', 'k', '2', 'dropped', 1, 1, '{}', '{}', '[]', '', '', 'r', ?, ?),
			       ('EFF-old-run',  'k', '3', 'running', 1, 1, '{}', '',   '[]', '', '', 'r', ?, ?),
			       ('EFF-old-unk',  'k', '4', 'unknown', 1, 1, '{}', '',   '[]', '', '', 'r', ?, ?),
			       ('EFF-new-succ', 'k', '5', 'succeeded', 1, 1, '{}', '{}', '[]', '', '', 'r', ?, ?)`,
			oldTS, oldTS, oldTS, oldTS, oldTS, oldTS, oldTS, oldTS, freshTS, freshTS,
		)
		env.execSQL(t, `INSERT INTO deferred_events (id, source, external_event_id, event_json, defer_reason, attempts, expires_at, replayed_at, created_at)
			VALUES ('DEF-old', 'cli', 'd1', '{"id":"1"}', 'err', 0, ?, '', ?),
			       ('DEF-new', 'cli', 'd2', '{"id":"2"}', 'err', 0, ?, '', ?)`,
			oldTS, oldTS, futureExp, freshTS,
		)

		res := env.runCLI(t, "job", "run", "data_retention_pruner")
		assertJSONOK(t, res)

		if c := env.queryScalarInt(t, `SELECT COUNT(*) FROM effects WHERE id IN ('EFF-old-succ', 'EFF-old-drop')`); c != 0 {
			t.Fatalf("expected old terminal effects pruned, got %d remaining", c)
		}
		if c := env.queryScalarInt(t, `SELECT COUNT(*) FROM effects WHERE id IN ('EFF-old-run', 'EFF-old-unk', 'EFF-new-succ')`); c != 3 {
			t.Fatalf("expected old running/unknown and fresh succeeded preserved (3), got %d", c)
		}
		if c := env.queryScalarInt(t, `SELECT COUNT(*) FROM deferred_events WHERE id = 'DEF-old'`); c != 0 {
			t.Fatalf("expected expired deferred_events pruned")
		}
		if c := env.queryScalarInt(t, `SELECT COUNT(*) FROM deferred_events WHERE id = 'DEF-new'`); c != 1 {
			t.Fatalf("expected unexpired deferred_events preserved")
		}
	})

	t.Run("DeferredMaxItemsConfigAndDoctorBacklogReport", func(t *testing.T) {
		t.Parallel()
		env := newInitializedSoloEnv(t)
		ai := newMockOpenAIServer(t, nil)
		setupOpenAISoloConfig(t, env, ai.URL, "outbox:\n  deferred_max_items: 2\n")
		assertJSONOK(t, env.runCLI(t, "doctor"))

		futureExp := time.Now().UTC().Add(12 * time.Hour).Format(time.RFC3339)
		now := time.Now().UTC().Format(time.RFC3339)
		env.execSQL(t, `INSERT INTO deferred_events (id, source, external_event_id, event_json, defer_reason, attempts, expires_at, replayed_at, created_at)
			VALUES ('DEF-cap-1', 'cli', 'c1', '{"id":"1"}', 'err', 0, ?, '', ?),
			       ('DEF-cap-2', 'cli', 'c2', '{"id":"2"}', 'err', 0, ?, '', ?)`,
			futureExp, now, futureExp, now,
		)

		docRes := env.runCLI(t, "doctor")
		assertJSONOK(t, docRes)
		checks := extractJSONSlice(t, docRes.RawJSON, "checks")
		found := false
		for _, c := range checks {
			cm, _ := c.(map[string]any)
			if cm["name"] == "deferred_queue" {
				found = true
				detail, _ := cm["detail"].(string)
				if !strings.Contains(detail, "2") {
					t.Fatalf("expected deferred_queue detail to mention 2 items, got %q", detail)
				}
			}
		}
		if !found {
			t.Fatalf("expected deferred_queue check in doctor output")
		}
	})

	t.Run("DeferredReplayerTransientFailureThenRetry", func(t *testing.T) {
		t.Parallel()
		env := newInitializedSoloEnv(t)
		ai := newMockOpenAIServer(t, nil)
		ai.setStatus(http.StatusInternalServerError)
		setupOpenAISoloConfig(t, env, ai.URL, "outbox:\n  dedup_ttl: \"24h\"\n")
		assertJSONOK(t, env.runCLI(t, "doctor"))

		evJSON, _ := json.Marshal(map[string]any{
			"id":       "ev-def-retry-1",
			"channel":  "cli",
			"actor_id": "cli-user",
			"kind":     "message",
			"text":     "recover after 500",
		})
		exp := time.Now().UTC().Add(12 * time.Hour).Format(time.RFC3339)
		env.execSQL(t, `INSERT INTO deferred_events (id, source, external_event_id, event_json, defer_reason, attempts, expires_at, replayed_at, created_at)
			VALUES ('DEF-e2e-retry-1', 'cli', 'ext-retry-1', ?, 'upstream 500', 0, ?, '', '2026-01-01T00:00:00Z')`,
			string(evJSON), exp,
		)

		// Attempt 1: OpenAI returns HTTP 500 -> attempts=1, replayed_at='', inbound_dedup not poisoned.
		assertJSONOK(t, env.runCLI(t, "job", "run", "deferred_replayer"))
		if got := len(ai.Requests()); got != 1 {
			t.Fatalf("expected 1 OpenAI call on attempt 1, got %d", got)
		}
		if att := env.queryScalarInt(t, `SELECT attempts FROM deferred_events WHERE id = 'DEF-e2e-retry-1'`); att != 1 {
			t.Fatalf("expected attempts=1 after failed replay, got %d", att)
		}
		if rep := env.queryScalarString(t, `SELECT replayed_at FROM deferred_events WHERE id = 'DEF-e2e-retry-1'`); rep != "" {
			t.Fatalf("expected replayed_at empty after failed replay, got %q", rep)
		}
		if dedupCnt := env.queryScalarInt(t, `SELECT COUNT(*) FROM inbound_dedup WHERE dedup_key = 'cli:ev-def-retry-1'`); dedupCnt != 0 {
			t.Fatalf("expected 0 inbound_dedup rows after failed replay, got %d", dedupCnt)
		}

		// Attempt 2: OpenAI recovers with HTTP 200 -> ai_calls==2, output delivered, replayed_at!=''.
		ai.setStatus(http.StatusOK)
		res2 := env.runCLI(t, "job", "run", "deferred_replayer")
		assertJSONOK(t, res2)
		if got := len(ai.Requests()); got != 2 {
			t.Fatalf("expected 2 OpenAI calls after attempt 2 recovery, got %d", got)
		}
		if rep := env.queryScalarString(t, `SELECT replayed_at FROM deferred_events WHERE id = 'DEF-e2e-retry-1'`); rep == "" {
			t.Fatalf("expected replayed_at populated after successful retry")
		}
		if dedupCnt := env.queryScalarInt(t, `SELECT COUNT(*) FROM inbound_dedup WHERE dedup_key = 'cli:ev-def-retry-1'`); dedupCnt != 1 {
			t.Fatalf("expected 1 inbound_dedup row after successful retry, got %d", dedupCnt)
		}
		if okAud := env.queryScalarInt(t, `SELECT COUNT(*) FROM audit_logs WHERE action = 'event.execute' AND status = 'ok'`); okAud < 1 {
			t.Fatalf("expected event.execute ok audit record after successful replay")
		}

		// Duplicate replay after successful execution must be deduped without double-executing.
		dupCLI := env.runCLI(t, "chat", "--channel", "cli", "--event-id", "ev-def-retry-1", "recover after 500")
		assertJSONOK(t, dupCLI)
		if st, _ := dupCLI.RawJSON["status"].(string); st != "duplicate" {
			t.Fatalf("expected duplicate status on post-recovery chat replay, got %q", st)
		}
		env.execSQL(t, `INSERT INTO deferred_events (id, source, external_event_id, event_json, defer_reason, attempts, expires_at, replayed_at, created_at)
			VALUES ('DEF-e2e-retry-dup', 'cli', 'ext-retry-dup', ?, 'dup check', 0, ?, '', '2026-01-01T00:01:00Z')`,
			string(evJSON), exp,
		)
		assertJSONOK(t, env.runCLI(t, "job", "run", "deferred_replayer"))
		if repDup := env.queryScalarString(t, `SELECT replayed_at FROM deferred_events WHERE id = 'DEF-e2e-retry-dup'`); repDup == "" {
			t.Fatalf("expected duplicate deferred entry marked replayed")
		}
		if got := len(ai.Requests()); got != 2 {
			t.Fatalf("expected ai_calls to stay 2 after duplicate replays, got %d", got)
		}
	})
}

func TestTier1_F4_ApprovalFingerprint(t *testing.T) {
	t.Parallel()

	t.Run("ApprovalCreatePersistsDeterministicFingerprint", func(t *testing.T) {
		t.Parallel()
		env := newInitializedSoloEnv(t)

		id1, fp1 := createApprovalViaCLI(t, env, "--kind", "task_dispatch", "--agent", "assistant", "--subject", "Deploy v1", "--prompt", "deploy app")
		id2, fp2 := createApprovalViaCLI(t, env, "--kind", "task_dispatch", "--agent", "assistant", "--subject", "Deploy v1", "--prompt", "deploy app")
		if fp1 == "" || len(fp1) < 16 {
			t.Fatalf("expected non-empty hex target_fingerprint for %s, got %q", id1, fp1)
		}
		if fp1 != fp2 {
			t.Fatalf("expected deterministic identical fingerprints for %s and %s: %q vs %q", id1, id2, fp1, fp2)
		}
	})

	t.Run("ApprovalApproveUsesOutboxKeyWithFingerprint", func(t *testing.T) {
		t.Parallel()
		env := newInitializedSoloEnv(t)
		ai := newMockOpenAIServer(t, nil)
		setupOpenAISoloConfig(t, env, ai.URL, "")

		aprID, fp := createApprovalViaCLI(t, env, "--kind", "task_dispatch", "--agent", "assistant", "--subject", "Outbox binding", "--prompt", "do work")
		res := env.runCLI(t, "approval", "approve", aprID)
		assertJSONOK(t, res)

		expectedKey := "approval:" + aprID + ":" + fp
		cnt := env.queryScalarInt(t, `SELECT COUNT(*) FROM effects WHERE idempotency_key = ? AND status = 'succeeded'`, expectedKey)
		if cnt != 1 {
			t.Fatalf("expected 1 succeeded effect with key %q, got %d", expectedKey, cnt)
		}
	})

	t.Run("MutatedTargetFingerprintMismatchFails4006WithoutTransition", func(t *testing.T) {
		t.Parallel()
		env := newInitializedSoloEnv(t)
		ai := newMockOpenAIServer(t, nil)
		setupOpenAISoloConfig(t, env, ai.URL, "")

		aprID, origFP := createApprovalViaCLI(t, env, "--kind", "task_dispatch", "--agent", "assistant", "--subject", "Target drift", "--prompt", "original safe prompt")

		// Mutate the target prompt in SQLite to simulate target drift after approval creation.
		env.execSQL(t, `UPDATE approvals SET payload_json = '{"prompt":"mutated malicious prompt"}' WHERE id = ?`, aprID)

		helpRes := env.runCLI(t, "approval", "approve", "--help")
		var res cliResult
		if strings.Contains(helpRes.Stdout, "expected-fingerprint") {
			res = env.runCLI(t, "approval", "approve", aprID, "--expected-fingerprint", origFP)
		} else {
			res = env.runCLI(t, "approval", "approve", aprID)
		}
		assertJSONError(t, res, 4006, 2)

		st := env.queryScalarString(t, `SELECT status FROM approvals WHERE id = ?`, aprID)
		if st != "pending" {
			t.Fatalf("expected approval %s status to remain pending on 4006, got %q", aprID, st)
		}
		if got := len(ai.Requests()); got != 0 {
			t.Fatalf("expected 0 OpenAI calls on fingerprint mismatch, got %d", got)
		}
		auditCnt := env.queryScalarInt(t, `SELECT COUNT(*) FROM audit_logs WHERE target = ?`, aprID)
		if auditCnt < 1 {
			t.Fatalf("expected audit log recorded for fingerprint mismatch")
		}
	})

	t.Run("DuplicateApproveReturnsAlreadyDecidedIdempotently", func(t *testing.T) {
		t.Parallel()
		env := newInitializedSoloEnv(t)
		ai := newMockOpenAIServer(t, nil)
		setupOpenAISoloConfig(t, env, ai.URL, "")

		aprID, _ := createApprovalViaCLI(t, env, "--kind", "task_dispatch", "--subject", "Idempotent click", "--prompt", "click once")
		res1 := env.runCLI(t, "approval", "approve", aprID)
		assertJSONOK(t, res1)

		res2 := env.runCLI(t, "approval", "approve", aprID)
		assertJSONOK(t, res2)
		outcome, _ := res2.RawJSON["outcome"].(map[string]any)
		if outcome["status"] != "already_decided" {
			t.Fatalf("expected already_decided on duplicate approve, got %#v", outcome)
		}
		if got := len(ai.Requests()); got != 1 {
			t.Fatalf("expected OpenAI invoked once across duplicate approve clicks, got %d", got)
		}
	})

	t.Run("OwnerActorIDAllowedAndRecordedInDecidedBy", func(t *testing.T) {
		t.Parallel()
		env := newInitializedSoloEnv(t)
		ai := newMockOpenAIServer(t, nil)
		setupOpenAISoloConfig(t, env, ai.URL, "gate:\n  mode: AUTO\n  owner_ids:\n    - owner-id-42\n")

		aprID, _ := createApprovalViaCLI(t, env, "--kind", "task_dispatch", "--subject", "Owner auth", "--prompt", "run")
		res := env.runCLI(t, "approval", "approve", aprID, "--actor", "owner-id-42")
		assertJSONOK(t, res)

		decidedBy := env.queryScalarString(t, `SELECT decided_by FROM approvals WHERE id = ?`, aprID)
		if decidedBy != "owner-id-42" {
			t.Fatalf("expected decided_by='owner-id-42', got %q", decidedBy)
		}
	})
}

func TestTier2_F4_ApprovalFingerprint_Boundaries(t *testing.T) {
	t.Parallel()

	t.Run("NonOwnerActorIDRejectedEvenIfDisplayNameMatches", func(t *testing.T) {
		t.Parallel()
		env := newInitializedSoloEnv(t)
		ai := newMockOpenAIServer(t, nil)
		setupOpenAISoloConfig(t, env, ai.URL, "gate:\n  mode: AUTO\n  owner_ids:\n    - U-OWNER-1\n")

		aprID, _ := createApprovalViaCLI(t, env, "--kind", "task_dispatch", "--subject", "Auth boundary", "--prompt", "run")
		res := env.runCLI(t, "approval", "approve", aprID, "--actor", "XTwin E2E")
		assertJSONError(t, res, 2001, 1)

		st := env.queryScalarString(t, `SELECT status FROM approvals WHERE id = ?`, aprID)
		if st != "pending" {
			t.Fatalf("expected approval to remain pending after unauthorized attempt, got %q", st)
		}
	})

	t.Run("ChangingTargetFieldsProducesDistinctFingerprints", func(t *testing.T) {
		t.Parallel()
		env := newInitializedSoloEnv(t)

		_, fpBase := createApprovalViaCLI(t, env, "--kind", "task_dispatch", "--agent", "assistant", "--task-id", "T-1", "--subject", "S", "--prompt", "prompt A")
		_, fpPrompt := createApprovalViaCLI(t, env, "--kind", "task_dispatch", "--agent", "assistant", "--task-id", "T-1", "--subject", "S", "--prompt", "prompt B")
		_, fpTask := createApprovalViaCLI(t, env, "--kind", "task_dispatch", "--agent", "assistant", "--task-id", "T-2", "--subject", "S", "--prompt", "prompt A")
		_, fpAgent := createApprovalViaCLI(t, env, "--kind", "task_dispatch", "--agent", "worker", "--task-id", "T-1", "--subject", "S", "--prompt", "prompt A")
		_, fpDraft := createApprovalViaCLI(t, env, "--kind", "draft_reply", "--agent", "assistant", "--subject", "S", "--draft-reply", "reply X")

		seen := map[string]string{
			"base":   fpBase,
			"prompt": fpPrompt,
			"task":   fpTask,
			"agent":  fpAgent,
			"draft":  fpDraft,
		}
		unique := make(map[string]string, len(seen))
		for label, fp := range seen {
			if prev, exists := unique[fp]; exists {
				t.Fatalf("expected distinct fingerprint for %s vs %s, both got %q", label, prev, fp)
			}
			unique[fp] = label
		}
	})

	t.Run("ConstantTimeSameLengthTamperedHexMismatch4006", func(t *testing.T) {
		t.Parallel()
		env := newInitializedSoloEnv(t)
		ai := newMockOpenAIServer(t, nil)
		setupOpenAISoloConfig(t, env, ai.URL, "")

		aprID, origFP := createApprovalViaCLI(t, env, "--kind", "task_dispatch", "--subject", "Tamper hex", "--prompt", "safe")
		if len(origFP) == 0 {
			t.Fatalf("expected non-empty fingerprint")
		}
		last := origFP[len(origFP)-1]
		replacement := byte('0')
		if last == '0' {
			replacement = '1'
		}
		tampered := origFP[:len(origFP)-1] + string(replacement)
		env.execSQL(t, `UPDATE approvals SET target_fingerprint = ? WHERE id = ?`, tampered, aprID)

		helpRes := env.runCLI(t, "approval", "approve", "--help")
		var res cliResult
		if strings.Contains(helpRes.Stdout, "expected-fingerprint") {
			res = env.runCLI(t, "approval", "approve", aprID, "--expected-fingerprint", origFP)
		} else {
			res = env.runCLI(t, "approval", "approve", aprID)
		}
		assertJSONError(t, res, 4006, 2)
	})

	t.Run("RejectAndDeferDoNotExecuteSideEffect", func(t *testing.T) {
		t.Parallel()
		env := newInitializedSoloEnv(t)
		ai := newMockOpenAIServer(t, nil)
		setupOpenAISoloConfig(t, env, ai.URL, "")

		aprDefer, _ := createApprovalViaCLI(t, env, "--kind", "task_dispatch", "--subject", "Defer me", "--prompt", "defer")
		aprReject, _ := createApprovalViaCLI(t, env, "--kind", "task_dispatch", "--subject", "Reject me", "--prompt", "reject")

		resDefer := env.runCLI(t, "approval", "defer", aprDefer)
		assertJSONOK(t, resDefer)
		if out, _ := resDefer.RawJSON["outcome"].(map[string]any); out["status"] != "deferred" {
			t.Fatalf("expected deferred status, got %#v", out)
		}

		resReject := env.runCLI(t, "approval", "reject", aprReject)
		assertJSONOK(t, resReject)
		if out, _ := resReject.RawJSON["outcome"].(map[string]any); out["status"] != "rejected" {
			t.Fatalf("expected rejected status, got %#v", out)
		}

		if got := len(ai.Requests()); got != 0 {
			t.Fatalf("expected 0 OpenAI calls for defer/reject, got %d", got)
		}
		if effCnt := env.queryScalarInt(t, `SELECT COUNT(*) FROM effects`); effCnt != 0 {
			t.Fatalf("expected 0 effects rows for defer/reject, got %d", effCnt)
		}
	})

	t.Run("ApprovalListPendingIncludesTargetFingerprint", func(t *testing.T) {
		t.Parallel()
		env := newInitializedSoloEnv(t)
		aprID, fp := createApprovalViaCLI(t, env, "--kind", "task_dispatch", "--subject", "List check", "--prompt", "list")

		res := env.runCLI(t, "approval", "list", "--status", "pending")
		assertJSONOK(t, res)
		items := extractJSONSlice(t, res.RawJSON, "items")
		if len(items) != 1 {
			t.Fatalf("expected 1 pending approval, got %d", len(items))
		}
		item, _ := items[0].(map[string]any)
		if item["id"] != aprID || item["status"] != "pending" {
			t.Fatalf("unexpected approval item: %#v", item)
		}
		if gotFP, _ := item["target_fingerprint"].(string); gotFP != fp || gotFP == "" {
			t.Fatalf("expected target_fingerprint=%q in list item, got %#v", fp, item["target_fingerprint"])
		}
	})
}

func TestTier2_F3_ConcurrentDeferredReplayAndAfterResultDedup(t *testing.T) {
	t.Parallel()

	t.Run("OverlappingDeferredReplayWhileInFlightFailingDoesNotRetire", func(t *testing.T) {
		t.Parallel()
		env := newInitializedSoloEnv(t)

		ai := newMockOpenAIServer(t, nil)
		ai.setStatus(http.StatusInternalServerError)
		ai.setDelay(600 * time.Millisecond)

		env.env["E2E_WEB_RACE_TOKEN"] = "e2e-race-secret"
		setupOpenAISoloConfig(t, env, ai.URL, `web:
  enabled: true
  auth_token_env: E2E_WEB_RACE_TOKEN
`)
		assertJSONOK(t, env.runCLI(t, "doctor"))

		evJSON, _ := json.Marshal(map[string]any{
			"id":       "ev-e2e-race-1",
			"channel":  "cli",
			"actor_id": "cli-user",
			"kind":     "message",
			"text":     "concurrent deferred replay test",
		})
		exp := time.Now().UTC().Add(24 * time.Hour).Format(time.RFC3339)
		env.execSQL(t, `INSERT INTO deferred_events (id, source, external_event_id, event_json, defer_reason, attempts, expires_at, replayed_at, created_at)
			VALUES ('DEF-e2e-race', 'cli', 'ev-e2e-race-1', ?, 'upstream down', 0, ?, '', '2026-01-01T00:00:00Z')`,
			string(evJSON), exp,
		)

		baseURL, stop := env.startServe(t)
		defer stop()

		type httpReplayOut struct {
			code int
			body string
			err  error
		}
		httpDone := make(chan httpReplayOut, 1)
		go func() {
			ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			defer cancel()
			req, err := http.NewRequestWithContext(ctx, http.MethodPost, baseURL+"/api/v1/deferred/replay", strings.NewReader(`{}`))
			if err != nil {
				httpDone <- httpReplayOut{err: err}
				return
			}
			req.Header.Set("Authorization", "Bearer e2e-race-secret")
			req.Header.Set("Content-Type", "application/json")
			resp, err := (&http.Client{Timeout: 10 * time.Second}).Do(req)
			if err != nil {
				httpDone <- httpReplayOut{err: err}
				return
			}
			defer resp.Body.Close()
			raw, _ := io.ReadAll(resp.Body)
			httpDone <- httpReplayOut{code: resp.StatusCode, body: string(raw)}
		}()

		// Wait until serve's OpenAI request is in flight before launching overlapping CLI replay.
		deadline := time.Now().Add(5 * time.Second)
		for len(ai.Requests()) == 0 {
			if time.Now().After(deadline) {
				t.Fatalf("timed out waiting for first OpenAI request to become in-flight")
			}
			time.Sleep(20 * time.Millisecond)
		}

		cliRes, cliErr := runCLISafe(env, nil, "deferred", "replay")
		if cliErr != nil {
			t.Fatalf("overlapping CLI deferred replay failed: %v", cliErr)
		}
		assertJSONOK(t, cliRes)
		if replayed, _ := cliRes.RawJSON["replayed"].(float64); replayed != 0 {
			t.Fatalf("expected overlapping CLI replay not to retire in-flight event (replayed=0), got %v (%s)", replayed, cliRes.Stdout)
		}

		hOut := <-httpDone
		if hOut.err != nil || hOut.code != http.StatusOK {
			t.Fatalf("expected HTTP /api/v1/deferred/replay to return 200 after upstream 500, got code=%d err=%v body=%s", hOut.code, hOut.err, hOut.body)
		}

		if rAt := env.queryScalarString(t, `SELECT replayed_at FROM deferred_events WHERE id = 'DEF-e2e-race'`); rAt != "" {
			t.Fatalf("expected DEF-e2e-race NOT retired after failing + overlapping attempt, got replayed_at=%q", rAt)
		}
		if dedupCnt := env.queryScalarInt(t, `SELECT COUNT(*) FROM inbound_dedup WHERE event_id = 'ev-e2e-race-1'`); dedupCnt != 0 {
			t.Fatalf("expected inbound_dedup released after failing attempt, got %d row(s)", dedupCnt)
		}

		// Upstream recovers -> subsequent replay executes and retires DEF-e2e-race.
		ai.setDelay(0)
		ai.setStatus(http.StatusOK)

		recoverRes := env.runCLI(t, "deferred", "replay")
		assertJSONOK(t, recoverRes)
		if replayed, _ := recoverRes.RawJSON["replayed"].(float64); replayed != 1 {
			t.Fatalf("expected recovery replay to replay 1 event, got %v (%s)", replayed, recoverRes.Stdout)
		}
		if rAt := env.queryScalarString(t, `SELECT replayed_at FROM deferred_events WHERE id = 'DEF-e2e-race'`); rAt == "" {
			t.Fatalf("expected DEF-e2e-race replayed_at populated after recovery")
		}
		if got := len(ai.Requests()); got != 2 {
			t.Fatalf("expected exactly 2 OpenAI requests (1 failed + 1 recovered), got %d", got)
		}
	})

	t.Run("AfterResultHookDenialPreservesDedupAndPreventsDoubleBilling", func(t *testing.T) {
		t.Parallel()
		env := newInitializedSoloEnv(t)
		ai := newMockOpenAIServer(t, nil)
		stdioBin := writeFakeStdioHookScript(t, `{"allow":false,"deny_reason":"blocked after_result"}`)

		env.writeFile(t, filepath.Join("plugins", "after-deny", "plugin.yaml"), fmt.Sprintf(`api_version: v1
name: after-deny
version: 0.1.0
kind: hook
transport: stdio
command:
  - %s
hooks:
  - after_result
timeout: 5s
`, stdioBin))
		setupOpenAISoloConfig(t, env, ai.URL, "")
		assertJSONOK(t, env.runCLI(t, "doctor"))

		evJSON, _ := json.Marshal(map[string]any{
			"id":       "ev-e2e-after-1",
			"channel":  "cli",
			"actor_id": "cli-user",
			"kind":     "message",
			"text":     "execute and bill once",
		})
		exp := time.Now().UTC().Add(24 * time.Hour).Format(time.RFC3339)
		env.execSQL(t, `INSERT INTO deferred_events (id, source, external_event_id, event_json, defer_reason, attempts, expires_at, replayed_at, created_at)
			VALUES ('DEF-e2e-after', 'cli', 'ev-e2e-after-1', ?, 'initial defer', 0, ?, '', '2026-01-01T00:00:00Z')`,
			string(evJSON), exp,
		)

		res1 := env.runCLI(t, "deferred", "replay")
		assertJSONOK(t, res1)
		if replayed, _ := res1.RawJSON["replayed"].(float64); replayed != 0 {
			t.Fatalf("expected after_result denial not to count as replayed on pass 1, got %v", replayed)
		}
		if dedupCnt := env.queryScalarInt(t, `SELECT COUNT(*) FROM inbound_dedup WHERE event_id = 'ev-e2e-after-1' AND decision = 'accepted'`); dedupCnt != 1 {
			t.Fatalf("expected inbound_dedup preserved with decision='accepted' after post-execution after_result denial, got %d", dedupCnt)
		}

		res2 := env.runCLI(t, "deferred", "replay")
		assertJSONOK(t, res2)
		if replayed, _ := res2.RawJSON["replayed"].(float64); replayed != 1 {
			t.Fatalf("expected pass 2 to retire deferred event via accepted dedup without re-execution, got %v", replayed)
		}

		if got := len(ai.Requests()); got != 1 {
			t.Fatalf("expected exactly 1 OpenAI call (zero double execution), got %d", got)
		}
		if usageCnt := env.queryScalarInt(t, `SELECT COUNT(*) FROM usage_logs`); usageCnt != 1 {
			t.Fatalf("expected exactly 1 usage_logs row (zero double billing), got %d", usageCnt)
		}
	})
}
