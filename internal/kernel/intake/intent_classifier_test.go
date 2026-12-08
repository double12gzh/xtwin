package intake

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/double12gzh/xtwin/internal/config"
	"github.com/double12gzh/xtwin/internal/kernel/guard"
)

func TestHTTPIntentClassifier_OrthogonalIntentAndEvidenceStatus(t *testing.T) {
	ctx := context.Background()
	var (
		mu       sync.Mutex
		respBody string
	)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		mu.Lock()
		body := respBody
		mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"choices": []map[string]any{
				{"message": map[string]any{"content": body}},
			},
		})
	}))
	defer srv.Close()

	cls := NewHTTPIntentClassifier(config.IntentClassifierConfig{
		Enabled:             true,
		BaseURL:             srv.URL,
		Model:               "mini-cls",
		ConfidenceThreshold: 0.75,
		CacheTTL:            "off",
	})

	// 1. code_fix + missing_key_clue preserves IntentCodeFix (does NOT overwrite intent to missing_clue).
	mu.Lock()
	respBody = `{"intent":"code_fix","confidence":0.91,"reason":"wants timeout fix","evidence_status":"missing_key_clue","missing_clues":["target repo","stacktrace"],"target_repo_hint":"gateway","base_branch_hint":"main","short_desc":"fix-timeout"}`
	mu.Unlock()
	v1 := cls.Classify(ctx, "fix the timeout bug", false)
	if v1.FellOpen || v1.Intent != guard.IntentCodeFix || v1.EvidenceStatus != EvidenceMissingKeyClue ||
		len(v1.MissingClues) != 2 || v1.TargetRepoHint != "gateway" || v1.BaseBranchHint != "main" || v1.ShortDesc != "fix-timeout" {
		t.Fatalf("expected orthogonal code_fix + missing_key_clue preserved, got %+v", v1)
	}

	// 2. When hasClue=true, missing_key_clue is upgraded to sufficient while keeping IntentCodeFix.
	v2 := cls.Classify(ctx, "fix the timeout bug in gateway.go:42", true)
	if v2.FellOpen || v2.Intent != guard.IntentCodeFix || v2.EvidenceStatus != EvidenceSufficient || len(v2.MissingClues) != 0 {
		t.Fatalf("expected hasClue=true to keep IntentCodeFix and mark EvidenceSufficient, got %+v", v2)
	}

	// 3. help_or_status canonical intent is supported.
	mu.Lock()
	respBody = `{"intent":"help_or_status","confidence":0.88,"reason":"asking capabilities","evidence_status":"sufficient"}`
	mu.Unlock()
	v3 := cls.Classify(ctx, "what repos do you support?", false)
	if v3.FellOpen || v3.Intent != IntentHelpOrStatus || v3.EvidenceStatus != EvidenceSufficient {
		t.Fatalf("expected help_or_status intent, got %+v", v3)
	}
}

