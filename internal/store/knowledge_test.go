package store

import (
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"math"
	"testing"
	"time"

	"github.com/double12gzh/xtwin/pkg/errcode"
	"github.com/double12gzh/xtwin/pkg/logger"
)

func TestMigrateKnowledgeIdempotentAndFTS5(t *testing.T) {
	ctx := context.Background()
	st, err := Open(ctx, t.TempDir(), "T", "AUTO", "echo")
	if err != nil {
		t.Fatalf("Open failed: %v", err)
	}
	defer func() { _ = st.Close() }()

	if err := st.migrateKnowledge(ctx); err != nil {
		t.Fatalf("idempotent migrateKnowledge failed: %v", err)
	}

	for _, tbl := range []string{"kb_notes", "kb_notes_fts", "kb_embeddings", "kb_telemetry", "kb_drafts"} {
		var count int
		if err := st.db.QueryRowContext(
			ctx,
			`SELECT COUNT(*) FROM sqlite_master WHERE name = ?`,
			tbl,
		).Scan(&count); err != nil || count == 0 {
			t.Fatalf("expected table %s to exist, count=%d err=%v", tbl, count, err)
		}
	}

	// Verify FTS5 MATCH + bm25 works under CGO_ENABLED=0.
	n1, err := st.UpsertKBNote(ctx, KBNote{
		VaultID:       "default",
		RelPath:       "01-Notes/sqlite-wal.md",
		ContentSHA256: "sha-wal-1",
		FileModTimeNS: 123456789,
		Title:         "SQLite WAL Tuning",
		Folder:        "01-Notes",
		Status:        KBStatusPublished,
		CurationTier:  KBTierPublished,
		TagsJSON:      `["sqlite","wal"]`,
		Summary:       "Single writer busy_timeout guidance",
		WikiLinksJSON: `["01-Notes/outbox"]`,
		BodyPreview:   "Configure SetMaxOpenConns(1) and busy_timeout(5000).",
	}, KBNoteFTSTokens{
		TitleTok:   "sqlite wal tuning",
		TagsTok:    "sqlite wal",
		SummaryTok: "single writer busy_timeout guidance",
		BodyTok:    "configure setmaxopenconns busy_timeout",
	})
	if err != nil {
		t.Fatalf("UpsertKBNote failed: %v", err)
	}
	if n1.ID != KBNoteID("default", "01-Notes/sqlite-wal.md") || len(n1.ID) != 16 {
		t.Fatalf("unexpected KBNoteID: %q", n1.ID)
	}

	var matchedID string
	var bm25Score float64
	if err := st.db.QueryRowContext(
		ctx,
		`SELECT note_id, bm25(kb_notes_fts, 0.0, 0.0, 8.0, 5.0, 4.0, 1.0)
		 FROM kb_notes_fts WHERE vault_id = ? AND kb_notes_fts MATCH ?`,
		"default",
		"sqlite",
	).Scan(&matchedID, &bm25Score); err != nil {
		t.Fatalf("FTS5 MATCH + bm25 query failed: %v", err)
	}
	if matchedID != n1.ID {
		t.Fatalf("expected FTS5 match %q, got %q", n1.ID, matchedID)
	}

	// Updating same note must replace its FTS5 row without duplicating.
	n1Updated, err := st.UpsertKBNote(ctx, KBNote{
		VaultID:       "default",
		RelPath:       "01-Notes/sqlite-wal.md",
		ContentSHA256: "sha-wal-2",
		FileModTimeNS: 223456789,
		Title:         "SQLite WAL Tuning v2",
		Status:        KBStatusDraft,
	}, KBNoteFTSTokens{
		TitleTok: "sqlite wal tuning v2",
		BodyTok:  "updated body token",
	})
	if err != nil {
		t.Fatalf("second UpsertKBNote failed: %v", err)
	}
	if n1Updated.CurationTier != KBTierRawCandidate {
		t.Fatalf("expected omitted curation_tier on draft to default to raw_candidate, got %q", n1Updated.CurationTier)
	}

	var ftsCount int
	if err := st.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM kb_notes_fts WHERE note_id = ?`, n1.ID).Scan(&ftsCount); err != nil {
		t.Fatal(err)
	}
	if ftsCount != 1 {
		t.Fatalf("expected exactly 1 FTS5 row after upsert, got %d", ftsCount)
	}

	got, found, err := st.GetKBNote(ctx, "default", "01-Notes/sqlite-wal.md")
	if err != nil || !found || got.ContentSHA256 != "sha-wal-2" {
		t.Fatalf("GetKBNote mismatch: found=%v err=%v got=%+v", found, err, got)
	}
	gotByID, foundByID, err := st.GetKBNoteByID(ctx, n1.ID)
	if err != nil || !foundByID || gotByID.RelPath != "01-Notes/sqlite-wal.md" {
		t.Fatalf("GetKBNoteByID mismatch: found=%v err=%v got=%+v", foundByID, err, gotByID)
	}

	if err := st.ClearKBNotesFTS(ctx, "default"); err != nil {
		t.Fatalf("ClearKBNotesFTS failed: %v", err)
	}
	if err := st.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM kb_notes_fts WHERE vault_id = 'default'`).Scan(&ftsCount); err != nil {
		t.Fatal(err)
	}
	if ftsCount != 0 {
		t.Fatalf("expected 0 FTS rows after ClearKBNotesFTS, got %d", ftsCount)
	}
}

