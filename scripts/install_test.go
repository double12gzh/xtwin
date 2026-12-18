// Package scripts_test verifies release and installer helper scripts.
package scripts_test

import (
	"archive/tar"
	"archive/zip"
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

func buildTestAppZip(t *testing.T) []byte {
	t.Helper()
	var buf bytes.Buffer
	zw := zip.NewWriter(&buf)

	addFile := func(name string, mode os.FileMode, content []byte) {
		hdr := &zip.FileHeader{
			Name:   name,
			Method: zip.Deflate,
		}
		hdr.SetMode(mode)
		w, err := zw.CreateHeader(hdr)
		if err != nil {
			t.Fatalf("create zip entry %s: %v", name, err)
		}
		if _, err := w.Write(content); err != nil {
			t.Fatalf("write zip entry %s: %v", name, err)
		}
	}

	addFile("XTwinMenuBar.app/Contents/MacOS/XTwinMenuBar", 0o755, []byte("#!/bin/sh\necho app-ok\n"))
	addFile("XTwinMenuBar.app/Contents/Info.plist", 0o644, []byte("<plist><dict></dict></plist>"))

	if err := zw.Close(); err != nil {
		t.Fatalf("close zip: %v", err)
	}
	return buf.Bytes()
}

func TestInstallScriptDryRunWithMacOSApp(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX sh test skipped on windows")
	}
	script := installScriptPath(t)
	binDir := filepath.Join(t.TempDir(), "custom-bin")
	appDir := filepath.Join(t.TempDir(), "custom-apps")

	// macOS prints app archive, checksums, and target path without touching disk.
	cmd := exec.Command(script, "--dry-run", "--version", "v1.2.3", "--bin-dir", binDir, "--with-macos-app", "--app-dir", appDir)
	cmd.Env = append(os.Environ(),
		"XTWIN_INSTALL_OS=darwin",
		"XTWIN_INSTALL_ARCH=arm64",
	)
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("install.sh --dry-run --with-macos-app (darwin) failed: %v\n%s", err, out)
	}
	got := string(out)
	for _, want := range []string{
		"https://github.com/double12gzh/xtwin/releases/download/v1.2.3/XTwinMenuBar_1.2.3_darwin_universal.zip",
		"https://github.com/double12gzh/xtwin/releases/download/v1.2.3/XTwinMenuBar_1.2.3_darwin_universal_checksums.txt",
		filepath.Join(appDir, "XTwinMenuBar.app"),
	} {
		if !strings.Contains(got, want) {
			t.Errorf("darwin dry-run missing %q\ngot:\n%s", want, got)
		}
	}
	if _, err := os.Stat(appDir); !os.IsNotExist(err) {
		t.Fatalf("dry-run must not create appDir %s", appDir)
	}

	// Non-macOS cleanly skips macOS app installation.
	linuxCmd := exec.Command(script, "--dry-run", "--version", "v1.2.3", "--bin-dir", binDir, "--with-macos-app")
	linuxCmd.Env = append(os.Environ(),
		"XTWIN_INSTALL_OS=linux",
		"XTWIN_INSTALL_ARCH=amd64",
	)
	linuxOut, linuxErr := linuxCmd.CombinedOutput()
	if linuxErr != nil {
		t.Fatalf("install.sh --dry-run --with-macos-app (linux) failed: %v\n%s", linuxErr, linuxOut)
	}
	if !strings.Contains(string(linuxOut), "skipped (linux is not macOS)") {
		t.Errorf("linux dry-run missing skip notice\ngot:\n%s", linuxOut)
	}
}

func TestInstallScriptWithMacOSAppChecksumAndInstall(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX sh test skipped on windows")
	}
	script := installScriptPath(t)

	cliBytes := buildTestTarGz(t, []byte("#!/bin/sh\necho cli-ok\n"))
	cliSum := sha256.Sum256(cliBytes)
	cliSHA := hex.EncodeToString(cliSum[:])
	cliArchive := "xtwin_1.2.3_darwin_arm64.tar.gz"

	appBytes := buildTestAppZip(t)
	appSum := sha256.Sum256(appBytes)
	appSHA := hex.EncodeToString(appSum[:])
	appArchive := "XTwinMenuBar_1.2.3_darwin_universal.zip"
	appChecksumsName := "XTwinMenuBar_1.2.3_darwin_universal_checksums.txt"

	var (
		mu              sync.RWMutex
		appChecksumBody string
	)
	setAppChecksum := func(body string) {
		mu.Lock()
		appChecksumBody = body
		mu.Unlock()
	}

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/v1.2.3/" + cliArchive:
			_, _ = w.Write(cliBytes)
		case "/v1.2.3/checksums.txt":
			_, _ = fmt.Fprintf(w, "%s  %s\n", cliSHA, cliArchive)
		case "/v1.2.3/" + appArchive:
			_, _ = w.Write(appBytes)
		case "/v1.2.3/" + appChecksumsName:
			mu.RLock()
			body := appChecksumBody
			mu.RUnlock()
			_, _ = w.Write([]byte(body))
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	// 1. Valid checksum installs both CLI and XTwinMenuBar.app.
	setAppChecksum(fmt.Sprintf("%s  %s\n", appSHA, appArchive))
	binDir := filepath.Join(t.TempDir(), "bin")
	appDir := filepath.Join(t.TempDir(), "Applications")
	cmd := exec.Command(script, "--version", "v1.2.3", "--bin-dir", binDir, "--with-macos-app", "--app-dir", appDir)
	cmd.Env = append(os.Environ(),
		"XTWIN_INSTALL_BASE_URL="+srv.URL,
		"XTWIN_INSTALL_OS=darwin",
		"XTWIN_INSTALL_ARCH=arm64",
	)
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("install with macOS app failed: %v\n%s", err, out)
	}
	if _, err := os.Stat(filepath.Join(binDir, "xtwin")); err != nil {
		t.Fatalf("expected installed CLI binary: %v", err)
	}
	appExec := filepath.Join(appDir, "XTwinMenuBar.app", "Contents", "MacOS", "XTwinMenuBar")
	if _, err := os.Stat(appExec); err != nil {
		t.Fatalf("expected installed app executable at %s: %v", appExec, err)
	}

	// 2. Tampered app checksum fails and does not install XTwinMenuBar.app.
	setAppChecksum(fmt.Sprintf("%s  %s\n", strings.Repeat("0", 64), appArchive))
	badBinDir := filepath.Join(t.TempDir(), "bad-bin")
	badAppDir := filepath.Join(t.TempDir(), "bad-Apps")
	badCmd := exec.Command(script, "--version", "v1.2.3", "--bin-dir", badBinDir, "--with-macos-app", "--app-dir", badAppDir)
	badCmd.Env = append(os.Environ(),
		"XTWIN_INSTALL_BASE_URL="+srv.URL,
		"XTWIN_INSTALL_OS=darwin",
		"XTWIN_INSTALL_ARCH=arm64",
	)
	badOut, badErr := badCmd.CombinedOutput()
	if badErr == nil {
		t.Fatalf("expected app checksum mismatch failure, but succeeded:\n%s", badOut)
	}
	if !strings.Contains(string(badOut), "SHA256 mismatch") {
		t.Fatalf("expected SHA256 mismatch error, got:\n%s", badOut)
	}
	if _, err := os.Stat(filepath.Join(badAppDir, "XTwinMenuBar.app")); !os.IsNotExist(err) {
		t.Fatalf("XTwinMenuBar.app must not be installed on checksum mismatch")
	}
}
