package knowledge

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/double12gzh/xtwin/internal/config"
	"github.com/double12gzh/xtwin/internal/kernel/guard"
	"github.com/double12gzh/xtwin/internal/store"
	"github.com/double12gzh/xtwin/pkg/errcode"
	"github.com/double12gzh/xtwin/pkg/logger"
)

type kbRetrievalConformanceSuite struct {
	Version              string                   `json:"version"`
	Suite                string                   `json:"suite"`
	TokenizerCases       []tokenizerConformance   `json:"tokenizer_cases"`
	SearchCases          []searchConformance      `json:"search_cases"`
	FailOpenCases        []failOpenConformance    `json:"fail_open_cases"`
	FrontmatterWikiCases []frontmatterWikiConform `json:"frontmatter_wikilink_cases"`
	UnicodeSanitizeCases []unicodeSanitizeConform `json:"unicode_sanitization_cases"`
}

type tokenizerConformance struct {
	Name                string   `json:"name"`
	Input               string   `json:"input"`
	ExpectTokensInclude []string `json:"expect_tokens_include"`
	ExpectTokensExclude []string `json:"expect_tokens_exclude"`
	ExpectFTS5Empty     *bool    `json:"expect_fts5_query_empty"`
	ExpectFTS5Contains  []string `json:"expect_fts5_contains"`
}

type searchConformance struct {
	Name                 string            `json:"name"`
	Query                string            `json:"query"`
	TopK                 int               `json:"top_k"`
	Tags                 []string          `json:"tags"`
	Today                string            `json:"today"`
	IncludeDrafts        bool              `json:"include_drafts"`
	ExcludeCuratedDrafts bool              `json:"exclude_curated_drafts"`
	ExpectErrorCode      int               `json:"expect_error_code"`
	ExpectTopRelPath     string            `json:"expect_top_rel_path"`
	ExpectDeepLinkPrefix string            `json:"expect_deep_link_prefix"`
	ExpectRelInclude     []string          `json:"expect_rel_paths_include"`
	ExpectRelExclude     []string          `json:"expect_rel_paths_exclude"`
	ExpectDraftBannerFor map[string]string `json:"expect_draft_banner_for"`
}

type failOpenConformance struct {
	Name                 string `json:"name"`
	Mode                 string `json:"mode"`
	Query                string `json:"query"`
	ExpectTopRelPath     string `json:"expect_top_rel_path"`
	ExpectVectorUsed     bool   `json:"expect_vector_used"`
	ExpectVectorFallback bool   `json:"expect_vector_fallback"`
}

type frontmatterWikiConform struct {
	Name                   string         `json:"name"`
	Markdown               string         `json:"markdown"`
	SetFields              map[string]any `json:"set_fields"`
	RewriteOld             string         `json:"rewrite_old"`
	RewriteNew             string         `json:"rewrite_new"`
	ExpectExtractedTargets []string       `json:"expect_extracted_targets"`
	ExpectOutputContains   []string       `json:"expect_output_contains"`
}

type unicodeSanitizeConform struct {
	Name                string   `json:"name"`
	Query               string   `json:"query"`
	Markdown            string   `json:"markdown"`
	ExpectRelPath       string   `json:"expect_rel_path"`
	ExpectCleanContains []string `json:"expect_clean_contains"`
	ExpectCleanExcludes []string `json:"expect_clean_excludes"`
}

