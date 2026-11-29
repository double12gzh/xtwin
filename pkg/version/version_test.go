package version

import (
	"strings"
	"testing"
)

func TestGet(t *testing.T) {
	info := Get()
	if info.Version == "" {
		t.Fatal("expected non-empty Version")
	}
	if !strings.Contains(info.Platform, "/") {
		t.Fatalf("expected GOOS/GOARCH platform, got %q", info.Platform)
	}
	if !strings.HasPrefix(info.GoVersion, "go") {
		t.Fatalf("expected GoVersion starting with 'go', got %q", info.GoVersion)
	}
}
