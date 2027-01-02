package knowledge

import (
	"bytes"
	"context"
	"encoding/json"
	"path"
	"sort"
	"strings"
	"sync"
	"time"
	"unicode"
	"unicode/utf8"

	"go.uber.org/zap"

	"github.com/double12gzh/xtwin/internal/kernel/guard"
	"github.com/double12gzh/xtwin/internal/store"
	"github.com/double12gzh/xtwin/pkg/errcode"
	"github.com/double12gzh/xtwin/pkg/logger"
)

const (
	// DraftVerificationBanner flags draft or unverified notes in search results.
	DraftVerificationBanner = "[Draft - 待人工核验]"
	// CodeDriftBanner warns agents when a note's referenced source paths no longer exist in configured code roots.
	CodeDriftBanner          = "[⚠️ Referenced code paths changed; verify current source]"
	codeDriftScoreMultiplier = 0.7

	defaultSearchTopK      = 5
	maxSearchTopK          = 50
	minCandidateLimit      = 50
	rrfK                   = 60.0
	maxSnippetRunes        = 240
	hitSnippetWindowRadius = 120

	exactBonusMax  = 0.015
	exactBonusHalf = 25.0

	pathBonusExact    = 0.048
	pathBonusSlash    = 0.025
	pathBonusBoundary = 0.020
	pathBonusStemOnly = 0.012

	exactScoreFullTitle      = 6.0
	exactScoreFullStem       = 6.0
	exactScoreFullPath       = 10.0
	exactScoreTagMatch       = 4.0
	exactScorePathExact      = 10.0
	exactScorePathSlash      = 8.0
	exactScorePathBoundary   = 6.0
	exactScorePathStem       = 6.0
	exactScoreIdentStemExact = 6.0
	exactScoreIdentStemPart  = 3.0
	exactScoreIdentFolder    = 0.25
	exactScoreIdentTitle     = 5.0
	exactScoreIdentSummary   = 2.5
	exactScoreIdentBody      = 1.5
)

// SearchRequest configures a 3-way hybrid knowledge retrieval query.
type SearchRequest struct {
	Query                string   `json:"query"`
	VaultID              string   `json:"vault_id,omitempty"`
	TopK                 int      `json:"top_k,omitempty"`
	Tags                 []string `json:"tags,omitempty"`
	IncludeDrafts        bool     `json:"include_drafts,omitempty"`
	ExcludeCuratedDrafts bool     `json:"exclude_curated_drafts,omitempty"`
	TelemetrySource      string   `json:"telemetry_source,omitempty"`
	SkipTelemetry        bool     `json:"skip_telemetry,omitempty"`
}

// SearchHit represents one ranked knowledge note returned by Searcher.Search.
type SearchHit struct {
	NoteID          string   `json:"note_id"`
	VaultID         string   `json:"vault_id"`
	RelPath         string   `json:"rel_path"`
	Title           string   `json:"title"`
	Status          string   `json:"status"`
	CurationTier    string   `json:"curation_tier"`
	Tags            []string `json:"tags,omitempty"`
	Summary         string   `json:"summary,omitempty"`
	Snippet         string   `json:"snippet,omitempty"`
	DeepLink        string   `json:"deep_link"`
	DraftBanner     string   `json:"draft_banner,omitempty"`
	CodeDrift       bool     `json:"code_drift,omitempty"`
	CodeDriftBanner string   `json:"code_drift_banner,omitempty"`
	MissingCodeRefs []string `json:"missing_code_refs,omitempty"`
	Score           float64  `json:"score"`
	FTSScore        float64  `json:"fts_score,omitempty"`
	FTSRank         int      `json:"fts_rank,omitempty"`
	ExactScore      float64  `json:"exact_score,omitempty"`
	ExactRank       int      `json:"exact_rank,omitempty"`
	VectorScore     float64  `json:"vector_score,omitempty"`
	VectorRank      int      `json:"vector_rank,omitempty"`
}

// SearchResult captures the ranked hits and vector execution telemetry of Searcher.Search.
type SearchResult struct {
	Query          string      `json:"query"`
	VaultID        string      `json:"vault_id,omitempty"`
	Hits           []SearchHit `json:"hits"`
	Total          int         `json:"total"`
	VectorUsed     bool        `json:"vector_used"`
	VectorFallback bool        `json:"vector_fallback,omitempty"`
}

// SearchOption configures optional dependencies on Searcher.
type SearchOption func(*Searcher)

// WithVaults registers VaultProvider instances used to format Obsidian/vault deep links.
func WithVaults(vaults ...VaultProvider) SearchOption {
	return func(s *Searcher) {
		for _, v := range vaults {
			if v != nil && strings.TrimSpace(v.ID()) != "" {
				s.vaults[v.ID()] = v
			}
		}
	}
}

