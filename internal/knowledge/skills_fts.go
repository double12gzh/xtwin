package knowledge

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"io"
	"io/fs"
	"math"
	"os"
	"path/filepath"
	"sort"
	"strings"

	"gopkg.in/yaml.v3"

	"github.com/double12gzh/xtwin/pkg/errcode"
	"github.com/double12gzh/xtwin/pkg/sdk"
)

const (
	maxSkillDocBytes          = 512 * 1024
	skillDocKindSkill         = "skill"
	skillDocKindReference     = "reference"
	skillOverlapSuggestUpdate = "update_skill_reference"
	skillOverlapSuggestNewRef = "new_skill_reference"
	skillOverlapSuggestRel    = "related"
	skillStrongOverlapRatio   = 0.35
	skillStrongBM25Threshold  = 3.5

	bm25K1 = 1.2
	bm25B  = 0.75

	weightSkillName = 6.0
	weightSkillTitl = 8.0
	weightSkillDesc = 5.0
	weightSkillBody = 1.5
)

// SkillDocument represents one scanned L1 plugin skill or reference Markdown file.
type SkillDocument struct {
	DocKey        string   `json:"doc_key"`
	SkillName     string   `json:"skill_name"`
	PackSlug      string   `json:"pack_slug"`
	DocKind       string   `json:"doc_kind"` // skill | reference
	RelPath       string   `json:"rel_path"`
	SourcePath    string   `json:"source_path"`
	Title         string   `json:"title"`
	Description   string   `json:"description"`
	Tags          []string `json:"tags,omitempty"`
	Content       string   `json:"content"`
	ContentSHA256 string   `json:"content_sha256"`
}

// SkillOverlapMatch describes an overlapping existing L1 plugin skill or reference document.
type SkillOverlapMatch struct {
	DocKey       string  `json:"doc_key"`
	SkillName    string  `json:"skill_name"`
	PackSlug     string  `json:"pack_slug"`
	DocKind      string  `json:"doc_kind"`
	RelPath      string  `json:"rel_path"`
	Title        string  `json:"title"`
	Description  string  `json:"description,omitempty"`
	BM25Score    float64 `json:"bm25_score"`
	OverlapRatio float64 `json:"overlap_ratio"`
	Suggestion   string  `json:"suggestion"`
}

type indexedSkillDoc struct {
	doc         SkillDocument
	nameTF      map[string]int
	titleTF     map[string]int
	descTF      map[string]int
	bodyTF      map[string]int
	nameLen     int
	titleLen    int
	descLen     int
	bodyLen     int
	allTokenSet map[string]struct{}
}

// SkillsFTSIndex is an in-memory BM25 + token-overlap index across installed L1 plugin SKILL.md
// and references/*.md files, built with strict os.Lstat confinement and zero CGO/external deps.
type SkillsFTSIndex struct {
	docs       []indexedSkillDoc
	avgNameLen float64
	avgTitlLen float64
	avgDescLen float64
	avgBodyLen float64
	docFreq    map[string]int
}

