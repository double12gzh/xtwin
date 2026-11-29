package knowledge

import (
	"context"
	"encoding/binary"
	"encoding/json"
	"math"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/double12gzh/xtwin/internal/config"
	"github.com/double12gzh/xtwin/internal/store"
	"github.com/double12gzh/xtwin/pkg/logger"
)

func TestResolveEmbedEndpointAndFloat32Helpers(t *testing.T) {
	cases := []struct {
		in   string
		want string
	}{
		{"", "https://api.openai.com/v1/embeddings"},
		{"http://localhost:11434", "http://localhost:11434/v1/embeddings"},
		{"http://127.0.0.1:8080/v1", "http://127.0.0.1:8080/v1/embeddings"},
		{"http://127.0.0.1:8080/v1/", "http://127.0.0.1:8080/v1/embeddings"},
		{"http://127.0.0.1:8080/embeddings", "http://127.0.0.1:8080/embeddings"},
		{"http://127.0.0.1:8080/v1/embeddings", "http://127.0.0.1:8080/v1/embeddings"},
	}
	for _, tc := range cases {
		if got := resolveEmbedEndpoint(tc.in); got != tc.want {
			t.Fatalf("resolveEmbedEndpoint(%q) = %q, want %q", tc.in, got, tc.want)
		}
	}

	orig := []float32{0.5, -1.25, 2.0, 0.0}
	blob := EncodeFloat32LE(orig)
	if len(blob) != 16 {
		t.Fatalf("expected 16 bytes for 4 float32 values, got %d", len(blob))
	}
	decoded, ok := DecodeFloat32LE(blob, 4)
	if !ok || len(decoded) != 4 {
		t.Fatalf("DecodeFloat32LE failed: ok=%v decoded=%v", ok, decoded)
	}
	for i := range orig {
		if decoded[i] != orig[i] {
			t.Fatalf("decoded[%d]=%v, want %v", i, decoded[i], orig[i])
		}
	}

	if _, ok := DecodeFloat32LE([]byte{1, 2, 3}, 0); ok {
		t.Fatal("expected odd-length blob rejected")
	}
	if _, ok := DecodeFloat32LE(blob, 3); ok {
		t.Fatal("expected dim mismatch rejected")
	}

	nanBlob := make([]byte, 4)
	binary.LittleEndian.PutUint32(nanBlob, math.Float32bits(float32(math.NaN())))
	if _, ok := DecodeFloat32LE(nanBlob, 1); ok {
		t.Fatal("expected NaN blob rejected")
	}

	if sim := CosineSimilarity([]float32{1, 0}, []float32{1, 0}); math.Abs(sim-1.0) > 1e-6 {
		t.Fatalf("expected cosine 1.0, got %v", sim)
	}
	if sim := CosineSimilarity([]float32{1, 0}, []float32{0, 1}); math.Abs(sim) > 1e-6 {
		t.Fatalf("expected orthogonal cosine 0, got %v", sim)
	}
	if sim := CosineSimilarity([]float32{0, 0}, []float32{1, 0}); sim != 0 {
		t.Fatalf("expected zero-norm cosine 0, got %v", sim)
	}
	if sim := CosineSimilarity([]float32{1, 0}, []float32{1, 0, 0}); sim != 0 {
		t.Fatalf("expected dim-mismatch cosine 0, got %v", sim)
	}
	if sim := CosineSimilarity([]float32{float32(math.NaN()), 1}, []float32{1, 1}); sim != 0 {
		t.Fatalf("expected NaN cosine 0, got %v", sim)
	}
}

