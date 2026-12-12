package knowledge

import (
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/double12gzh/xtwin/internal/kernel/guard"
)

const maxFTSQueryTerms = 48

var (
	cjkSplitParticles = map[rune]struct{}{
		'的': {}, '了': {}, '吗': {}, '呢': {}, '吧': {}, '啊': {}, '哦': {},
		'嗯': {}, '呀': {}, '哇': {}, '呗': {}, '嘛': {}, '啦': {}, '着': {},
	}

	cjkIsolatedStopwords = map[rune]struct{}{
		'的': {}, '了': {}, '吗': {}, '呢': {}, '吧': {}, '啊': {}, '哦': {},
		'嗯': {}, '呀': {}, '哇': {}, '呗': {}, '嘛': {}, '啦': {}, '着': {},
		'在': {}, '是': {}, '和': {}, '与': {}, '或': {}, '之': {}, '把': {},
		'被': {}, '给': {}, '让': {}, '也': {}, '都': {}, '就': {}, '很': {},
		'太': {}, '我': {}, '你': {}, '他': {}, '她': {}, '它': {}, '这': {},
		'那': {},
	}

	// Ordered longest-first for greedy matching without breaking valid technical terms
	// like 在线, 存在, 一致性, or 不可用.
	cjkMultiStopwords = [][]rune{
		[]rune("为什么"),
		[]rune("如何"),
		[]rune("怎么"),
		[]rune("怎样"),
		[]rune("什么"),
		[]rune("请问"),
		[]rune("一下"),
		[]rune("是否"),
		[]rune("能否"),
		[]rune("在是"),
		[]rune("的在"),
		[]rune("了吗"),
		[]rune("的是"),
	}

	englishQueryStopwords = map[string]struct{}{
		"a": {}, "an": {}, "the": {}, "is": {}, "are": {}, "was": {}, "were": {},
		"be": {}, "been": {}, "being": {}, "to": {}, "of": {}, "for": {}, "with": {},
		"in": {}, "on": {}, "at": {}, "by": {}, "from": {}, "as": {}, "into": {},
		"about": {}, "how": {}, "what": {}, "why": {}, "when": {}, "where": {},
		"who": {}, "which": {}, "please": {}, "explain": {}, "handle": {},
		"diagnose": {}, "execute": {}, "do": {}, "does": {}, "did": {}, "can": {},
		"could": {}, "should": {}, "would": {}, "and": {}, "or": {}, "not": {},
	}
)

// Tokenize transforms mixed CJK+ASCII text into space-separated lowercase FTS5 tokens.
// Contiguous CJK (unicode.Han) runs are split around Chinese grammatical/interrogative
// stopwords and expanded into 2-grams + 3-grams (plus 1-gram for isolated single
// non-stopword Han runes such as 锁). ASCII identifiers preserve the full lowercased
// identifier, bidirectional '-' <-> '_' variants, separator-stripped fused forms, and
// split/CamelCase subtokens.
func Tokenize(text string) string {
	tokens := tokenizeText(text, false)
	return strings.Join(tokens, " ")
}

// TokenizeQuery produces deduplicated search tokens for a user query, removing
// conservative English conversational glue words unless doing so would leave 0 tokens.
func TokenizeQuery(query string) []string {
	return tokenizeText(query, true)
}

// BuildFTS5Query converts a raw query into a syntax-safe FTS5 MATCH expression by
// double-quoting every validated token (escaping internal quotes) and joining with " OR ".
// Returns "" for empty or punctuation-only queries so FTS5 MATCH is safely skipped.
func BuildFTS5Query(query string) string {
	tokens := TokenizeQuery(query)
	if len(tokens) == 0 {
		return ""
	}
	quoted := make([]string, 0, min(len(tokens), maxFTSQueryTerms))
	for _, tok := range tokens {
		if !hasLetterOrDigit(tok) {
			continue
		}
		escaped := strings.ReplaceAll(tok, `"`, `""`)
		quoted = append(quoted, `"`+escaped+`"`)
		if len(quoted) >= maxFTSQueryTerms {
			break
		}
	}
	return strings.Join(quoted, " OR ")
}