// CollectSkillDocuments deterministically scans `<pluginsDir>/<pack>/SKILL.md` and
// `<pluginsDir>/<pack>/references/*.md`, rejecting symlinks and path traversals.
func CollectSkillDocuments(pluginsDir string) ([]SkillDocument, error) {
	trimmed := strings.TrimSpace(pluginsDir)
	if trimmed == "" {
		return nil, nil
	}
	absPlugins, err := filepath.Abs(trimmed)
	if err != nil {
		return nil, errcode.ErrConfigInvalid.Wrap(err)
	}
	info, err := os.Lstat(absPlugins)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, errcode.ErrInternal.Wrap(err)
	}
	if info.Mode()&os.ModeSymlink != 0 || !info.IsDir() {
		return nil, errcode.ErrPluginInvalid.WithMsg("plugins_dir must be a real non-symlink directory")
	}

	entries, err := os.ReadDir(absPlugins)
	if err != nil {
		return nil, errcode.ErrInternal.Wrap(err)
	}
	sort.Slice(entries, func(i, j int) bool { return entries[i].Name() < entries[j].Name() })

	var docs []SkillDocument
	for _, entry := range entries {
		packSlug := entry.Name()
		if strings.HasPrefix(packSlug, ".") || !entry.IsDir() {
			continue
		}
		packDir := filepath.Join(absPlugins, packSlug)
		pInfo, lErr := os.Lstat(packDir)
		if lErr != nil || pInfo.Mode()&os.ModeSymlink != 0 || !pInfo.IsDir() {
			continue
		}

		skillName := packSlug
		manifestDesc := ""
		if mfBytes, mfErr := readConfinedSkillFile(packDir, "plugin.yaml"); mfErr == nil && len(mfBytes) > 0 {
			var mf sdk.PluginManifest
			if yaml.Unmarshal(mfBytes, &mf) == nil {
				if s := strings.TrimSpace(mf.Name); s != "" {
					skillName = s
				}
				manifestDesc = strings.TrimSpace(mf.Description)
			}
		}

		skillPath := filepath.Join(packDir, "SKILL.md")
		hasSkillMD := false
		if rawSkill, sErr := readConfinedSkillFile(packDir, "SKILL.md"); sErr == nil && len(rawSkill) > 0 {
			hasSkillMD = true
			doc := buildSkillDocument(packSlug, skillName, skillDocKindSkill, packSlug+"/SKILL.md", skillPath, manifestDesc, rawSkill)
			if doc.SkillName != "" {
				skillName = doc.SkillName
			}
			docs = append(docs, doc)
		}

		refsDir := filepath.Join(packDir, "references")
		rInfo, rErr := os.Lstat(refsDir)
		if rErr != nil || rInfo.Mode()&os.ModeSymlink != 0 || !rInfo.IsDir() {
			continue
		}

		var refRelPaths []string
		_ = filepath.WalkDir(refsDir, func(curr string, d fs.DirEntry, walkErr error) error {
			if walkErr != nil {
				return walkErr
			}
			if curr == refsDir || d == nil {
				return nil
			}
			if strings.HasPrefix(d.Name(), ".") {
				if d.IsDir() {
					return filepath.SkipDir
				}
				return nil
			}
			fi, fErr := os.Lstat(curr)
			if fErr != nil || fi.Mode()&os.ModeSymlink != 0 {
				if d.IsDir() {
					return filepath.SkipDir
				}
				return nil
			}
			if fi.IsDir() || !fi.Mode().IsRegular() {
				return nil
			}
			if !strings.EqualFold(filepath.Ext(curr), ".md") {
				return nil
			}
			if rel, rErr := filepath.Rel(packDir, curr); rErr == nil {
				refRelPaths = append(refRelPaths, filepath.ToSlash(rel))
			}
			return nil
		})
		sort.Strings(refRelPaths)
		if !hasSkillMD && len(refRelPaths) == 0 {
			continue
		}
		for _, relInPack := range refRelPaths {
			rawRef, refErr := readConfinedSkillFile(packDir, filepath.FromSlash(relInPack))
			if refErr != nil || len(rawRef) == 0 {
				continue
			}
			doc := buildSkillDocument(
				packSlug,
				skillName,
				skillDocKindReference,
				packSlug+"/"+relInPack,
				filepath.Join(packDir, filepath.FromSlash(relInPack)),
				"",
				rawRef,
			)
			docs = append(docs, doc)
		}
	}

	sort.Slice(docs, func(i, j int) bool { return docs[i].DocKey < docs[j].DocKey })
	return docs, nil
}

func readConfinedSkillFile(baseDir, relPath string) ([]byte, error) {
	if filepath.IsAbs(relPath) {
		return nil, errcode.ErrPluginInvalid.WithMsg("skill file path must be relative")
	}
	target := filepath.Clean(filepath.Join(baseDir, relPath))
	rel, err := filepath.Rel(baseDir, target)
	if err != nil || rel == "." || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
		return nil, errcode.ErrPluginInvalid.WithMsg("skill file path escapes pack directory")
	}
	cur := baseDir
	for _, seg := range strings.Split(rel, string(filepath.Separator)) {
		cur = filepath.Join(cur, seg)
		fi, lErr := os.Lstat(cur)
		if lErr != nil {
			return nil, lErr
		}
		if fi.Mode()&os.ModeSymlink != 0 {
			return nil, errcode.ErrPluginInvalid.WithMsg("symlinks disallowed in skill pack")
		}
	}
	fi, err := os.Lstat(target)
	if err != nil {
		return nil, err
	}
	if !fi.Mode().IsRegular() || fi.Size() > maxSkillDocBytes {
		return nil, errcode.ErrPluginInvalid.WithMsg("invalid or oversized skill file")
	}
	f, err := os.Open(target) // #nosec G304 -- Lstat-verified regular file confined inside baseDir
	if err != nil {
		return nil, err
	}
	defer func() { _ = f.Close() }()
	data, err := io.ReadAll(io.LimitReader(f, maxSkillDocBytes+1))
	if err != nil {
		return nil, err
	}
	if len(data) > maxSkillDocBytes {
		return nil, errcode.ErrPluginInvalid.WithMsg("skill file exceeds max size")
	}
	return data, nil
}

