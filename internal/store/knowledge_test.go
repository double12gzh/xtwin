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
