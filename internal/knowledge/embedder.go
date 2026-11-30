package knowledge

import (
	"bytes"
	"context"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"io"
	"math"
	"net/http"
	"net/url"
	"os"
	"sort"
	"strings"
	"time"

	"github.com/double12gzh/xtwin/internal/config"
	"github.com/double12gzh/xtwin/internal/store"
	"github.com/double12gzh/xtwin/pkg/errcode"
	"github.com/double12gzh/xtwin/pkg/logger"
)

const (
	defaultOpenAIEmbedBaseURL = "https://api.openai.com/v1"
	defaultEmbedModel         = "text-embedding-3-small"
	defaultEmbedAPIKeyEnv     = "OPENAI_API_KEY" // #nosec G101 -- env var name, not an API credential
	maxEmbedResponseBytes     = 16 << 20
	maxEmbedInputRunes        = 8000
	maxEmbedErrSnippetRunes   = 256
)

// EmbedderOption configures optional dependencies on Embedder.
type EmbedderOption func(*Embedder)

// WithEmbedHTTPClient overrides the HTTP client used by Embedder.
func WithEmbedHTTPClient(client *http.Client) EmbedderOption {
	return func(e *Embedder) {
		if client != nil {
			e.client = client
		}
	}
}

// Embedder calls an OpenAI/Ollama-compatible /v1/embeddings endpoint with Fail-Open
// isolation and content_sha256 caching in kb_embeddings.
type Embedder struct {
	cfg     config.EmbeddingConfig
	store   store.KnowledgeStore
	client  *http.Client
	timeout time.Duration
}

// NewEmbedder constructs a Fail-Open Embedder backed by cfg and optional st cache.
func NewEmbedder(cfg config.EmbeddingConfig, st store.KnowledgeStore, opts ...EmbedderOption) *Embedder {
	if store.IsNil(st) {
		st = nil
	}
	timeout := cfg.TimeoutDuration()
	if timeout <= 0 {
		timeout = 5 * time.Second
	}
	e := &Embedder{
		cfg:     cfg,
		store:   st,
		client:  &http.Client{},
		timeout: timeout,
	}
	for _, opt := range opts {
		if opt != nil {
			opt(e)
		}
	}
	return e
}

// Enabled reports whether embedding generation/querying is enabled.
func (e *Embedder) Enabled() bool {
	return e != nil && e.cfg.Enabled
}

// Model returns the configured embedding model name or the default OpenAI model.
func (e *Embedder) Model() string {
	if e == nil {
		return defaultEmbedModel
	}
	if m := strings.TrimSpace(e.cfg.Model); m != "" {
		return m
	}
	return defaultEmbedModel
}

// EmbedOne generates a single dense embedding vector for text.
func (e *Embedder) EmbedOne(ctx context.Context, text string) ([]float32, error) {
	vecs, err := e.Embed(ctx, []string{text})
	if err != nil {
		return nil, err
	}
	if len(vecs) != 1 {
		return nil, errcode.ErrInternal.WithMsg(fmt.Sprintf("unexpected embedding count: got %d, want 1", len(vecs)))
	}
	return vecs[0], nil
}

// Embed generates dense embedding vectors for inputs using an OpenAI/Ollama-compatible
// /v1/embeddings endpoint under an independent timeout.
func (e *Embedder) Embed(ctx context.Context, inputs []string) ([][]float32, error) {
	if !e.Enabled() {
		return nil, errcode.ErrParamInvalid.WithMsg("embedding client is disabled")
	}
	if len(inputs) == 0 {
		return nil, nil
	}

	endpoint := resolveEmbedEndpoint(e.cfg.BaseURL)
	apiKey, err := e.resolveAPIKey(endpoint)
	if err != nil {
		return nil, err
	}

	var inputPayload any = inputs
	if len(inputs) == 1 {
		inputPayload = inputs[0]
	}
	reqBody := struct {
		Model string `json:"model"`
		Input any    `json:"input"`
	}{
		Model: e.Model(),
		Input: inputPayload,
	}
	payload, err := json.Marshal(reqBody)
	if err != nil {
		return nil, errcode.ErrInternal.Wrap(err)
	}

	reqCtx, cancel := context.WithTimeout(ctx, e.timeout)
	defer cancel()

	httpReq, err := http.NewRequestWithContext(reqCtx, http.MethodPost, endpoint, bytes.NewReader(payload))
	if err != nil {
		return nil, errcode.ErrConfigInvalid.WithMsg(logger.RedactSecrets(err.Error()))
	}
	httpReq.Header.Set("Content-Type", "application/json")
	httpReq.Header.Set("Accept", "application/json")
	if apiKey != "" {
		httpReq.Header.Set("Authorization", "Bearer "+apiKey)
	}
	if reqID := logger.RequestIDFromContext(ctx); reqID != "" {
		httpReq.Header.Set(logger.RequestIDHeader, reqID)
	}

	resp, err := e.client.Do(httpReq)
	if err != nil {
		return nil, fmt.Errorf("embedding request failed: %s", logger.RedactSecrets(err.Error()))
	}
	defer func() { _ = resp.Body.Close() }()

	raw, err := io.ReadAll(io.LimitReader(resp.Body, maxEmbedResponseBytes))
	if err != nil {
		return nil, fmt.Errorf("read embedding response failed: %s", logger.RedactSecrets(err.Error()))
	}
	if resp.StatusCode < http.StatusOK || resp.StatusCode >= http.StatusMultipleChoices {
		snippet := logger.RedactSecrets(truncateRunes(strings.TrimSpace(string(raw)), maxEmbedErrSnippetRunes))
		return nil, fmt.Errorf("embedding endpoint returned status %d: %s", resp.StatusCode, snippet)
	}

	return parseEmbeddingResponse(raw, len(inputs))
}