func buildSkillDocument(packSlug, skillName, docKind, docKey, sourcePath, fallbackDesc string, rawBytes []byte) SkillDocument {
	sum := sha256.Sum256(rawBytes)
	shaHex := hex.EncodeToString(sum[:])

	parsed, parseErr := ParseDocument(rawBytes)
	body := string(rawBytes)
	title := ""
	desc := strings.TrimSpace(fallbackDesc)
	var tags []string
	if parseErr == nil {
		body = parsed.Body
		title = strings.TrimSpace(parsed.Frontmatter.Title)
		if s := strings.TrimSpace(parsed.Frontmatter.Summary); s != "" {
			desc = s
		}
		tags = append(tags, parsed.Frontmatter.Tags...)
		if docKind == skillDocKindSkill {
			if fmName, ok := extractSkillFrontmatterField(parsed.RawYAML, "name"); ok && fmName != "" {
				skillName = fmName
			}
			if fmDesc, ok := extractSkillFrontmatterField(parsed.RawYAML, "description"); ok && fmDesc != "" {
				desc = fmDesc
			}
		}
	}

	if title == "" {
		title = extractFirstMarkdownHeading(body)
	}
	if title == "" {
		title = filenameStem(docKey)
	}
	if desc == "" {
		desc = firstSentence(stripMarkdownHeadings(body), 240)
	}
	tags = append(tags, skillName, packSlug, docKind)
	if docKind == skillDocKindReference {
		tags = append(tags, filenameStem(docKey))
	}

	return SkillDocument{
		DocKey:        docKey,
		SkillName:     skillName,
		PackSlug:      packSlug,
		DocKind:       docKind,
		RelPath:       docKey,
		SourcePath:    sourcePath,
		Title:         title,
		Description:   desc,
		Tags:          dedupeStrings(tags),
		Content:       strings.TrimSpace(body),
		ContentSHA256: shaHex,
	}
}

func extractSkillFrontmatterField(rawYAML, key string) (string, bool) {
	if strings.TrimSpace(rawYAML) == "" {
		return "", false
	}
	var m map[string]any
	if yaml.Unmarshal([]byte(rawYAML), &m) != nil || m == nil {
		return "", false
	}
	val, ok := m[key]
	if !ok {
		return "", false
	}
	s, ok := val.(string)
	if !ok {
		return "", false
	}
	return strings.TrimSpace(s), true
}

// BuildSkillsFTSIndex scans pluginsDir and builds an in-memory weighted BM25 overlap index.
func BuildSkillsFTSIndex(pluginsDir string) (*SkillsFTSIndex, error) {
	rawDocs, err := CollectSkillDocuments(pluginsDir)
	if err != nil {
		return nil, err
	}
	return NewSkillsFTSIndex(rawDocs), nil
}

// NewSkillsFTSIndex constructs a weighted BM25 index from a pre-collected slice of SkillDocuments.
func NewSkillsFTSIndex(rawDocs []SkillDocument) *SkillsFTSIndex {
	idx := &SkillsFTSIndex{
		docs:    make([]indexedSkillDoc, 0, len(rawDocs)),
		docFreq: make(map[string]int),
	}
	if len(rawDocs) == 0 {
		return idx
	}

	var sumName, sumTitl, sumDesc, sumBody int
	for _, doc := range rawDocs {
		nameToks := strings.Fields(Tokenize(doc.SkillName + " " + doc.RelPath + " " + strings.Join(doc.Tags, " ")))
		titleToks := strings.Fields(Tokenize(doc.Title))
		descToks := strings.Fields(Tokenize(doc.Description))
		bodyToks := strings.Fields(Tokenize(truncateRunes(doc.Content, 16000)))

		nameTF := termFreqMap(nameToks)
		titleTF := termFreqMap(titleToks)
		descTF := termFreqMap(descToks)
		bodyTF := termFreqMap(bodyToks)

		allSet := make(map[string]struct{}, len(nameTF)+len(titleTF)+len(descTF)+len(bodyTF))
		for k := range nameTF {
			allSet[k] = struct{}{}
		}
		for k := range titleTF {
			allSet[k] = struct{}{}
		}
		for k := range descTF {
			allSet[k] = struct{}{}
		}
		for k := range bodyTF {
			allSet[k] = struct{}{}
		}
		for k := range allSet {
			idx.docFreq[k]++
		}

		sumName += len(nameToks)
		sumTitl += len(titleToks)
		sumDesc += len(descToks)
		sumBody += len(bodyToks)

		idx.docs = append(idx.docs, indexedSkillDoc{
			doc:         doc,
			nameTF:      nameTF,
			titleTF:     titleTF,
			descTF:      descTF,
			bodyTF:      bodyTF,
			nameLen:     len(nameToks),
			titleLen:    len(titleToks),
			descLen:     len(descToks),
			bodyLen:     len(bodyToks),
			allTokenSet: allSet,
		})
	}

	n := float64(len(idx.docs))
	idx.avgNameLen = math.Max(1.0, float64(sumName)/n)
	idx.avgTitlLen = math.Max(1.0, float64(sumTitl)/n)
	idx.avgDescLen = math.Max(1.0, float64(sumDesc)/n)
	idx.avgBodyLen = math.Max(1.0, float64(sumBody)/n)
	return idx
}

