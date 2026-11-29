package knowledge

import (
	"slices"
	"strings"
	"testing"
)

func TestTokenizeCJKAndStopwords(t *testing.T) {
	got := Tokenize("如何的在是容器内存泄漏了吗")
	tokens := strings.Fields(got)

	// Content n-grams preserved cleanly without stopword pollution.
	for _, want := range []string{"容器", "器内", "内存", "存泄", "泄漏", "容器内", "器内存", "内存泄", "存泄漏"} {
		if !slices.Contains(tokens, want) {
			t.Fatalf("expected token %q in %v", want, tokens)
		}
	}
	for _, unwanted := range []string{"如何", "在是", "是容", "漏了", "了吗", "的", "了", "吗"} {
		if slices.Contains(tokens, unwanted) {
			t.Fatalf("unexpected stopword token %q in %v", unwanted, tokens)
		}
	}

	// Valid technical terms containing 在, 是, 一, 不 must NOT be broken.
	for _, tc := range []struct {
		input string
		wants []string
	}{
		{"在线升级", []string{"在线", "线升", "升级", "在线升", "线升级"}},
		{"存在锁", []string{"存在", "在锁", "存在锁"}},
		{"一致性", []string{"一致", "致性", "一致性"}},
		{"不可用", []string{"不可", "可用", "不可用"}},
		{"锁", []string{"锁"}},
	} {
		toks := strings.Fields(Tokenize(tc.input))
		for _, w := range tc.wants {
			if !slices.Contains(toks, w) {
				t.Fatalf("Tokenize(%q) missing %q in %v", tc.input, w, toks)
			}
		}
	}
}

func TestTokenizeASCIIIdentifiersAndVariants(t *testing.T) {
	got := strings.Fields(Tokenize("--HTTP-502 ErrBudgetExceeded busy_timeout---"))
	for _, want := range []string{
		"http-502", "http_502", "http502", "http", "502",
		"errbudgetexceeded", "err", "budget", "exceeded",
		"busy_timeout", "busy-timeout", "busytimeout", "busy", "timeout",
	} {
		if !slices.Contains(got, want) {
			t.Fatalf("expected ASCII variant %q in %v", want, got)
		}
	}

	// Leading/trailing dashes only must yield empty tokens.
	if tok := Tokenize("--- ___ --"); tok != "" {
		t.Fatalf("expected empty token string for punctuation-only dashes, got %q", tok)
	}
}

func TestBuildFTS5QuerySafetyAndCaps(t *testing.T) {
	if q := BuildFTS5Query("   --- / : * () ???   "); q != "" {
		t.Fatalf("expected empty FTS5 query on punctuation-only input, got %q", q)
	}

	safe := BuildFTS5Query(`AND OR NOT NEAR (HTTP-502) title:foo* "quoted"`)
	if safe == "" {
		t.Fatal("expected non-empty safe FTS5 query")
	}
	if !strings.Contains(safe, `"http-502"`) || !strings.Contains(safe, `"http_502"`) || !strings.Contains(safe, `"http502"`) {
		t.Fatalf("expected quoted identifier variants in %q", safe)
	}
	if !strings.Contains(safe, " OR ") {
		t.Fatalf("expected OR-joined terms in %q", safe)
	}

	// All-stopword English query falls back to quoting the original words rather than returning "".
	if fallback := BuildFTS5Query("how to"); fallback != `"how" OR "to"` {
		t.Fatalf("expected fallback quoted query, got %q", fallback)
	}

	// Invalid UTF-8 sequences must not panic or leak RuneError.
	badUTF8 := Tokenize("\xff\xfe测试")
	if badUTF8 != "测试" {
		t.Fatalf("expected invalid UTF-8 stripped cleanly leaving 测试, got %q", badUTF8)
	}

	// Term cap enforced at maxFTSQueryTerms.
	var many []string
	for i := 0; i < 80; i++ {
		many = append(many, "tok"+string(rune('a'+i%26))+string(rune('0'+i%10))+string(rune('a'+(i/10)%26)))
	}
	capped := BuildFTS5Query(strings.Join(many, " "))
	if parts := strings.Split(capped, " OR "); len(parts) > maxFTSQueryTerms {
		t.Fatalf("expected at most %d FTS5 terms, got %d", maxFTSQueryTerms, len(parts))
	}
}

func TestExtractQueryIdentifiers(t *testing.T) {
	idents := ExtractQueryIdentifiers("how to handle HTTP-502 & busy_timeout 容器内存泄漏")
	for _, want := range []string{"http-502", "http_502", "http502", "busy_timeout", "busy-timeout", "busytimeout", "容器内存泄漏"} {
		if !slices.Contains(idents, want) {
			t.Fatalf("expected identifier %q in %v", want, idents)
		}
	}
	for _, stop := range []string{"how", "to", "handle"} {
		if slices.Contains(idents, stop) {
			t.Fatalf("did not expect English stopword %q in %v", stop, idents)
		}
	}
}