// SyncHook returns a Syncer EmbedFunc that reuses kb_embeddings by (note_id, model)
// and (content_sha256, model) outside DB transactions before calling /v1/embeddings.
func (e *Embedder) SyncHook() EmbedFunc {
	return func(ctx context.Context, note store.KBNote, rawContent []byte) error {
		if !e.Enabled() || e.store == nil {
			return nil
		}
		text := buildEmbeddingInput(note, rawContent)
		if text == "" {
			return nil
		}

		model := e.Model()
		if existing, found, err := e.store.GetKBEmbedding(ctx, note.ID, model); err == nil && found {
			if existing.ContentSHA256 == note.ContentSHA256 && existing.Dim > 0 && len(existing.VectorBlob) == existing.Dim*4 {
				return nil
			}
		}

		if reused, foundHash, err := e.store.GetKBEmbeddingByHash(ctx, note.ContentSHA256, model); err == nil && foundHash {
			if reused.Dim > 0 && len(reused.VectorBlob) == reused.Dim*4 {
				return e.store.SaveKBEmbedding(ctx, store.KBEmbedding{
					NoteID:        note.ID,
					Model:         model,
					ContentSHA256: note.ContentSHA256,
					Dim:           reused.Dim,
					VectorBlob:    reused.VectorBlob,
				})
			}
		}

		vec, err := e.EmbedOne(ctx, text)
		if err != nil {
			return err
		}
		return e.store.SaveKBEmbedding(ctx, store.KBEmbedding{
			NoteID:        note.ID,
			Model:         model,
			ContentSHA256: note.ContentSHA256,
			Dim:           len(vec),
			VectorBlob:    EncodeFloat32LE(vec),
		})
	}
}

// EncodeFloat32LE encodes vec as little-endian IEEE-754 float32 bytes (4*len(vec) bytes).
func EncodeFloat32LE(vec []float32) []byte {
	buf := make([]byte, len(vec)*4)
	for i, v := range vec {
		binary.LittleEndian.PutUint32(buf[i*4:(i+1)*4], math.Float32bits(v))
	}
	return buf
}

// DecodeFloat32LE decodes a little-endian float32 BLOB, validating expectedDim (if > 0)
// and rejecting corrupt lengths or NaN/Inf values.
func DecodeFloat32LE(blob []byte, expectedDim int) ([]float32, bool) {
	if len(blob) == 0 || len(blob)%4 != 0 {
		return nil, false
	}
	dim := len(blob) / 4
	if expectedDim > 0 && dim != expectedDim {
		return nil, false
	}
	vec := make([]float32, dim)
	for i := 0; i < dim; i++ {
		v := math.Float32frombits(binary.LittleEndian.Uint32(blob[i*4 : (i+1)*4]))
		if math.IsNaN(float64(v)) || math.IsInf(float64(v), 0) {
			return nil, false
		}
		vec[i] = v
	}
	return vec, true
}

