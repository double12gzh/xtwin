package knowledge

import (
	"bytes"
	"context"
	"encoding/json"
	"path"
	"sort"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"go.uber.org/zap"

	"github.com/double12gzh/xtwin/internal/store"
	"github.com/double12gzh/xtwin/pkg/errcode"
	"github.com/double12gzh/xtwin/pkg/logger"
)

const (
	// DraftVerificationBanner flags draft or unverified notes in search results.
	DraftVerificationBanner = "[Draft - 待人工核验]"

	defaultSearchTopK = 5
	maxSearchTopK     = 50
	minCandidateLimit = 50
	rrfK              = 60.0
	maxSnippetRunes   = 240

	exactBonusMax  = 0.015
	exactBonusHalf = 25.0

	pathBonusExact    = 0.048
	pathBonusSlash    = 0.025
	pathBonusBoundary = 0.020
	pathBonusStemOnly = 0.012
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
	NoteID       string   `json:"note_id"`
	VaultID      string   `json:"vault_id"`
	RelPath      string   `json:"rel_path"`
	Title        string   `json:"title"`
	Status       string   `json:"status"`
	CurationTier string   `json:"curation_tier"`
	Tags         []string `json:"tags,omitempty"`
	Summary      string   `json:"summary,omitempty"`
	Snippet      string   `json:"snippet,omitempty"`
	DeepLink     string   `json:"deep_link"`
	DraftBanner  string   `json:"draft_banner,omitempty"`
	Score        float64  `json:"score"`
	FTSScore     float64  `json:"fts_score,omitempty"`
	FTSRank      int      `json:"fts_rank,omitempty"`
	ExactScore   float64  `json:"exact_score,omitempty"`
	ExactRank    int      `json:"exact_rank,omitempty"`
	VectorScore  float64  `json:"vector_score,omitempty"`
	VectorRank   int      `json:"vector_rank,omitempty"`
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

// Searcher executes 3-way hybrid RRF (k=60) retrieval over SQLite FTS5 BM25,
// exact identifier/path/tag matching, and optional Fail-Open cosine similarity.
type Searcher struct {
	store    store.KnowledgeStore
	vaults   map[string]VaultProvider
	embedder *Embedder
	nowFn    func() time.Time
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

// Search executes 3-way hybrid RRF retrieval with hard SQL filters, governance scoring,
// draft verification banners, and synchronous Fail-Open telemetry recording.
func (s *Searcher) Search(ctx context.Context, req SearchRequest) (SearchResult, error) {
	if s == nil || s.store == nil {
		return SearchResult{}, errcode.ErrParamMissing.WithMsg("searcher store is required")
	}
	trimmedQuery := strings.TrimSpace(req.Query)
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

	ranked := scoreAndSortCandidates(candidates)
	if len(ranked) > topK {
		ranked = ranked[:topK]
	}

	hits := make([]SearchHit, 0, len(ranked))
	for _, c := range ranked {
		hits = append(hits, s.buildSearchHit(c))
	}
	result.Hits = hits
	result.Total = len(hits)

	if !req.SkipTelemetry && len(hits) > 0 {
		s.recordSearchTelemetry(ctx, req.TelemetrySource, hits)
	}
	return result, nil
}

type rrfCandidate struct {
	note        store.KBNote
	tags        []string
	ftsScore    float64
	ftsRank     int
	exactScore  float64
	exactRank   int
	pathBonus   float64
	vectorScore float64
	vectorRank  int
	totalScore  float64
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

	cached, listErr := s.store.ListKBEmbeddings(ctx, filter.VaultID, s.embedder.Model())
	if listErr != nil {
		logger.Warn(
			ctx,
			"fail-open embedding cache list failed; using lexical retrieval",
			zap.String("vault_id", filter.VaultID),
			zap.String("error", logger.RedactSecrets(listErr.Error())),
		)
		return false, true
	}
	if len(cached) == 0 {
		return false, false
	}

	queryVec, embErr := s.embedder.EmbedOne(ctx, trimmedQuery)
	if embErr != nil || len(queryVec) == 0 {
		errText := "empty embedding vector"
		if embErr != nil {
			errText = logger.RedactSecrets(embErr.Error())
		}
		logger.Warn(
			ctx,
			"fail-open embedding query failed; using lexical retrieval",
			zap.String("vault_id", filter.VaultID),
			zap.String("error", errText),
		)
		return false, true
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

func scoreAndSortCandidates(candidates map[string]*rrfCandidate) []*rrfCandidate {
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

func (s *Searcher) buildSearchHit(c *rrfCandidate) SearchHit {
	note := c.note
	deepLink := note.RelPath
	if v, ok := s.vaults[note.VaultID]; ok && v != nil {
		deepLink = v.DeepLink(note.RelPath)
	}

	draftBanner := ""
	if note.Status == store.KBStatusDraft ||
		note.CurationTier == store.KBTierCurated ||
		note.CurationTier == store.KBTierRawCandidate {
		draftBanner = DraftVerificationBanner
	}

	snippet := buildSearchSnippet(note)
	return SearchHit{
		NoteID:       note.ID,
		VaultID:      note.VaultID,
		RelPath:      note.RelPath,
		Title:        note.Title,
		Status:       note.Status,
		CurationTier: note.CurationTier,
		Tags:         c.tags,
		Summary:      note.Summary,
		Snippet:      snippet,
		DeepLink:     deepLink,
		DraftBanner:  draftBanner,
		Score:        c.totalScore,
		FTSScore:     c.ftsScore,
		FTSRank:      c.ftsRank,
		ExactScore:   c.exactScore,
		ExactRank:    c.exactRank,
		VectorScore:  c.vectorScore,
		VectorRank:   c.vectorRank,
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
			score += 6.0
		}
		if normStem == normFullQuery {
			score += 6.0
		}
		if normPathNoExt == normFullQuery {
			score += 10.0
		}
		for _, nt := range normTags {
			if nt == normFullQuery {
				score += 4.0
				break
			}
		}
	}

	for _, qp := range queryPaths {
		switch {
		case normPathNoExt == qp:
			score += 10.0
			if pathBonus < pathBonusExact {
				pathBonus = pathBonusExact
			}
		case strings.HasSuffix(normPathNoExt, "/"+qp):
			score += 8.0
			if pathBonus < pathBonusSlash {
				pathBonus = pathBonusSlash
			}
		case hasPathSuffixAtBoundary(normPathNoExt, qp):
			score += 6.0
			if pathBonus < pathBonusBoundary {
				pathBonus = pathBonusBoundary
			}
		}
		if qpStem := normalizeDashLower(path.Base(qp)); qpStem != "" && normStem == qpStem {
			score += 6.0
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
				score += 4.0
				break
			}
		}
		switch {
		case normStem == normIdent:
			score += 6.0
		case containsIdentTerm(normStem, normIdent):
			score += 3.0
		case containsIdentTerm(normFolder, normIdent):
			score += 0.25
		}
		if containsIdentTerm(normTitle, normIdent) {
			score += 5.0
		}
		if containsIdentTerm(normSummary, normIdent) {
			score += 2.5
		}
		if containsIdentTerm(normBody, normIdent) {
			score += 1.5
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
	src := strings.TrimSpace(note.BodyPreview)
	if src == "" {
		src = strings.TrimSpace(note.Summary)
	}
	if src == "" {
		src = path.Base(note.RelPath)
	}
	collapsed := strings.Join(strings.Fields(src), " ")
	return truncateRunes(collapsed, maxSnippetRunes)
}