// WithEmbedderClient attaches an optional Fail-Open Embedder for Leg 3 vector retrieval.
func WithEmbedderClient(emb *Embedder) SearchOption {
	return func(s *Searcher) {
		if emb != nil {
			s.embedder = emb
		}
	}
}

// WithSearchNow overrides the clock used for valid_until expiry filtering in tests.
func WithSearchNow(nowFn func() time.Time) SearchOption {
	return func(s *Searcher) {
		if nowFn != nil {
			s.nowFn = nowFn
		}
	}
}

// WithSearchCodeRoots configures local repository/agent CWD directories used to detect code-reference drift.
func WithSearchCodeRoots(roots ...string) SearchOption {
	return func(s *Searcher) {
		s.codeRoots = normalizeExistingCodeRoots(roots)
	}
}

// Searcher executes 3-way hybrid RRF (k=60) retrieval over SQLite FTS5 BM25,
// exact identifier/path/tag matching, and optional Fail-Open cosine similarity.
type Searcher struct {
	store     store.KnowledgeStore
	vaultsMu  sync.RWMutex
	vaults    map[string]VaultProvider
	codeRoots []string
	embedder  *Embedder
	nowFn     func() time.Time
}

// NewSearcher constructs a Searcher backed by st and optional SearchOption hooks.
func NewSearcher(st store.KnowledgeStore, opts ...SearchOption) *Searcher {
	if store.IsNil(st) {
		st = nil
	}
	s := &Searcher{
		store:  st,
		vaults: make(map[string]VaultProvider),
		nowFn:  func() time.Time { return time.Now().UTC() },
	}
	for _, opt := range opts {
		if opt != nil {
			opt(s)
		}
	}
	return s
}

// SetVaults registers or updates VaultProvider instances used for deep links and full-body hit snippets.
func (s *Searcher) SetVaults(vaults ...VaultProvider) {
	if s == nil {
		return
	}
	s.vaultsMu.Lock()
	defer s.vaultsMu.Unlock()
	if s.vaults == nil {
		s.vaults = make(map[string]VaultProvider)
	}
	for _, v := range vaults {
		if v != nil && strings.TrimSpace(v.ID()) != "" {
			s.vaults[v.ID()] = v
		}
	}
}

// SetCodeRoots configures or updates the repository/agent CWD roots checked for code-reference drift.
func (s *Searcher) SetCodeRoots(roots ...string) {
	if s == nil {
		return
	}
	s.vaultsMu.Lock()
	s.codeRoots = normalizeExistingCodeRoots(roots)
	s.vaultsMu.Unlock()
}

func (s *Searcher) activeCodeRoots() []string {
	if s == nil {
		return nil
	}
	s.vaultsMu.RLock()
	out := append([]string(nil), s.codeRoots...)
	s.vaultsMu.RUnlock()
	return out
}

func (s *Searcher) lookupVault(vaultID string) VaultProvider {
	if s == nil {
		return nil
	}
	s.vaultsMu.RLock()
	v := s.vaults[vaultID]
	s.vaultsMu.RUnlock()
	return v
}