func TestHTTPIntentClassifier_LRUCacheHitExpiryEvictionAndNoCacheOnError(t *testing.T) {
	ctx := context.Background()
	var (
		calls  atomic.Int32
		status atomic.Int32
	)
	status.Store(http.StatusOK)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		calls.Add(1)
		st := int(status.Load())
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(st)
		if st >= 400 {
			_, _ = w.Write([]byte(`{"error":"boom"}`))
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{
			"choices": []map[string]any{
				{"message": map[string]any{"content": `{"intent":"kb_qa","confidence":0.92,"reason":"cached ok","evidence_status":"sufficient"}`}},
			},
		})
	}))
	defer srv.Close()

	cfg := config.IntentClassifierConfig{
		Enabled:             true,
		BaseURL:             srv.URL,
		Model:               "mini-cls",
		ConfidenceThreshold: 0.75,
		CacheSize:           2,
	}
	if cfg.CacheTTLDuration() != 120*time.Second {
		t.Fatalf("expected default CacheTTLDuration=120s, got %s", cfg.CacheTTLDuration())
	}

	cls := NewHTTPIntentClassifier(cfg)
	var clockMu sync.Mutex
	now := time.Date(2026, 12, 7, 10, 0, 0, 0, time.UTC)
	cls.SetCacheClock(func() time.Time {
		clockMu.Lock()
		defer clockMu.Unlock()
		return now
	})

	// 1. First call hits HTTP; second identical call within 120s hits LRU cache (0 extra HTTP calls).
	v1 := cls.Classify(ctx, "how to configure timeout?", false)
	v2 := cls.Classify(ctx, "how to configure timeout?", false)
	if v1.Intent != IntentKBQA || v2.Intent != IntentKBQA || calls.Load() != 1 {
		t.Fatalf("expected 1 HTTP call and cached kb_qa verdict, got calls=%d v1=%+v v2=%+v", calls.Load(), v1, v2)
	}

	// 2. Advancing clock past 120s expires the entry -> triggers new HTTP call.
	clockMu.Lock()
	now = now.Add(121 * time.Second)
	clockMu.Unlock()
	v3 := cls.Classify(ctx, "how to configure timeout?", false)
	if v3.Intent != IntentKBQA || calls.Load() != 2 {
		t.Fatalf("expected TTL expiry to re-query HTTP, got calls=%d v3=%+v", calls.Load(), v3)
	}

	// 3. LRU capacity=2 eviction test: insert key B, touch key A (timeout), insert key C -> key B is evicted.
	_ = cls.Classify(ctx, "question B", false)                // calls=3; cache=[B, A]
	_ = cls.Classify(ctx, "how to configure timeout?", false) // hit; cache=[A, B]
	if calls.Load() != 3 {
		t.Fatalf("expected cache hit on A, calls=%d", calls.Load())
	}
	_ = cls.Classify(ctx, "question C", false)                // calls=4; evicts B; cache=[C, A]
	_ = cls.Classify(ctx, "how to configure timeout?", false) // A still cached -> calls=4
	if calls.Load() != 4 {
		t.Fatalf("expected A retained in LRU cache, calls=%d", calls.Load())
	}
	_ = cls.Classify(ctx, "question B", false) // B was evicted -> calls=5
	if calls.Load() != 5 {
		t.Fatalf("expected B evicted from 2-slot LRU cache, calls=%d", calls.Load())
	}

	// 4. Upstream HTTP 500 fail-open responses MUST NOT be cached.
	status.Store(http.StatusInternalServerError)
	errV1 := cls.Classify(ctx, "transient error query", false)
	errV2 := cls.Classify(ctx, "transient error query", false)
	if !errV1.FellOpen || !errV2.FellOpen || calls.Load() != 7 {
		t.Fatalf("expected fail-open errors not to be cached, got calls=%d errV1=%+v errV2=%+v", calls.Load(), errV1, errV2)
	}
}