func TestDeleteMissingKBNotesLargeScaleAndCascade(t *testing.T) {
	ctx := context.Background()
	st, err := Open(ctx, t.TempDir(), "T", "AUTO", "echo")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = st.Close() }()

	// Insert >1050 notes to verify DeleteMissingKBNotes handles >999 SQLite parameter limit safely.
	const totalNotes = 1050
	activePaths := make([]string, 0, totalNotes-10)
	for i := 0; i < totalNotes; i++ {
		rel := fmt.Sprintf("01-Notes/note-%04d.md", i)
		note, err := st.UpsertKBNote(ctx, KBNote{
			VaultID:       "default",
			RelPath:       rel,
			ContentSHA256: fmt.Sprintf("sha-%04d", i),
			Title:         fmt.Sprintf("Note %04d", i),
		}, KBNoteFTSTokens{TitleTok: fmt.Sprintf("note %04d", i)})
		if err != nil {
			t.Fatalf("UpsertKBNote %d failed: %v", i, err)
		}
		if i < 10 {
			if err := st.SaveKBEmbedding(ctx, KBEmbedding{
				NoteID:        note.ID,
				Model:         "text-embedding-3-small",
				ContentSHA256: note.ContentSHA256,
				Dim:           2,
				VectorBlob:    encodeFloat32LE([]float32{0.5, 0.5}),
			}); err != nil {
				t.Fatalf("SaveKBEmbedding %d failed: %v", i, err)
			}
		} else {
			activePaths = append(activePaths, rel)
		}
	}

	deleted, err := st.DeleteMissingKBNotes(ctx, "default", activePaths)
	if err != nil {
		t.Fatalf("DeleteMissingKBNotes failed: %v", err)
	}
	if deleted != 10 {
		t.Fatalf("expected 10 deleted notes, got %d", deleted)
	}

	remaining, err := st.ListKBNotes(ctx, "default")
	if err != nil {
		t.Fatal(err)
	}
	if len(remaining) != totalNotes-10 {
		t.Fatalf("expected %d remaining notes, got %d", totalNotes-10, len(remaining))
	}

	embs, err := st.ListKBEmbeddings(ctx, "default", "text-embedding-3-small")
	if err != nil {
		t.Fatal(err)
	}
	if len(embs) != 0 {
		t.Fatalf("expected embeddings for deleted notes cascaded away, got %d", len(embs))
	}
}