// Search executes 3-way hybrid RRF retrieval with hard SQL filters, governance scoring,
// draft verification banners, and synchronous Fail-Open telemetry recording.
func (s *Searcher) Search(ctx context.Context, req SearchRequest) (SearchResult, error) {
	if s == nil || s.store == nil {
		return SearchResult{}, errcode.ErrParamMissing.WithMsg("searcher store is required")
	}
	trimmedQuery := strings.TrimSpace(guard.SanitizeInvisibleUnicode(req.Query))
	if trimmedQuery == "" {
		return SearchResult{}, errcode.ErrParamMissing.WithMsg("search query is required")
	}

	topK := req.TopK
	if topK <= 0 {
		topK = defaultSearchTopK
	}
	if topK > maxSearchTopK {
		topK = maxSearchTopK
	}

	vaultID := strings.TrimSpace(req.VaultID)
	today := s.nowFn().UTC().Format("2006-01-02")
	candidateLimit := max(topK*10, minCandidateLimit)

	filter := store.KBSearchFilter{
		VaultID:              vaultID,
		Tags:                 req.Tags,
		IncludeDrafts:        req.IncludeDrafts,
		ExcludeCuratedDrafts: req.ExcludeCuratedDrafts,
		Today:                today,
		Limit:                candidateLimit,
	}

	result := SearchResult{
		Query:   trimmedQuery,
		VaultID: vaultID,
		Hits:    []SearchHit{},
	}
	if !hasLetterOrDigit(trimmedQuery) {
		return result, nil
	}

	eligibleNotes, err := s.store.ListEligibleKBNotes(ctx, filter)
	if err != nil {
		return SearchResult{}, err
	}
	eligibleMap, parsedTagsMap := filterEligibleByTags(eligibleNotes, req.Tags)
	if len(eligibleMap) == 0 {
		return result, nil
	}

	candidates := make(map[string]*rrfCandidate)
	getCandidate := func(note store.KBNote) *rrfCandidate {
		if c, ok := candidates[note.ID]; ok {
			return c
		}
		c := &rrfCandidate{
			note: note,
			tags: parsedTagsMap[note.ID],
		}
		candidates[note.ID] = c
		return c
	}

	// Leg 1: Weighted FTS5 BM25 retrieval.
	if err := s.runFTSLeg(ctx, trimmedQuery, filter, eligibleMap, getCandidate); err != nil {
		return SearchResult{}, err
	}

	// Leg 2: Exact identifier / path / tag / title / summary / body match.
	runExactLeg(trimmedQuery, eligibleMap, parsedTagsMap, candidateLimit, getCandidate)

	// Leg 3: Optional Fail-Open cosine similarity over cached kb_embeddings.
	vectorUsed, vectorFallback := s.runVectorLeg(ctx, trimmedQuery, filter, eligibleMap, candidateLimit, getCandidate)
	result.VectorUsed = vectorUsed
	result.VectorFallback = vectorFallback

	if len(candidates) == 0 {
		return result, nil
	}

	ranked := s.scoreAndSortCandidates(ctx, candidates)
	if len(ranked) > topK {
		ranked = ranked[:topK]
	}

	hits := make([]SearchHit, 0, len(ranked))
	for _, c := range ranked {
		hits = append(hits, s.buildSearchHit(ctx, trimmedQuery, c))
	}
	result.Hits = hits
	result.Total = len(hits)

	if !req.SkipTelemetry && len(hits) > 0 {
		s.recordSearchTelemetry(ctx, req.TelemetrySource, hits)
	}
	return result, nil
}

type rrfCandidate struct {
	note            store.KBNote
	tags            []string
	ftsScore        float64
	ftsRank         int
	exactScore      float64
	exactRank       int
	pathBonus       float64
	vectorScore     float64
	vectorRank      int
	totalScore      float64
	codeDrift       bool
	missingCodeRefs []string
}

func (s *Searcher) runFTSLeg(
	ctx context.Context,
	trimmedQuery string,
	filter store.KBSearchFilter,
	eligibleMap map[string]store.KBNote,
	getCandidate func(store.KBNote) *rrfCandidate,
) error {
	ftsQuery := BuildFTS5Query(trimmedQuery)
	if ftsQuery == "" {
		return nil
	}
	matches, err := s.store.SearchKBNotesFTS(ctx, ftsQuery, filter)
	if err != nil {
		return err
	}
	rank := 0
	for _, m := range matches {
		note, ok := eligibleMap[m.Note.ID]
		if !ok {
			continue
		}
		rank++
		c := getCandidate(note)
		c.ftsRank = rank
		c.ftsScore = m.BM25Score
	}
	return nil
}

func runExactLeg(
	trimmedQuery string,
	eligibleMap map[string]store.KBNote,
	parsedTagsMap map[string][]string,
	limit int,
	getCandidate func(store.KBNote) *rrfCandidate,
) {
	idents := ExtractQueryIdentifiers(trimmedQuery)
	queryPaths := extractQueryPaths(trimmedQuery)
	normFullQuery := normalizeDashLower(trimmedQuery)
	if len(idents) == 0 && len(queryPaths) == 0 && normFullQuery == "" {
		return
	}

	type exactHit struct {
		note      store.KBNote
		score     float64
		pathBonus float64
	}
	var hits []exactHit
	for id, note := range eligibleMap {
		score, pathBonus := scoreExactNote(note, parsedTagsMap[id], normFullQuery, queryPaths, idents)
		if score > 0 || pathBonus > 0 {
			hits = append(hits, exactHit{note: note, score: score, pathBonus: pathBonus})
		}
	}
	sort.Slice(hits, func(i, j int) bool {
		effI := exactScoreBonus(hits[i].score) + hits[i].pathBonus
		effJ := exactScoreBonus(hits[j].score) + hits[j].pathBonus
		if effI != effJ {
			return effI > effJ
		}
		if hits[i].pathBonus != hits[j].pathBonus {
			return hits[i].pathBonus > hits[j].pathBonus
		}
		if hits[i].score != hits[j].score {
			return hits[i].score > hits[j].score
		}
		return hits[i].note.RelPath < hits[j].note.RelPath
	})
	topHits := hits
	if len(topHits) > limit {
		for _, h := range hits[limit:] {
			if h.pathBonus > 0 {
				c := getCandidate(h.note)
				c.pathBonus = h.pathBonus
			}
		}
		topHits = hits[:limit]
	}
	for i, h := range topHits {
		c := getCandidate(h.note)
		c.exactRank = i + 1
		c.exactScore = h.score
		c.pathBonus = h.pathBonus
	}
}