// CosineSimilarity computes cosine similarity between a and b, returning 0 on
// dimension mismatch, zero-norm vectors, or NaN/Inf values.
func CosineSimilarity(a, b []float32) float64 {
	if len(a) == 0 || len(a) != len(b) {
		return 0
	}
	var dot, normA, normB float64
	for i := range a {
		va := float64(a[i])
		vb := float64(b[i])
		if math.IsNaN(va) || math.IsInf(va, 0) || math.IsNaN(vb) || math.IsInf(vb, 0) {
			return 0
		}
		dot += va * vb
		normA += va * va
		normB += vb * vb
	}
	if normA <= 0 || normB <= 0 {
		return 0
	}
	cos := dot / (math.Sqrt(normA) * math.Sqrt(normB))
	if math.IsNaN(cos) || math.IsInf(cos, 0) {
		return 0
	}
	return cos
}

func resolveEmbedEndpoint(rawBase string) string {
	base := strings.TrimRight(strings.TrimSpace(rawBase), "/")
	if base == "" {
		base = defaultOpenAIEmbedBaseURL
	}
	switch {
	case strings.HasSuffix(base, "/embeddings"):
		return base
	case strings.HasSuffix(base, "/v1"):
		return base + "/embeddings"
	default:
		return base + "/v1/embeddings"
	}
}

func (e *Embedder) resolveAPIKey(endpoint string) (string, error) {
	envName := strings.TrimSpace(e.cfg.APIKeyEnv)
	if envName == "" {
		envName = defaultEmbedAPIKeyEnv
	}
	apiKey := strings.TrimSpace(os.Getenv(envName))
	if apiKey != "" {
		return apiKey, nil
	}
	if isLoopbackURL(endpoint) {
		return "", nil
	}
	return "", fmt.Errorf("embedding api key env %q is empty for non-loopback endpoint", envName)
}

func isLoopbackURL(rawURL string) bool {
	u, err := url.Parse(rawURL)
	if err != nil {
		return false
	}
	host := strings.ToLower(strings.TrimSpace(u.Hostname()))
	return host == "localhost" || host == "127.0.0.1" || host == "::1"
}

type embeddingItemResp struct {
	Embedding []float64 `json:"embedding"`
	Index     int       `json:"index"`
}

func parseEmbeddingResponse(raw []byte, wantCount int) ([][]float32, error) {
	var parsed struct {
		Data      []embeddingItemResp `json:"data"`
		Embedding []float64           `json:"embedding"`
	}
	if err := json.Unmarshal(raw, &parsed); err != nil {
		return nil, fmt.Errorf("invalid embedding response json: %s", logger.RedactSecrets(err.Error()))
	}

	items := parsed.Data
	if len(items) == 0 && len(parsed.Embedding) > 0 && wantCount == 1 {
		items = []embeddingItemResp{{Embedding: parsed.Embedding, Index: 0}}
	}
	if len(items) != wantCount {
		return nil, fmt.Errorf("embedding response count mismatch: got %d, want %d", len(items), wantCount)
	}

	sort.SliceStable(items, func(i, j int) bool {
		return items[i].Index < items[j].Index
	})

	out := make([][]float32, len(items))
	dim := 0
	for i, item := range items {
		if len(item.Embedding) == 0 {
			return nil, fmt.Errorf("embedding vector at index %d is empty", i)
		}
		if dim == 0 {
			dim = len(item.Embedding)
		} else if len(item.Embedding) != dim {
			return nil, fmt.Errorf("embedding vector dimension mismatch at index %d: got %d, want %d", i, len(item.Embedding), dim)
		}
		vec := make([]float32, dim)
		for j, v := range item.Embedding {
			if math.IsNaN(v) || math.IsInf(v, 0) {
				return nil, fmt.Errorf("embedding vector at index %d contains non-finite value", i)
			}
			fv := float32(v)
			if math.IsNaN(float64(fv)) || math.IsInf(float64(fv), 0) {
				return nil, fmt.Errorf("embedding vector at index %d overflows float32", i)
			}
			vec[j] = fv
		}
		out[i] = vec
	}
	return out, nil
}

func buildEmbeddingInput(note store.KBNote, rawContent []byte) string {
	var parts []string
	if t := strings.TrimSpace(note.Title); t != "" {
		parts = append(parts, t)
	}
	if s := strings.TrimSpace(note.Summary); s != "" {
		parts = append(parts, s)
	}
	body := strings.TrimSpace(string(rawContent))
	if doc, err := ParseDocument(rawContent); err == nil {
		body = strings.TrimSpace(doc.Body)
	}
	if body == "" {
		body = strings.TrimSpace(note.BodyPreview)
	}
	if body != "" {
		parts = append(parts, body)
	}
	return truncateRunes(strings.TrimSpace(strings.Join(parts, "\n")), maxEmbedInputRunes)
}