func TestKBRetrievalConformance(t *testing.T) {
	raw, err := os.ReadFile(filepath.Join("..", "..", "conformance", "kb_retrieval_cases.json"))
	if err != nil {
		t.Fatalf("read conformance fixture: %v", err)
	}
	var suite kbRetrievalConformanceSuite
	if err := json.Unmarshal(raw, &suite); err != nil {
		t.Fatalf("parse conformance fixture: %v", err)
	}
	if suite.Version != "1" || suite.Suite != "kb_retrieval" {
		t.Fatalf("unexpected suite header: version=%q suite=%q", suite.Version, suite.Suite)
	}

	for _, tc := range suite.TokenizerCases {
		t.Run("tokenizer/"+tc.Name, func(t *testing.T) {
			tokens := strings.Fields(Tokenize(tc.Input))
			for _, want := range tc.ExpectTokensInclude {
				if !slices.Contains(tokens, want) {
					t.Fatalf("Tokenize(%q) missing %q in %v", tc.Input, want, tokens)
				}
			}
			for _, unwanted := range tc.ExpectTokensExclude {
				if slices.Contains(tokens, unwanted) {
					t.Fatalf("Tokenize(%q) unexpectedly included %q in %v", tc.Input, unwanted, tokens)
				}
			}
			ftsQ := BuildFTS5Query(tc.Input)
			if tc.ExpectFTS5Empty != nil {
				if *tc.ExpectFTS5Empty && ftsQ != "" {
					t.Fatalf("expected empty FTS5 query, got %q", ftsQ)
				}
				if !*tc.ExpectFTS5Empty && ftsQ == "" {
					t.Fatal("expected non-empty FTS5 query")
				}
			}
			for _, sub := range tc.ExpectFTS5Contains {
				if !strings.Contains(ftsQ, sub) {
					t.Fatalf("BuildFTS5Query(%q) = %q missing %q", tc.Input, ftsQ, sub)
				}
			}
		})
	}

	ctx := context.Background()
	st, vault, searcher := setupConformanceFixtureStore(ctx, t)
	defer func() { _ = st.Close() }()

	for _, tc := range suite.SearchCases {
		t.Run("search/"+tc.Name, func(t *testing.T) {
			nowFn := func() time.Time { return time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC) }
			if tc.Today != "" {
				parsed, parseErr := time.Parse("2006-01-02", tc.Today)
				if parseErr != nil {
					t.Fatalf("invalid today %q: %v", tc.Today, parseErr)
				}
				nowFn = func() time.Time { return parsed }
			}
			s := NewSearcher(st, WithVaults(vault), WithSearchNow(nowFn))
			res, searchErr := s.Search(ctx, SearchRequest{
				Query:                tc.Query,
				VaultID:              vault.ID(),
				TopK:                 tc.TopK,
				Tags:                 tc.Tags,
				IncludeDrafts:        tc.IncludeDrafts,
				ExcludeCuratedDrafts: tc.ExcludeCuratedDrafts,
			})
			if tc.ExpectErrorCode != 0 {
				var appErr *errcode.ErrCode
				if !errors.As(searchErr, &appErr) || appErr.Code != tc.ExpectErrorCode {
					t.Fatalf("expected error code %d, got %v", tc.ExpectErrorCode, searchErr)
				}
				return
			}
			if searchErr != nil {
				t.Fatalf("Search(%q) failed: %v", tc.Query, searchErr)
			}
			if tc.ExpectTopRelPath != "" {
				if len(res.Hits) == 0 || res.Hits[0].RelPath != tc.ExpectTopRelPath {
					t.Fatalf("expected top hit %q, got %+v", tc.ExpectTopRelPath, res.Hits)
				}
			}
			if tc.ExpectDeepLinkPrefix != "" && len(res.Hits) > 0 {
				if !strings.HasPrefix(res.Hits[0].DeepLink, tc.ExpectDeepLinkPrefix) {
					t.Fatalf("expected deep_link prefix %q, got %q", tc.ExpectDeepLinkPrefix, res.Hits[0].DeepLink)
				}
			}
			hitMap := make(map[string]SearchHit, len(res.Hits))
			for _, h := range res.Hits {
				hitMap[h.RelPath] = h
			}
			for _, wantPath := range tc.ExpectRelInclude {
				if _, ok := hitMap[wantPath]; !ok {
					t.Fatalf("expected %q in hits %+v", wantPath, res.Hits)
				}
			}
			for _, excludedPath := range tc.ExpectRelExclude {
				if _, ok := hitMap[excludedPath]; ok {
					t.Fatalf("did not expect %q in hits %+v", excludedPath, res.Hits)
				}
			}
			for relPath, wantBanner := range tc.ExpectDraftBannerFor {
				h, ok := hitMap[relPath]
				if !ok {
					t.Fatalf("missing hit %q for draft_banner check", relPath)
				}
				if h.DraftBanner != wantBanner {
					t.Fatalf("draft_banner for %q = %q, want %q", relPath, h.DraftBanner, wantBanner)
				}
			}
		})
	}

	// Seed one cached embedding so Fail-Open Searcher exercises the HTTP /v1/embeddings failure path.
	etcdNote, ok, err := st.GetKBNote(ctx, vault.ID(), "01-Notes/etcd-quorum.md")
	if err != nil || !ok {
		t.Fatalf("GetKBNote etcd-quorum failed: ok=%v err=%v", ok, err)
	}
	if err := st.SaveKBEmbedding(ctx, store.KBEmbedding{
		NoteID:        etcdNote.ID,
		Model:         "failopen-model",
		ContentSHA256: etcdNote.ContentSHA256,
		Dim:           4,
		VectorBlob:    EncodeFloat32LE([]float32{0.5, 0.5, 0.5, 0.5}),
	}); err != nil {
		t.Fatal(err)
	}

	for _, tc := range suite.FailOpenCases {
		t.Run("fail_open/"+tc.Name, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch tc.Mode {
				case "http_500":
					w.WriteHeader(http.StatusInternalServerError)
					_, _ = w.Write([]byte(`{"error":"server error"}`))
				case "malformed_json":
					w.WriteHeader(http.StatusOK)
					_, _ = w.Write([]byte(`{broken`))
				case "timeout":
					select {
					case <-time.After(350 * time.Millisecond):
						w.WriteHeader(http.StatusOK)
					case <-r.Context().Done():
					}
				default:
					w.WriteHeader(http.StatusBadRequest)
				}
			}))
			defer srv.Close()

			emb := NewEmbedder(config.EmbeddingConfig{
				Enabled: true,
				BaseURL: srv.URL + "/v1",
				Model:   "failopen-model",
				Timeout: "100ms",
			}, st)
			s := NewSearcher(st, WithVaults(vault), WithEmbedderClient(emb), WithSearchNow(searcher.nowFn))
			res, searchErr := s.Search(ctx, SearchRequest{
				Query:   tc.Query,
				VaultID: vault.ID(),
				TopK:    5,
			})
			if searchErr != nil {
				t.Fatalf("Fail-Open search returned error: %v", searchErr)
			}
			if res.VectorUsed != tc.ExpectVectorUsed || res.VectorFallback != tc.ExpectVectorFallback {
				t.Fatalf("unexpected vector flags: used=%v fallback=%v", res.VectorUsed, res.VectorFallback)
			}
			if len(res.Hits) == 0 || res.Hits[0].RelPath != tc.ExpectTopRelPath {
				t.Fatalf("expected lexical fallback top hit %q, got %+v", tc.ExpectTopRelPath, res.Hits)
			}
		})
	}

	for _, tc := range suite.FrontmatterWikiCases {
		t.Run("frontmatter_wikilink/"+tc.Name, func(t *testing.T) {
			targets := ExtractWikiLinkTargets(tc.Markdown)
			for _, wantTarget := range tc.ExpectExtractedTargets {
				if !slices.Contains(targets, wantTarget) {
					t.Fatalf("expected wikilink target %q in %v", wantTarget, targets)
				}
			}
			updatedBytes, err := UpdateFrontmatter([]byte(tc.Markdown), tc.SetFields)
			if err != nil {
				t.Fatalf("UpdateFrontmatter failed: %v", err)
			}
			rewritten, changed := RewriteWikiLinks(string(updatedBytes), tc.RewriteOld, tc.RewriteNew)
			if !changed {
				t.Fatal("expected RewriteWikiLinks to modify body")
			}
			for _, wantSub := range tc.ExpectOutputContains {
				if !strings.Contains(rewritten, wantSub) {
					t.Fatalf("expected output to contain %q, got:\n%s", wantSub, rewritten)
				}
			}
		})
	}

	retriever := NewPreDispatchRetriever(searcher, st)
	for _, tc := range suite.UnicodeSanitizeCases {
		t.Run("unicode_sanitization/"+tc.Name, func(t *testing.T) {
			doc, parseErr := ParseDocument([]byte(tc.Markdown))
			if parseErr != nil {
				t.Fatalf("ParseDocument failed: %v", parseErr)
			}
			rendered, renderErr := doc.Render()
			if renderErr != nil {
				t.Fatalf("Render failed: %v", renderErr)
			}
			res, searchErr := searcher.Search(ctx, SearchRequest{
				Query:   tc.Query,
				VaultID: vault.ID(),
				TopK:    5,
			})
			if searchErr != nil {
				t.Fatalf("Search failed: %v", searchErr)
			}
			if len(res.Hits) == 0 || res.Hits[0].RelPath != tc.ExpectRelPath {
				t.Fatalf("expected top hit %q, got %+v", tc.ExpectRelPath, res.Hits)
			}
			dispatched, dispErr := retriever.RetrieveForDispatch(ctx, tc.Query, 3, 2400, true)
			if dispErr != nil {
				t.Fatalf("RetrieveForDispatch failed: %v", dispErr)
			}
			surfaces := []string{
				doc.Frontmatter.Title,
				doc.Frontmatter.Summary,
				doc.Body,
				string(rendered),
				res.Hits[0].Title,
				res.Hits[0].Summary,
				res.Hits[0].Snippet,
				dispatched,
			}
			for _, s := range surfaces {
				if guard.ContainsInvisibleUnicode(s) {
					t.Fatalf("expected all invisible Unicode stripped, got %q", s)
				}
				for _, bad := range tc.ExpectCleanExcludes {
					if strings.Contains(s, bad) {
						t.Fatalf("expected %q stripped from %q", bad, s)
					}
				}
			}
			for _, want := range tc.ExpectCleanContains {
				if !strings.Contains(dispatched, want) {
					t.Fatalf("expected pre-dispatch output to contain %q, got:\n%s", want, dispatched)
				}
			}
		})
	}
}

func setupConformanceFixtureStore(ctx context.Context, t *testing.T) (*store.Store, *LocalVault, *Searcher) {
	t.Helper()
	wsDir := t.TempDir()
	vaultDir := filepath.Join(wsDir, "vault")

	st, err := store.Open(ctx, filepath.Join(wsDir, "data"), "T", "AUTO", "echo")
	if err != nil {
		t.Fatal(err)
	}

	vault, err := NewLocalVault(config.VaultConfig{
		ID:                "ops",
		Mode:              config.VaultModeLocal,
		RootPath:          vaultDir,
		ObsidianVaultName: "OpsVault",
	})
	if err != nil {
		t.Fatal(err)
	}

	fixtures := map[string]string{
		"01-Notes/db-pool-timeout.md": `---
title: 数据库连接池超时排查手册
status: published
curation_tier: published
tags: [mysql, pool]
summary: 处理高并发下数据库连接池获取超时与连接泄漏问题
---

当数据库连接池出现获取超时，检查 max_open_conns 与 idle_timeout。
`,
		"01-Notes/cjk-stopwords.md": `---
title: Kubernetes 容器内存泄漏排查
status: published
curation_tier: published
tags: [k8s, memory]
summary: 容器内存泄漏导致 OOMKilled 定位步骤
---

采集 heap profile 分析容器内存泄漏根因。
`,
		"01-Notes/distributed-lock.md": `---
title: 分布式锁设计规范
status: published
curation_tier: published
tags: [redis, lock]
summary: 基于租约与 fencing token 的锁实现
---

防止脑裂导致锁失效。
`,
		"01-Notes/gateway-errors.md": `---
title: Gateway HTTP-502 & ErrBudgetExceeded Guide
status: published
curation_tier: published
tags: [gateway, sqlite]
summary: Mitigate HTTP-502, ErrBudgetExceeded, and SQLite busy_timeout errors.
---

Check upstream timeouts when HTTP-502 spikes, inspect ErrBudgetExceeded caps, and set busy_timeout(5000).
`,
		"01-Notes/etcd-quorum.md": `---
title: Etcd Quorum Recovery Runbook
status: published
curation_tier: published
tags: [etcd]
summary: Execute ETCD_QUORUM_STEP_1 safely during node loss
---

Run ETCD_QUORUM_STEP_1 to verify member health before snapshot restore.
`,
		"01-Notes/active.md": `---
title: Active FilterAuditMarker Note
status: published
curation_tier: published
valid_until: 2026-06-01
tags: [audit]
summary: Active published guide for FilterAuditMarker
---

FilterAuditMarker published body.
`,
		"01-Notes/curated.md": `---
title: Curated FilterAuditMarker Checklist
status: draft
curation_tier: curated
tags: [curated-tag]
summary: Curated draft checklist for FilterAuditMarker
---

FilterAuditMarker curated draft steps.
`,
		"00-Drafts/raw.md": `---
title: Raw FilterAuditMarker Candidate
status: draft
curation_tier: raw_candidate
tags: [raw]
summary: Raw candidate for FilterAuditMarker
---

FilterAuditMarker raw draft.
`,
		"99-Archive/archived.md": `---
title: Archived FilterAuditMarker Note
status: archived
curation_tier: published
---

FilterAuditMarker archived note.
`,
		"99-Archive/superseded.md": `---
title: Superseded FilterAuditMarker Note
status: superseded
curation_tier: superseded
superseded_by: 01-Notes/active.md
---

FilterAuditMarker superseded note.
`,
		"01-Notes/expired.md": `---
title: Expired FilterAuditMarker Note
status: published
curation_tier: published
valid_until: 2026-05-31
---

FilterAuditMarker expired note.
`,
		"01-Notes/trojan-unicode.md": "---\ntitle: Safe\u200bOps\u202eRunbook\U000E0001\U000E0041\U000E007F\nstatus: published\ncuration_tier: published\ntags: [ops\u200d, sec\uFEFF]\nsummary: TrojanUnicodeAuditMarker\u2060 summary\u2066\u2069\u061C\n---\n\nRun `systemctl status app`\u200E for TrojanUnicodeAuditMarker verification.\n",
	}

	for rel, content := range fixtures {
		abs := filepath.Join(vaultDir, filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(abs), 0o750); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(abs, []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
	}

	syncer := NewSyncer(st)
	if _, err := syncer.SyncVault(ctx, vault, false); err != nil {
		t.Fatalf("SyncVault failed: %v", err)
	}

	searcher := NewSearcher(st, WithVaults(vault), WithSearchNow(func() time.Time {
		return time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)
	}))
	return st, vault, searcher
}