func TestEmbedderFailOpenModesAndHeaders(t *testing.T) {
	t.Run("http_500_redacts_secrets", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.Header.Get(logger.RequestIDHeader) != "req-emb-500" {
				t.Errorf("expected X-Request-Id header, got %q", r.Header.Get(logger.RequestIDHeader))
			}
			w.WriteHeader(http.StatusInternalServerError)
			_, _ = w.Write([]byte(`{"error":"upstream failed with api_key=sk-secret1234567890abcd"}`))
		}))
		defer srv.Close()

		emb := NewEmbedder(config.EmbeddingConfig{
			Enabled: true,
			BaseURL: srv.URL + "/v1",
			Model:   "text-embedding-3-small",
		}, nil)
		ctx := logger.WithRequestID(context.Background(), "req-emb-500")
		_, err := emb.EmbedOne(ctx, "hello")
		if err == nil {
			t.Fatal("expected error on HTTP 500")
		}
		if strings.Contains(err.Error(), "sk-secret1234567890abcd") {
			t.Fatalf("expected secret redacted from error, got %q", err.Error())
		}
	})

	t.Run("malformed_json", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(`{not-valid-json`))
		}))
		defer srv.Close()

		emb := NewEmbedder(config.EmbeddingConfig{
			Enabled: true,
			BaseURL: srv.URL,
		}, nil)
		if _, err := emb.EmbedOne(context.Background(), "hello"); err == nil {
			t.Fatal("expected error on malformed JSON")
		}
	})

	t.Run("independent_timeout", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			select {
			case <-time.After(450 * time.Millisecond):
				w.WriteHeader(http.StatusOK)
			case <-r.Context().Done():
			}
		}))
		defer srv.Close()

		emb := NewEmbedder(config.EmbeddingConfig{
			Enabled: true,
			BaseURL: srv.URL + "/v1",
			Timeout: "120ms",
		}, nil)
		start := time.Now()
		_, err := emb.EmbedOne(context.Background(), "hello")
		elapsed := time.Since(start)
		if err == nil {
			t.Fatal("expected timeout error")
		}
		if elapsed > 400*time.Millisecond {
			t.Fatalf("expected timeout around 120ms, took %v", elapsed)
		}
	})
}

func TestEmbedderSyncHookSHA256Reuse(t *testing.T) {
	ctx := context.Background()
	var calls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		if r.URL.Path != "/v1/embeddings" {
			t.Errorf("unexpected path %q", r.URL.Path)
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"model": "test-embed-v1",
			"data": []map[string]any{
				{"index": 0, "embedding": []float64{0.8, 0.6, 0.0, 0.0}},
			},
		})
	}))
	defer srv.Close()

	st, err := store.Open(ctx, filepath.Join(t.TempDir(), "data"), "T", "AUTO", "echo")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = st.Close() }()

	emb := NewEmbedder(config.EmbeddingConfig{
		Enabled: true,
		BaseURL: srv.URL + "/v1",
		Model:   "test-embed-v1",
	}, st)
	hook := emb.SyncHook()

	raw := []byte("---\ntitle: Gateway Timeout\n---\nInvestigate HTTP-502 upstream errors.\n")
	sha := ComputeSHA256Hex(raw)
	n1, err := st.UpsertKBNote(ctx, store.KBNote{
		VaultID:       "default",
		RelPath:       "01-Notes/gateway.md",
		ContentSHA256: sha,
		Title:         "Gateway Timeout",
	}, store.KBNoteFTSTokens{TitleTok: "gateway timeout"})
	if err != nil {
		t.Fatal(err)
	}

	// First call hits HTTP endpoint once and writes 16-byte BLOB.
	if err := hook(ctx, n1, raw); err != nil {
		t.Fatalf("first SyncHook failed: %v", err)
	}
	if calls.Load() != 1 {
		t.Fatalf("expected 1 embedding HTTP call, got %d", calls.Load())
	}
	saved, ok, err := st.GetKBEmbedding(ctx, n1.ID, "test-embed-v1")
	if err != nil || !ok || saved.Dim != 4 || len(saved.VectorBlob) != 16 {
		t.Fatalf("unexpected saved embedding: ok=%v err=%v saved=%+v", ok, err, saved)
	}

	// Second call on same note_id + content_sha256 makes 0 HTTP calls.
	if err := hook(ctx, n1, raw); err != nil {
		t.Fatalf("second SyncHook failed: %v", err)
	}
	if calls.Load() != 1 {
		t.Fatalf("expected 0 extra HTTP calls for unchanged note, got total=%d", calls.Load())
	}

	// Identical content_sha256 under a renamed/copied note_id reuses BLOB via GetKBEmbeddingByHash.
	n2, err := st.UpsertKBNote(ctx, store.KBNote{
		VaultID:       "default",
		RelPath:       "01-Notes/gateway-copy.md",
		ContentSHA256: sha,
		Title:         "Gateway Timeout",
	}, store.KBNoteFTSTokens{TitleTok: "gateway timeout"})
	if err != nil {
		t.Fatal(err)
	}
	if err := hook(ctx, n2, raw); err != nil {
		t.Fatalf("reuse SyncHook failed: %v", err)
	}
	if calls.Load() != 1 {
		t.Fatalf("expected 0 extra HTTP calls when content_sha256 matches, got total=%d", calls.Load())
	}
	cloned, okCloned, err := st.GetKBEmbedding(ctx, n2.ID, "test-embed-v1")
	if err != nil || !okCloned || len(cloned.VectorBlob) != 16 {
		t.Fatalf("expected cloned embedding on n2: ok=%v err=%v", okCloned, err)
	}
}