func TestKBEmbeddingsTelemetryAndDrafts(t *testing.T) {
	ctx := logger.WithRequestID(context.Background(), "req-kb-test")
	st, err := Open(ctx, t.TempDir(), "T", "AUTO", "echo")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = st.Close() }()

	note, err := st.UpsertKBNote(ctx, KBNote{
		VaultID:       "v1",
		RelPath:       "01-Notes/embed.md",
		ContentSHA256: "sha-embed-1",
		Title:         "Embed Note",
	}, KBNoteFTSTokens{TitleTok: "embed note"})
	if err != nil {
		t.Fatal(err)
	}

	vec := []float32{0.1, 0.2, 0.3, 0.4}
	if err := st.SaveKBEmbedding(ctx, KBEmbedding{
		NoteID:        note.ID,
		Model:         "m1",
		ContentSHA256: note.ContentSHA256,
		Dim:           4,
		VectorBlob:    encodeFloat32LE(vec),
	}); err != nil {
		t.Fatalf("SaveKBEmbedding failed: %v", err)
	}

	if err := st.SaveKBEmbedding(ctx, KBEmbedding{
		NoteID:        note.ID,
		Model:         "m1",
		ContentSHA256: note.ContentSHA256,
		Dim:           4,
		VectorBlob:    []byte{1, 2, 3},
	}); !errors.Is(err, errcode.ErrParamInvalid) {
		t.Fatalf("expected ErrParamInvalid on blob length mismatch, got %v", err)
	}

	gotEmb, ok, err := st.GetKBEmbedding(ctx, note.ID, "m1")
	if err != nil || !ok || gotEmb.Dim != 4 || len(gotEmb.VectorBlob) != 16 {
		t.Fatalf("GetKBEmbedding failed: ok=%v err=%v emb=%+v", ok, err, gotEmb)
	}
	byHash, okHash, err := st.GetKBEmbeddingByHash(ctx, "sha-embed-1", "m1")
	if err != nil || !okHash || byHash.NoteID != note.ID {
		t.Fatalf("GetKBEmbeddingByHash failed: ok=%v err=%v emb=%+v", okHash, err, byHash)
	}

	// Telemetry supports inject, tool, and search sources without restrictive CHECK failure.
	now := time.Now().UTC()
	if err := st.RecordKBTelemetry(ctx,
		KBTelemetryEntry{VaultID: "v1", RelPath: "01-Notes/embed.md", Score: 0.91, Source: KBTelemetrySourceInject, CreatedAt: now.Add(-48 * time.Hour).Format(time.RFC3339)},
		KBTelemetryEntry{VaultID: "v1", RelPath: "01-Notes/embed.md", Score: 0.85, Source: KBTelemetrySourceSearch, CreatedAt: now.Format(time.RFC3339)},
		KBTelemetryEntry{VaultID: "v1", RelPath: "01-Notes/other.md", Score: 0.72, Source: KBTelemetrySourceTool, CreatedAt: now.Format(time.RFC3339)},
	); err != nil {
		t.Fatalf("RecordKBTelemetry failed: %v", err)
	}

	allCounts, err := st.ListKBTelemetryCounts(ctx, "v1", time.Time{})
	if err != nil {
		t.Fatal(err)
	}
	if allCounts["01-Notes/embed.md"] != 2 || allCounts["01-Notes/other.md"] != 1 {
		t.Fatalf("unexpected telemetry counts: %+v", allCounts)
	}

	recentCounts, err := st.ListKBTelemetryCounts(ctx, "v1", now.Add(-1*time.Hour))
	if err != nil {
		t.Fatal(err)
	}
	if recentCounts["01-Notes/embed.md"] != 1 {
		t.Fatalf("expected 1 recent hit for embed.md, got %+v", recentCounts)
	}

	// Drafts CRUD lifecycle.
	draft, err := st.InsertKBDraft(ctx, KBDraft{
		VaultID:      "v1",
		DraftRelPath: "00-Drafts/new-tip.md",
		OverlapJSON:  `["01-Notes/embed.md"]`,
		CreatedBy:    "agent-1",
	})
	if err != nil {
		t.Fatalf("InsertKBDraft failed: %v", err)
	}
	if draft.Status != KBDraftStatusPendingReview || draft.ID == "" {
		t.Fatalf("unexpected draft defaults: %+v", draft)
	}

	fetched, err := st.GetKBDraft(ctx, draft.ID)
	if err != nil || fetched.DraftRelPath != "00-Drafts/new-tip.md" {
		t.Fatalf("GetKBDraft failed: err=%v draft=%+v", err, fetched)
	}

	updated, err := st.UpdateKBDraft(ctx, draft.ID, KBDraftStatusPromoted, "01-Notes/new-tip.md", "APR-001", "owner-1")
	if err != nil {
		t.Fatalf("UpdateKBDraft failed: %v", err)
	}
	if updated.Status != KBDraftStatusPromoted || updated.TargetRelPath != "01-Notes/new-tip.md" || updated.ApprovalID != "APR-001" || updated.ReviewedBy != "owner-1" {
		t.Fatalf("unexpected updated draft: %+v", updated)
	}

	promotedList, err := st.ListKBDrafts(ctx, "v1", KBDraftStatusPromoted, 10)
	if err != nil || len(promotedList) != 1 || promotedList[0].ID != draft.ID {
		t.Fatalf("ListKBDrafts failed: err=%v list=%+v", err, promotedList)
	}

	if _, err := st.GetKBDraft(ctx, "KBD-missing"); !errors.Is(err, errcode.ErrTaskNotFound) {
		t.Fatalf("expected ErrTaskNotFound for missing draft, got %v", err)
	}
}