// Documents returns a copy of all indexed SkillDocuments.
func (idx *SkillsFTSIndex) Documents() []SkillDocument {
	if idx == nil || len(idx.docs) == 0 {
		return nil
	}
	out := make([]SkillDocument, len(idx.docs))
	for i, d := range idx.docs {
		out[i] = d.doc
	}
	return out
}

// Search scores indexed skill documents against query using weighted Okapi BM25 + token overlap ratio.
func (idx *SkillsFTSIndex) Search(query string, limit int) []SkillOverlapMatch {
	if idx == nil || len(idx.docs) == 0 {
		return nil
	}
	qToks := TokenizeQuery(query)
	if len(qToks) == 0 {
		return nil
	}
	if limit <= 0 {
		limit = overlapTopK
	}

	qSet := tokenSet(qToks)
	nDocs := float64(len(idx.docs))
	matches := make([]SkillOverlapMatch, 0, len(idx.docs))

	for _, d := range idx.docs {
		var score float64
		for _, term := range qToks {
			df := idx.docFreq[term]
			if df == 0 {
				continue
			}
			idf := math.Log(1.0 + (nDocs-float64(df)+0.5)/(float64(df)+0.5))
			score += weightSkillName * bm25Field(d.nameTF[term], d.nameLen, idx.avgNameLen, idf)
			score += weightSkillTitl * bm25Field(d.titleTF[term], d.titleLen, idx.avgTitlLen, idf)
			score += weightSkillDesc * bm25Field(d.descTF[term], d.descLen, idx.avgDescLen, idf)
			score += weightSkillBody * bm25Field(d.bodyTF[term], d.bodyLen, idx.avgBodyLen, idf)
		}
		if score <= 0 {
			continue
		}
		ratio := overlapCoefficient(qSet, d.allTokenSet)
		suggestion := skillOverlapSuggestRel
		switch d.doc.DocKind {
		case skillDocKindReference:
			if ratio >= skillStrongOverlapRatio || (sharedTokenCount(qSet, d.allTokenSet) >= 2 && score >= 1.5) {
				suggestion = skillOverlapSuggestUpdate
			}
		case skillDocKindSkill:
			if ratio >= skillStrongOverlapRatio || score >= skillStrongBM25Threshold {
				suggestion = skillOverlapSuggestNewRef
			}
		}
		matches = append(matches, SkillOverlapMatch{
			DocKey:       d.doc.DocKey,
			SkillName:    d.doc.SkillName,
			PackSlug:     d.doc.PackSlug,
			DocKind:      d.doc.DocKind,
			RelPath:      d.doc.RelPath,
			Title:        d.doc.Title,
			Description:  d.doc.Description,
			BM25Score:    math.Round(score*1e6) / 1e6,
			OverlapRatio: math.Round(ratio*1e4) / 1e4,
			Suggestion:   suggestion,
		})
	}

	sort.Slice(matches, func(i, j int) bool {
		if matches[i].BM25Score != matches[j].BM25Score {
			return matches[i].BM25Score > matches[j].BM25Score
		}
		if matches[i].OverlapRatio != matches[j].OverlapRatio {
			return matches[i].OverlapRatio > matches[j].OverlapRatio
		}
		return matches[i].DocKey < matches[j].DocKey
	})
	if len(matches) > limit {
		matches = matches[:limit]
	}
	return matches
}

func bm25Field(tf, docLen int, avgLen, idf float64) float64 {
	if tf <= 0 {
		return 0
	}
	f := float64(tf)
	norm := 1.0 - bm25B + bm25B*(float64(docLen)/math.Max(1.0, avgLen))
	return idf * (f * (bm25K1 + 1.0)) / (f + bm25K1*norm)
}

func termFreqMap(tokens []string) map[string]int {
	tf := make(map[string]int, len(tokens))
	for _, t := range tokens {
		if t != "" {
			tf[t]++
		}
	}
	return tf
}

func sharedTokenCount(a, b map[string]struct{}) int {
	cnt := 0
	for k := range a {
		if _, ok := b[k]; ok {
			cnt++
		}
	}
	return cnt
}

func dedupeStrings(in []string) []string {
	seen := make(map[string]struct{}, len(in))
	out := make([]string, 0, len(in))
	for _, raw := range in {
		s := strings.TrimSpace(raw)
		if s == "" {
			continue
		}
		if _, ok := seen[s]; ok {
			continue
		}
		seen[s] = struct{}{}
		out = append(out, s)
	}
	return out
}