// ExtractQueryIdentifiers extracts normalized ASCII/symbol identifiers (including '-' <-> '_'
// and fused variants) plus non-stopword CJK runs for exact identifier/path/tag matching.
func ExtractQueryIdentifiers(query string) []string {
	query = guard.SanitizeInvisibleUnicode(query)
	if strings.TrimSpace(query) == "" {
		return nil
	}
	seen := make(map[string]struct{})
	var rawIdents []string
	var nonStopIdents []string

	emit := func(tok string, isStopword bool) {
		if tok == "" || !hasLetterOrDigit(tok) {
			return
		}
		if _, exists := seen[tok]; exists {
			return
		}
		seen[tok] = struct{}{}
		rawIdents = append(rawIdents, tok)
		if !isStopword {
			nonStopIdents = append(nonStopIdents, tok)
		}
	}

	var hanRun []rune
	var asciiRun strings.Builder
	var otherRun strings.Builder

	flushHan := func() {
		if len(hanRun) == 0 {
			return
		}
		for _, sub := range splitHanStopwords(hanRun) {
			if len(sub) == 1 {
				if _, stop := cjkIsolatedStopwords[sub[0]]; stop {
					continue
				}
			}
			emit(string(sub), false)
		}
		hanRun = hanRun[:0]
	}

	flushASCII := func() {
		if asciiRun.Len() == 0 {
			return
		}
		trimmed := strings.Trim(asciiRun.String(), "-_")
		asciiRun.Reset()
		if trimmed == "" || !hasLetterOrDigit(trimmed) {
			return
		}
		lower := strings.ToLower(trimmed)
		_, isStop := englishQueryStopwords[lower]
		emit(lower, isStop)
		if strings.ContainsAny(lower, "-_") {
			swapped := swapDashUnderscore(lower)
			emit(swapped, false)
			fused := stripDashUnderscore(lower)
			emit(fused, false)
		}
	}

	flushOther := func() {
		if otherRun.Len() == 0 {
			return
		}
		tok := strings.ToLower(otherRun.String())
		otherRun.Reset()
		emit(tok, false)
	}

	skipUntil := -1
	for i, r := range query {
		if i < skipUntil {
			continue
		}
		if r == utf8.RuneError {
			flushHan()
			flushASCII()
			flushOther()
			continue
		}
		if r == '.' && (asciiRun.Len() > 0 || len(hanRun) > 0 || otherRun.Len() > 0) {
			if extLen := matchMarkdownExtSuffix(query[i+1:]); extLen > 0 {
				flushHan()
				flushASCII()
				flushOther()
				skipUntil = i + 1 + extLen
				continue
			}
		}
		switch {
		case unicode.Is(unicode.Han, r):
			flushASCII()
			flushOther()
			hanRun = append(hanRun, r)
		case isASCIIIdentRune(r):
			flushHan()
			flushOther()
			asciiRun.WriteRune(r)
		case unicode.IsLetter(r) || unicode.IsDigit(r):
			flushHan()
			flushASCII()
			otherRun.WriteRune(r)
		default:
			flushHan()
			flushASCII()
			flushOther()
		}
	}
	flushHan()
	flushASCII()
	flushOther()

	if len(nonStopIdents) > 0 {
		return nonStopIdents
	}
	return rawIdents
}

func tokenizeText(text string, queryMode bool) []string {
	text = guard.SanitizeInvisibleUnicode(text)
	if strings.TrimSpace(text) == "" {
		return nil
	}

	seen := make(map[string]struct{})
	var allTokens []string
	var filteredTokens []string

	emit := func(tok string, stopword bool) {
		if tok == "" || !hasLetterOrDigit(tok) {
			return
		}
		if _, ok := seen[tok]; ok {
			return
		}
		seen[tok] = struct{}{}
		allTokens = append(allTokens, tok)
		if !stopword {
			filteredTokens = append(filteredTokens, tok)
		}
	}

	var hanRun []rune
	var asciiRun strings.Builder
	var otherRun strings.Builder

	flushHan := func() {
		if len(hanRun) == 0 {
			return
		}
		for _, sub := range splitHanStopwords(hanRun) {
			emitHanNGrams(sub, emit)
		}
		hanRun = hanRun[:0]
	}

	flushASCII := func() {
		if asciiRun.Len() == 0 {
			return
		}
		raw := strings.Trim(asciiRun.String(), "-_")
		asciiRun.Reset()
		if raw == "" || !hasLetterOrDigit(raw) {
			return
		}
		emitASCIIVariants(raw, queryMode, emit)
	}

	flushOther := func() {
		if otherRun.Len() == 0 {
			return
		}
		tok := strings.ToLower(otherRun.String())
		otherRun.Reset()
		emit(tok, false)
	}

	skipUntil := -1
	for i, r := range text {
		if i < skipUntil {
			continue
		}
		if r == utf8.RuneError {
			flushHan()
			flushASCII()
			flushOther()
			continue
		}
		if queryMode && r == '.' && (asciiRun.Len() > 0 || len(hanRun) > 0 || otherRun.Len() > 0) {
			if extLen := matchMarkdownExtSuffix(text[i+1:]); extLen > 0 {
				flushHan()
				flushASCII()
				flushOther()
				skipUntil = i + 1 + extLen
				continue
			}
		}
		switch {
		case unicode.Is(unicode.Han, r):
			flushASCII()
			flushOther()
			hanRun = append(hanRun, r)
		case isASCIIIdentRune(r):
			flushHan()
			flushOther()
			asciiRun.WriteRune(r)
		case unicode.IsLetter(r) || unicode.IsDigit(r):
			flushHan()
			flushASCII()
			otherRun.WriteRune(r)
		default:
			flushHan()
			flushASCII()
			flushOther()
		}
	}
	flushHan()
	flushASCII()
	flushOther()

	if queryMode && len(filteredTokens) > 0 {
		return filteredTokens
	}
	return allTokens
}

