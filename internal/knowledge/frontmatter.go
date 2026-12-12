// Package knowledge implements XTwin's pure-Go local/Git Markdown knowledge engine,
// lossless YAML frontmatter & WikiLink processing, and incremental vault synchronization.
package knowledge

import (
	"bytes"
	"fmt"
	"sort"
	"strings"
	"time"

	"gopkg.in/yaml.v3"

	"github.com/double12gzh/xtwin/internal/kernel/guard"
	"github.com/double12gzh/xtwin/internal/store"
	"github.com/double12gzh/xtwin/pkg/errcode"
)

// Standard YAML frontmatter field keys.
const (
	FMKeyTitle        = "title"
	FMKeyStatus       = "status"
	FMKeyCurationTier = "curation_tier"
	FMKeyTags         = "tags"
	FMKeySummary      = "summary"
	FMKeyValidUntil   = "valid_until"
	FMKeySupersededBy = "superseded_by"
	FMKeySourceRefs   = "source_refs"
	FMKeyCodeRefs     = "code_refs"
)

const (
	utf8BOM            = "\xEF\xBB\xBF"
	fmDelimiterDash    = "---"
	fmDelimiterDot     = "..."
	yamlTagStr         = "!!str"
	yamlTagSeq         = "!!seq"
	yamlTagNull        = "!!null"
	yamlTagTimestamp   = "!!timestamp"
	dateLayoutISO      = "2006-01-02"
	defaultLineEnding  = "\n"
	crlfLineEnding     = "\r\n"
	markdownExtension  = ".md"
	wikiLinkOpenToken  = "[["
	wikiLinkCloseToken = "]]"
)

// Frontmatter captures the standard XTwin knowledge metadata fields.
type Frontmatter struct {
	Title        string   `yaml:"title,omitempty"`
	Status       string   `yaml:"status,omitempty"`
	CurationTier string   `yaml:"curation_tier,omitempty"`
	Tags         []string `yaml:"tags,omitempty"`
	Summary      string   `yaml:"summary,omitempty"`
	ValidUntil   string   `yaml:"valid_until,omitempty"`
	SupersededBy string   `yaml:"superseded_by,omitempty"`
	SourceRefs   []string `yaml:"source_refs,omitempty"`
	CodeRefs     []string `yaml:"code_refs,omitempty"`
}

// Document represents a parsed Markdown note with a lossless YAML AST when frontmatter is present.
type Document struct {
	Frontmatter    Frontmatter
	HasFrontmatter bool
	Body           string
	LineEnding     string
	RawYAML        string
	hasBOM         bool
	docNode        *yaml.Node
}

// WikiLink represents a parsed Obsidian-style [[target#heading|alias]] link.
type WikiLink struct {
	Raw     string `json:"raw"`
	Target  string `json:"target"`
	Heading string `json:"heading,omitempty"`
	Alias   string `json:"alias,omitempty"`
	Embed   bool   `json:"embed,omitempty"`
}

// ParseDocument parses raw Markdown bytes, preserving YAML key ordering, comments, and unknown keys via yaml.Node.
func ParseDocument(raw []byte) (Document, error) {
	doc := Document{
		LineEnding: defaultLineEnding,
	}

	work := raw
	if bytes.HasPrefix(work, []byte(utf8BOM)) {
		doc.hasBOM = true
		work = work[len(utf8BOM):]
	}
	if bytes.Contains(work, []byte(crlfLineEnding)) {
		doc.LineEnding = crlfLineEnding
	}

	fmStart, fmEnd, bodyStart, found, err := scanFrontmatterOffsets(string(work))
	if err != nil {
		return Document{}, err
	}
	if !found {
		doc.HasFrontmatter = false
		doc.Body = guard.SanitizeInvisibleUnicode(string(work))
		return doc, nil
	}

	doc.HasFrontmatter = true
	doc.RawYAML = guard.SanitizeInvisibleUnicode(string(work[fmStart:fmEnd]))
	doc.Body = guard.SanitizeInvisibleUnicode(string(work[bodyStart:]))

	var root yaml.Node
	if strings.TrimSpace(doc.RawYAML) == "" {
		doc.docNode = newEmptyDocNode()
		return doc, nil
	}
	if err := yaml.Unmarshal([]byte(doc.RawYAML), &root); err != nil {
		return Document{}, errcode.ErrParamInvalid.WithMsg("invalid YAML frontmatter").Wrap(err)
	}
	if root.Kind == 0 {
		// Comment-only frontmatter.
		doc.docNode = newEmptyDocNode()
		if comment := normalizeCommentOnlyYAML(doc.RawYAML); comment != "" {
			doc.docNode.HeadComment = comment
		}
		return doc, nil
	}
	if root.Kind != yaml.DocumentNode || len(root.Content) == 0 || root.Content[0].Kind != yaml.MappingNode {
		return Document{}, errcode.ErrParamInvalid.WithMsg("frontmatter root must be a YAML mapping")
	}

	sanitizeYAMLNode(&root)
	doc.docNode = &root
	fm, err := extractFrontmatter(root.Content[0])
	if err != nil {
		return Document{}, err
	}
	doc.Frontmatter = fm
	return doc, nil
}

