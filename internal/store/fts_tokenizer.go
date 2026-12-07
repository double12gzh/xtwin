package store

import (
	"strings"
	"unicode"
	"unicode/utf8"
)

const maxStoreFTSQueryTerms = 48

var (
	storeCJKSplitParticles = map[rune]struct{}{
		'的': {}, '了': {}, '吗': {}, '呢': {}, '吧': {}, '啊': {}, '哦': {},
		'嗯': {}, '呀': {}, '哇': {}, '呗': {}, '嘛': {}, '啦': {}, '着': {},
	}

	storeCJKIsolatedStopwords = map[rune]struct{}{
		'的': {}, '了': {}, '吗': {}, '呢': {}, '吧': {}, '啊': {}, '哦': {},
		'嗯': {}, '呀': {}, '哇': {}, '呗': {}, '嘛': {}, '啦': {}, '着': {},
		'在': {}, '是': {}, '和': {}, '与': {}, '或': {}, '之': {}, '把': {},
		'被': {}, '给': {}, '让': {}, '也': {}, '都': {}, '就': {}, '很': {},
		'太': {}, '我': {}, '你': {}, '他': {}, '她': {}, '它': {}, '这': {},
		'那': {},
	}

	storeCJKMultiStopwords = [][]rune{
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

	storeEnglishQueryStopwords = map[string]struct{}{
		"a": {}, "an": {}, "the": {}, "is": {}, "are": {}, "was": {}, "were": {},
		"be": {}, "been": {}, "being": {}, "to": {}, "of": {}, "for": {}, "with": {},
		"in": {}, "on": {}, "at": {}, "by": {}, "from": {}, "as": {}, "into": {},
		"about": {}, "how": {}, "what": {}, "why": {}, "when": {}, "where": {},
		"who": {}, "which": {}, "please": {}, "explain": {}, "handle": {},
		"diagnose": {}, "execute": {}, "do": {}, "does": {}, "did": {}, "can": {},
		"could": {}, "should": {}, "would": {}, "and": {}, "or": {}, "not": {},
	}
)

// TokenizeFTS transforms mixed CJK+ASCII text into space-separated lowercase FTS5 tokens
// (matching BuildSafeFTS5Query semantics so hyphenated error codes and CJK phrases match reliably).
func TokenizeFTS(text string) string {
	return strings.Join(tokenizeFTSText(text, false), " ")
}

// BuildSafeFTS5Query converts a raw query into a syntax-safe FTS5 / PostgreSQL websearch_to_tsquery
// expression by double-quoting every validated token and joining with " OR ".
// Returns "" for empty or punctuation-only queries so FTS5 MATCH is safely skipped.
func BuildSafeFTS5Query(query string) string {
	tokens := tokenizeFTSText(query, true)
	if len(tokens) == 0 {
		return ""
	}
	quoted := make([]string, 0, min(len(tokens), maxStoreFTSQueryTerms))
	for _, tok := range tokens {
		if !ftsHasLetterOrDigit(tok) {
			continue
		}
		escaped := strings.ReplaceAll(tok, `"`, `""`)
		quoted = append(quoted, `"`+escaped+`"`)
		if len(quoted) >= maxStoreFTSQueryTerms {
			break
		}
	}
	return strings.Join(quoted, " OR ")
}

func tokenizeFTSText(text string, queryMode bool) []string {
	if strings.TrimSpace(text) == "" {
		return nil
	}

	seen := make(map[string]struct{})
	var allTokens []string
	var filteredTokens []string

	emit := func(tok string, stopword bool) {
		if tok == "" || !ftsHasLetterOrDigit(tok) {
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
		for _, sub := range splitFTSHanStopwords(hanRun) {
			emitFTSHanNGrams(sub, emit)
		}
		hanRun = hanRun[:0]
	}

	flushASCII := func() {
		if asciiRun.Len() == 0 {
			return
		}
		raw := strings.Trim(asciiRun.String(), "-_")
		asciiRun.Reset()
		if raw == "" || !ftsHasLetterOrDigit(raw) {
			return
		}
		emitFTSASCIIVariants(raw, queryMode, emit)
	}

	flushOther := func() {
		if otherRun.Len() == 0 {
			return
		}
		tok := strings.ToLower(otherRun.String())
		otherRun.Reset()
		emit(tok, false)
	}

	for _, r := range text {
		if r == utf8.RuneError {
			flushHan()
			flushASCII()
			flushOther()
			continue
		}
		switch {
		case unicode.Is(unicode.Han, r):
			flushASCII()
			flushOther()
			hanRun = append(hanRun, r)
		case isFTSASCIIIdentRune(r):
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

func splitFTSHanStopwords(run []rune) [][]rune {
	var particleSegments [][]rune
	start := 0
	for i, r := range run {
		if _, ok := storeCJKSplitParticles[r]; ok {
			if i > start {
				particleSegments = append(particleSegments, run[start:i])
			}
			start = i + 1
		}
	}
	if start < len(run) {
		particleSegments = append(particleSegments, run[start:])
	}

	out := make([][]rune, 0, len(particleSegments))
	for _, seg := range particleSegments {
		segStart := 0
		i := 0
		for i < len(seg) {
			if matchLen := matchFTSMultiStopword(seg[i:]); matchLen > 0 {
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

func matchFTSMultiStopword(slice []rune) int {
	for _, sw := range storeCJKMultiStopwords {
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

func emitFTSHanNGrams(sub []rune, emit func(tok string, stopword bool)) {
	n := len(sub)
	if n == 0 {
		return
	}
	if n == 1 {
		if _, stop := storeCJKIsolatedStopwords[sub[0]]; stop {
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

func emitFTSASCIIVariants(raw string, queryMode bool, emit func(tok string, stopword bool)) {
	lower := strings.ToLower(raw)
	isStop := false
	if queryMode {
		_, isStop = storeEnglishQueryStopwords[lower]
	}
	emit(lower, isStop)

	if strings.ContainsAny(lower, "-_") {
		swapped := swapFTSDashUnderscore(lower)
		emit(swapped, false)
		fused := stripFTSDashUnderscore(lower)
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
			_, pStop := storeEnglishQueryStopwords[partLower]
			emit(partLower, queryMode && pStop)
		}
		camel := splitFTSCamelCase(part)
		if len(camel) > 1 {
			for _, sub := range camel {
				subLower := strings.ToLower(sub)
				if subLower != "" && subLower != lower && subLower != partLower {
					_, sStop := storeEnglishQueryStopwords[subLower]
					emit(subLower, queryMode && sStop)
				}
			}
		}
	}
}

func splitFTSCamelCase(part string) []string {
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

func isFTSASCIIIdentRune(r rune) bool {
	return (r >= 'a' && r <= 'z') ||
		(r >= 'A' && r <= 'Z') ||
		(r >= '0' && r <= '9') ||
		r == '-' ||
		r == '_'
}

func swapFTSDashUnderscore(s string) string {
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

func stripFTSDashUnderscore(s string) string {
	var b strings.Builder
	b.Grow(len(s))
	for i := 0; i < len(s); i++ {
		if s[i] != '-' && s[i] != '_' {
			b.WriteByte(s[i])
		}
	}
	return b.String()
}

func ftsHasLetterOrDigit(s string) bool {
	for _, r := range s {
		if unicode.IsLetter(r) || unicode.IsDigit(r) {
			return true
		}
	}
	return false
}
