package builtin

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/double12gzh/xtwin/internal/config"
	"github.com/double12gzh/xtwin/internal/store"
	"github.com/double12gzh/xtwin/pkg/errcode"
	"github.com/double12gzh/xtwin/pkg/sdk"
)

type recordingAuditStore struct {
	mu      sync.Mutex
	entries []store.AuditEntry
}

func (r *recordingAuditStore) RecordAudit(_ context.Context, entry store.AuditEntry) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.entries = append(r.entries, entry)
	return nil
}

func (r *recordingAuditStore) ListAudits(_ context.Context, _ int) ([]store.AuditEntry, error) {
	return r.snapshot(), nil
}

func (r *recordingAuditStore) QueryAudits(_ context.Context, _ store.AuditFilter) ([]store.AuditEntry, error) {
	return r.snapshot(), nil
}

func (r *recordingAuditStore) snapshot() []store.AuditEntry {
	r.mu.Lock()
	defer r.mu.Unlock()
	out := make([]store.AuditEntry, len(r.entries))
	copy(out, r.entries)
	return out
}

func TestOpenAIExecutorFallbackOn429And503AndUsageAttribution(t *testing.T) {
	for _, streamMode := range []bool{false, true} {
		name := "non_stream"
		if streamMode {
			name = "stream"
		}
		t.Run(name, func(t *testing.T) {
			var (
				primaryHits  atomic.Int32
				fallbackHits atomic.Int32
			)
			primarySrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				n := primaryHits.Add(1)
				if r.Header.Get("Authorization") != "Bearer sk-primary-secret" {
					w.WriteHeader(http.StatusUnauthorized)
					return
				}
				w.Header().Set("Content-Type", "application/json")
				if n == 1 {
					w.Header().Set("Retry-After", "5")
					w.WriteHeader(http.StatusTooManyRequests)
					_, _ = w.Write([]byte(`{"error":{"message":"rate limited sk-primary-secret"}}`))
					return
				}
				w.WriteHeader(http.StatusServiceUnavailable)
				_, _ = w.Write([]byte(`{"error":{"message":"upstream overloaded"}}`))
			}))
			defer primarySrv.Close()

			fallbackSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				fallbackHits.Add(1)
				if r.Header.Get("Authorization") != "Bearer sk-fallback-secret" {
					w.WriteHeader(http.StatusUnauthorized)
					return
				}
				var req chatCompletionReq
				_ = json.NewDecoder(r.Body).Decode(&req)
				if req.Model != "deepseek-chat" {
					t.Errorf("expected fallback model deepseek-chat, got %q", req.Model)
				}
				if streamMode && req.Stream {
					w.Header().Set("Content-Type", "text/event-stream")
					_, _ = fmt.Fprint(w, "data: {\"id\":\"cmpl-fb-sse\",\"choices\":[{\"index\":0,\"delta\":{\"role\":\"assistant\",\"content\":\"fallback \"}}]}\n\n")
					_, _ = fmt.Fprint(w, "data: {\"id\":\"cmpl-fb-sse\",\"choices\":[{\"index\":0,\"delta\":{\"content\":\"reply\"},\"finish_reason\":\"stop\"}],\"usage\":{\"prompt_tokens\":11,\"completion_tokens\":7,\"total_tokens\":18}}\n\n")
					_, _ = fmt.Fprint(w, "data: [DONE]\n\n")
					return
				}
				w.Header().Set("Content-Type", "application/json")
				_ = json.NewEncoder(w).Encode(map[string]any{
					"id": "cmpl-fb-json",
					"choices": []map[string]any{
						{"message": map[string]any{"role": "assistant", "content": "fallback reply"}},
					},
					"usage": map[string]any{
						"prompt_tokens":     11,
						"completion_tokens": 7,
						"total_tokens":      18,
					},
				})
			}))
			defer fallbackSrv.Close()

			t.Setenv("TEST_PRIMARY_KEY", "sk-primary-secret")
			t.Setenv("TEST_FALLBACK_KEY", "sk-fallback-secret")

			streamFlag := streamMode
			cfg := &config.Config{
				Executor: config.ExecutorConfig{
					Type:      "openai",
					Model:     "gpt-4o",
					BaseURL:   primarySrv.URL,
					APIKeyEnv: "TEST_PRIMARY_KEY",
					Timeout:   "5s",
					Stream:    &streamFlag,
					Fallbacks: []config.ExecutorFallbackConfig{
						{
							Name:      "deepseek-backup",
							BaseURL:   fallbackSrv.URL,
							APIKeyEnv: "TEST_FALLBACK_KEY",
							Model:     "deepseek-chat",
							Timeout:   "5s",
						},
					},
				},
			}

			execImpl := NewOpenAIExecutor(cfg)
			audits := &recordingAuditStore{}
			execImpl.SetAuditStore(audits)

			// Run 1: primary returns 429 -> falls back to deepseek-backup.
			res1, err := execImpl.Execute(context.Background(), sdk.DispatchRequest{
				RequestID:      "req-fb-1",
				AgentName:      "assistant",
				RenderedPrompt: "hello",
			})
			if err != nil {
				t.Fatalf("Execute 1 failed: %v", err)
			}
			if res1.Output != "fallback reply" {
				t.Fatalf("unexpected output: %q", res1.Output)
			}
			if res1.Usage == nil || res1.Usage.Model != "deepseek-chat" || res1.Usage.Provider != "deepseek-backup" || res1.Usage.TotalTokens != 18 {
				t.Fatalf("expected UsageMetrics attributed to deepseek-chat/deepseek-backup, got %+v", res1.Usage)
			}
			if res1.Metadata["model"] != "deepseek-chat" ||
				res1.Metadata["provider"] != "deepseek-backup" ||
				res1.Metadata["fallback_used"] != "true" ||
				res1.Metadata["primary_model"] != "gpt-4o" ||
				res1.Metadata["primary_provider"] != "primary" {
				t.Fatalf("unexpected fallback metadata: %#v", res1.Metadata)
			}
			if strings.Contains(res1.Metadata["fallback_reason"], "sk-primary-secret") {
				t.Fatalf("secret leaked in fallback_reason: %q", res1.Metadata["fallback_reason"])
			}

			// Run 2: primary returns 503 -> falls back to deepseek-backup.
			res2, err := execImpl.Execute(context.Background(), sdk.DispatchRequest{
				RequestID:      "req-fb-2",
				AgentName:      "assistant",
				RenderedPrompt: "hello again",
			})
			if err != nil {
				t.Fatalf("Execute 2 failed: %v", err)
			}
			if res2.Usage == nil || res2.Usage.Model != "deepseek-chat" || res2.Metadata["model"] != "deepseek-chat" {
				t.Fatalf("expected Run 2 winning model deepseek-chat, got usage=%+v meta=%#v", res2.Usage, res2.Metadata)
			}
			if primaryHits.Load() != 2 || fallbackHits.Load() != 2 {
				t.Fatalf("expected 2 primary hits and 2 fallback hits, got primary=%d fallback=%d", primaryHits.Load(), fallbackHits.Load())
			}

			recordedAudits := audits.snapshot()
			if len(recordedAudits) != 2 || recordedAudits[0].Action != "executor.fallback" || recordedAudits[0].Status != "ok" {
				t.Fatalf("expected 2 executor.fallback audit entries, got %+v", recordedAudits)
			}
			if strings.Contains(recordedAudits[0].Summary, "sk-primary-secret") {
				t.Fatalf("secret leaked in audit summary: %q", recordedAudits[0].Summary)
			}
		})
	}
}