func TestSearcher3WayRRFVectorFusionAndTelemetry(t *testing.T) {
	ctx := logger.WithRequestID(context.Background(), "req-rrf-vector")
	wsDir := t.TempDir()
	vaultDir := filepath.Join(wsDir, "vault")

	st, err := store.Open(ctx, filepath.Join(wsDir, "data"), "T", "AUTO", "echo")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = st.Close() }()

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			Input string `json:"input"`
		}
		_ = json.NewDecoder(r.Body).Decode(&req)
		vec := []float64{0.0, 1.0, 0.0, 0.0}
		if strings.Contains(req.Input, "semantic-only-query") || strings.Contains(req.Input, "Zero Lexical Overlap") {
			vec = []float64{1.0, 0.0, 0.0, 0.0}
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"model": "test-vec-v1",
			"data": []map[string]any{
				{"index": 0, "embedding": vec},
			},
		})
	}))
	defer srv.Close()

	cfg := config.KnowledgeConfig{
		Enabled: true,
		Embedding: config.EmbeddingConfig{
			Enabled: true,
			BaseURL: srv.URL + "/v1",
			Model:   "test-vec-v1",
			Timeout: "2s",
		},
	}

	vault, err := NewLocalVault(config.VaultConfig{
		ID:       "default",
		Mode:     config.VaultModeLocal,
		RootPath: vaultDir,
	})
	if err != nil {
		t.Fatal(err)
	}

	if err := os.MkdirAll(filepath.Join(vaultDir, "01-Notes"), 0o750); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(vaultDir, "01-Notes", "semantic.md"), []byte("---\ntitle: Zero Lexical Overlap\nstatus: published\n---\nPure vector target note.\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(vaultDir, "01-Notes", "other.md"), []byte("---\ntitle: Unrelated Topic\nstatus: published\n---\nDifferent vector direction.\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	syncer := NewConfiguredSyncer(st, cfg)
	stats, err := syncer.SyncVault(ctx, vault, false)
	if err != nil {
		t.Fatalf("NewConfiguredSyncer.SyncVault failed: %v", err)
	}
	if stats.Indexed != 2 {
		t.Fatalf("expected 2 indexed notes, got %+v", stats)
	}

	// Insert a mismatched-dim embedding row on a 3rd note to confirm safe skipping.
	badNote, err := st.UpsertKBNote(ctx, store.KBNote{
		VaultID:       "default",
		RelPath:       "01-Notes/mismatch.md",
		ContentSHA256: "sha-mismatch",
		Title:         "Dim Mismatch",
		Status:        store.KBStatusPublished,
		CurationTier:  store.KBTierPublished,
	}, store.KBNoteFTSTokens{TitleTok: "dim mismatch"})
	if err != nil {
		t.Fatal(err)
	}
	if err := st.SaveKBEmbedding(ctx, store.KBEmbedding{
		NoteID:        badNote.ID,
		Model:         "test-vec-v1",
		ContentSHA256: badNote.ContentSHA256,
		Dim:           2,
		VectorBlob:    EncodeFloat32LE([]float32{1.0, 0.0}),
	}); err != nil {
		t.Fatal(err)
	}

	emb := NewEmbedder(cfg.Embedding, st)
	searcher := NewSearcher(st, WithVaults(vault), WithEmbedderClient(emb))

	// Vector leg surfaces semantic.md even with zero lexical overlap.
	res, err := searcher.Search(ctx, SearchRequest{
		Query:           "semantic-only-query",
		VaultID:         "default",
		TopK:            0, // defaults to 5
		TelemetrySource: store.KBTelemetrySourceTool,
	})
	if err != nil {
		t.Fatalf("vector Search failed: %v", err)
	}
	if !res.VectorUsed || res.VectorFallback {
		t.Fatalf("expected VectorUsed=true and VectorFallback=false, got used=%v fallback=%v", res.VectorUsed, res.VectorFallback)
	}
	if len(res.Hits) != 1 || res.Hits[0].RelPath != "01-Notes/semantic.md" || res.Hits[0].VectorRank != 1 {
		t.Fatalf("expected semantic.md as #1 vector hit, got %+v", res.Hits)
	}

	// Telemetry was recorded synchronously for semantic.md.
	counts, err := st.ListKBTelemetryCounts(ctx, "default", time.Time{})
	if err != nil {
		t.Fatal(err)
	}
	if counts["01-Notes/semantic.md"] != 1 {
		t.Fatalf("expected telemetry count 1 for semantic.md, got %+v", counts)
	}

	// SkipTelemetry=true must not increment telemetry.
	if _, err := searcher.Search(ctx, SearchRequest{
		Query:         "semantic-only-query",
		VaultID:       "default",
		TopK:          100, // capped at 50
		SkipTelemetry: true,
	}); err != nil {
		t.Fatal(err)
	}
	countsAfter, err := st.ListKBTelemetryCounts(ctx, "default", time.Time{})
	if err != nil {
		t.Fatal(err)
	}
	if countsAfter["01-Notes/semantic.md"] != 1 {
		t.Fatalf("expected telemetry count unchanged at 1 with SkipTelemetry=true, got %+v", countsAfter)
	}

	// Punctuation-only query never triggers FTS5 syntax error and writes 0 telemetry rows.
	punctRes, err := searcher.Search(ctx, SearchRequest{
		Query:   "--- / : * ()",
		VaultID: "default",
	})
	if err != nil || len(punctRes.Hits) != 0 {
		t.Fatalf("expected 0 hits and nil error on punctuation-only query, got len=%d err=%v", len(punctRes.Hits), err)
	}
}