func (s *Searcher) runVectorLeg(
	ctx context.Context,
	trimmedQuery string,
	filter store.KBSearchFilter,
	eligibleMap map[string]store.KBNote,
	limit int,
	getCandidate func(store.KBNote) *rrfCandidate,
) (vectorUsed, vectorFallback bool) {
	if s.embedder == nil || !s.embedder.Enabled() {
		return false, false
	}

	queryVec, cached, ok, fallback := s.loadVectorQueryAndCache(ctx, trimmedQuery, filter.VaultID)
	if !ok {
		return false, fallback
	}

	type vecHit struct {
		note store.KBNote
		sim  float64
	}
	var hits []vecHit
	for _, emb := range cached {
		note, ok := eligibleMap[emb.NoteID]
		if !ok || emb.Dim != len(queryVec) {
			continue
		}
		docVec, decodedOK := DecodeFloat32LE(emb.VectorBlob, len(queryVec))
		if !decodedOK {
			continue
		}
		sim := CosineSimilarity(queryVec, docVec)
		if sim > 0 {
			hits = append(hits, vecHit{note: note, sim: sim})
		}
	}
	sort.Slice(hits, func(i, j int) bool {
		if hits[i].sim != hits[j].sim {
			return hits[i].sim > hits[j].sim
		}
		return hits[i].note.RelPath < hits[j].note.RelPath
	})
	if len(hits) > limit {
		hits = hits[:limit]
	}
	for i, h := range hits {
		c := getCandidate(h.note)
		c.vectorRank = i + 1
		c.vectorScore = h.sim
	}
	return true, false
}

func (s *Searcher) loadVectorQueryAndCache(
	ctx context.Context,
	trimmedQuery, vaultID string,
) (queryVec []float32, cached []store.KBEmbedding, ok, fallback bool) {
	model := s.embedder.Model()
	if presence, hasPresence := s.store.(store.KBEmbeddingPresenceStore); hasPresence {
		hasEmb, presErr := presence.HasKBEmbeddings(ctx, vaultID, model)
		if presErr != nil {
			logger.Warn(
				ctx,
				"fail-open embedding presence check failed; using lexical retrieval",
				zap.String("vault_id", vaultID),
				zap.String("error", logger.RedactSecrets(presErr.Error())),
			)
			return nil, nil, false, true
		}
		if !hasEmb {
			return nil, nil, false, false
		}
		queryVec, ok = s.embedQueryFailOpen(ctx, trimmedQuery, vaultID)
		if !ok {
			return nil, nil, false, true
		}
		cached, ok, fallback = s.listEmbeddingsFailOpen(ctx, vaultID, model)
		if !ok {
			return nil, nil, false, fallback
		}
		return queryVec, cached, true, false
	}

	cached, ok, fallback = s.listEmbeddingsFailOpen(ctx, vaultID, model)
	if !ok {
		return nil, nil, false, fallback
	}
	queryVec, ok = s.embedQueryFailOpen(ctx, trimmedQuery, vaultID)
	if !ok {
		return nil, nil, false, true
	}
	return queryVec, cached, true, false
}

func (s *Searcher) embedQueryFailOpen(ctx context.Context, trimmedQuery, vaultID string) ([]float32, bool) {
	queryVec, embErr := s.embedder.EmbedOne(ctx, trimmedQuery)
	if embErr == nil && len(queryVec) > 0 {
		return queryVec, true
	}
	errText := "empty embedding vector"
	if embErr != nil {
		errText = logger.RedactSecrets(embErr.Error())
	}
	logger.Warn(
		ctx,
		"fail-open embedding query failed; using lexical retrieval",
		zap.String("vault_id", vaultID),
		zap.String("error", errText),
	)
	return nil, false
}

func (s *Searcher) listEmbeddingsFailOpen(ctx context.Context, vaultID, model string) (cached []store.KBEmbedding, ok, fallback bool) {
	rows, listErr := s.store.ListKBEmbeddings(ctx, vaultID, model)
	if listErr != nil {
		logger.Warn(
			ctx,
			"fail-open embedding cache list failed; using lexical retrieval",
			zap.String("vault_id", vaultID),
			zap.String("error", logger.RedactSecrets(listErr.Error())),
		)
		return nil, false, true
	}
	if len(rows) == 0 {
		return nil, false, false
	}
	return rows, true, false
}