func encodeFloat32LE(vec []float32) []byte {
	buf := make([]byte, len(vec)*4)
	for i, v := range vec {
		binary.LittleEndian.PutUint32(buf[i*4:(i+1)*4], math.Float32bits(v))
	}
	return buf
}

func TestSearchKBNotesFTSWeightsAndHardFilters(t *testing.T) {
	ctx := context.Background()
	st, err := Open(ctx, t.TempDir(), "T", "AUTO", "echo")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = st.Close() }()

	// Seed notes testing BM25 column weights and hard filter boundaries.
	seed := []struct {
		note   KBNote
		tokens KBNoteFTSTokens
	}{
		{
			note: KBNote{
				VaultID:       "v1",
				RelPath:       "01-Notes/body-only.md",
				ContentSHA256: "sha-body",
				Title:         "General Ops",
				Status:        KBStatusPublished,
				CurationTier:  KBTierPublished,
			},
			tokens: KBNoteFTSTokens{
				TitleTok: "general ops",
				BodyTok:  "filterauditmarker troubleshoot guide",
			},
		},
		{
			note: KBNote{
				VaultID:       "v1",
				RelPath:       "01-Notes/title-hit.md",
				ContentSHA256: "sha-title",
				Title:         "FilterAuditMarker Runbook",
				Status:        KBStatusPublished,
				CurationTier:  KBTierPublished,
				ValidUntil:    "2026-06-01",
			},
			tokens: KBNoteFTSTokens{
				TitleTok: "filterauditmarker runbook",
				BodyTok:  "steps",
			},
		},
		{
			note: KBNote{
				VaultID:       "v1",
				RelPath:       "01-Notes/curated-draft.md",
				ContentSHA256: "sha-curated",
				Title:         "Curated Checklist",
				Status:        KBStatusDraft,
				CurationTier:  KBTierCurated,
			},
			tokens: KBNoteFTSTokens{
				TitleTok: "curated checklist",
				BodyTok:  "filterauditmarker check",
			},
		},
		{
			note: KBNote{
				VaultID:       "v1",
				RelPath:       "00-Drafts/raw.md",
				ContentSHA256: "sha-raw",
				Title:         "Raw Candidate",
				Status:        KBStatusDraft,
				CurationTier:  KBTierRawCandidate,
			},
			tokens: KBNoteFTSTokens{
				TitleTok: "filterauditmarker raw candidate",
			},
		},
		{
			note: KBNote{
				VaultID:       "v1",
				RelPath:       "99-Archive/archived.md",
				ContentSHA256: "sha-arch",
				Title:         "FilterAuditMarker Archived",
				Status:        KBStatusArchived,
				CurationTier:  KBTierPublished,
			},
			tokens: KBNoteFTSTokens{
				TitleTok: "filterauditmarker archived",
			},
		},
		{
			note: KBNote{
				VaultID:       "v1",
				RelPath:       "99-Archive/superseded.md",
				ContentSHA256: "sha-sup",
				Title:         "FilterAuditMarker Superseded",
				Status:        KBStatusSuperseded,
				CurationTier:  KBTierSuperseded,
			},
			tokens: KBNoteFTSTokens{
				TitleTok: "filterauditmarker superseded",
			},
		},
		{
			note: KBNote{
				VaultID:       "v1",
				RelPath:       "01-Notes/expired.md",
				ContentSHA256: "sha-exp",
				Title:         "FilterAuditMarker Expired",
				Status:        KBStatusPublished,
				CurationTier:  KBTierPublished,
				ValidUntil:    "2026-05-31",
			},
			tokens: KBNoteFTSTokens{
				TitleTok: "filterauditmarker expired",
			},
		},
		{
			note: KBNote{
				VaultID:       "v2",
				RelPath:       "01-Notes/other-vault.md",
				ContentSHA256: "sha-v2",
				Title:         "FilterAuditMarker V2",
				Status:        KBStatusPublished,
				CurationTier:  KBTierPublished,
			},
			tokens: KBNoteFTSTokens{
				TitleTok: "filterauditmarker v2",
			},
		},
	}

	for _, item := range seed {
		if _, err := st.UpsertKBNote(ctx, item.note, item.tokens); err != nil {
			t.Fatalf("seed UpsertKBNote(%s): %v", item.note.RelPath, err)
		}
	}

	// Empty query returns nil cleanly without calling FTS5 MATCH.
	emptyRes, err := st.SearchKBNotesFTS(ctx, "   ", KBSearchFilter{VaultID: "v1"})
	if err != nil || len(emptyRes) != 0 {
		t.Fatalf("expected nil, nil on empty query, got len=%d err=%v", len(emptyRes), err)
	}

	// Default filter on v1 today=2026-06-01: includes title-hit (valid_until == today), body-only, curated-draft;
	// excludes raw, archived, superseded, expired, and v2.
	hits, err := st.SearchKBNotesFTS(ctx, `"filterauditmarker"`, KBSearchFilter{
		VaultID: "v1",
		Today:   "2026-06-01",
		Limit:   10,
	})
	if err != nil {
		t.Fatalf("SearchKBNotesFTS default failed: %v", err)
	}
	if len(hits) != 3 {
		t.Fatalf("expected 3 hits (title-hit, curated-draft, body-only), got %d: %+v", len(hits), hits)
	}
	if hits[0].Note.RelPath != "01-Notes/title-hit.md" {
		t.Fatalf("expected title-hit.md ranked first by weighted bm25, got %q", hits[0].Note.RelPath)
	}
	if hits[0].BM25Score <= hits[2].BM25Score {
		t.Fatalf("expected positive title BM25Score (%f) > body BM25Score (%f)", hits[0].BM25Score, hits[2].BM25Score)
	}

	// Hard filters must run before LIMIT: Limit=1 must return title-hit.md, not archived/superseded/expired.
	limitedHits, err := st.SearchKBNotesFTS(ctx, `"filterauditmarker"`, KBSearchFilter{
		VaultID:              "v1",
		ExcludeCuratedDrafts: true,
		Today:                "2026-06-01",
		Limit:                1,
	})
	if err != nil || len(limitedHits) != 1 || limitedHits[0].Note.RelPath != "01-Notes/title-hit.md" {
		t.Fatalf("expected Limit=1 to return title-hit.md after hard filters, got err=%v hits=%+v", err, limitedHits)
	}

	// ExcludeCuratedDrafts=true drops curated-draft.md as well.
	strictHits, err := st.SearchKBNotesFTS(ctx, `"filterauditmarker"`, KBSearchFilter{
		VaultID:              "v1",
		ExcludeCuratedDrafts: true,
		Today:                "2026-06-01",
		Limit:                10,
	})
	if err != nil || len(strictHits) != 2 {
		t.Fatalf("expected 2 published hits with ExcludeCuratedDrafts=true, got err=%v len=%d", err, len(strictHits))
	}

	// IncludeDrafts=true surfaces raw.md + curated-draft.md while keeping archived/superseded/expired excluded.
	draftHits, err := st.SearchKBNotesFTS(ctx, `"filterauditmarker"`, KBSearchFilter{
		VaultID:       "v1",
		IncludeDrafts: true,
		Today:         "2026-06-01",
		Limit:         10,
	})
	if err != nil || len(draftHits) != 4 {
		t.Fatalf("expected 4 hits with IncludeDrafts=true, got err=%v len=%d", err, len(draftHits))
	}

	// ListEligibleKBNotes enforces identical hard filters.
	eligibleDefault, err := st.ListEligibleKBNotes(ctx, KBSearchFilter{
		VaultID: "v1",
		Today:   "2026-06-01",
	})
	if err != nil || len(eligibleDefault) != 3 {
		t.Fatalf("expected 3 eligible notes on default filter, got err=%v len=%d", err, len(eligibleDefault))
	}
	eligibleStrict, err := st.ListEligibleKBNotes(ctx, KBSearchFilter{
		VaultID:              "v1",
		ExcludeCuratedDrafts: true,
		Today:                "2026-06-01",
	})
	if err != nil || len(eligibleStrict) != 2 {
		t.Fatalf("expected 2 eligible notes with ExcludeCuratedDrafts=true, got err=%v len=%d", err, len(eligibleStrict))
	}
}

