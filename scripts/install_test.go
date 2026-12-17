// Package scripts_test verifies release and installer helper scripts.
package scripts_test

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"
)

func installScriptPath(t *testing.T) string {
	t.Helper()
	p, err := filepath.Abs("install.sh")
	if err != nil {
		t.Fatalf("resolve install.sh: %v", err)
	}
	info, err := os.Stat(p)
	if err != nil {
		t.Fatalf("stat install.sh: %v", err)
	}
	if info.Mode()&0o111 == 0 {
		t.Fatalf("install.sh must be executable (mode=%o)", info.Mode())
	}
	return p
}

func TestInstallScriptPOSIXSyntax(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX sh test skipped on windows")
	}
	script := installScriptPath(t)
	cmd := exec.Command("sh", "-n", script)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("sh -n install.sh failed: %v\n%s", err, out)
	}
}

func TestInstallScriptDryRun(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX sh test skipped on windows")
	}
	script := installScriptPath(t)
	targetDir := filepath.Join(t.TempDir(), "custom-bin")

	cmd := exec.Command(script, "--dry-run", "--version", "v1.2.3", "--bin-dir", targetDir)
	cmd.Env = append(os.Environ(),
		"XTWIN_INSTALL_OS=linux",
		"XTWIN_INSTALL_ARCH=amd64",
		"PATH=/usr/bin:/bin",
	)
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("install.sh --dry-run failed: %v\n%s", err, out)
	}
	got := string(out)
	for _, want := range []string{
		"XTwin installer (dry-run)",
		"version:   v1.2.3",
		"os/arch:   linux/amd64",
		"https://github.com/double12gzh/xtwin/releases/download/v1.2.3/xtwin_1.2.3_linux_amd64.tar.gz",
		"https://github.com/double12gzh/xtwin/releases/download/v1.2.3/checksums.txt",
		"target:    " + filepath.Join(targetDir, "xtwin"),
		"not currently on your PATH",
	} {
		if !strings.Contains(got, want) {
			t.Errorf("dry-run output missing %q\ngot:\n%s", want, got)
		}
	}

	if _, err := os.Stat(targetDir); !os.IsNotExist(err) {
		t.Fatalf("dry-run must not create target dir %s", targetDir)
	}
}

func buildTestTarGz(t *testing.T, binaryContent []byte) []byte {
	t.Helper()
	var buf bytes.Buffer
	gz := gzip.NewWriter(&buf)
	tw := tar.NewWriter(gz)
	hdr := &tar.Header{
		Name: "xtwin",
		Mode: 0o755,
		Size: int64(len(binaryContent)),
	}
	if err := tw.WriteHeader(hdr); err != nil {
		t.Fatalf("write tar header: %v", err)
	}
	if _, err := tw.Write(binaryContent); err != nil {
		t.Fatalf("write tar payload: %v", err)
	}
	if err := tw.Close(); err != nil {
		t.Fatalf("close tar: %v", err)
	}
	if err := gz.Close(); err != nil {
		t.Fatalf("close gzip: %v", err)
	}
	return buf.Bytes()
}

func TestInstallScriptChecksumVerificationAndInstall(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX sh test skipped on windows")
	}
	script := installScriptPath(t)

	fakeBin := []byte("#!/bin/sh\necho xtwin-test-ok\n")
	archiveBytes := buildTestTarGz(t, fakeBin)
	sum := sha256.Sum256(archiveBytes)
	validSHA := hex.EncodeToString(sum[:])
	archiveName := "xtwin_1.2.3_darwin_arm64.tar.gz"

	var (
		mu           sync.RWMutex
		checksumBody string
	)
	setChecksum := func(body string) {
		mu.Lock()
		checksumBody = body
		mu.Unlock()
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/v1.2.3/" + archiveName:
			_, _ = w.Write(archiveBytes)
		case "/v1.2.3/checksums.txt":
			mu.RLock()
			body := checksumBody
			mu.RUnlock()
			_, _ = w.Write([]byte(body))
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	// 1. Valid checksum installs executable binary.
	setChecksum(fmt.Sprintf("%s  %s\n", validSHA, archiveName))
	binDir := filepath.Join(t.TempDir(), "bin")
	cmd := exec.Command(script, "--version", "1.2.3", "--bin-dir", binDir)
	cmd.Env = append(os.Environ(),
		"XTWIN_INSTALL_BASE_URL="+srv.URL,
		"XTWIN_INSTALL_OS=darwin",
		"XTWIN_INSTALL_ARCH=arm64",
	)
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("valid install failed: %v\n%s", err, out)
	}
	installed := filepath.Join(binDir, "xtwin")
	info, err := os.Stat(installed)
	if err != nil {
		t.Fatalf("expected installed binary at %s: %v", installed, err)
	}
	if info.Mode().Perm() != 0o755 {
		t.Fatalf("expected mode 0755, got %04o", info.Mode().Perm())
	}
	runOut, err := exec.Command(installed).CombinedOutput()
	if err != nil || strings.TrimSpace(string(runOut)) != "xtwin-test-ok" {
		t.Fatalf("unexpected binary execution: err=%v out=%q", err, string(runOut))
	}

	// 2. Tampered checksum fails and does not install binary.
	setChecksum(fmt.Sprintf("%s  %s\n", strings.Repeat("0", 64), archiveName))
	badDir := filepath.Join(t.TempDir(), "bad-bin")
	badCmd := exec.Command(script, "--version", "v1.2.3", "--bin-dir", badDir)
	badCmd.Env = append(os.Environ(),
		"XTWIN_INSTALL_BASE_URL="+srv.URL,
		"XTWIN_INSTALL_OS=darwin",
		"XTWIN_INSTALL_ARCH=arm64",
	)
	badOut, badErr := badCmd.CombinedOutput()
	if badErr == nil {
		t.Fatalf("expected checksum mismatch failure, but succeeded:\n%s", badOut)
	}
	if !strings.Contains(string(badOut), "SHA256 mismatch") {
		t.Fatalf("expected SHA256 mismatch error, got:\n%s", badOut)
	}
	if _, err := os.Stat(filepath.Join(badDir, "xtwin")); !os.IsNotExist(err) {
		t.Fatalf("binary must not be installed on checksum mismatch")
	}
}