func splitHanStopwords(run []rune) [][]rune {
	// First split on ultra-safe single-rune particles.
	var particleSegments [][]rune
	start := 0
	for i, r := range run {
		if _, ok := cjkSplitParticles[r]; ok {
			if i > start {
				particleSegments = append(particleSegments, run[start:i])
			}
			start = i + 1
		}
	}
	if start < len(run) {
		particleSegments = append(particleSegments, run[start:])
	}

	// Next split around multi-character interrogative/filler stopwords.
	out := make([][]rune, 0, len(particleSegments))
	for _, seg := range particleSegments {
		segStart := 0
		i := 0
		for i < len(seg) {
			if matchLen := matchMultiStopword(seg[i:]); matchLen > 0 {
				if i > segStart {
					out = append(out, seg[segStart:i])
				}
				i += matchLen
				segStart = i
				continue
			}
			i++
		}
		if segStart < len(seg) {
			out = append(out, seg[segStart:])
		}
	}
	return out
}

func matchMultiStopword(slice []rune) int {
	for _, sw := range cjkMultiStopwords {
		if len(slice) < len(sw) {
			continue
		}
		matched := true
		for i, r := range sw {
			if slice[i] != r {
				matched = false
				break
			}
		}
		if matched {
			return len(sw)
		}
	}
	return 0
}

func emitHanNGrams(sub []rune, emit func(tok string, stopword bool)) {
	n := len(sub)
	if n == 0 {
		return
	}
	if n == 1 {
		if _, stop := cjkIsolatedStopwords[sub[0]]; stop {
			return
		}
		emit(string(sub), false)
		return
	}
	for i := 0; i+2 <= n; i++ {
		emit(string(sub[i:i+2]), false)
	}
	for i := 0; i+3 <= n; i++ {
		emit(string(sub[i:i+3]), false)
	}
}

func emitASCIIVariants(raw string, queryMode bool, emit func(tok string, stopword bool)) {
	lower := strings.ToLower(raw)
	isStop := false
	if queryMode {
		_, isStop = englishQueryStopwords[lower]
	}
	emit(lower, isStop)

	if strings.ContainsAny(lower, "-_") {
		swapped := swapDashUnderscore(lower)
		emit(swapped, false)
		fused := stripDashUnderscore(lower)
		if fused != "" && fused != lower && fused != swapped {
			emit(fused, false)
		}
	}

	parts := strings.FieldsFunc(raw, func(r rune) bool {
		return r == '-' || r == '_'
	})
	for _, part := range parts {
		if part == "" {
			continue
		}
		partLower := strings.ToLower(part)
		if partLower != lower {
			emit(partLower, queryMode && isEnglishStopword(partLower))
		}
		camel := splitCamelCase(part)
		if len(camel) > 1 {
			for _, sub := range camel {
				subLower := strings.ToLower(sub)
				if subLower != "" && subLower != lower && subLower != partLower {
					emit(subLower, queryMode && isEnglishStopword(subLower))
				}
			}
		}
	}
}