func (s *Searcher) scoreAndSortCandidates(ctx context.Context, candidates map[string]*rrfCandidate) []*rrfCandidate {
	codeRoots := s.activeCodeRoots()
	list := make([]*rrfCandidate, 0, len(candidates))
	for _, c := range candidates {
		score := 0.0
		if c.ftsRank > 0 {
			score += 1.0 / (rrfK + float64(c.ftsRank))
		}
		if c.exactRank > 0 {
			score += 1.0 / (rrfK + float64(c.exactRank))
		}
		if c.vectorRank > 0 {
			score += 1.0 / (rrfK + float64(c.vectorRank))
		}
		if c.exactScore > 0 {
			score += exactScoreBonus(c.exactScore)
		}
		score += c.pathBonus
		score += governanceBoost(c.note)
		if len(codeRoots) > 0 {
			if missing := s.detectCandidateCodeDrift(ctx, c.note, codeRoots); len(missing) > 0 {
				c.codeDrift = true
				c.missingCodeRefs = missing
				score *= codeDriftScoreMultiplier
			}
		}
		c.totalScore = score
		list = append(list, c)
	}

	sort.Slice(list, func(i, j int) bool {
		if list[i].totalScore != list[j].totalScore {
			return list[i].totalScore > list[j].totalScore
		}
		if list[i].ftsScore != list[j].ftsScore {
			return list[i].ftsScore > list[j].ftsScore
		}
		return list[i].note.RelPath < list[j].note.RelPath
	})
	return list
}

func (s *Searcher) detectCandidateCodeDrift(ctx context.Context, note store.KBNote, codeRoots []string) []string {
	v := s.lookupVault(note.VaultID)
	if v == nil {
		return nil
	}
	vf, err := v.ReadFile(ctx, note.RelPath)
	if err != nil || len(vf.Content) == 0 {
		return nil
	}
	doc, err := ParseDocument(vf.Content)
	if err != nil {
		return nil
	}
	refs := ExtractDocumentCodeRefs(doc)
	return FindMissingCodeRefs(refs, codeRoots)
}

func exactScoreBonus(exactScore float64) float64 {
	if exactScore <= 0 {
		return 0
	}
	return exactBonusMax * (exactScore / (exactScore + exactBonusHalf))
}

func governanceBoost(note store.KBNote) float64 {
	if note.Status == store.KBStatusPublished && note.CurationTier != store.KBTierRawCandidate {
		return 0.004
	}
	if note.CurationTier == store.KBTierCurated {
		return 0.001
	}
	return 0
}

func (s *Searcher) buildSearchHit(ctx context.Context, query string, c *rrfCandidate) SearchHit {
	note := c.note
	deepLink := note.RelPath
	if v := s.lookupVault(note.VaultID); v != nil {
		deepLink = v.DeepLink(note.RelPath)
	}

	draftBanner := ""
	if note.Status == store.KBStatusDraft ||
		note.CurationTier == store.KBTierCurated ||
		note.CurationTier == store.KBTierRawCandidate {
		draftBanner = DraftVerificationBanner
	}

	codeDriftBanner := ""
	if c.codeDrift {
		codeDriftBanner = CodeDriftBanner
	}
	snippet := guard.SanitizeInvisibleUnicode(s.extractHitSnippet(ctx, query, note))
	cleanTags := make([]string, 0, len(c.tags))
	for _, t := range c.tags {
		if ct := strings.TrimSpace(guard.SanitizeInvisibleUnicode(t)); ct != "" {
			cleanTags = append(cleanTags, ct)
		}
	}
	return SearchHit{
		NoteID:          note.ID,
		VaultID:         note.VaultID,
		RelPath:         note.RelPath,
		Title:           guard.SanitizeInvisibleUnicode(note.Title),
		Status:          note.Status,
		CurationTier:    note.CurationTier,
		Tags:            cleanTags,
		Summary:         guard.SanitizeInvisibleUnicode(note.Summary),
		Snippet:         snippet,
		DeepLink:        deepLink,
		DraftBanner:     draftBanner,
		CodeDrift:       c.codeDrift,
		CodeDriftBanner: codeDriftBanner,
		MissingCodeRefs: c.missingCodeRefs,
		Score:           c.totalScore,
		FTSScore:        c.ftsScore,
		FTSRank:         c.ftsRank,
		ExactScore:      c.exactScore,
		ExactRank:       c.exactRank,
		VectorScore:     c.vectorScore,
		VectorRank:      c.vectorRank,
	}
}