func TestSearchKBNotesFTSTagsFilterBeforeLimit(t *testing.T) {
	ctx := context.Background()
	st, err := Open(ctx, t.TempDir(), "T", "AUTO", "echo")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = st.Close() }()

	// Seed 60 high-BM25 notes with ["legacy"] tag matching in title.
	for i := 0; i < 60; i++ {
		if _, err := st.UpsertKBNote(ctx, KBNote{
			VaultID:       "v1",
			RelPath:       fmt.Sprintf("01-Notes/legacy-%03d.md", i),
			ContentSHA256: fmt.Sprintf("sha-legacy-%03d", i),
			Title:         fmt.Sprintf("TagStarveNeedle Legacy %03d", i),
			Status:        KBStatusPublished,
			CurationTier:  KBTierPublished,
			TagsJSON:      `["legacy"]`,
		}, KBNoteFTSTokens{
			TitleTok: fmt.Sprintf("tagstarveneedle legacy %03d", i),
			TagsTok:  "legacy",
		}); err != nil {
			t.Fatalf("UpsertKBNote legacy %d: %v", i, err)
		}
	}

	// Seed 1 note with ["k8s_prod"] tag matching only in body (lower BM25).
	if _, err := st.UpsertKBNote(ctx, KBNote{
		VaultID:       "v1",
		RelPath:       "01-Notes/k8s-target.md",
		ContentSHA256: "sha-k8s-target",
		Title:         "Cluster Ingress Guide",
		Status:        KBStatusPublished,
		CurationTier:  KBTierPublished,
		TagsJSON:      `["k8s_prod"]`,
	}, KBNoteFTSTokens{
		TitleTok: "cluster ingress guide",
		TagsTok:  "k8s_prod k8s-prod",
		BodyTok:  "padding words tagstarveneedle deep in body",
	}); err != nil {
		t.Fatalf("UpsertKBNote k8s-target: %v", err)
	}

	// Also ensure invalid JSON in tags_json does not break json_each filter.
	if _, err := st.UpsertKBNote(ctx, KBNote{
		VaultID:       "v1",
		RelPath:       "01-Notes/bad-tags-json.md",
		ContentSHA256: "sha-bad-tags",
		Title:         "TagStarveNeedle Bad Tags",
		Status:        KBStatusPublished,
		CurationTier:  KBTierPublished,
		TagsJSON:      `not-json`,
	}, KBNoteFTSTokens{
		TitleTok: "tagstarveneedle bad tags",
	}); err != nil {
		t.Fatalf("UpsertKBNote bad-tags-json: %v", err)
	}

	// Normalized Tags filter ("K8S-Prod" matches "k8s_prod") must apply before LIMIT 10.
	hits, err := st.SearchKBNotesFTS(ctx, `"tagstarveneedle"`, KBSearchFilter{
		VaultID: "v1",
		Tags:    []string{"K8S-Prod"},
		Limit:   10,
	})
	if err != nil {
		t.Fatalf("SearchKBNotesFTS with Tags failed: %v", err)
	}
	if len(hits) != 1 || hits[0].Note.RelPath != "01-Notes/k8s-target.md" {
		t.Fatalf("expected k8s-target.md via SQL Tags filter before LIMIT, got %+v", hits)
	}

	eligible, err := st.ListEligibleKBNotes(ctx, KBSearchFilter{
		VaultID: "v1",
		Tags:    []string{"k8s-prod"},
	})
	if err != nil {
		t.Fatalf("ListEligibleKBNotes with Tags failed: %v", err)
	}
	if len(eligible) != 1 || eligible[0].RelPath != "01-Notes/k8s-target.md" {
		t.Fatalf("expected 1 eligible k8s-target note, got %+v", eligible)
	}

	// Whitespace-only Tags acts as unfiltered.
	unfiltered, err := st.SearchKBNotesFTS(ctx, `"tagstarveneedle"`, KBSearchFilter{
		VaultID: "v1",
		Tags:    []string{"   "},
		Limit:   5,
	})
	if err != nil || len(unfiltered) != 5 {
		t.Fatalf("expected 5 unfiltered hits when Tags are blank, got len=%d err=%v", len(unfiltered), err)
	}
}