// SetField updates or appends a single frontmatter field in-place on the underlying yaml.Node AST.
func (d *Document) SetField(key string, value any) error {
	k := strings.TrimSpace(guard.SanitizeInvisibleUnicode(key))
	if k == "" {
		return errcode.ErrParamMissing.WithMsg("frontmatter key is required")
	}
	if d.docNode == nil || d.docNode.Kind != yaml.DocumentNode || len(d.docNode.Content) == 0 {
		d.docNode = newEmptyDocNode()
	}
	mapping := d.docNode.Content[0]
	if mapping.Kind != yaml.MappingNode {
		return errcode.ErrParamInvalid.WithMsg("frontmatter root must be a YAML mapping")
	}
	d.HasFrontmatter = true

	cleanValue := sanitizeFrontmatterValue(value)
	if err := validateStandardField(k, cleanValue); err != nil {
		return err
	}

	valNode, err := buildScalarOrSeqNode(cleanValue)
	if err != nil {
		return err
	}
	upsertMappingNode(mapping, k, valNode)
	syncStructField(&d.Frontmatter, k, cleanValue)
	return nil
}

// SetFields updates multiple frontmatter fields deterministically in sorted key order.
func (d *Document) SetFields(updates map[string]any) error {
	if len(updates) == 0 {
		return nil
	}
	keys := make([]string, 0, len(updates))
	for k := range updates {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, k := range keys {
		if err := d.SetField(k, updates[k]); err != nil {
			return err
		}
	}
	return nil
}

// Render serializes the document back to Markdown bytes, preserving frontmatter order/unknown keys and body verbatim.
func (d Document) Render() ([]byte, error) {
	var prefix string
	if d.hasBOM {
		prefix = utf8BOM
	}
	if !d.HasFrontmatter {
		return []byte(prefix + d.Body), nil
	}

	eol := d.LineEnding
	if eol == "" {
		eol = defaultLineEnding
	}

	if d.docNode == nil || len(d.docNode.Content) == 0 || len(d.docNode.Content[0].Content) == 0 {
		if strings.TrimSpace(d.RawYAML) != "" {
			rawOut := d.RawYAML
			if !strings.HasSuffix(rawOut, "\n") {
				rawOut += eol
			}
			return []byte(prefix + fmDelimiterDash + eol + rawOut + fmDelimiterDash + eol + d.Body), nil
		}
		return []byte(prefix + fmDelimiterDash + eol + fmDelimiterDash + eol + d.Body), nil
	}

	var buf bytes.Buffer
	enc := yaml.NewEncoder(&buf)
	enc.SetIndent(2)
	if err := enc.Encode(d.docNode); err != nil {
		_ = enc.Close()
		return nil, errcode.ErrInternal.WithMsg("failed to encode YAML frontmatter").Wrap(err)
	}
	if err := enc.Close(); err != nil {
		return nil, errcode.ErrInternal.WithMsg("failed to finalize YAML frontmatter").Wrap(err)
	}

	yamlOut := buf.String()
	if eol == crlfLineEnding {
		yamlOut = strings.ReplaceAll(yamlOut, crlfLineEnding, defaultLineEnding)
		yamlOut = strings.ReplaceAll(yamlOut, defaultLineEnding, crlfLineEnding)
	}
	if yamlOut != "" && !strings.HasSuffix(yamlOut, eol) {
		yamlOut += eol
	}

	return []byte(prefix + fmDelimiterDash + eol + yamlOut + fmDelimiterDash + eol + d.Body), nil
}

// UpdateFrontmatter parses raw Markdown, applies updates losslessly in-place, and renders the updated bytes.
func UpdateFrontmatter(raw []byte, updates map[string]any) ([]byte, error) {
	doc, err := ParseDocument(raw)
	if err != nil {
		return nil, err
	}
	if err := doc.SetFields(updates); err != nil {
		return nil, err
	}
	return doc.Render()
}

// ExtractWikiLinks returns all [[target#heading|alias]] links in md outside YAML frontmatter,
// fenced code blocks (``` / ~~~), and inline code spans.
func ExtractWikiLinks(md string) []WikiLink {
	var links []WikiLink
	bodyStart := frontmatterBodyOffset(md)
	if bodyStart >= len(md) {
		return nil
	}
	scanMarkdownBody(md[bodyStart:], func(line string) string {
		scanLineWikiLinks(line, false, "", "", func(wl WikiLink) string {
			links = append(links, wl)
			return wl.Raw
		})
		return line
	})
	return links
}

// ExtractWikiLinkTargets returns deduplicated normalized WikiLink targets in order of appearance.
func ExtractWikiLinkTargets(md string) []string {
	links := ExtractWikiLinks(md)
	if len(links) == 0 {
		return nil
	}
	seen := make(map[string]struct{}, len(links))
	targets := make([]string, 0, len(links))
	for _, wl := range links {
		if _, ok := seen[wl.Target]; ok {
			continue
		}
		seen[wl.Target] = struct{}{}
		targets = append(targets, wl.Target)
	}
	return targets
}

// RewriteWikiLinks rewrites exact matches of oldTarget to newTarget outside YAML frontmatter,
// fenced code blocks (``` / ~~~), and inline code spans, preserving #heading and |alias.
func RewriteWikiLinks(md, oldTarget, newTarget string) (string, bool) {
	oldNorm := normalizeWikiTarget(oldTarget)
	newNorm := normalizeWikiTarget(newTarget)
	if oldNorm == "" || newNorm == "" || oldNorm == newNorm {
		return md, false
	}

	bodyStart := frontmatterBodyOffset(md)
	if bodyStart >= len(md) {
		return md, false
	}

	changed := false
	rewrittenBody := scanMarkdownBody(md[bodyStart:], func(line string) string {
		out, lineChanged := scanLineWikiLinks(line, true, oldNorm, newNorm, nil)
		if lineChanged {
			changed = true
		}
		return out
	})
	if !changed {
		return md, false
	}
	return md[:bodyStart] + rewrittenBody, true
}

func scanFrontmatterOffsets(s string) (fmStart, fmEnd, bodyStart int, found bool, err error) {
	if s == "" {
		return 0, 0, 0, false, nil
	}
	line1End, nextPos := nextLineBounds(s, 0)
	line1 := strings.TrimRight(strings.TrimSuffix(s[:line1End], "\r"), " \t")
	if line1 != fmDelimiterDash {
		return 0, 0, 0, false, nil
	}
	if nextPos >= len(s) {
		return 0, 0, 0, false, errcode.ErrParamInvalid.WithMsg("unterminated YAML frontmatter")
	}

	fmStart = nextPos
	pos := nextPos
	for pos < len(s) {
		lineEnd, afterLine := nextLineBounds(s, pos)
		trimmed := strings.TrimRight(strings.TrimSuffix(s[pos:lineEnd], "\r"), " \t")
		if trimmed == fmDelimiterDash || trimmed == fmDelimiterDot {
			return fmStart, pos, afterLine, true, nil
		}
		pos = afterLine
	}
	return 0, 0, 0, false, errcode.ErrParamInvalid.WithMsg("unterminated YAML frontmatter")
}

func frontmatterBodyOffset(md string) int {
	offset := 0
	if strings.HasPrefix(md, utf8BOM) {
		offset = len(utf8BOM)
	}
	_, _, bodyStart, found, err := scanFrontmatterOffsets(md[offset:])
	if err != nil || !found {
		return 0
	}
	return offset + bodyStart
}

func nextLineBounds(s string, start int) (lineEnd, nextPos int) {
	idx := strings.IndexByte(s[start:], '\n')
	if idx < 0 {
		return len(s), len(s)
	}
	return start + idx, start + idx + 1
}

func normalizeCommentOnlyYAML(raw string) string {
	norm := strings.ReplaceAll(raw, crlfLineEnding, defaultLineEnding)
	norm = strings.Trim(norm, "\n")
	if strings.TrimSpace(norm) == "" {
		return ""
	}
	lines := strings.Split(norm, "\n")
	for i, line := range lines {
		trimmed := strings.TrimLeft(line, " \t")
		if strings.HasPrefix(trimmed, "#") {
			lines[i] = trimmed
		} else if strings.TrimSpace(line) == "" {
			lines[i] = ""
		}
	}
	return strings.Join(lines, "\n")
}

func newEmptyDocNode() *yaml.Node {
	return &yaml.Node{
		Kind: yaml.DocumentNode,
		Content: []*yaml.Node{
			{
				Kind: yaml.MappingNode,
				Tag:  "!!map",
			},
		},
	}
}

func extractFrontmatter(mapping *yaml.Node) (Frontmatter, error) {
	var fm Frontmatter
	for i := 0; i+1 < len(mapping.Content); i += 2 {
		kNode := mapping.Content[i]
		vNode := mapping.Content[i+1]
		switch kNode.Value {
		case FMKeyTitle:
			fm.Title = scalarString(vNode)
		case FMKeyStatus:
			fm.Status = strings.TrimSpace(scalarString(vNode))
		case FMKeyCurationTier:
			fm.CurationTier = strings.TrimSpace(scalarString(vNode))
		case FMKeyTags:
			fm.Tags = stringSliceFromNode(vNode)
		case FMKeySummary:
			fm.Summary = scalarString(vNode)
		case FMKeyValidUntil:
			vu, err := parseValidUntilNode(vNode)
			if err != nil {
				return Frontmatter{}, err
			}
			fm.ValidUntil = vu
		case FMKeySupersededBy:
			fm.SupersededBy = strings.TrimSpace(scalarString(vNode))
		case FMKeySourceRefs:
			fm.SourceRefs = stringSliceFromNode(vNode)
		case FMKeyCodeRefs:
			fm.CodeRefs = stringSliceFromNode(vNode)
		}
	}

	if fm.Status != "" && !isValidStatusValue(fm.Status) {
		return Frontmatter{}, errcode.ErrParamInvalid.WithMsg(fmt.Sprintf("invalid frontmatter status %q", fm.Status))
	}
	if fm.CurationTier != "" && !isValidCurationTierValue(fm.CurationTier) {
		return Frontmatter{}, errcode.ErrParamInvalid.WithMsg(fmt.Sprintf("invalid frontmatter curation_tier %q", fm.CurationTier))
	}
	return fm, nil
}

func scalarString(n *yaml.Node) string {
	if n == nil || n.Kind != yaml.ScalarNode || n.Tag == yamlTagNull {
		return ""
	}
	return n.Value
}

func stringSliceFromNode(n *yaml.Node) []string {
	if n == nil || n.Tag == yamlTagNull {
		return nil
	}
	switch n.Kind {
	case yaml.SequenceNode:
		out := make([]string, 0, len(n.Content))
		for _, item := range n.Content {
			if item != nil && item.Kind == yaml.ScalarNode && item.Tag != yamlTagNull {
				if trimmed := strings.TrimSpace(item.Value); trimmed != "" {
					out = append(out, trimmed)
				}
			}
		}
		return out
	case yaml.ScalarNode:
		raw := strings.TrimSpace(n.Value)
		if raw == "" {
			return nil
		}
		parts := strings.Split(raw, ",")
		out := make([]string, 0, len(parts))
		for _, p := range parts {
			if trimmed := strings.TrimSpace(p); trimmed != "" {
				out = append(out, trimmed)
			}
		}
		return out
	default:
		return nil
	}
}

func parseValidUntilNode(n *yaml.Node) (string, error) {
	if n == nil || n.Kind != yaml.ScalarNode || n.Tag == yamlTagNull {
		return "", nil
	}
	raw := strings.TrimSpace(n.Value)
	if raw == "" {
		return "", nil
	}
	if n.Tag == yamlTagTimestamp {
		var ts time.Time
		if err := n.Decode(&ts); err == nil {
			return ts.UTC().Format(dateLayoutISO), nil
		}
	}
	if parsed, ok := parseValidUntilString(raw); ok {
		return parsed, nil
	}
	return "", errcode.ErrParamInvalid.WithMsg(fmt.Sprintf("invalid valid_until date %q (expected YYYY-MM-DD)", raw))
}

func parseValidUntilString(raw string) (string, bool) {
	s := strings.TrimSpace(raw)
	if s == "" {
		return "", true
	}
	if t, err := time.Parse(dateLayoutISO, s); err == nil {
		return t.Format(dateLayoutISO), true
	}
	if t, err := time.Parse(time.RFC3339, s); err == nil {
		return t.UTC().Format(dateLayoutISO), true
	}
	if t, err := time.Parse(time.RFC3339Nano, s); err == nil {
		return t.UTC().Format(dateLayoutISO), true
	}
	return "", false
}

func validateStandardField(key string, value any) error {
	switch key {
	case FMKeyStatus:
		s, ok := value.(string)
		if !ok {
			return errcode.ErrParamInvalid.WithMsg("frontmatter status must be a string")
		}
		s = strings.TrimSpace(s)
		if s != "" && !isValidStatusValue(s) {
			return errcode.ErrParamInvalid.WithMsg(fmt.Sprintf("invalid frontmatter status %q", s))
		}
	case FMKeyCurationTier:
		s, ok := value.(string)
		if !ok {
			return errcode.ErrParamInvalid.WithMsg("frontmatter curation_tier must be a string")
		}
		s = strings.TrimSpace(s)
		if s != "" && !isValidCurationTierValue(s) {
			return errcode.ErrParamInvalid.WithMsg(fmt.Sprintf("invalid frontmatter curation_tier %q", s))
		}
	case FMKeyValidUntil:
		s, ok := value.(string)
		if !ok {
			return errcode.ErrParamInvalid.WithMsg("frontmatter valid_until must be a string")
		}
		if _, valid := parseValidUntilString(s); !valid {
			return errcode.ErrParamInvalid.WithMsg(fmt.Sprintf("invalid valid_until date %q", s))
		}
	}
	return nil
}

func buildScalarOrSeqNode(value any) (*yaml.Node, error) {
	switch v := value.(type) {
	case string:
		return &yaml.Node{
			Kind:  yaml.ScalarNode,
			Tag:   yamlTagStr,
			Value: v,
		}, nil
	case []string:
		items := make([]*yaml.Node, 0, len(v))
		for _, item := range v {
			items = append(items, &yaml.Node{
				Kind:  yaml.ScalarNode,
				Tag:   yamlTagStr,
				Value: item,
			})
		}
		return &yaml.Node{
			Kind:    yaml.SequenceNode,
			Tag:     yamlTagSeq,
			Content: items,
		}, nil
	default:
		var node yaml.Node
		if err := node.Encode(v); err != nil {
			return nil, errcode.ErrParamInvalid.WithMsg("unsupported frontmatter value").Wrap(err)
		}
		return &node, nil
	}
}

func upsertMappingNode(mapping *yaml.Node, key string, valNode *yaml.Node) {
	for i := 0; i+1 < len(mapping.Content); i += 2 {
		if mapping.Content[i].Value != key {
			continue
		}
		existing := mapping.Content[i+1]
		if existing.Kind == yaml.SequenceNode && valNode.Kind == yaml.SequenceNode {
			valNode.Style = existing.Style
		}
		valNode.HeadComment = existing.HeadComment
		valNode.LineComment = existing.LineComment
		valNode.FootComment = existing.FootComment
		mapping.Content[i+1] = valNode
		return
	}
	mapping.Content = append(
		mapping.Content,
		&yaml.Node{Kind: yaml.ScalarNode, Tag: yamlTagStr, Value: key},
		valNode,
	)
}

func syncStructField(fm *Frontmatter, key string, value any) {
	switch key {
	case FMKeyTitle:
		if s, ok := value.(string); ok {
			fm.Title = s
		}
	case FMKeyStatus:
		if s, ok := value.(string); ok {
			fm.Status = strings.TrimSpace(s)
		}
	case FMKeyCurationTier:
		if s, ok := value.(string); ok {
			fm.CurationTier = strings.TrimSpace(s)
		}
	case FMKeyTags:
		if sl, ok := value.([]string); ok {
			fm.Tags = append([]string(nil), sl...)
		}
	case FMKeySummary:
		if s, ok := value.(string); ok {
			fm.Summary = s
		}
	case FMKeyValidUntil:
		if s, ok := value.(string); ok {
			if norm, valid := parseValidUntilString(s); valid {
				fm.ValidUntil = norm
			}
		}
	case FMKeySupersededBy:
		if s, ok := value.(string); ok {
			fm.SupersededBy = strings.TrimSpace(s)
		}
	case FMKeySourceRefs:
		if sl, ok := value.([]string); ok {
			fm.SourceRefs = append([]string(nil), sl...)
		}
	case FMKeyCodeRefs:
		if sl, ok := value.([]string); ok {
			fm.CodeRefs = append([]string(nil), sl...)
		}
	}
}

func isValidStatusValue(s string) bool {
	switch s {
	case store.KBStatusDraft, store.KBStatusPublished, store.KBStatusArchived, store.KBStatusSuperseded:
		return true
	default:
		return false
	}
}

func isValidCurationTierValue(t string) bool {
	switch t {
	case store.KBTierRawCandidate, store.KBTierCurated, store.KBTierPublished, store.KBTierSuperseded:
		return true
	default:
		return false
	}
}

func scanMarkdownBody(body string, onLine func(line string) string) string {
	var out strings.Builder
	out.Grow(len(body))

	inFence := false
	var fenceChar byte
	fenceLen := 0

	pos := 0
	for pos < len(body) {
		_, nextPos := nextLineBounds(body, pos)
		rawLine := body[pos:nextPos]
		pos = nextPos

		trimmedLine := strings.TrimRight(rawLine, "\r\n")
		if !inFence {
			if fc, fl, ok := parseFenceOpen(trimmedLine); ok {
				inFence = true
				fenceChar = fc
				fenceLen = fl
				out.WriteString(rawLine)
				continue
			}
			out.WriteString(onLine(rawLine))
			continue
		}

		if isFenceClose(trimmedLine, fenceChar, fenceLen) {
			inFence = false
			fenceChar = 0
			fenceLen = 0
		}
		out.WriteString(rawLine)
	}
	return out.String()
}

func parseFenceOpen(line string) (char byte, count int, ok bool) {
	i := 0
	for i < len(line) && i < 3 && line[i] == ' ' {
		i++
	}
	if i >= len(line) {
		return 0, 0, false
	}
	ch := line[i]
	if ch != '`' && ch != '~' {
		return 0, 0, false
	}
	n := 0
	for i+n < len(line) && line[i+n] == ch {
		n++
	}
	if n < 3 {
		return 0, 0, false
	}
	if ch == '`' {
		info := line[i+n:]
		if strings.ContainsRune(info, '`') {
			return 0, 0, false
		}
	}
	return ch, n, true
}

func isFenceClose(line string, fenceChar byte, minLen int) bool {
	i := 0
	for i < len(line) && i < 3 && line[i] == ' ' {
		i++
	}
	n := 0
	for i+n < len(line) && line[i+n] == fenceChar {
		n++
	}
	if n < minLen {
		return false
	}
	rest := line[i+n:]
	return strings.Trim(rest, " \t") == ""
}

func scanLineWikiLinks(
	line string,
	rewrite bool,
	oldNorm, newNorm string,
	onLink func(WikiLink) string,
) (string, bool) {
	var out strings.Builder
	changed := false
	i := 0
	for i < len(line) {
		if line[i] == '`' {
			k := 0
			for i+k < len(line) && line[i+k] == '`' {
				k++
			}
			closeStart, closeEnd, found := findClosingBacktickRun(line, i+k, k)
			if found {
				if rewrite {
					out.WriteString(line[i:closeEnd])
				}
				_ = closeStart
				i = closeEnd
				continue
			}
			if rewrite {
				out.WriteString(line[i : i+k])
			}
			i += k
			continue
		}

		if i+1 < len(line) && line[i] == '[' && line[i+1] == '[' {
			endRel := strings.Index(line[i+2:], wikiLinkCloseToken)
			if endRel >= 0 {
				closeIdx := i + 2 + endRel
				inner := line[i+2 : closeIdx]
				if !strings.ContainsAny(inner, "[]\r\n") && strings.TrimSpace(inner) != "" {
					raw := line[i : closeIdx+2]
					embed := i > 0 && line[i-1] == '!'
					wl, rawTarget, hasHeading, hasAlias := parseWikiLinkInner(raw, inner, embed)
					if wl.Target != "" {
						if onLink != nil {
							_ = onLink(wl)
						}
						if rewrite && wl.Target == oldNorm {
							replacementTarget := newNorm
							trimmedRawTarget := strings.ToLower(strings.TrimSpace(rawTarget))
							switch {
							case strings.HasSuffix(trimmedRawTarget, markdownAltExtension):
								replacementTarget += markdownAltExtension
							case strings.HasSuffix(trimmedRawTarget, markdownExtension):
								replacementTarget += markdownExtension
							}
							var rebuilt strings.Builder
							rebuilt.WriteString(wikiLinkOpenToken)
							rebuilt.WriteString(replacementTarget)
							if hasHeading {
								rebuilt.WriteByte('#')
								rebuilt.WriteString(wl.Heading)
							}
							if hasAlias {
								rebuilt.WriteByte('|')
								rebuilt.WriteString(wl.Alias)
							}
							rebuilt.WriteString(wikiLinkCloseToken)
							out.WriteString(rebuilt.String())
							changed = true
							i = closeIdx + 2
							continue
						}
					}
					if rewrite {
						out.WriteString(raw)
					}
					i = closeIdx + 2
					continue
				}
			}
		}

		if rewrite {
			out.WriteByte(line[i])
		}
		i++
	}
	if !rewrite {
		return line, false
	}
	return out.String(), changed
}

func findClosingBacktickRun(line string, start, wantLen int) (closeStart, closeEnd int, found bool) {
	i := start
	for i < len(line) {
		if line[i] == '`' {
			k := 0
			for i+k < len(line) && line[i+k] == '`' {
				k++
			}
			if k == wantLen {
				return i, i + k, true
			}
			i += k
			continue
		}
		i++
	}
	return 0, 0, false
}

func parseWikiLinkInner(raw, inner string, embed bool) (wl WikiLink, rawTarget string, hasHeading, hasAlias bool) {
	targetAndHeading := inner
	var alias string
	if before, after, ok := strings.Cut(inner, "|"); ok {
		targetAndHeading = before
		alias = strings.TrimSpace(after)
		hasAlias = true
	}

	rawTarget = targetAndHeading
	var heading string
	if before, after, ok := strings.Cut(targetAndHeading, "#"); ok {
		rawTarget = before
		heading = strings.TrimSpace(after)
		hasHeading = true
	}

	wl = WikiLink{
		Raw:     raw,
		Target:  normalizeWikiTarget(rawTarget),
		Heading: heading,
		Alias:   alias,
		Embed:   embed,
	}
	return wl, rawTarget, hasHeading, hasAlias
}

func normalizeWikiTarget(raw string) string {
	s := strings.TrimSpace(guard.SanitizeInvisibleUnicode(raw))
	s = strings.ReplaceAll(s, `\`, "/")
	for strings.HasPrefix(s, "./") {
		s = strings.TrimPrefix(s, "./")
	}
	return trimMarkdownExtension(strings.TrimSpace(s))
}

func sanitizeYAMLNode(n *yaml.Node) {
	if n == nil {
		return
	}
	n.Value = guard.SanitizeInvisibleUnicode(n.Value)
	n.HeadComment = guard.SanitizeInvisibleUnicode(n.HeadComment)
	n.LineComment = guard.SanitizeInvisibleUnicode(n.LineComment)
	n.FootComment = guard.SanitizeInvisibleUnicode(n.FootComment)
	for _, child := range n.Content {
		sanitizeYAMLNode(child)
	}
}

func sanitizeFrontmatterValue(value any) any {
	switch v := value.(type) {
	case string:
		return guard.SanitizeInvisibleUnicode(v)
	case []string:
		out := make([]string, len(v))
		for i, item := range v {
			out[i] = guard.SanitizeInvisibleUnicode(item)
		}
		return out
	default:
		return value
	}
}