func (s *Searcher) recordSearchTelemetry(ctx context.Context, rawSource string, hits []SearchHit) {
	source := strings.TrimSpace(rawSource)
	if source == "" {
		source = store.KBTelemetrySourceSearch
	}
	reqID := logger.RequestIDFromContext(ctx)
	if reqID == "" {
		reqID = logger.NewRequestID("kb")
	}

	entries := make([]store.KBTelemetryEntry, 0, len(hits))
	for _, h := range hits {
		entries = append(entries, store.KBTelemetryEntry{
			RequestID: reqID,
			VaultID:   h.VaultID,
			RelPath:   h.RelPath,
			Score:     h.Score,
			Source:    source,
		})
	}
	if err := s.store.RecordKBTelemetry(ctx, entries...); err != nil {
		logger.Warn(
			ctx,
			"fail-open kb telemetry write failed",
			zap.String("source", source),
			zap.String("error", logger.RedactSecrets(err.Error())),
		)
	}
}

func filterEligibleByTags(notes []store.KBNote, reqTags []string) (map[string]store.KBNote, map[string][]string) {
	wantTags := make([]string, 0, len(reqTags))
	for _, t := range reqTags {
		if norm := normalizeDashLower(t); norm != "" {
			wantTags = append(wantTags, norm)
		}
	}

	eligibleMap := make(map[string]store.KBNote, len(notes))
	parsedTagsMap := make(map[string][]string, len(notes))
	for _, n := range notes {
		tags := parseTagsJSON(n.TagsJSON)
		if len(wantTags) > 0 && !tagsIntersect(tags, wantTags) {
			continue
		}
		eligibleMap[n.ID] = n
		parsedTagsMap[n.ID] = tags
	}
	return eligibleMap, parsedTagsMap
}

func parseTagsJSON(raw string) []string {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" || trimmed == "[]" {
		return nil
	}
	var items []json.RawMessage
	if err := json.Unmarshal([]byte(trimmed), &items); err != nil {
		return nil
	}
	var tags []string
	for _, item := range items {
		elem := bytes.TrimSpace(item)
		if len(elem) == 0 || elem[0] != '"' {
			continue
		}
		var s string
		if err := json.Unmarshal(elem, &s); err == nil {
			tags = append(tags, s)
		}
	}
	if len(tags) == 0 {
		return nil
	}
	return tags
}

func tagsIntersect(noteTags, wantNorm []string) bool {
	if len(noteTags) == 0 || len(wantNorm) == 0 {
		return false
	}
	for _, nt := range noteTags {
		norm := normalizeDashLower(nt)
		for _, w := range wantNorm {
			if norm == w {
				return true
			}
		}
	}
	return false
}

func scoreExactNote(note store.KBNote, tags []string, normFullQuery string, queryPaths, idents []string) (float64, float64) {
	score := 0.0
	pathBonus := 0.0

	normTitle := normalizeDashLower(note.Title)
	normStem := normalizeDashLower(filenameStem(note.RelPath))
	normPathNoExt := normalizeDashLower(trimMarkdownExtension(note.RelPath))
	dir := path.Dir(note.RelPath)
	if dir == "." {
		dir = ""
	}
	normFolder := normalizeDashLower(dir)
	normSummary := normalizeDashLower(note.Summary)
	normBody := normalizeDashLower(note.BodyPreview)

	normTags := make([]string, 0, len(tags))
	for _, t := range tags {
		if nt := normalizeDashLower(t); nt != "" {
			normTags = append(normTags, nt)
		}
	}

	if normFullQuery != "" {
		if normTitle == normFullQuery {
			score += exactScoreFullTitle
		}
		if normStem == normFullQuery {
			score += exactScoreFullStem
		}
		if normPathNoExt == normFullQuery {
			score += exactScoreFullPath
		}
		for _, nt := range normTags {
			if nt == normFullQuery {
				score += exactScoreTagMatch
				break
			}
		}
	}

	for _, qp := range queryPaths {
		switch {
		case normPathNoExt == qp:
			score += exactScorePathExact
			if pathBonus < pathBonusExact {
				pathBonus = pathBonusExact
			}
		case strings.HasSuffix(normPathNoExt, "/"+qp):
			score += exactScorePathSlash
			if pathBonus < pathBonusSlash {
				pathBonus = pathBonusSlash
			}
		case hasPathSuffixAtBoundary(normPathNoExt, qp):
			score += exactScorePathBoundary
			if pathBonus < pathBonusBoundary {
				pathBonus = pathBonusBoundary
			}
		}
		if qpStem := normalizeDashLower(path.Base(qp)); qpStem != "" && normStem == qpStem {
			score += exactScorePathStem
			stemBonus := pathBonusSlash
			if strings.Contains(qp, "/") {
				stemBonus = pathBonusStemOnly
			}
			if pathBonus < stemBonus {
				pathBonus = stemBonus
			}
		}
	}

	matchedIdents := make(map[string]struct{}, len(idents))
	for _, rawIdent := range idents {
		normIdent := normalizeDashLower(rawIdent)
		if normIdent == "" {
			continue
		}
		if _, seen := matchedIdents[normIdent]; seen {
			continue
		}
		matchedIdents[normIdent] = struct{}{}

		for _, nt := range normTags {
			if nt == normIdent {
				score += exactScoreTagMatch
				break
			}
		}
		switch {
		case normStem == normIdent:
			score += exactScoreIdentStemExact
		case containsIdentTerm(normStem, normIdent):
			score += exactScoreIdentStemPart
		case containsIdentTerm(normFolder, normIdent):
			score += exactScoreIdentFolder
		}
		if containsIdentTerm(normTitle, normIdent) {
			score += exactScoreIdentTitle
		}
		if containsIdentTerm(normSummary, normIdent) {
			score += exactScoreIdentSummary
		}
		if containsIdentTerm(normBody, normIdent) {
			score += exactScoreIdentBody
		}
	}
	return score, pathBonus
}