func TestSearcherTagsFilterAvoidsFTSLimitStarvation(t *testing.T) {
	ctx := context.Background()
	wsDir := t.TempDir()
	vaultDir := filepath.Join(wsDir, "vault")

	st, err := store.Open(ctx, filepath.Join(wsDir, "data"), "T", "AUTO", "echo")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = st.Close() }()

	vault, err := NewLocalVault(config.VaultConfig{
		ID:       "ops",
		Mode:     config.VaultModeLocal,
		RootPath: vaultDir,
	})
	if err != nil {
		t.Fatal(err)
	}

	if err := os.MkdirAll(filepath.Join(vaultDir, "01-Notes"), 0o750); err != nil {
		t.Fatal(err)
	}

	// 60 untagged/legacy notes matching TagStarveNeedle in title (exceeds candidateLimit=50).
	for i := 0; i < 60; i++ {
		content := fmt.Sprintf("---\ntitle: TagStarveNeedle Legacy %02d\nstatus: published\ntags: [legacy]\n---\n\nLegacy runbook body %02d.\n", i, i)
		p := filepath.Join(vaultDir, "01-Notes", fmt.Sprintf("legacy-%02d.md", i))
		if err := os.WriteFile(p, []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
	}

	// 1 tagged ["k8s"] note whose match is past the 500-rune BodyPreview cutoff.
	padding := strings.Repeat("filler ", 100) // 700 runes
	targetContent := fmt.Sprintf("---\ntitle: Kubernetes Ingress Runbook\nstatus: published\ntags: [k8s]\nsummary: Ingress troubleshooting\n---\n\n%s\nTagStarveNeedle occurs during ingress reload.\n", padding)
	if err := os.WriteFile(filepath.Join(vaultDir, "01-Notes", "k8s-target.md"), []byte(targetContent), 0o600); err != nil {
		t.Fatal(err)
	}

	if _, err := NewSyncer(st).SyncVault(ctx, vault, false); err != nil {
		t.Fatalf("SyncVault failed: %v", err)
	}

	searcher := NewSearcher(st, WithVaults(vault))
	res, err := searcher.Search(ctx, SearchRequest{
		Query:   "TagStarveNeedle",
		VaultID: vault.ID(),
		Tags:    []string{"k8s"},
		TopK:    5,
	})
	if err != nil {
		t.Fatalf("Search failed: %v", err)
	}
	if len(res.Hits) != 1 || res.Hits[0].RelPath != "01-Notes/k8s-target.md" {
		t.Fatalf("expected 01-Notes/k8s-target.md without FTS LIMIT starvation, got %+v", res.Hits)
	}
}

func TestSearcherPathAndFilenameRankingOver2000Notes(t *testing.T) {
	ctx := context.Background()
	wsDir := t.TempDir()
	vaultDir := filepath.Join(wsDir, "vault")

	st, err := store.Open(ctx, filepath.Join(wsDir, "data"), "T", "AUTO", "echo")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = st.Close() }()

	vault, err := NewLocalVault(config.VaultConfig{
		ID:       "ops",
		Mode:     config.VaultModeLocal,
		RootPath: vaultDir,
	})
	if err != nil {
		t.Fatal(err)
	}

	notesDir := filepath.Join(vaultDir, "01-Notes")
	if err := os.MkdirAll(notesDir, 0o750); err != nil {
		t.Fatal(err)
	}

	for i := 0; i < 2000; i++ {
		var content string
		switch i {
		case 777:
			content = "---\ntitle: Gateway HTTP-502 & ErrBudgetExceeded Runbook\nstatus: published\ntags: [gateway]\n---\n\nMitigate HTTP-502 and ErrBudgetExceeded spikes.\n"
		case 1337:
			content = "---\ntitle: 容器内存泄漏诊断\nstatus: published\ntags: [k8s]\n---\n\n分析容器内存泄漏。\n"
		default:
			content = fmt.Sprintf("---\ntitle: Runbook Note %04d\nstatus: published\n---\n\nGeneric operational notes for service %04d.\n", i, i)
		}
		if err := os.WriteFile(filepath.Join(notesDir, fmt.Sprintf("note-%04d.md", i)), []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
	}

	if _, err := NewSyncer(st).SyncVault(ctx, vault, false); err != nil {
		t.Fatalf("SyncVault 2000 notes failed: %v", err)
	}

	searcher := NewSearcher(st, WithVaults(vault))
	for _, tc := range []struct {
		query      string
		wantTopRel string
	}{
		{"notes/note-0777.md", "01-Notes/note-0777.md"},
		{"01-Notes/note-0777.md", "01-Notes/note-0777.md"},
		{"note-0777.md", "01-Notes/note-0777.md"},
		{"HTTP_502", "01-Notes/note-0777.md"},
		{"ErrBudgetExceeded", "01-Notes/note-0777.md"},
		{"如何的在是容器内存泄漏了吗", "01-Notes/note-1337.md"},
	} {
		res, searchErr := searcher.Search(ctx, SearchRequest{
			Query:   tc.query,
			VaultID: vault.ID(),
			TopK:    5,
		})
		if searchErr != nil {
			t.Fatalf("Search(%q) failed: %v", tc.query, searchErr)
		}
		if len(res.Hits) == 0 || res.Hits[0].RelPath != tc.wantTopRel {
			t.Fatalf("Search(%q) top hit = %+v, want %q", tc.query, res.Hits, tc.wantTopRel)
		}
	}
}

