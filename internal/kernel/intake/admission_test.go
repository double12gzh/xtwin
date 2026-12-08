package intake

import (
	"errors"
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/double12gzh/xtwin/internal/config"
	"github.com/double12gzh/xtwin/pkg/errcode"
)

func TestAdmissionFilterZeroValueProgrammaticConfigAndTruncationBounds(t *testing.T) {
	filter, err := NewAdmissionFilter(config.AdmissionConfig{Enabled: true}, nil)
	if err != nil {
		t.Fatalf("NewAdmissionFilter failed: %v", err)
	}
	// Programmatic config defaults: PureAckEnabled=true, MinLength=2, MaxInlineChars=16384.
	if res := filter.Evaluate("ok"); res.Decision != AdmissionDecisionIgnore || res.MatchedRule != "pure_ack" {
		t.Fatalf("expected pure_ack drop with zero-value config, got %#v", res)
	}
	if res := filter.Evaluate("a"); res.Decision != AdmissionDecisionIgnore || res.MatchedRule != "min_length" {
		t.Fatalf("expected min_length drop with zero-value config, got %#v", res)
	}
	big := strings.Repeat("日志异常排查：", 3000) // 21000 runes
	res := filter.Evaluate(big)
	if res.Decision != AdmissionDecisionAllow || !res.Truncated || res.MatchedRule != "max_inline_chars" {
		t.Fatalf("expected truncation at 16384 runes, got %#v", res)
	}
	if !utf8.ValidString(res.Text) || res.InlineChars > DefaultAdmissionMaxInlineChars || res.InlineChars >= res.OriginalChars {
		t.Fatalf("unexpected inline rune bounds: orig=%d inline=%d valid=%v", res.OriginalChars, res.InlineChars, utf8.ValidString(res.Text))
	}

	// Tiny maxInline edge cases.
	for _, limit := range []int{2, 3, 10, 25} {
		out, trunc, origR, inR := TruncateInlineText("你好世界abcdefghij1234567890EXTRA_RUNES", limit)
		if !trunc || !utf8.ValidString(out) || inR > limit || inR >= origR {
			t.Fatalf("TruncateInlineText(limit=%d) invalid: trunc=%v orig=%d inline=%d out=%q", limit, trunc, origR, inR, out)
		}
	}

	// Negative bounds fail with ErrConfigInvalid.
	neg := -1
	if _, err := NewAdmissionFilter(config.AdmissionConfig{MinLength: &neg}, nil); err == nil {
		t.Fatal("expected error for negative min_length")
	} else {
		assertErrCodeMatches(t, err, errcode.ErrConfigInvalid.Code)
	}
	if _, err := NewAdmissionFilter(config.AdmissionConfig{MaxInlineChars: -5}, nil); err == nil {
		t.Fatal("expected error for negative max_inline_chars")
	} else {
		assertErrCodeMatches(t, err, errcode.ErrConfigInvalid.Code)
	}
}

func TestTruncateInlineTextHeadTailPreservesStackBottomAndResourceID(t *testing.T) {
	head := "HEADER_CONTEXT_START: service=order-api region=us-east-1 trace=tr-01\n"
	middle := strings.Repeat("  at internal/worker/frame.go:88 +0x120\n", 100)
	tail := "Caused by: panic: nil pointer dereference at handler.go:142"
	full := head + middle + tail

	outPlain, didTrunc, origR, inlineR := TruncateInlineText(full, 400)
	if !didTrunc || inlineR > 400 || origR <= 400 {
		t.Fatalf("unexpected TruncateInlineText bounds: trunc=%v orig=%d inline=%d", didTrunc, origR, inlineR)
	}
	if !strings.Contains(outPlain, "HEADER_CONTEXT_START: service=order-api") {
		t.Fatalf("expected head preserved in TruncateInlineText:\n%s", outPlain)
	}
	if !strings.Contains(outPlain, "Caused by: panic: nil pointer dereference at handler.go:142") {
		t.Fatalf("expected stack-bottom tail preserved in TruncateInlineText:\n%s", outPlain)
	}

	outWithRes, didTruncRes, _, inlineRes := TruncateInlineTextWithResource(full, 400, "req-trace-01")
	if !didTruncRes || inlineRes > 400 {
		t.Fatalf("unexpected TruncateInlineTextWithResource bounds: trunc=%v inline=%d", didTruncRes, inlineRes)
	}
	if !strings.Contains(outWithRes, "resource_id=req-trace-01") ||
		!strings.Contains(outWithRes, "HEADER_CONTEXT_START") ||
		!strings.Contains(outWithRes, "Caused by: panic: nil pointer dereference at handler.go:142") {
		t.Fatalf("expected head, resource_id, and stack tail in TruncateInlineTextWithResource:\n%s", outWithRes)
	}
}

func assertErrCodeMatches(t *testing.T, err error, wantCode int) {
	t.Helper()
	if wantCode == 0 {
		if err != nil {
			t.Fatalf("expected nil error, got %v", err)
		}
		return
	}
	if err == nil {
		t.Fatalf("expected error code %d, got nil", wantCode)
	}
	var ec *errcode.ErrCode
	if !errors.As(err, &ec) || ec == nil {
		t.Fatalf("expected *errcode.ErrCode(%d), got %T (%v)", wantCode, err, err)
	}
	if ec.Code != wantCode {
		t.Fatalf("expected error code %d, got %d (%v)", wantCode, ec.Code, err)
	}
}