func TestQueryMarkdownExtensionStrippingAndPathExtraction(t *testing.T) {
	idents := ExtractQueryIdentifiers("notes/note-0777.md")
	for _, want := range []string{"notes", "note-0777", "note_0777", "note0777"} {
		if !slices.Contains(idents, want) {
			t.Fatalf("expected %q in %v", want, idents)
		}
	}
	if slices.Contains(idents, "md") {
		t.Fatalf("did not expect bare extension token %q in %v", "md", idents)
	}

	ftsQ := BuildFTS5Query("notes/note-0777.md")
	if strings.Contains(ftsQ, `"md"`) {
		t.Fatalf("did not expect bare \"md\" in FTS5 query %q", ftsQ)
	}

	// Standalone "md" and non-markdown ".md5" must still be preserved.
	if bare := ExtractQueryIdentifiers("how to render md"); !slices.Contains(bare, "md") {
		t.Fatalf("expected standalone md token in %v", bare)
	}
	if md5Idents := ExtractQueryIdentifiers("checksum.md5"); !slices.Contains(md5Idents, "md5") {
		t.Fatalf("expected md5 token in %v", md5Idents)
	}

	paths := extractQueryPaths("please inspect notes/note-0777.md#section and [[01-Notes/etcd_quorum.markdown]]")
	for _, want := range []string{"notes/note-0777", "01-notes/etcd-quorum"} {
		if !slices.Contains(paths, want) {
			t.Fatalf("expected extracted path %q in %v", want, paths)
		}
	}

	// Trailing sentence punctuation after .md / .markdown must strip the extension cleanly,
	// while compound suffixes like .md.bak remain intact.
	sentenceIdents := ExtractQueryIdentifiers("See notes/note-0777.md.")
	for _, want := range []string{"notes", "note-0777", "note_0777", "note0777"} {
		if !slices.Contains(sentenceIdents, want) {
			t.Fatalf("expected %q in %v", want, sentenceIdents)
		}
	}
	if slices.Contains(sentenceIdents, "md") {
		t.Fatalf("did not expect leaked extension token %q in %v", "md", sentenceIdents)
	}
	if sentenceFTS := BuildFTS5Query("See notes/note-0777.md."); strings.Contains(sentenceFTS, `"md"`) {
		t.Fatalf("did not expect bare \"md\" in FTS5 query %q", sentenceFTS)
	}
	if parenIdents := ExtractQueryIdentifiers("See (notes/note-0777.md.)"); slices.Contains(parenIdents, "md") {
		t.Fatalf("did not expect leaked \"md\" in %v", parenIdents)
	}
	if bakIdents := ExtractQueryIdentifiers("file.md.bak"); !slices.Contains(bakIdents, "bak") || !slices.Contains(bakIdents, "md") {
		t.Fatalf("expected file.md.bak tokens preserved in %v", bakIdents)
	}
	sentencePaths := extractQueryPaths("See notes/note-0777.md. Also docs/guide.markdown.")
	for _, want := range []string{"notes/note-0777", "docs/guide"} {
		if !slices.Contains(sentencePaths, want) {
			t.Fatalf("expected extracted sentence path %q in %v", want, sentencePaths)
		}
	}

	// CJK / Unicode sentence punctuation after .md / .markdown must split cleanly.
	for _, tc := range []struct {
		query string
		want  string
	}{
		{query: "请看 notes/note-0777.md。", want: "notes/note-0777"},
		{query: "请看 (notes/note-0777.md）", want: "notes/note-0777"},
		{query: "note-0777.md。", want: "note-0777"},
		{query: "「notes/note-0777.md」", want: "notes/note-0777"},
		{query: "参考 docs/guide.markdown？", want: "docs/guide"},
	} {
		gotPaths := extractQueryPaths(tc.query)
		if !slices.Contains(gotPaths, tc.want) {
			t.Fatalf("extractQueryPaths(%q) = %v, want %q", tc.query, gotPaths, tc.want)
		}
		for _, p := range gotPaths {
			if strings.ContainsAny(p, "。）「」？") {
				t.Fatalf("extractQueryPaths(%q) leaked CJK punctuation in %q", tc.query, p)
			}
		}
		cjkIdents := ExtractQueryIdentifiers(tc.query)
		if slices.Contains(cjkIdents, "md") || slices.Contains(cjkIdents, "markdown") {
			t.Fatalf("ExtractQueryIdentifiers(%q) leaked extension token in %v", tc.query, cjkIdents)
		}
		if fts := BuildFTS5Query(tc.query); strings.Contains(fts, `"md"`) || strings.Contains(fts, `"markdown"`) {
			t.Fatalf("BuildFTS5Query(%q) leaked extension token in %q", tc.query, fts)
		}
	}
}
