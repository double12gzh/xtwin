package config

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/double12gzh/xtwin/pkg/errcode"
)

func TestExpandPromptFragmentsNestedCycleAndDepthBounds(t *testing.T) {
	fragsDir := filepath.Join(t.TempDir(), "fragments")
	if err := os.MkdirAll(fragsDir, 0o750); err != nil {
		t.Fatal(err)
	}

	writeFrag := func(name, content string) {
		t.Helper()
		if err := os.WriteFile(filepath.Join(fragsDir, name+".md"), []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
	}

	// 1. Valid depth-3 nested expansion + diamond reuse of a shared leaf fragment.
	writeFrag("leaf", "LEAF_OK")
	writeFrag("level3", "L3[{{fragment:leaf}}]")
	writeFrag("level2", "L2[{{fragment:level3}}]")
	writeFrag("side", "SIDE[{{fragment:leaf}}]")

	got, err := ExpandPromptFragments("ROOT: {{fragment:level2}} + {{fragment:side}}", fragsDir)
	if err != nil {
		t.Fatalf("expected depth-3 + diamond expansion to succeed, got %v", err)
	}
	if got != "ROOT: L2[L3[LEAF_OK]] + SIDE[LEAF_OK]" {
		t.Fatalf("unexpected expanded output: %q", got)
	}

	// 2. Depth 4 (> maxPromptFragmentDepth=3) must fail closed.
	writeFrag("level4", "L4[{{fragment:leaf}}]")
	writeFrag("level3-deep", "L3[{{fragment:level4}}]")
	writeFrag("level2-deep", "L2[{{fragment:level3-deep}}]")
	_, err = ExpandPromptFragments("{{fragment:level2-deep}}", fragsDir)
	if !errors.Is(err, errcode.ErrPluginInvalid) || !strings.Contains(err.Error(), "depth exceeds") {
		t.Fatalf("expected ErrPluginInvalid depth exceeds error, got %v", err)
	}

	// 3. Direct self-cycle (a -> a) and indirect cycle (a -> b -> a) must fail closed.
	writeFrag("self", "loop {{fragment:self}}")
	_, err = ExpandPromptFragments("{{fragment:self}}", fragsDir)
	if !errors.Is(err, errcode.ErrPluginInvalid) || !strings.Contains(err.Error(), "cyclic") {
		t.Fatalf("expected ErrPluginInvalid cyclic error for self-cycle, got %v", err)
	}

	writeFrag("cyc-a", "A -> {{fragment:cyc-b}}")
	writeFrag("cyc-b", "B -> {{fragment:cyc-a}}")
	_, err = ExpandPromptFragments("{{fragment:cyc-a}}", fragsDir)
	if !errors.Is(err, errcode.ErrPluginInvalid) || !strings.Contains(err.Error(), "cyc-a -> cyc-b -> cyc-a") {
		t.Fatalf("expected cycle chain cyc-a -> cyc-b -> cyc-a, got %v", err)
	}

	// 4. Unterminated directive inside nested fragment must fail closed.
	writeFrag("bad-nested", "ok {{fragment:unclosed")
	_, err = ExpandPromptFragments("{{fragment:bad-nested}}", fragsDir)
	if !errors.Is(err, errcode.ErrPluginInvalid) {
		t.Fatalf("expected ErrPluginInvalid for unterminated nested directive, got %v", err)
	}
}