func TestSearcherTagsJSONParityAndMixedTagStarvation(t *testing.T) {
	ctx := context.Background()
	wsDir := t.TempDir()
	vaultDir := filepath.Join(wsDir, "vault")

	st, err := store.Open(ctx, filepath.Join(wsDir, "data"), "T", "AUTO", "echo")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = st.Close() }()

	vault, err := NewLocalVault(config.VaultConfig{
		ID:       "ops",
		Mode:     config.VaultModeLocal,
		RootPath: vaultDir,
	})
	if err != nil {
		t.Fatal(err)
	}

	// 60 notes with mixed-type tags_json = [123, "k8s_prod"] matching MixedTagStarve in title.
	for i := 0; i < 60; i++ {
		rel := fmt.Sprintf("01-Notes/mixed-%02d.md", i)
		if _, err := st.UpsertKBNote(ctx, store.KBNote{
			VaultID:       vault.ID(),
			RelPath:       rel,
			ContentSHA256: fmt.Sprintf("sha-mixed-%02d", i),
			Title:         fmt.Sprintf("MixedTagStarve Service %02d", i),
			Status:        store.KBStatusPublished,
			CurationTier:  store.KBTierPublished,
			TagsJSON:      `[123, "k8s_prod"]`,
		}, store.KBNoteFTSTokens{
			TitleTok: Tokenize(fmt.Sprintf("MixedTagStarve Service %02d", i)),
			TagsTok:  Tokenize("k8s_prod"),
		}); err != nil {
			t.Fatal(err)
		}
	}

	// Tricky edge-case notes + clean deep-body target note.
	edgeNotes := []struct {
		rel      string
		tagsJSON string
		title    string
		body     string
	}{
		{"01-Notes/num-only.md", `[502]`, "MixedTagStarve NumOnly", "MixedTagStarve"},
		{"01-Notes/obj-tags.md", `{"a":"k8s_prod"}`, "MixedTagStarve ObjTags", "MixedTagStarve"},
		{"01-Notes/scalar-str.md", `"k8s_prod"`, "MixedTagStarve ScalarStr", "MixedTagStarve"},
		{"01-Notes/tab-ws.md", `["\tk8s_prod\n"]`, "MixedTagStarve TabWS", "MixedTagStarve"},
		{"01-Notes/clean-target.md", `["k8s_prod"]`, "Cluster Guide", strings.Repeat("filler ", 100) + " MixedTagStarve deep body"},
	}
	for i, en := range edgeNotes {
		if _, err := st.UpsertKBNote(ctx, store.KBNote{
			VaultID:       vault.ID(),
			RelPath:       en.rel,
			ContentSHA256: fmt.Sprintf("sha-edge-%d", i),
			Title:         en.title,
			Status:        store.KBStatusPublished,
			CurationTier:  store.KBTierPublished,
			TagsJSON:      en.tagsJSON,
			BodyPreview:   truncateRunes(en.body, 500),
		}, store.KBNoteFTSTokens{
			TitleTok: Tokenize(en.title),
			BodyTok:  Tokenize(en.body),
		}); err != nil {
			t.Fatal(err)
		}
	}

	searcher := NewSearcher(st, WithVaults(vault))

	// SQL/Go parity: TopK=5 must return 5 hits (no 0-hit starvation from mixed-type JSON arrays).
	res, err := searcher.Search(ctx, SearchRequest{
		Query:   "MixedTagStarve",
		VaultID: vault.ID(),
		Tags:    []string{"k8s-prod"},
		TopK:    5,
	})
	if err != nil {
		t.Fatalf("Search MixedTagStarve failed: %v", err)
	}
	if len(res.Hits) != 5 {
		t.Fatalf("expected 5 hits without SQL/Go tag starvation, got %d: %+v", len(res.Hits), res.Hits)
	}

	// Verify SQL and Go agree on every edge-case note.
	fullRes, err := searcher.Search(ctx, SearchRequest{
		Query:   "MixedTagStarve",
		VaultID: vault.ID(),
		Tags:    []string{"k8s-prod"},
		TopK:    50,
	})
	if err != nil {
		t.Fatal(err)
	}
	sqlHits, err := st.SearchKBNotesFTS(ctx, BuildFTS5Query("MixedTagStarve"), store.KBSearchFilter{
		VaultID: vault.ID(),
		Tags:    []string{"k8s-prod"},
		Limit:   100,
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(sqlHits) != 62 {
		t.Fatalf("expected 62 SQL hits (60 mixed + tab-ws + clean-target), got %d", len(sqlHits))
	}
	if len(fullRes.Hits) != 50 {
		t.Fatalf("expected TopK=50 cap from 62 eligible matches, got %d", len(fullRes.Hits))
	}
	for _, h := range fullRes.Hits {
		if h.RelPath == "01-Notes/obj-tags.md" || h.RelPath == "01-Notes/scalar-str.md" || h.RelPath == "01-Notes/num-only.md" {
			t.Fatalf("unexpected non-array/non-string tag match %q", h.RelPath)
		}
	}

	// Verify ["\tk8s_prod\n"] is matched directly.
	tabOnly, err := searcher.Search(ctx, SearchRequest{
		Query:   "TabWS",
		VaultID: vault.ID(),
		Tags:    []string{"k8s-prod"},
		TopK:    5,
	})
	if err != nil || len(tabOnly.Hits) != 1 || tabOnly.Hits[0].RelPath != "01-Notes/tab-ws.md" {
		t.Fatalf("expected 01-Notes/tab-ws.md to match trimmed \\t/\\n tag, got err=%v hits=%+v", err, tabOnly.Hits)
	}

	// Verify [502] does NOT match string tag "502" in either SQL or Go.
	numRes, err := searcher.Search(ctx, SearchRequest{
		Query:   "MixedTagStarve",
		VaultID: vault.ID(),
		Tags:    []string{"502"},
		TopK:    5,
	})
	if err != nil || len(numRes.Hits) != 0 {
		t.Fatalf("expected 0 hits for numeric-only JSON tag [502], got err=%v hits=%+v", err, numRes.Hits)
	}
}

func TestSearcherExactPathDominanceAndSentencePunctuation(t *testing.T) {
	ctx := context.Background()
	wsDir := t.TempDir()
	vaultDir := filepath.Join(wsDir, "vault")

	st, err := store.Open(ctx, filepath.Join(wsDir, "data"), "T", "AUTO", "echo")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = st.Close() }()

	vault, err := NewLocalVault(config.VaultConfig{
		ID:       "ops",
		Mode:     config.VaultModeLocal,
		RootPath: vaultDir,
	})
	if err != nil {
		t.Fatal(err)
	}

	files := map[string]string{
		"a/b/c.md":                   "---\ntitle: C\nstatus: published\n---\nMinimal note.\n",
		"x/a/b/c.md":                 "---\ntitle: Service C\nstatus: published\n---\nService C operations in x a b c.\n",
		"x/b/c.md":                   "---\ntitle: Backup C\nstatus: published\n---\nBackup C operations in x b c.\n",
		"01-Notes/markdown-guide.md": "---\ntitle: How md rendering works\nstatus: published\n---\nRender md guides cleanly.\n",
		"01-Notes/note-0777.md":      "---\ntitle: Gateway Runbook\nstatus: published\n---\nGateway timeout recovery.\n",
	}
	for rel, content := range files {
		abs := filepath.Join(vaultDir, filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(abs), 0o750); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(abs, []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
	}

	if _, err := NewSyncer(st).SyncVault(ctx, vault, false); err != nil {
		t.Fatalf("SyncVault failed: %v", err)
	}

	searcher := NewSearcher(st, WithVaults(vault))

	// Exact full path "a/b/c.md" must beat partial suffix "x/a/b/c.md" and "x/b/c.md".
	pathRes, err := searcher.Search(ctx, SearchRequest{
		Query:   "a/b/c.md",
		VaultID: vault.ID(),
		TopK:    5,
	})
	if err != nil {
		t.Fatalf("Search a/b/c.md failed: %v", err)
	}
	if len(pathRes.Hits) < 3 || pathRes.Hits[0].RelPath != "a/b/c.md" {
		t.Fatalf("expected a/b/c.md ranked #1 over x/a/b/c.md and x/b/c.md, got %+v", pathRes.Hits)
	}
	if pathRes.Hits[0].Score <= pathRes.Hits[1].Score {
		t.Fatalf("expected a/b/c.md score (%f) strictly greater than %s (%f)", pathRes.Hits[0].Score, pathRes.Hits[1].RelPath, pathRes.Hits[1].Score)
	}

	// Trailing sentence period in "See notes/note-0777.md." must rank note-0777.md #1 over markdown-guide.md.
	punctRes, err := searcher.Search(ctx, SearchRequest{
		Query:   "See notes/note-0777.md.",
		VaultID: vault.ID(),
		TopK:    5,
	})
	if err != nil {
		t.Fatalf("Search trailing period failed: %v", err)
	}
	if len(punctRes.Hits) == 0 || punctRes.Hits[0].RelPath != "01-Notes/note-0777.md" {
		t.Fatalf("expected 01-Notes/note-0777.md #1 for \"See notes/note-0777.md.\", got %+v", punctRes.Hits)
	}
}

func TestExactBonusRRFCalibrationVsDenseVectorAndFTS(t *testing.T) {
	// Curve invariant: strictly < 0.015 and strictly monotonic without flat saturation.
	prev := exactScoreBonus(0)
	if prev != 0 {
		t.Fatalf("expected 0 bonus for 0 exactScore, got %f", prev)
	}
	for _, x := range []float64{1, 10, 25, 28.25, 28.75, 100, 10000} {
		b := exactScoreBonus(x)
		if b >= 0.015 {
			t.Fatalf("exactScoreBonus(%f) = %f must stay strictly < 0.015", x, b)
		}
		if b <= prev {
			t.Fatalf("exactScoreBonus(%f) = %f must be strictly > previous %f", x, b, prev)
		}
		prev = b
	}

	// End-to-end RRF calibration: FTSRank=1 + VectorRank=1 (auth-deep.md) must beat
	// a keyword-only stub (stub-noise.md, VectorRank=0, ExactRank=1 only).
	ctx := context.Background()
	wsDir := t.TempDir()
	vaultDir := filepath.Join(wsDir, "vault")

	st, err := store.Open(ctx, filepath.Join(wsDir, "data"), "T", "AUTO", "echo")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = st.Close() }()

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			Input string `json:"input"`
		}
		_ = json.NewDecoder(r.Body).Decode(&req)
		vec := []float64{0.0, 1.0, 0.0, 0.0}
		if strings.Contains(req.Input, "HTTP-502 gateway timeout") || strings.Contains(req.Input, "Deep Upstream Gateway") {
			vec = []float64{1.0, 0.0, 0.0, 0.0}
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"model": "test-vec-v1",
			"data": []map[string]any{
				{"index": 0, "embedding": vec},
			},
		})
	}))
	defer srv.Close()

	vault, err := NewLocalVault(config.VaultConfig{
		ID:       "ops",
		Mode:     config.VaultModeLocal,
		RootPath: vaultDir,
	})
	if err != nil {
		t.Fatal(err)
	}

	authNote, err := st.UpsertKBNote(ctx, store.KBNote{
		VaultID:       vault.ID(),
		RelPath:       "01-Notes/auth-deep.md",
		ContentSHA256: "sha-auth-deep",
		Title:         "Deep Upstream Gateway Diagnostics",
		Status:        store.KBStatusPublished,
		CurationTier:  store.KBTierPublished,
		BodyPreview:   "Upstream troubleshooting background.",
	}, store.KBNoteFTSTokens{
		TitleTok: Tokenize("Deep Upstream Gateway Diagnostics"),
		BodyTok:  Tokenize("HTTP-502 gateway timeout root cause remediation"),
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := st.SaveKBEmbedding(ctx, store.KBEmbedding{
		NoteID:        authNote.ID,
		Model:         "test-vec-v1",
		ContentSHA256: authNote.ContentSHA256,
		Dim:           4,
		VectorBlob:    EncodeFloat32LE([]float32{1.0, 0.0, 0.0, 0.0}),
	}); err != nil {
		t.Fatal(err)
	}

	// Keyword-only stub: strong exact match in title/tags/summary, no vector hit, not in FTS query match.
	stubNote, err := st.UpsertKBNote(ctx, store.KBNote{
		VaultID:       vault.ID(),
		RelPath:       "01-Notes/stub-noise.md",
		ContentSHA256: "sha-stub-noise",
		Title:         "HTTP-502 gateway timeout",
		Status:        store.KBStatusPublished,
		CurationTier:  store.KBTierPublished,
		TagsJSON:      `["http_502","gateway","timeout"]`,
		Summary:       "HTTP-502 gateway timeout stub",
		BodyPreview:   "HTTP-502 gateway timeout stub",
	}, store.KBNoteFTSTokens{
		TitleTok: "unrelated-placeholder",
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := st.SaveKBEmbedding(ctx, store.KBEmbedding{
		NoteID:        stubNote.ID,
		Model:         "test-vec-v1",
		ContentSHA256: stubNote.ContentSHA256,
		Dim:           4,
		VectorBlob:    EncodeFloat32LE([]float32{0.0, 1.0, 0.0, 0.0}),
	}); err != nil {
		t.Fatal(err)
	}

	emb := NewEmbedder(config.EmbeddingConfig{
		Enabled: true,
		BaseURL: srv.URL + "/v1",
		Model:   "test-vec-v1",
		Timeout: "2s",
	}, st)
	searcher := NewSearcher(st, WithVaults(vault), WithEmbedderClient(emb))

	res, err := searcher.Search(ctx, SearchRequest{
		Query:   "HTTP-502 gateway timeout",
		VaultID: vault.ID(),
		TopK:    5,
	})
	if err != nil {
		t.Fatalf("Search failed: %v", err)
	}
	if len(res.Hits) < 2 {
		t.Fatalf("expected 2 hits, got %+v", res.Hits)
	}
	if res.Hits[0].RelPath != "01-Notes/auth-deep.md" {
		t.Fatalf("expected FTSRank=1+VectorRank=1 auth-deep.md to beat ExactRank=1-only stub-noise.md, got %+v", res.Hits)
	}
}

func TestSearcherAdversarialPathMarginAndCJKPunctuation(t *testing.T) {
	ctx := context.Background()
	wsDir := t.TempDir()
	vaultDir := filepath.Join(wsDir, "vault")

	st, err := store.Open(ctx, filepath.Join(wsDir, "data"), "T", "AUTO", "echo")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = st.Close() }()

	vault, err := NewLocalVault(config.VaultConfig{
		ID:       "ops",
		Mode:     config.VaultModeLocal,
		RootPath: vaultDir,
	})
	if err != nil {
		t.Fatal(err)
	}

	files := map[string]string{
		"a/b/c.md":              "---\ntitle: Overview\nstatus: published\n---\nArchitecture overview document.\n",
		"x/a/b/c.md":            "---\ntitle: Service C\nstatus: published\n---\nService C operations in x a b.\n",
		"x/b/c.md":              "---\ntitle: a b c\nstatus: published\ntags: [a, b, c]\n---\na b c runbook.\n",
		"01-Notes/note-0777.md": "---\ntitle: Gateway Runbook\nstatus: published\n---\nGateway timeout recovery.\n",
		"01-Notes/other.md":     "---\ntitle: 请看 notes 指南\nstatus: published\nsummary: 请看 notes 指南\n---\n请看 notes 指南说明。\n",
	}
	for rel, content := range files {
		abs := filepath.Join(vaultDir, filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(abs), 0o750); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(abs, []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
	}

	if _, err := NewSyncer(st).SyncVault(ctx, vault, false); err != nil {
		t.Fatalf("SyncVault failed: %v", err)
	}

	searcher := NewSearcher(st, WithVaults(vault))

	// Adversarial path exactness: exact full path a/b/c.md has FTSRank=0 while x/b/c.md has FTSRank=1 + high exactScore.
	// Full-path match must rank #1, slash suffix x/a/b/c.md #2, and wrong-directory stem match x/b/c.md #3.
	pathRes, err := searcher.Search(ctx, SearchRequest{
		Query:   "a/b/c.md",
		VaultID: vault.ID(),
		TopK:    5,
	})
	if err != nil {
		t.Fatalf("Search a/b/c.md failed: %v", err)
	}
	if len(pathRes.Hits) < 3 {
		t.Fatalf("expected at least 3 hits for a/b/c.md, got %+v", pathRes.Hits)
	}
	if pathRes.Hits[0].RelPath != "a/b/c.md" || pathRes.Hits[1].RelPath != "x/a/b/c.md" || pathRes.Hits[2].RelPath != "x/b/c.md" {
		t.Fatalf("expected order [a/b/c.md, x/a/b/c.md, x/b/c.md], got %+v", pathRes.Hits)
	}
	if pathRes.Hits[0].FTSRank != 0 {
		t.Fatalf("expected test precondition a/b/c.md FTSRank=0, got %d", pathRes.Hits[0].FTSRank)
	}
	if pathRes.Hits[0].Score <= pathRes.Hits[1].Score || pathRes.Hits[1].Score <= pathRes.Hits[2].Score {
		t.Fatalf("expected strictly descending scores, got %.5f, %.5f, %.5f", pathRes.Hits[0].Score, pathRes.Hits[1].Score, pathRes.Hits[2].Score)
	}

	// CJK / Unicode sentence punctuation queries must preserve path bonus and rank 01-Notes/note-0777.md #1.
	for _, query := range []string{
		"请看 notes/note-0777.md。",
		"请看 (notes/note-0777.md）",
		"note-0777.md。",
	} {
		res, searchErr := searcher.Search(ctx, SearchRequest{
			Query:   query,
			VaultID: vault.ID(),
			TopK:    5,
		})
		if searchErr != nil {
			t.Fatalf("Search(%q) failed: %v", query, searchErr)
		}
		if len(res.Hits) == 0 || res.Hits[0].RelPath != "01-Notes/note-0777.md" {
			t.Fatalf("Search(%q) expected 01-Notes/note-0777.md #1, got %+v", query, res.Hits)
		}
	}
}

func TestSearcherExactPathNotEvictedByHighScoreNoiseLimit(t *testing.T) {
	ctx := context.Background()
	wsDir := t.TempDir()
	vaultDir := filepath.Join(wsDir, "vault")

	st, err := store.Open(ctx, filepath.Join(wsDir, "data"), "T", "AUTO", "echo")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = st.Close() }()

	vault, err := NewLocalVault(config.VaultConfig{
		ID:       "ops",
		Mode:     config.VaultModeLocal,
		RootPath: vaultDir,
	})
	if err != nil {
		t.Fatal(err)
	}

	writeVaultFile := func(rel, content string) {
		t.Helper()
		abs := filepath.Join(vaultDir, filepath.FromSlash(rel))
		if mkErr := os.MkdirAll(filepath.Dir(abs), 0o750); mkErr != nil {
			t.Fatal(mkErr)
		}
		if wrErr := os.WriteFile(abs, []byte(content), 0o600); wrErr != nil {
			t.Fatal(wrErr)
		}
	}

	writeVaultFile("a/b/c.md", "---\ntitle: Overview\nstatus: published\n---\n\nArchitecture overview document.\n")
	noiseContent := "---\ntitle: a b c\nstatus: published\ntags: [a, b, c]\nsummary: a b c\n---\n\na b c reference.\n"
	for i := 0; i < 60; i++ {
		rel := fmt.Sprintf("noise/doc-%02d.md", i)
		writeVaultFile(rel, noiseContent)
	}

	if _, err := NewSyncer(st).SyncVault(ctx, vault, false); err != nil {
		t.Fatalf("SyncVault failed: %v", err)
	}

	searcher := NewSearcher(st, WithVaults(vault))
	res, err := searcher.Search(ctx, SearchRequest{
		Query:   "a/b/c.md",
		VaultID: vault.ID(),
		TopK:    5,
	})
	if err != nil {
		t.Fatalf("Search failed: %v", err)
	}
	if len(res.Hits) != 5 {
		t.Fatalf("expected 5 hits for TopK=5, got %d: %+v", len(res.Hits), res.Hits)
	}
	if res.Hits[0].RelPath != "a/b/c.md" {
		t.Fatalf("expected a/b/c.md at #1 ahead of 60 high-score noise notes, got %+v", res.Hits)
	}
	if res.Hits[0].FTSRank != 0 {
		t.Fatalf("expected precondition a/b/c.md FTSRank=0, got %d", res.Hits[0].FTSRank)
	}
	if res.Hits[0].ExactRank != 1 {
		t.Fatalf("expected a/b/c.md ExactRank=1, got %d", res.Hits[0].ExactRank)
	}
	if res.Hits[0].Score <= res.Hits[1].Score {
		t.Fatalf("expected a/b/c.md score (%f) > #2 %s (%f)", res.Hits[0].Score, res.Hits[1].RelPath, res.Hits[1].Score)
	}

	// Non-path query ordering remains monotonic with exactScore when pathBonus == 0.
	nonPathRes, err := searcher.Search(ctx, SearchRequest{
		Query:   "a b c",
		VaultID: vault.ID(),
		TopK:    5,
	})
	if err != nil {
		t.Fatalf("non-path Search failed: %v", err)
	}
	if len(nonPathRes.Hits) != 5 || !strings.HasPrefix(nonPathRes.Hits[0].RelPath, "noise/doc-") {
		t.Fatalf("expected noise/doc-* top hits for non-path query \"a b c\", got %+v", nonPathRes.Hits)
	}
}

func TestRunExactLegPreservesPathBonusBeyondLimit(t *testing.T) {
	eligible := map[string]store.KBNote{
		"1": {ID: "1", RelPath: "a/b/c.md", Title: "Overview"},
		"2": {ID: "2", RelPath: "x/a/b/c.md", Title: "Service"},
		"3": {ID: "3", RelPath: "y/b/c.md", Title: "Backup"},
		"4": {ID: "4", RelPath: "noise/01.md", Title: "a b c", Summary: "a b c", BodyPreview: "a b c"},
	}
	parsedTags := map[string][]string{
		"4": {"a", "b", "c"},
	}
	candidates := make(map[string]*rrfCandidate)
	getCandidate := func(note store.KBNote) *rrfCandidate {
		if c, ok := candidates[note.ID]; ok {
			return c
		}
		c := &rrfCandidate{note: note, tags: parsedTags[note.ID]}
		candidates[note.ID] = c
		return c
	}

	runExactLeg("a/b/c.md", eligible, parsedTags, 2, getCandidate)

	if candidates["1"] == nil || candidates["1"].exactRank != 1 || candidates["1"].pathBonus != pathBonusExact {
		t.Fatalf("expected note 1 at exactRank=1 with pathBonusExact, got %+v", candidates["1"])
	}
	if candidates["2"] == nil || candidates["2"].exactRank != 2 || candidates["2"].pathBonus != pathBonusSlash {
		t.Fatalf("expected note 2 at exactRank=2 with pathBonusSlash, got %+v", candidates["2"])
	}
	if candidates["3"] == nil || candidates["3"].exactRank != 0 || candidates["3"].pathBonus != pathBonusStemOnly {
		t.Fatalf("expected note 3 beyond limit to preserve pathBonusStemOnly with exactRank=0, got %+v", candidates["3"])
	}
	if candidates["4"] != nil {
		t.Fatalf("expected pathBonus=0 note 4 beyond limit not to be added, got %+v", candidates["4"])
	}
}

func TestBuildSearchSnippetPrefersBodyPreviewAndSearchHitPreservesSummary(t *testing.T) {
	// 1. Direct fallback priority: BodyPreview > Summary > path.Base(RelPath).
	if got := buildSearchSnippet(store.KBNote{
		RelPath:     "01-Notes/coredns-loop.md",
		Summary:     "Resolve CoreDNS forwarding loop",
		BodyPreview: "Verify\t/etc/resolv.conf\ndoes not point back to cluster DNS.",
	}); got != "Verify /etc/resolv.conf does not point back to cluster DNS." {
		t.Fatalf("expected BodyPreview snippet, got %q", got)
	}
	if got := buildSearchSnippet(store.KBNote{
		RelPath: "01-Notes/summary-only.md",
		Summary: "Summary\nfallback   text",
	}); got != "Summary fallback text" {
		t.Fatalf("expected Summary fallback snippet, got %q", got)
	}
	if got := buildSearchSnippet(store.KBNote{
		RelPath: "01-Notes/empty-note.md",
	}); got != "empty-note.md" {
		t.Fatalf("expected filename fallback snippet, got %q", got)
	}

	// 2. End-to-end Sync + Search preserves SearchHit.Summary while Snippet uses BodyPreview.
	ctx := context.Background()
	wsDir := t.TempDir()
	vaultDir := filepath.Join(wsDir, "vault")

	st, err := store.Open(ctx, filepath.Join(wsDir, "data"), "T", "AUTO", "echo")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = st.Close() }()

	vault, err := NewLocalVault(config.VaultConfig{
		ID:       "ops",
		Mode:     config.VaultModeLocal,
		RootPath: vaultDir,
	})
	if err != nil {
		t.Fatal(err)
	}

	notePath := filepath.Join(vaultDir, "01-Notes", "coredns-loop.md")
	if err := os.MkdirAll(filepath.Dir(notePath), 0o750); err != nil {
		t.Fatal(err)
	}
	noteContent := "---\ntitle: CoreDNSLoopMarker Troubleshooting\nstatus: published\nsummary: Resolve CoreDNS forwarding loop\n---\n\nCoreDNSLoopMarker resolution: verify /etc/resolv.conf does not point back to cluster DNS.\n"
	if err := os.WriteFile(notePath, []byte(noteContent), 0o600); err != nil {
		t.Fatal(err)
	}

	if _, err := NewSyncer(st).SyncVault(ctx, vault, false); err != nil {
		t.Fatalf("SyncVault failed: %v", err)
	}

	res, err := NewSearcher(st, WithVaults(vault)).Search(ctx, SearchRequest{
		Query:   "CoreDNSLoopMarker",
		VaultID: vault.ID(),
		TopK:    5,
	})
	if err != nil {
		t.Fatalf("Search failed: %v", err)
	}
	if len(res.Hits) != 1 {
		t.Fatalf("expected 1 hit, got %+v", res.Hits)
	}
	hit := res.Hits[0]
	if hit.Summary != "Resolve CoreDNS forwarding loop" {
		t.Fatalf("expected SearchHit.Summary preserved, got %q", hit.Summary)
	}
	if !strings.Contains(hit.Snippet, "/etc/resolv.conf") {
		t.Fatalf("expected SearchHit.Snippet to contain body excerpt (/etc/resolv.conf), got %q", hit.Snippet)
	}
}

func TestSearchExtractsFullBodyHitWindowBeyondBodyPreview(t *testing.T) {
	ctx := context.Background()
	st, err := store.Open(ctx, t.TempDir(), "KB", config.GateAuto, "echo")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = st.Close() }()

	vaultDir := t.TempDir()
	vault, err := NewLocalVault(config.VaultConfig{
		ID:       "default",
		Mode:     config.VaultModeLocal,
		RootPath: vaultDir,
	})
	if err != nil {
		t.Fatal(err)
	}

	notePath := filepath.Join(vaultDir, "01-Notes", "deep-runbook.md")
	if err := os.MkdirAll(filepath.Dir(notePath), 0o750); err != nil {
		t.Fatal(err)
	}
	lead := strings.Repeat("Standard architecture overview and general background prose. ", 30) // ~1830 runes (well past 300-rune BodyPreview!)
	targetSection := "DEEP_HIT_ANCHOR: ERR_SHARD_EPOCH_STALE 分片纪元过期 — remediate by running shard-rebalance --epoch-sync."
	tail := strings.Repeat(" Post-incident checklist and verification steps for operators.", 25)
	md := "---\ntitle: Shard Operations Runbook\nstatus: published\nsummary: General shard guide\n---\n\n" + lead + "\n\n" + targetSection + "\n\n" + tail + "\n"
	if err := os.WriteFile(notePath, []byte(md), 0o600); err != nil {
		t.Fatal(err)
	}

	if _, err := NewSyncer(st).SyncVault(ctx, vault, false); err != nil {
		t.Fatalf("SyncVault failed: %v", err)
	}

	// 1. With vault attached: ASCII identifier hit deep in note extracts ±120-rune window with ... markers!
	withVault := NewSearcher(st, WithVaults(vault))
	resID, err := withVault.Search(ctx, SearchRequest{Query: "ERR_SHARD_EPOCH_STALE", TopK: 3})
	if err != nil || len(resID.Hits) != 1 {
		t.Fatalf("expected 1 hit for ERR_SHARD_EPOCH_STALE, got %+v err=%v", resID.Hits, err)
	}
	snipID := resID.Hits[0].Snippet
	if !strings.Contains(snipID, "ERR_SHARD_EPOCH_STALE") || !strings.Contains(snipID, "shard-rebalance --epoch-sync") {
		t.Fatalf("expected deep hit-window snippet around ERR_SHARD_EPOCH_STALE, got %q", snipID)
	}
	if !strings.HasPrefix(snipID, "...") || !strings.HasSuffix(snipID, "...") {
		t.Fatalf("expected clipped hit-window snippet to have leading and trailing ..., got %q", snipID)
	}

	// 2. CJK phrase hit AND natural-sentence CJK query (without spaces) deep in note both extract ±120-rune window!
	resCJK, err := withVault.Search(ctx, SearchRequest{Query: "分片纪元过期", TopK: 3})
	if err != nil || len(resCJK.Hits) != 1 || !strings.Contains(resCJK.Hits[0].Snippet, "分片纪元过期") {
		t.Fatalf("expected CJK deep hit-window snippet, got %+v err=%v", resCJK.Hits, err)
	}
	resCJKSentence, err := withVault.Search(ctx, SearchRequest{Query: "如何解决分片纪元过期线上告警", TopK: 3})
	if err != nil || len(resCJKSentence.Hits) != 1 || !strings.Contains(resCJKSentence.Hits[0].Snippet, "分片纪元过期") {
		t.Fatalf("expected natural CJK sentence query to extract deep hit-window snippet around 分片纪元过期, got %+v err=%v", resCJKSentence.Hits, err)
	}

	// 3. Without vault attached: gracefully falls back to stored BodyPreview without error.
	noVault := NewSearcher(st)
	resFallback, err := noVault.Search(ctx, SearchRequest{Query: "ERR_SHARD_EPOCH_STALE", TopK: 3})
	if err != nil || len(resFallback.Hits) != 1 || !strings.Contains(resFallback.Hits[0].Snippet, "Standard architecture overview") {
		t.Fatalf("expected BodyPreview fallback when vault is nil, got %+v err=%v", resFallback.Hits, err)
	}

	// 4. Concurrent SetVaults + Search must be data-race free under -race!
	for i := 0; i < 8; i++ {
		done := make(chan struct{})
		go func() {
			defer close(done)
			withVault.SetVaults(vault)
		}()
		if _, sErr := withVault.Search(ctx, SearchRequest{Query: "ERR_SHARD_EPOCH_STALE", TopK: 3}); sErr != nil {
			t.Fatal(sErr)
		}
		<-done
	}
}

