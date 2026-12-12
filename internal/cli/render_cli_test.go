package cli

import (
	"bytes"
	"encoding/json"
	"os"
	"strings"
	"testing"
)

func runRootCaptureStdout(t *testing.T, args ...string) (string, error) {
	t.Helper()
	oldStdout := os.Stdout
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatalf("os.Pipe failed: %v", err)
	}
	os.Stdout = w
	defer func() {
		os.Stdout = oldStdout
	}()

	cmd := NewRootCmd()
	cmd.SetArgs(args)
	execErr := cmd.Execute()
	_ = w.Close()

	var buf bytes.Buffer
	_, _ = buf.ReadFrom(r)
	_ = r.Close()
	return buf.String(), execErr
}

func TestGlobalOutputFormatFlagsAndNonTTYDefault(t *testing.T) {
	// Default non-TTY pipe must preserve canonical JSON output.
	jsonOut, err := runRootCaptureStdout(t, "version")
	if err != nil {
		t.Fatalf("version json failed: %v", err)
	}
	var parsed map[string]any
	if err := json.Unmarshal([]byte(jsonOut), &parsed); err != nil {
		t.Fatalf("expected valid JSON on non-TTY stdout, got err=%v\nout=%s", err, jsonOut)
	}
	if parsed["ok"] != true || parsed["binary"] != "xtwin" {
		t.Fatalf("unexpected version JSON payload: %#v", parsed)
	}

	// Explicit -o pretty renders human-readable summary even on non-TTY.
	prettyOut, err := runRootCaptureStdout(t, "version", "-o", "pretty", "--no-color")
	if err != nil {
		t.Fatalf("version pretty failed: %v", err)
	}
	if !strings.Contains(prettyOut, "xtwin version") || !strings.Contains(prettyOut, "binary: xtwin") {
		t.Fatalf("unexpected pretty version output:\n%s", prettyOut)
	}

	// Explicit --detail includes request_id and code in generic pretty view.
	detailOut, err := runRootCaptureStdout(t, "version", "--format", "pretty", "--detail", "--no-color")
	if err != nil {
		t.Fatalf("version pretty --detail failed: %v", err)
	}
	if !strings.Contains(detailOut, "request_id:") {
		t.Fatalf("expected request_id in pretty --detail output:\n%s", detailOut)
	}

	// XTWIN_FORMAT=pretty enables pretty output, and explicit -o json overrides it.
	t.Setenv("XTWIN_FORMAT", "pretty")
	envPrettyOut, err := runRootCaptureStdout(t, "version", "--no-color")
	if err != nil {
		t.Fatalf("XTWIN_FORMAT=pretty failed: %v", err)
	}
	if !strings.Contains(envPrettyOut, "xtwin version") {
		t.Fatalf("expected pretty output under XTWIN_FORMAT=pretty:\n%s", envPrettyOut)
	}

	overrideJSON, err := runRootCaptureStdout(t, "version", "-o", "json")
	if err != nil {
		t.Fatalf("-o json override failed: %v", err)
	}
	if err := json.Unmarshal([]byte(overrideJSON), &parsed); err != nil {
		t.Fatalf("expected JSON when -o json overrides env: %v\nout=%s", err, overrideJSON)
	}

	// Invalid --format returns an error.
	if _, err := runRootCaptureStdout(t, "version", "-o", "bogus"); err == nil {
		t.Fatalf("expected error for invalid --format bogus")
	}
}
