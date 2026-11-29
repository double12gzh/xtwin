package logger

import (
	"context"
	"strings"
	"testing"
)

func TestRedactSecrets(t *testing.T) {
	raw := "Authorization: Bearer supersecret999 api_key=sk-1234567890abcdef password=my_pass"
	got := RedactSecrets(raw)
	for _, leak := range []string{"supersecret999", "sk-1234567890abcdef", "my_pass"} {
		if strings.Contains(got, leak) {
			t.Fatalf("expected secret %q to be redacted, got %q", leak, got)
		}
	}
}

func TestRequestIDPropagation(t *testing.T) {
	ctx, id := EnsureRequestID(context.Background(), "cli")
	if !strings.HasPrefix(id, "cli-") {
		t.Fatalf("expected prefix cli-, got %q", id)
	}
	if got := RequestIDFromContext(ctx); got != id {
		t.Fatalf("expected %q from ctx, got %q", id, got)
	}
	ctx2, id2 := EnsureRequestID(ctx, "other")
	if id2 != id || RequestIDFromContext(ctx2) != id {
		t.Fatalf("expected EnsureRequestID to reuse %q, got %q", id, id2)
	}
}