func TestOpenAIExecutorFallbackCircuitBreakerAndTimeoutAndNonTransient(t *testing.T) {
	t.Run("circuit breaker opens after threshold and recovers after cooldown", func(t *testing.T) {
		var (
			primaryHealthy atomic.Bool
			primaryHits    atomic.Int32
			fallbackHits   atomic.Int32
		)
		primarySrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			primaryHits.Add(1)
			if !primaryHealthy.Load() {
				w.WriteHeader(http.StatusServiceUnavailable)
				_, _ = w.Write([]byte(`{"error":"down"}`))
				return
			}
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{
				"id":      "cmpl-primary-ok",
				"choices": []map[string]any{{"message": map[string]any{"role": "assistant", "content": "primary recovered"}}},
				"usage":   map[string]any{"prompt_tokens": 4, "completion_tokens": 2, "total_tokens": 6},
			})
		}))
		defer primarySrv.Close()

		fallbackSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			fallbackHits.Add(1)
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{
				"id":      "cmpl-fb-ok",
				"choices": []map[string]any{{"message": map[string]any{"role": "assistant", "content": "from fallback"}}},
				"usage":   map[string]any{"prompt_tokens": 5, "completion_tokens": 3, "total_tokens": 8},
			})
		}))
		defer fallbackSrv.Close()

		streamFalse := false
		cfg := &config.Config{
			Executor: config.ExecutorConfig{
				Type:             "openai",
				Model:            "gpt-4o",
				BaseURL:          primarySrv.URL,
				Timeout:          "5s",
				Stream:           &streamFalse,
				FailureThreshold: 2,
				Cooldown:         "30s",
				Fallbacks: []config.ExecutorFallbackConfig{
					{
						Name:    "backup",
						BaseURL: fallbackSrv.URL,
						Model:   "gpt-4o-mini",
					},
				},
			},
		}

		var mu sync.Mutex
		now := time.Date(2026, 12, 12, 10, 0, 0, 0, time.UTC)
		execImpl := NewOpenAIExecutor(cfg)
		execImpl.nowFunc = func() time.Time {
			mu.Lock()
			defer mu.Unlock()
			return now
		}

		// Calls 1 & 2 hit primary (503), trip circuit breaker at threshold=2, and succeed via backup.
		for i := range 2 {
			res, err := execImpl.Execute(context.Background(), sdk.DispatchRequest{AgentName: "assistant", RenderedPrompt: "hi"})
			if err != nil || res.Output != "from fallback" {
				t.Fatalf("call %d expected fallback success, got res=%+v err=%v", i+1, res, err)
			}
		}
		if primaryHits.Load() != 2 {
			t.Fatalf("expected 2 primary hits before circuit open, got %d", primaryHits.Load())
		}

		// Call 3 within cooldown skips primary without making an HTTP call to primarySrv.
		res3, err := execImpl.Execute(context.Background(), sdk.DispatchRequest{AgentName: "assistant", RenderedPrompt: "hi"})
		if err != nil || res3.Output != "from fallback" {
			t.Fatalf("call 3 expected fallback success while primary circuit open, got res=%+v err=%v", res3, err)
		}
		if primaryHits.Load() != 2 || fallbackHits.Load() != 3 {
			t.Fatalf("expected primary skipped during cooldown (primary=2, fallback=3), got primary=%d fallback=%d", primaryHits.Load(), fallbackHits.Load())
		}
		if !strings.Contains(res3.Metadata["fallback_trace"], "circuit open") {
			t.Fatalf("expected circuit open recorded in fallback_trace, got %#v", res3.Metadata)
		}

		// Advance clock past cooldown and mark primary healthy -> probe succeeds and closes circuit.
		primaryHealthy.Store(true)
		mu.Lock()
		now = now.Add(31 * time.Second)
		mu.Unlock()

		res4, err := execImpl.Execute(context.Background(), sdk.DispatchRequest{AgentName: "assistant", RenderedPrompt: "hi"})
		if err != nil || res4.Output != "primary recovered" {
			t.Fatalf("call 4 expected primary recovery after cooldown, got res=%+v err=%v", res4, err)
		}
		if primaryHits.Load() != 3 || res4.Usage.Model != "gpt-4o" || res4.Metadata["fallback_used"] != "" {
			t.Fatalf("expected clean primary execution after recovery, got hits=%d res=%+v", primaryHits.Load(), res4)
		}
	})

	t.Run("timeout and connection refused trigger failover while 401 does not", func(t *testing.T) {
		slowPrimary := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			select {
			case <-r.Context().Done():
			case <-time.After(500 * time.Millisecond):
			}
		}))
		defer slowPrimary.Close()

		backupSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{
				"id":      "cmpl-timeout-fb",
				"choices": []map[string]any{{"message": map[string]any{"role": "assistant", "content": "backup after timeout"}}},
				"usage":   map[string]any{"prompt_tokens": 3, "completion_tokens": 2, "total_tokens": 5},
			})
		}))
		defer backupSrv.Close()

		// Also verify closed port connection error fails over cleanly.
		deadSrv := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}))
		deadURL := deadSrv.URL
		deadSrv.Close()

		streamFalse := false
		cfg := &config.Config{
			Executor: config.ExecutorConfig{
				Type:    "openai",
				Model:   "slow-model",
				BaseURL: slowPrimary.URL,
				Timeout: "50ms",
				Stream:  &streamFalse,
				Fallbacks: []config.ExecutorFallbackConfig{
					{Name: "dead-node", BaseURL: deadURL, Model: "dead-model", Timeout: "500ms"},
					{Name: "healthy-node", BaseURL: backupSrv.URL, Model: "healthy-model", Timeout: "2s"},
				},
			},
		}
		execImpl := NewOpenAIExecutor(cfg)
		res, err := execImpl.Execute(context.Background(), sdk.DispatchRequest{AgentName: "assistant", RenderedPrompt: "ping"})
		if err != nil || res.Output != "backup after timeout" || res.Usage.Model != "healthy-model" {
			t.Fatalf("expected failover past timeout + connection error to healthy-model, got res=%+v err=%v", res, err)
		}

		// Non-transient 401 on primary must NOT fail over to backup.
		authFailSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(http.StatusUnauthorized)
			_, _ = w.Write([]byte(`{"error":"bad key"}`))
		}))
		defer authFailSrv.Close()

		var backupCalled atomic.Bool
		unreachedBackup := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			backupCalled.Store(true)
			w.WriteHeader(http.StatusOK)
		}))
		defer unreachedBackup.Close()

		cfgAuth := &config.Config{
			Executor: config.ExecutorConfig{
				Type:    "openai",
				Model:   "primary-model",
				BaseURL: authFailSrv.URL,
				Stream:  &streamFalse,
				Fallbacks: []config.ExecutorFallbackConfig{
					{Name: "backup", BaseURL: unreachedBackup.URL, Model: "backup-model"},
				},
			},
		}
		_, authErr := NewOpenAIExecutor(cfgAuth).Execute(context.Background(), sdk.DispatchRequest{AgentName: "assistant", RenderedPrompt: "ping"})
		if !errors.Is(authErr, errcode.ErrExecutorFailed) || backupCalled.Load() {
			t.Fatalf("expected immediate non-transient 401 failure without failover, got err=%v backupCalled=%v", authErr, backupCalled.Load())
		}
	})

	t.Run("all providers 429 preserves RetryAfter and concurrent race safety", func(t *testing.T) {
		rateLimitedSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Retry-After", "12")
			w.WriteHeader(http.StatusTooManyRequests)
			_, _ = w.Write([]byte(`{"error":"too many requests"}`))
		}))
		defer rateLimitedSrv.Close()

		streamFalse := false
		cfg := &config.Config{
			Executor: config.ExecutorConfig{
				Type:             "openai",
				Model:            "m-primary",
				BaseURL:          rateLimitedSrv.URL,
				Stream:           &streamFalse,
				FailureThreshold: 10,
				Fallbacks: []config.ExecutorFallbackConfig{
					{Name: "fb-1", BaseURL: rateLimitedSrv.URL, Model: "m-fb"},
				},
			},
		}
		execImpl := NewOpenAIExecutor(cfg)
		_, err := execImpl.Execute(context.Background(), sdk.DispatchRequest{AgentName: "assistant", RenderedPrompt: "ping"})
		if !errors.Is(err, errcode.ErrExecutorFailed) {
			t.Fatalf("expected ErrExecutorFailed, got %v", err)
		}
		var ra interface{ RetryAfter() time.Duration }
		if !errors.As(err, &ra) || ra.RetryAfter() != 12*time.Second {
			t.Fatalf("expected RetryAfter=12s preserved, got err=%v", err)
		}

		// Concurrent failover calls under -race.
		okSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{
				"id":      "cmpl-race",
				"choices": []map[string]any{{"message": map[string]any{"role": "assistant", "content": "race ok"}}},
				"usage":   map[string]any{"prompt_tokens": 2, "completion_tokens": 1, "total_tokens": 3},
			})
		}))
		defer okSrv.Close()

		raceCfg := &config.Config{
			Executor: config.ExecutorConfig{
				Type:             "openai",
				Model:            "m-primary",
				BaseURL:          rateLimitedSrv.URL,
				Stream:           &streamFalse,
				FailureThreshold: 2,
				Cooldown:         "5s",
				Fallbacks: []config.ExecutorFallbackConfig{
					{Name: "ok-fb", BaseURL: okSrv.URL, Model: "m-ok"},
				},
			},
		}
		raceExec := NewOpenAIExecutor(raceCfg)
		var wg sync.WaitGroup
		for range 8 {
			wg.Add(1)
			go func() {
				defer wg.Done()
				res, gErr := raceExec.Execute(context.Background(), sdk.DispatchRequest{AgentName: "assistant", RenderedPrompt: "race"})
				if gErr != nil || res.Output != "race ok" || res.Usage.Model != "m-ok" {
					t.Errorf("concurrent failover failed: res=%+v err=%v", res, gErr)
				}
			}()
		}
		wg.Wait()
	})
}