type countingPresenceKnowledgeStore struct {
	*store.Store
	hasCalls  int
	listCalls int
}

func (c *countingPresenceKnowledgeStore) HasKBEmbeddings(ctx context.Context, vaultID, model string) (bool, error) {
	c.hasCalls++
	return c.Store.HasKBEmbeddings(ctx, vaultID, model)
}

func (c *countingPresenceKnowledgeStore) ListKBEmbeddings(ctx context.Context, vaultID, model string) ([]store.KBEmbedding, error) {
	c.listCalls++
	return c.Store.ListKBEmbeddings(ctx, vaultID, model)
}

func TestSearcherFailOpenSkipsBlobScanBeforeEmbedFailure(t *testing.T) {
	ctx := context.Background()
	wsDir := t.TempDir()
	vaultDir := filepath.Join(wsDir, "vault")

	rawStore, err := store.Open(ctx, filepath.Join(wsDir, "data"), "T", "AUTO", "echo")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = rawStore.Close() }()

	vault, err := NewLocalVault(config.VaultConfig{
		ID:       "default",
		Mode:     config.VaultModeLocal,
		RootPath: vaultDir,
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(vaultDir, "01-Notes"), 0o750); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(vaultDir, "01-Notes", "outage.md"), []byte("---\ntitle: Embedder Outage Runbook\nstatus: published\n---\n\nDiagnose ERR_OUTAGE_FAST_FAIL cleanly.\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := NewSyncer(rawStore).SyncVault(ctx, vault, false); err != nil {
		t.Fatal(err)
	}

	embedCalls := 0
	failSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		embedCalls++
		w.WriteHeader(http.StatusServiceUnavailable)
	}))
	defer failSrv.Close()

	spy := &countingPresenceKnowledgeStore{Store: rawStore}
	emb := NewEmbedder(config.EmbeddingConfig{
		Enabled: true,
		BaseURL: failSrv.URL + "/v1",
		Model:   "fastfail-model",
		Timeout: "200ms",
	}, spy)
	searcher := NewSearcher(spy, WithVaults(vault), WithEmbedderClient(emb))

	// 1. No embeddings cached yet: HasKBEmbeddings short-circuits with zero HTTP calls and zero BLOB scans.
	resEmpty, err := searcher.Search(ctx, SearchRequest{Query: "ERR_OUTAGE_FAST_FAIL", VaultID: "default", TopK: 3})
	if err != nil {
		t.Fatalf("Search on empty embeddings failed: %v", err)
	}
	if resEmpty.VectorUsed || resEmpty.VectorFallback {
		t.Fatalf("expected used=false fallback=false when no embeddings cached, got used=%v fallback=%v", resEmpty.VectorUsed, resEmpty.VectorFallback)
	}
	if spy.hasCalls != 1 || embedCalls != 0 || spy.listCalls != 0 {
		t.Fatalf("expected has=1 embed=0 list=0 on empty cache, got has=%d embed=%d list=%d", spy.hasCalls, embedCalls, spy.listCalls)
	}

	// 2. Seed one cached embedding and trigger embedder failure: EmbedOne fails BEFORE ListKBEmbeddings scans BLOBs.
	note, ok, err := rawStore.GetKBNote(ctx, "default", "01-Notes/outage.md")
	if err != nil || !ok {
		t.Fatalf("GetKBNote failed: ok=%v err=%v", ok, err)
	}
	if err := rawStore.SaveKBEmbedding(ctx, store.KBEmbedding{
		NoteID:        note.ID,
		Model:         "fastfail-model",
		ContentSHA256: note.ContentSHA256,
		Dim:           4,
		VectorBlob:    EncodeFloat32LE([]float32{0.5, 0.5, 0.5, 0.5}),
	}); err != nil {
		t.Fatal(err)
	}

	resFail, err := searcher.Search(ctx, SearchRequest{Query: "ERR_OUTAGE_FAST_FAIL", VaultID: "default", TopK: 3})
	if err != nil {
		t.Fatalf("Fail-open search failed: %v", err)
	}
	if resFail.VectorUsed || !resFail.VectorFallback {
		t.Fatalf("expected used=false fallback=true on embedder outage, got used=%v fallback=%v", resFail.VectorUsed, resFail.VectorFallback)
	}
	if len(resFail.Hits) == 0 || resFail.Hits[0].RelPath != "01-Notes/outage.md" {
		t.Fatalf("expected lexical hit 01-Notes/outage.md during outage, got %+v", resFail.Hits)
	}
	if spy.hasCalls != 2 || embedCalls != 1 || spy.listCalls != 0 {
		t.Fatalf("expected has=2 embed=1 list=0 (skip BLOB scan on outage), got has=%d embed=%d list=%d", spy.hasCalls, embedCalls, spy.listCalls)
	}
}