func trimMarkdownExtension(relPath string) string {
	lower := strings.ToLower(relPath)
	switch {
	case strings.HasSuffix(lower, ".markdown"):
		return relPath[:len(relPath)-len(".markdown")]
	case strings.HasSuffix(lower, ".md"):
		return relPath[:len(relPath)-len(".md")]
	default:
		return relPath
	}
}

func hasPathSuffixAtBoundary(haystack, suffix string) bool {
	if len(haystack) <= len(suffix) || !strings.HasSuffix(haystack, suffix) {
		return false
	}
	prefix := haystack[:len(haystack)-len(suffix)]
	r, _ := utf8.DecodeLastRuneInString(prefix)
	return !unicode.IsLetter(r) && !unicode.IsDigit(r)
}

func containsIdentTerm(haystack, needle string) bool {
	if haystack == "" || needle == "" {
		return false
	}
	if containsHanRune(needle) {
		return strings.Contains(haystack, needle)
	}
	start := 0
	for {
		idx := strings.Index(haystack[start:], needle)
		if idx < 0 {
			return false
		}
		pos := start + idx
		end := pos + len(needle)
		leftOK := pos == 0 || !isASCIIAlnumByte(haystack[pos-1])
		rightOK := end == len(haystack) || !isASCIIAlnumByte(haystack[end])
		if leftOK && rightOK {
			return true
		}
		start = pos + 1
	}
}

func containsHanRune(s string) bool {
	for _, r := range s {
		if unicode.Is(unicode.Han, r) {
			return true
		}
	}
	return false
}

func isASCIIAlnumByte(b byte) bool {
	return (b >= 'a' && b <= 'z') || (b >= 'A' && b <= 'Z') || (b >= '0' && b <= '9')
}

func normalizeDashLower(s string) string {
	trimmed := strings.TrimSpace(strings.ToLower(s))
	if trimmed == "" {
		return ""
	}
	return strings.ReplaceAll(trimmed, "_", "-")
}

func buildSearchSnippet(note store.KBNote) string {
	src := strings.TrimSpace(guard.SanitizeInvisibleUnicode(note.BodyPreview))
	if src == "" {
		src = strings.TrimSpace(guard.SanitizeInvisibleUnicode(note.Summary))
	}
	if src == "" {
		src = guard.SanitizeInvisibleUnicode(path.Base(note.RelPath))
	}
	collapsed := strings.Join(strings.Fields(src), " ")
	return truncateRunes(collapsed, maxSnippetRunes)
}

func (s *Searcher) extractHitSnippet(ctx context.Context, query string, note store.KBNote) string {
	if v := s.lookupVault(note.VaultID); v != nil {
		if vf, err := v.ReadFile(ctx, note.RelPath); err == nil && len(vf.Content) > 0 {
			var bodyText string
			if doc, fmErr := ParseDocument(vf.Content); fmErr == nil {
				bodyText = doc.Body
			} else {
				bodyText = stripBrokenFrontmatter(string(vf.Content))
			}
			bodyText = guard.SanitizeInvisibleUnicode(bodyText)
			if collapsed := strings.Join(strings.Fields(bodyText), " "); collapsed != "" {
				if win, ok := extractQueryMatchWindow(collapsed, query, hitSnippetWindowRadius); ok {
					return win
				}
				return truncateRunes(collapsed, maxSnippetRunes)
			}
		}
	}
	fallback := buildSearchSnippet(note)
	if win, ok := extractQueryMatchWindow(fallback, query, hitSnippetWindowRadius); ok {
		return win
	}
	return fallback
}