func TestHTTPIntentClassifier_ThreeProtocolsAutoDetectAndThinkStripping(t *testing.T) {
	ctx := context.Background()

	t.Run("openai_completions_with_think_tags", func(t *testing.T) {
		var gotPath, gotAuth string
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			gotPath = r.URL.Path
			gotAuth = r.Header.Get("Authorization")
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{
				"choices": []map[string]any{
					{
						"message": map[string]any{
							"content": "<think>\nInner reasoning: maybe {\"intent\":\"ignore\",\"confidence\":0.99}\n<think>nested</think>\n</think>\n```json\n{\"intent\":\"code_fix\",\"confidence\":0.93,\"reason\":\"patch bug\",\"evidence_status\":\"sufficient\",\"target_repo_hint\":\"core\"}\n```",
						},
					},
				},
			})
		}))
		defer srv.Close()

		t.Setenv("TEST_CLS_OPENAI_KEY", "sk-test-openai")
		cls := NewHTTPIntentClassifier(config.IntentClassifierConfig{
			Enabled:   true,
			Protocol:  config.ClassifierProtocolOpenAICompletions,
			BaseURL:   srv.URL + "/v1",
			APIKeyEnv: "TEST_CLS_OPENAI_KEY",
			Model:     "gpt-4o-mini",
			CacheTTL:  "off",
		})
		v := cls.Classify(ctx, "please fix null check in core", false)
		if gotPath != "/v1/chat/completions" || gotAuth != "Bearer sk-test-openai" {
			t.Fatalf("unexpected openai-completions request path=%q auth=%q", gotPath, gotAuth)
		}
		if v.FellOpen || v.Intent != guard.IntentCodeFix || v.TargetRepoHint != "core" {
			t.Fatalf("expected code_fix after stripping <think> decoy JSON, got %+v", v)
		}
	})

	t.Run("openai_responses_autodetect_and_orphan_think", func(t *testing.T) {
		var (
			gotPath string
			gotBody map[string]any
		)
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			gotPath = r.URL.Path
			_ = json.NewDecoder(r.Body).Decode(&gotBody)
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{
				"output": []map[string]any{
					{
						"type": "message",
						"content": []map[string]any{
							{
								"type": "output_text",
								"text": "decoy {\"intent\":\"ignore\"} </think> {\"intent\":\"decision\",\"confidence\":0.89,\"reason\":\"needs sign-off\",\"evidence_status\":\"sufficient\"}",
							},
						},
					},
				},
			})
		}))
		defer srv.Close()

		// Auto-detect responses protocol from BaseURL ending in /responses.
		cls := NewHTTPIntentClassifier(config.IntentClassifierConfig{
			Enabled:  true,
			Protocol: config.ClassifierProtocolAuto,
			BaseURL:  srv.URL + "/v1/responses",
			Model:    "gpt-4.1-mini",
			CacheTTL: "off",
		})
		v := cls.Classify(ctx, "approve prod deploy?", false)
		if gotPath != "/v1/responses" {
			t.Fatalf("expected /v1/responses path, got %q", gotPath)
		}
		if gotBody["instructions"] == "" || gotBody["input"] == "" {
			t.Fatalf("expected Responses API instructions + input fields, got %#v", gotBody)
		}
		if v.FellOpen || v.Intent != guard.IntentDecision {
			t.Fatalf("expected decision from Responses API + orphan </think> stripping, got %+v", v)
		}
	})

	t.Run("anthropic_messages_autodetect_from_claude_model", func(t *testing.T) {
		var (
			gotPath    string
			gotAPIKey  string
			gotVersion string
			gotBody    map[string]any
		)
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			gotPath = r.URL.Path
			gotAPIKey = r.Header.Get("x-api-key")
			gotVersion = r.Header.Get("anthropic-version")
			_ = json.NewDecoder(r.Body).Decode(&gotBody)
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{
				"id": "msg_1",
				"content": []map[string]any{
					{
						"type": "text",
						"text": "{\"intent\":\"triage\",\"confidence\":0.95,\"reason\":\"502 alert\",\"evidence_status\":\"sufficient\"}<think>trailing unclosed reasoning",
					},
				},
			})
		}))
		defer srv.Close()

		t.Setenv("ANTHROPIC_API_KEY", "sk-ant-test")
		// Protocol omitted -> auto-detect Anthropic Messages from claude-* model!
		cls := NewHTTPIntentClassifier(config.IntentClassifierConfig{
			Enabled:  true,
			BaseURL:  srv.URL,
			Model:    "claude-haiku-4-5",
			CacheTTL: "off",
		})
		v := cls.Classify(ctx, "HTTP 502 on gateway", true)
		if gotPath != "/v1/messages" || gotAPIKey != "sk-ant-test" || gotVersion != "2023-06-01" {
			t.Fatalf("unexpected anthropic request path=%q key=%q ver=%q", gotPath, gotAPIKey, gotVersion)
		}
		if gotBody["system"] == "" || gotBody["max_tokens"] == nil {
			t.Fatalf("expected Anthropic system + max_tokens payload, got %#v", gotBody)
		}
		if v.FellOpen || v.Intent != guard.IntentTriage || v.EvidenceStatus != EvidenceSufficient {
			t.Fatalf("expected triage verdict from Anthropic Messages API, got %+v", v)
		}
	})
}
