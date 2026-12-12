package guard

import (
	"fmt"
	"sort"
	"strings"
	"unicode/utf8"
)

// InvisibleUnicodeCategory classifies invisible or bidirectional control runes.
type InvisibleUnicodeCategory string

// Supported invisible/control Unicode categories.
const (
	InvisibleCategoryZeroWidth InvisibleUnicodeCategory = "zero_width"
	InvisibleCategoryBidi      InvisibleUnicodeCategory = "bidi_control"
	InvisibleCategoryTag       InvisibleUnicodeCategory = "unicode_tag"
)

const maxReportedCodePoints = 12

// InvisibleUnicodeReport summarizes invisible/control Unicode runes detected in a string.
type InvisibleUnicodeReport struct {
	ZeroWidthCount int
	BidiCount      int
	TagCount       int
	CodePoints     []string
}

// Total returns the total count of detected invisible/control runes.
func (r InvisibleUnicodeReport) Total() int {
	return r.ZeroWidthCount + r.BidiCount + r.TagCount
}

// HasAny reports whether at least one invisible/control rune was detected.
func (r InvisibleUnicodeReport) HasAny() bool {
	return r.Total() > 0
}

// ClassifyInvisibleRune identifies whether r belongs to a guarded invisible or Bidi control range:
// zero-width characters (U+200B..U+200F, U+FEFF, U+2060),
// Bidi override/isolate controls (U+202A..U+202E, U+2066..U+2069, U+061C),
// or the Unicode Tag block (U+E0000..U+E007F).
func ClassifyInvisibleRune(r rune) (InvisibleUnicodeCategory, bool) {
	switch {
	case (r >= 0x200B && r <= 0x200F) || r == 0xFEFF || r == 0x2060:
		return InvisibleCategoryZeroWidth, true
	case (r >= 0x202A && r <= 0x202E) || (r >= 0x2066 && r <= 0x2069) || r == 0x061C:
		return InvisibleCategoryBidi, true
	case r >= 0xE0000 && r <= 0xE007F:
		return InvisibleCategoryTag, true
	default:
		return "", false
	}
}

// IsInvisibleControlRune reports whether r is a guarded zero-width, Bidi, or Unicode Tag rune.
func IsInvisibleControlRune(r rune) bool {
	_, ok := ClassifyInvisibleRune(r)
	return ok
}

// ContainsInvisibleUnicode reports whether s contains any guarded invisible/control Unicode rune.
func ContainsInvisibleUnicode(s string) bool {
	for i := 0; i < len(s); {
		if s[i] < utf8.RuneSelf {
			i++
			continue
		}
		r, size := utf8.DecodeRuneInString(s[i:])
		if IsInvisibleControlRune(r) {
			return true
		}
		i += size
	}
	return false
}

// DetectInvisibleUnicode inspects s for zero-width, Bidi control, and Unicode Tag runes.
func DetectInvisibleUnicode(s string) InvisibleUnicodeReport {
	var rep InvisibleUnicodeReport
	var seen map[rune]struct{}
	for i := 0; i < len(s); {
		if s[i] < utf8.RuneSelf {
			i++
			continue
		}
		r, size := utf8.DecodeRuneInString(s[i:])
		if cat, ok := ClassifyInvisibleRune(r); ok {
			switch cat {
			case InvisibleCategoryZeroWidth:
				rep.ZeroWidthCount++
			case InvisibleCategoryBidi:
				rep.BidiCount++
			case InvisibleCategoryTag:
				rep.TagCount++
			}
			if seen == nil {
				seen = make(map[rune]struct{})
			}
			seen[r] = struct{}{}
		}
		i += size
	}
	if len(seen) > 0 {
		runes := make([]rune, 0, len(seen))
		for r := range seen {
			runes = append(runes, r)
		}
		sort.Slice(runes, func(i, j int) bool { return runes[i] < runes[j] })
		limit := min(len(runes), maxReportedCodePoints)
		rep.CodePoints = make([]string, 0, limit)
		for _, r := range runes[:limit] {
			rep.CodePoints = append(rep.CodePoints, fmt.Sprintf("U+%04X", r))
		}
	}
	return rep
}

// SanitizeInvisibleUnicode strips all zero-width, Bidi override/isolate, and Unicode Tag runes from s.
// Clean strings are returned without allocation.
func SanitizeInvisibleUnicode(s string) string {
	return rewriteInvisibleUnicode(s, nil)
}

// EscapeInvisibleUnicode replaces invisible/control Unicode runes with visible [U+XXXX] markers
// for safe security diagnostics and audit snippets. Clean strings are returned without allocation.
func EscapeInvisibleUnicode(s string) string {
	return rewriteInvisibleUnicode(s, func(r rune, b *strings.Builder) {
		fmt.Fprintf(b, "[U+%04X]", r)
	})
}

func rewriteInvisibleUnicode(s string, replace func(r rune, b *strings.Builder)) string {
	if s == "" {
		return s
	}
	var b strings.Builder
	lastCopy := 0
	modified := false
	for i := 0; i < len(s); {
		if s[i] < utf8.RuneSelf {
			i++
			continue
		}
		r, size := utf8.DecodeRuneInString(s[i:])
		if IsInvisibleControlRune(r) {
			if !modified {
				b.Grow(len(s))
				modified = true
			}
			if i > lastCopy {
				b.WriteString(s[lastCopy:i])
			}
			if replace != nil {
				replace(r, &b)
			}
			i += size
			lastCopy = i
			continue
		}
		i += size
	}
	if !modified {
		return s
	}
	if lastCopy < len(s) {
		b.WriteString(s[lastCopy:])
	}
	return b.String()
}