func splitCamelCase(part string) []string {
	runes := []rune(part)
	if len(runes) <= 1 {
		return []string{part}
	}
	var out []string
	start := 0
	for i := 1; i < len(runes); i++ {
		prev := runes[i-1]
		curr := runes[i]
		split := false
		if unicode.IsUpper(curr) {
			if unicode.IsLower(prev) || unicode.IsDigit(prev) {
				split = true
			} else if unicode.IsUpper(prev) && i+1 < len(runes) && unicode.IsLower(runes[i+1]) {
				split = true
			}
		}
		if split {
			out = append(out, string(runes[start:i]))
			start = i
		}
	}
	out = append(out, string(runes[start:]))
	return out
}

func isEnglishStopword(s string) bool {
	_, ok := englishQueryStopwords[s]
	return ok
}

func isASCIIIdentRune(r rune) bool {
	return (r >= 'a' && r <= 'z') ||
		(r >= 'A' && r <= 'Z') ||
		(r >= '0' && r <= '9') ||
		r == '-' ||
		r == '_'
}

func swapDashUnderscore(s string) string {
	var b strings.Builder
	b.Grow(len(s))
	for i := 0; i < len(s); i++ {
		switch s[i] {
		case '-':
			b.WriteByte('_')
		case '_':
			b.WriteByte('-')
		default:
			b.WriteByte(s[i])
		}
	}
	return b.String()
}

func stripDashUnderscore(s string) string {
	var b strings.Builder
	b.Grow(len(s))
	for i := 0; i < len(s); i++ {
		if s[i] != '-' && s[i] != '_' {
			b.WriteByte(s[i])
		}
	}
	return b.String()
}

func hasLetterOrDigit(s string) bool {
	for _, r := range s {
		if unicode.IsLetter(r) || unicode.IsDigit(r) {
			return true
		}
	}
	return false
}

func matchMarkdownExtSuffix(rest string) int {
	for _, ext := range []string{"markdown", "md"} {
		if len(rest) < len(ext) {
			continue
		}
		if !strings.EqualFold(rest[:len(ext)], ext) {
			continue
		}
		if len(rest) == len(ext) {
			return len(ext)
		}
		next, nextWidth := utf8.DecodeRuneInString(rest[len(ext):])
		if next == '.' {
			tail := rest[len(ext)+nextWidth:]
			if tail == "" {
				return len(ext)
			}
			afterDot, _ := utf8.DecodeRuneInString(tail)
			if !isASCIIIdentRune(afterDot) && !unicode.IsLetter(afterDot) && !unicode.IsDigit(afterDot) {
				return len(ext)
			}
			continue
		}
		if !isASCIIIdentRune(next) && !unicode.IsLetter(next) && !unicode.IsDigit(next) {
			return len(ext)
		}
	}
	return 0
}

func extractQueryPaths(query string) []string {
	if strings.TrimSpace(query) == "" {
		return nil
	}
	fields := strings.FieldsFunc(query, func(r rune) bool {
		if unicode.IsSpace(r) {
			return true
		}
		if unicode.IsPunct(r) || unicode.IsSymbol(r) {
			switch r {
			case '/', '\\', '.', '-', '_', '#', '~':
				return false
			default:
				return true
			}
		}
		return false
	})
	seen := make(map[string]struct{}, len(fields))
	out := make([]string, 0, len(fields))
	for _, f := range fields {
		if idx := strings.IndexByte(f, '#'); idx >= 0 {
			f = f[:idx]
		}
		f = strings.ReplaceAll(strings.TrimSpace(f), "\\", "/")
		for strings.HasPrefix(f, "./") {
			f = strings.TrimPrefix(f, "./")
		}
		f = strings.Trim(f, "/")
		f = strings.TrimRight(f, ".")
		if f == "" {
			continue
		}
		hasExt := false
		lower := strings.ToLower(f)
		switch {
		case strings.HasSuffix(lower, ".markdown"):
			f = f[:len(f)-len(".markdown")]
			hasExt = true
		case strings.HasSuffix(lower, ".md"):
			f = f[:len(f)-len(".md")]
			hasExt = true
		}
		f = strings.Trim(f, "/")
		if f == "" || (!hasExt && !strings.Contains(f, "/")) || !hasLetterOrDigit(f) {
			continue
		}
		norm := strings.ReplaceAll(strings.ToLower(f), "_", "-")
		if _, ok := seen[norm]; ok {
			continue
		}
		seen[norm] = struct{}{}
		out = append(out, norm)
	}
	return out
}