func TestSearchKBNotesFTSTagsJSONTypeAndWhitespaceParity(t *testing.T) {
	ctx := context.Background()
	st, err := Open(ctx, t.TempDir(), "T", "AUTO", "echo")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = st.Close() }()

	cases := []struct {
		relPath  string
		tagsJSON string
	}{
		{"01-Notes/num-mixed.md", `[123, "k8s_prod"]`},
		{"01-Notes/num-only.md", `[502]`},
		{"01-Notes/obj-tags.md", `{"a":"k8s_prod"}`},
		{"01-Notes/scalar-str.md", `"k8s_prod"`},
		{"01-Notes/tab-ws.md", `["\tk8s_prod\n"]`},
		{"01-Notes/cr-ws.md", `["\r  k8s_prod \t"]`},
		{"01-Notes/null-mixed.md", `[null, "k8s_prod"]`},
		{"01-Notes/bad-json.md", `{broken`},
	}

	for i, tc := range cases {
		if _, err := st.UpsertKBNote(ctx, KBNote{
			VaultID:       "v1",
			RelPath:       tc.relPath,
			ContentSHA256: fmt.Sprintf("sha-parity-%d", i),
			Title:         "TagParityNeedle " + tc.relPath,
			Status:        KBStatusPublished,
			CurationTier:  KBTierPublished,
			TagsJSON:      tc.tagsJSON,
		}, KBNoteFTSTokens{
			TitleTok: "tagparityneedle",
		}); err != nil {
			t.Fatalf("UpsertKBNote %s: %v", tc.relPath, err)
		}
	}

	ftsHits, err := st.SearchKBNotesFTS(ctx, `"tagparityneedle"`, KBSearchFilter{
		VaultID: "v1",
		Tags:    []string{"k8s-prod"},
		Limit:   20,
	})
	if err != nil {
		t.Fatalf("SearchKBNotesFTS k8s-prod failed: %v", err)
	}
	gotFTS := make(map[string]bool, len(ftsHits))
	for _, h := range ftsHits {
		gotFTS[h.Note.RelPath] = true
	}

	for _, want := range []string{"01-Notes/num-mixed.md", "01-Notes/tab-ws.md", "01-Notes/cr-ws.md", "01-Notes/null-mixed.md"} {
		if !gotFTS[want] {
			t.Fatalf("expected %q in FTS tag results, got %v", want, gotFTS)
		}
	}
	for _, unwanted := range []string{"01-Notes/num-only.md", "01-Notes/obj-tags.md", "01-Notes/scalar-str.md", "01-Notes/bad-json.md"} {
		if gotFTS[unwanted] {
			t.Fatalf("did not expect %q in FTS tag results, got %v", unwanted, gotFTS)
		}
	}

	// Non-string JSON elements ([502], [123, "k8s_prod"]) must NOT match string tag queries "502" or "123".
	for _, numTag := range []string{"502", "123"} {
		numHits, err := st.SearchKBNotesFTS(ctx, `"tagparityneedle"`, KBSearchFilter{
			VaultID: "v1",
			Tags:    []string{numTag},
			Limit:   20,
		})
		if err != nil {
			t.Fatalf("SearchKBNotesFTS %s failed: %v", numTag, err)
		}
		if len(numHits) != 0 {
			t.Fatalf("expected 0 hits for numeric-only JSON tag %q, got %+v", numTag, numHits)
		}
	}

	eligible, err := st.ListEligibleKBNotes(ctx, KBSearchFilter{
		VaultID: "v1",
		Tags:    []string{"k8s-prod"},
	})
	if err != nil {
		t.Fatalf("ListEligibleKBNotes k8s-prod failed: %v", err)
	}
	if len(eligible) != len(ftsHits) {
		t.Fatalf("expected ListEligibleKBNotes count (%d) to match SearchKBNotesFTS (%d)", len(eligible), len(ftsHits))
	}
}