func extractQueryMatchWindow(collapsed, query string, radius int) (string, bool) {
	bodyRunes := []rune(collapsed)
	if len(bodyRunes) == 0 {
		return "", false
	}
	primaryTerms, fallbackNGrams := collectSnippetMatchTerms(query)
	if len(primaryTerms) == 0 && len(fallbackNGrams) == 0 {
		return "", false
	}

	lowerBody := make([]rune, len(bodyRunes))
	for i, r := range bodyRunes {
		lowerBody[i] = unicode.ToLower(r)
	}

	bestStart, bestLen := findBestTermMatch(lowerBody, primaryTerms, false)
	if bestStart < 0 && len(fallbackNGrams) > 0 {
		bestStart, bestLen = findBestTermMatch(lowerBody, fallbackNGrams, true)
	}
	if bestStart < 0 {
		return "", false
	}

	winStart := max(0, bestStart-radius)
	winEnd := min(len(bodyRunes), bestStart+bestLen+radius)
	excerpt := strings.TrimSpace(string(bodyRunes[winStart:winEnd]))
	prefix := ""
	if winStart > 0 {
		prefix = "..."
	}
	suffix := ""
	if winEnd < len(bodyRunes) {
		suffix = "..."
	}
	return prefix + excerpt + suffix, true
}

func findBestTermMatch(lowerBody []rune, terms []string, preferLonger bool) (int, int) {
	bestStart := -1
	bestLen := 0
	for _, term := range terms {
		termRunes := []rune(term)
		if len(termRunes) == 0 || len(termRunes) > len(lowerBody) {
			continue
		}
		if preferLonger && bestStart >= 0 && len(termRunes) < bestLen {
			break
		}
		lowerTerm := make([]rune, len(termRunes))
		for i, r := range termRunes {
			lowerTerm[i] = unicode.ToLower(r)
		}
		idx := indexRuneSlice(lowerBody, lowerTerm)
		if idx < 0 {
			continue
		}
		if preferLonger {
			if bestStart < 0 || len(lowerTerm) > bestLen || (len(lowerTerm) == bestLen && idx < bestStart) {
				bestStart = idx
				bestLen = len(lowerTerm)
			}
		} else if bestStart < 0 || idx < bestStart || (idx == bestStart && len(lowerTerm) > bestLen) {
			bestStart = idx
			bestLen = len(lowerTerm)
		}
	}
	return bestStart, bestLen
}

func collectSnippetMatchTerms(query string) (primary []string, fallback []string) {
	trimmed := strings.TrimSpace(query)
	if trimmed == "" {
		return nil, nil
	}
	seen := make(map[string]struct{})
	add := func(dst *[]string, s string) {
		t := strings.TrimSpace(s)
		if t == "" {
			return
		}
		if utf8.RuneCountInString(t) < 2 && !containsHanRune(t) {
			return
		}
		key := strings.ToLower(t)
		if _, ok := seen[key]; ok {
			return
		}
		seen[key] = struct{}{}
		*dst = append(*dst, t)
	}
	add(&primary, trimmed)
	for _, id := range ExtractQueryIdentifiers(trimmed) {
		add(&primary, id)
	}
	for _, tok := range strings.Fields(trimmed) {
		cleaned := strings.TrimFunc(tok, func(r rune) bool {
			return !unicode.IsLetter(r) && !unicode.IsDigit(r) && r != '_' && r != '-' && r != '/' && r != '.'
		})
		add(&primary, cleaned)
	}
	for _, tok := range TokenizeQuery(trimmed) {
		add(&fallback, tok)
	}
	sort.SliceStable(fallback, func(i, j int) bool {
		return utf8.RuneCountInString(fallback[i]) > utf8.RuneCountInString(fallback[j])
	})
	return primary, fallback
}

func indexRuneSlice(haystack, needle []rune) int {
	n := len(needle)
	if n == 0 || n > len(haystack) {
		return -1
	}
	limit := len(haystack) - n
	first := needle[0]
	for i := 0; i <= limit; i++ {
		if haystack[i] != first {
			continue
		}
		match := true
		for j := 1; j < n; j++ {
			if haystack[i+j] != needle[j] {
				match = false
				break
			}
		}
		if match {
			return i
		}
	}
	return -1
}
