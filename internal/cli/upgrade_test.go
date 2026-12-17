package cli

import (
	"archive/tar"
	"archive/zip"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/double12gzh/xtwin/internal/discovery"
	"github.com/double12gzh/xtwin/internal/service"
	"github.com/double12gzh/xtwin/internal/skills"
	"github.com/double12gzh/xtwin/internal/store"
	"github.com/double12gzh/xtwin/pkg/errcode"
	"github.com/double12gzh/xtwin/pkg/logger"
)

type mockReleaseSpec struct {
	repo           string
	tag            string
	goos           string
	goarch         string
	binaryContent  []byte
	tamperChecksum bool
	omitChecksums  bool
	useZip         bool
}

type mockReleaseServer struct {
	server           *httptest.Server
	assetName        string
	expectedSHA256   string
	mu               sync.Mutex
	requestedPaths   []string
	authHeaderSeen   string
	archiveDownloads int
}

func newMockReleaseServer(t *testing.T, spec mockReleaseSpec) *mockReleaseServer {
	t.Helper()
	if spec.repo == "" {
		spec.repo = defaultUpgradeRepo
	}
	if spec.tag == "" {
		spec.tag = "v1.4.0"
	}
	if spec.goos == "" {
		spec.goos = runtime.GOOS
	}
	if spec.goarch == "" {
		spec.goarch = runtime.GOARCH
	}

	verNoV := strings.TrimPrefix(spec.tag, "v")
	ext := ".tar.gz"
	binEntry := upgradeBinaryName
	if spec.useZip || spec.goos == upgradeOSWindows {
		ext = ".zip"
		binEntry = upgradeBinaryNameWin
	}
	assetName := fmt.Sprintf("xtwin_%s_%s_%s%s", verNoV, spec.goos, spec.goarch, ext)

	var archiveBytes []byte
	if ext == ".zip" {
		archiveBytes = buildTestZipArchive(t, binEntry, spec.binaryContent)
	} else {
		archiveBytes = buildTestTarGzArchive(t, binEntry, spec.binaryContent)
	}

	sum := sha256.Sum256(archiveBytes)
	actualSHA := hex.EncodeToString(sum[:])
	publishedSHA := actualSHA
	if spec.tamperChecksum {
		publishedSHA = strings.Repeat("0", 64)
	}
	checksumsText := fmt.Sprintf("%s  %s\n", publishedSHA, assetName)

	ms := &mockReleaseServer{
		assetName:      assetName,
		expectedSHA256: actualSHA,
	}

	mux := http.NewServeMux()
	latestPath := fmt.Sprintf("/repos/%s/releases/latest", spec.repo)
	tagPath := fmt.Sprintf("/repos/%s/releases/tags/%s", spec.repo, spec.tag)
	archivePath := fmt.Sprintf("/downloads/%s/%s", spec.tag, assetName)
	checksumsPath := fmt.Sprintf("/downloads/%s/%s", spec.tag, upgradeChecksumsFile)

	var srv *httptest.Server
	writeReleaseJSON := func(w http.ResponseWriter, r *http.Request) {
		ms.mu.Lock()
		ms.requestedPaths = append(ms.requestedPaths, r.URL.Path)
		if auth := r.Header.Get("Authorization"); auth != "" {
			ms.authHeaderSeen = auth
		}
		ms.mu.Unlock()

		assets := []githubReleaseAsset{
			{
				Name:               assetName,
				BrowserDownloadURL: srv.URL + archivePath,
				Size:               int64(len(archiveBytes)),
			},
		}
		if !spec.omitChecksums {
			assets = append(assets, githubReleaseAsset{
				Name:               upgradeChecksumsFile,
				BrowserDownloadURL: srv.URL + checksumsPath,
				Size:               int64(len(checksumsText)),
			})
		}
		rel := githubRelease{
			TagName: spec.tag,
			Name:    "XTwin " + spec.tag,
			HTMLURL: fmt.Sprintf("https://github.com/%s/releases/tag/%s", spec.repo, spec.tag),
			Assets:  assets,
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(rel)
	}

	mux.HandleFunc(latestPath, writeReleaseJSON)
	mux.HandleFunc(tagPath, writeReleaseJSON)
	mux.HandleFunc(archivePath, func(w http.ResponseWriter, r *http.Request) {
		ms.mu.Lock()
		ms.requestedPaths = append(ms.requestedPaths, r.URL.Path)
		ms.archiveDownloads++
		ms.mu.Unlock()
		w.Header().Set("Content-Type", "application/octet-stream")
		_, _ = w.Write(archiveBytes)
	})
	mux.HandleFunc(checksumsPath, func(w http.ResponseWriter, r *http.Request) {
		ms.mu.Lock()
		ms.requestedPaths = append(ms.requestedPaths, r.URL.Path)
		ms.mu.Unlock()
		w.Header().Set("Content-Type", "text/plain")
		_, _ = io.WriteString(w, checksumsText)
	})

	srv = httptest.NewServer(mux)
	ms.server = srv
	t.Cleanup(srv.Close)
	return ms
}

func buildTestTarGzArchive(t *testing.T, entryName string, binaryContent []byte) []byte {
	t.Helper()
	var buf bytes.Buffer
	gzw := gzip.NewWriter(&buf)
	tw := tar.NewWriter(gzw)

	if err := tw.WriteHeader(&tar.Header{
		Name:     "README.md",
		Mode:     0o644,
		Size:     int64(len("xtwin release\n")),
		Typeflag: tar.TypeReg,
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := tw.Write([]byte("xtwin release\n")); err != nil {
		t.Fatal(err)
	}

	if err := tw.WriteHeader(&tar.Header{
		Name:     entryName,
		Mode:     0o755,
		Size:     int64(len(binaryContent)),
		Typeflag: tar.TypeReg,
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := tw.Write(binaryContent); err != nil {
		t.Fatal(err)
	}
	if err := tw.Close(); err != nil {
		t.Fatal(err)
	}
	if err := gzw.Close(); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

func buildTestZipArchive(t *testing.T, entryName string, binaryContent []byte) []byte {
	t.Helper()
	var buf bytes.Buffer
	zw := zip.NewWriter(&buf)
	hdr := &zip.FileHeader{
		Name:   entryName,
		Method: zip.Deflate,
	}
	hdr.SetMode(0o755)
	w, err := zw.CreateHeader(hdr)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := w.Write(binaryContent); err != nil {
		t.Fatal(err)
	}
	if err := zw.Close(); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

func makeFakeExecutableScript(ver string, failVersion bool, failDoctor bool) []byte {
	verBlock := fmt.Sprintf(`printf '{"ok":true,"binary":"xtwin","version":{"version":"%s"}}\n'; exit 0`, ver)
	if failVersion {
		verBlock = `echo "fatal: corrupted binary image" >&2; exit 1`
	}
	docBlock := `printf '{"ok":true,"overall_state":"healthy"}\n'; exit 0`
	if failDoctor {
		docBlock = `echo "fatal: post-upgrade doctor check failed" >&2; exit 1`
	}
	return []byte(fmt.Sprintf(`#!/bin/sh
case "$1" in
  version)
    %s
    ;;
  skill)
    printf '{"ok":true,"count":1}\n'
    exit 0
    ;;
  doctor)
    %s
    ;;
  *)
    printf '{"ok":true}\n'
    exit 0
    ;;
esac
`, verBlock, docBlock))
}

func setupTestWorkspaceWithSQLite(t *testing.T, homeDir, name string) string {
	t.Helper()
	wsDir := filepath.Join(homeDir, ".xtwin", name)
	if _, err := runCLIForTest(t, "init", "--preset", "solo", "--dir", wsDir); err != nil {
		t.Fatalf("init workspace failed: %v", err)
	}
	if _, err := runCLIForTest(t, "task", "create", "--workspace", wsDir, "--title", "Pre-upgrade task", "--agent", "assistant"); err != nil {
		t.Fatalf("create task failed: %v", err)
	}
	return wsDir
}

func captureStdoutForUpgrade(t *testing.T, fn func() error) (string, error) {
	t.Helper()
	origStdout := os.Stdout
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	os.Stdout = w

	execErr := fn()

	_ = w.Close()
	os.Stdout = origStdout

	var buf bytes.Buffer
	_, _ = io.Copy(&buf, r)
	_ = r.Close()
	return buf.String(), execErr
}

func TestUpgradeCheckAndDryRun(t *testing.T) {
	homeDir := t.TempDir()
	wsDir := setupTestWorkspaceWithSQLite(t, homeDir, "acme-solo")

	binPath := filepath.Join(t.TempDir(), "xtwin")
	origBytes := makeFakeExecutableScript("v0.9.0", false, false)
	if err := os.WriteFile(binPath, origBytes, 0o755); err != nil {
		t.Fatal(err)
	}

	// Pre-install bundled skills into homeDir/.agents/skills so dry-run detects them.
	agentsSkillDir := filepath.Join(homeDir, ".agents", "skills")
	if _, err := skills.Install(skills.InstallOptions{TargetDir: agentsSkillDir}); err != nil {
		t.Fatalf("install skills failed: %v", err)
	}

	newBytes := makeFakeExecutableScript("v1.2.0", false, false)
	ms := newMockReleaseServer(t, mockReleaseSpec{
		tag:           "v1.2.0",
		binaryContent: newBytes,
	})

	// 1. CLI --check via NewRootCmd (tests Cobra registration, flags, pure JSON output, no downloads).
	checkOut, err := runCLIForTest(t, "upgrade", "--check", "--api-base", ms.server.URL, "--request-id", "req-upg-check")
	if err != nil {
		t.Fatalf("xtwin upgrade --check failed: %v\nout=%s", err, checkOut)
	}
	var checkObj map[string]any
	if err := json.Unmarshal([]byte(checkOut), &checkObj); err != nil {
		t.Fatalf("invalid JSON from upgrade --check: %v\nout=%s", err, checkOut)
	}
	if checkObj["ok"] != true || checkObj["mode"] != upgradeModeCheck || checkObj["target_version"] != "v1.2.0" || checkObj["upgraded"] != false || checkObj["request_id"] != "req-upg-check" {
		t.Fatalf("unexpected --check JSON: %#v", checkObj)
	}
	if ms.archiveDownloads != 0 {
		t.Fatalf("expected 0 archive downloads during --check, got %d", ms.archiveDownloads)
	}

	// 2. --dry-run via executeUpgradeCommand with injected deps (plans backups, running services, skills, zero mutation).
	serviceStopCalls := 0
	serviceStartCalls := 0
	deps := upgradeDeps{
		HTTPClient:     ms.server.Client(),
		CurrentVersion: "v0.9.0",
		BinaryPath:     binPath,
		HomeDir:        homeDir,
		GitHubToken:    "ghp_secret_token_for_test_123456",
		ServiceStatusFunc: func(_ context.Context, spec service.Spec) map[string]any {
			if spec.Label == "io.xtwin.acme-solo" {
				return map[string]any{
					"installed": true,
					"running":   true,
					"detail":    "running",
				}
			}
			return map[string]any{"installed": false, "running": false}
		},
		ServiceStopFunc: func(_ context.Context, _ service.Spec) (map[string]any, error) {
			serviceStopCalls++
			return map[string]any{"stopped": true}, nil
		},
		ServiceStartFunc: func(_ context.Context, _ service.Spec) (map[string]any, error) {
			serviceStartCalls++
			return map[string]any{"started": true}, nil
		},
	}

	ctx := logger.WithRequestID(context.Background(), "req-upg-dryrun")
	dryOut, err := captureStdoutForUpgrade(t, func() error {
		return executeUpgradeCommand(ctx, upgradeOptions{
			DryRun:  true,
			Repo:    defaultUpgradeRepo,
			APIBase: ms.server.URL,
		}, deps)
	})
	if err != nil {
		t.Fatalf("upgrade --dry-run failed: %v\nout=%s", err, dryOut)
	}
	if strings.Contains(dryOut, "ghp_secret_token_for_test_123456") {
		t.Fatalf("GITHUB_TOKEN leaked into stdout output: %s", dryOut)
	}

	var dryObj map[string]any
	if err := json.Unmarshal([]byte(dryOut), &dryObj); err != nil {
		t.Fatalf("invalid --dry-run JSON: %v\nout=%s", err, dryOut)
	}
	if dryObj["ok"] != true || dryObj["dry_run"] != true || dryObj["mode"] != upgradeModeDryRun || dryObj["upgraded"] != false {
		t.Fatalf("unexpected --dry-run payload: %#v", dryObj)
	}
	if ms.authHeaderSeen != "Bearer ghp_secret_token_for_test_123456" {
		t.Fatalf("expected GITHUB_TOKEN Authorization header on API query, got %q", ms.authHeaderSeen)
	}
	if ms.archiveDownloads != 0 || serviceStopCalls != 0 || serviceStartCalls != 0 {
		t.Fatalf("dry-run must not mutate: downloads=%d stops=%d starts=%d", ms.archiveDownloads, serviceStopCalls, serviceStartCalls)
	}
	// Verify planned backups, services, skill targets, and steps were populated.
	if !strings.Contains(dryOut, "io.xtwin.acme-solo") || !strings.Contains(dryOut, `"planned_backups"`) || !strings.Contains(dryOut, `"planned_skill_targets"`) {
		t.Fatalf("expected dry-run plan to include workspace backup, service, and skills; got:\n%s", dryOut)
	}
	// Confirm no backup files were created under workspace during dry-run.
	if entries, rErr := os.ReadDir(filepath.Join(wsDir, "data", "backups")); rErr == nil && len(entries) > 0 {
		t.Fatalf("expected no backup files during dry-run, found %v", entries)
	}
	// Confirm binary untouched.
	afterBin, err := os.ReadFile(binPath)
	if err != nil || !bytes.Equal(afterBin, origBytes) {
		t.Fatalf("binary modified during dry-run")
	}
}

func TestUpgradeHappyPath(t *testing.T) {
	homeDir := t.TempDir()
	wsDir := setupTestWorkspaceWithSQLite(t, homeDir, "acme-prod")

	binPath := filepath.Join(t.TempDir(), "xtwin")
	origBytes := makeFakeExecutableScript("v1.0.0", false, false)
	if err := os.WriteFile(binPath, origBytes, 0o755); err != nil {
		t.Fatal(err)
	}

	// Pre-install bundled skills so upgrade triggers `<new-bin> skill install`.
	agentsSkillDir := filepath.Join(homeDir, ".agents", "skills")
	if _, err := skills.Install(skills.InstallOptions{TargetDir: agentsSkillDir}); err != nil {
		t.Fatalf("install skills failed: %v", err)
	}

	newBytes := makeFakeExecutableScript("v1.5.0", false, false)
	ms := newMockReleaseServer(t, mockReleaseSpec{
		tag:           "v1.5.0",
		binaryContent: newBytes,
	})

	var (
		mu      sync.Mutex
		events  []string
		running = map[string]bool{
			"io.xtwin.acme-prod": true,
			"io.xtwin.hub":       true,
		}
	)
	recordEvent := func(ev string) {
		mu.Lock()
		events = append(events, ev)
		mu.Unlock()
	}

	deps := upgradeDeps{
		HTTPClient:          ms.server.Client(),
		CurrentVersion:      "v1.0.0",
		BinaryPath:          binPath,
		HomeDir:             homeDir,
		HealthCheckAttempts: 2,
		HealthCheckInterval: time.Millisecond,
		ServiceStatusFunc: func(_ context.Context, spec service.Spec) map[string]any {
			mu.Lock()
			isRun, known := running[spec.Label]
			mu.Unlock()
			return map[string]any{
				"installed": known,
				"running":   isRun,
				"detail":    "mocked",
			}
		},
		ServiceStopFunc: func(_ context.Context, spec service.Spec) (map[string]any, error) {
			mu.Lock()
			running[spec.Label] = false
			mu.Unlock()
			recordEvent("stop:" + spec.Label)
			return map[string]any{"stopped": true}, nil
		},
		ServiceStartFunc: func(_ context.Context, spec service.Spec) (map[string]any, error) {
			mu.Lock()
			running[spec.Label] = true
			mu.Unlock()
			recordEvent("start:" + spec.Label)
			return map[string]any{"started": true}, nil
		},
		RunCommandFunc: func(ctx context.Context, execBin string, args ...string) ([]byte, error) {
			recordEvent("cmd:" + strings.Join(args, " "))
			if runtime.GOOS == upgradeOSWindows {
				return []byte(`{"ok":true,"version":{"version":"v1.5.0"}}`), nil
			}
			return defaultRunUpgradeCommand(ctx, execBin, args...)
		},
	}

	ctx := logger.WithRequestID(context.Background(), "req-upg-happy")
	out, err := captureStdoutForUpgrade(t, func() error {
		return executeUpgradeCommand(ctx, upgradeOptions{
			Version: "v1.5.0",
			Repo:    defaultUpgradeRepo,
			APIBase: ms.server.URL,
		}, deps)
	})
	if err != nil {
		t.Fatalf("happy path upgrade failed: %v\nout=%s", err, out)
	}

	var payload map[string]any
	if err := json.Unmarshal([]byte(out), &payload); err != nil {
		t.Fatalf("invalid upgrade JSON: %v\nout=%s", err, out)
	}
	if payload["ok"] != true || payload["upgraded"] != true || payload["rolled_back"] != false {
		t.Fatalf("unexpected upgrade response: %#v", payload)
	}
	if payload["current_version"] != "v1.0.0" || payload["target_version"] != "v1.5.0" || payload["verified_version"] != "v1.5.0" {
		t.Fatalf("unexpected version fields: %#v", payload)
	}
	if payload["sha256"] != ms.expectedSHA256 {
		t.Fatalf("expected sha256 %s, got %v", ms.expectedSHA256, payload["sha256"])
	}

	// Verify new binary is installed with 0755 permissions and .bak was cleaned up.
	installedBytes, err := os.ReadFile(binPath)
	if err != nil || !bytes.Equal(installedBytes, newBytes) {
		t.Fatalf("expected new binary to be installed atomically at %s", binPath)
	}
	if fi, statErr := os.Stat(binPath); statErr != nil || fi.Mode().Perm()&0o111 == 0 {
		t.Fatalf("expected executable permissions on %s, got err=%v mode=%v", binPath, statErr, fi.Mode())
	}
	if _, bakErr := os.Stat(binPath + ".bak"); !os.IsNotExist(bakErr) {
		t.Fatalf("expected %s.bak to be cleaned up after successful upgrade", binPath)
	}

	// Verify real SQLite backup file was created and passes integrity validation.
	bkpEntries, err := os.ReadDir(filepath.Join(wsDir, "data", "backups"))
	if err != nil || len(bkpEntries) != 1 {
		t.Fatalf("expected 1 SQLite backup file in %s/data/backups, got %v err=%v", wsDir, bkpEntries, err)
	}
	bkpFile := filepath.Join(wsDir, "data", "backups", bkpEntries[0].Name())
	if err := store.ValidateSQLiteBackupFile(context.Background(), bkpFile); err != nil {
		t.Fatalf("created SQLite backup failed integrity check: %v", err)
	}

	// Verify ordering: stop services -> verify version -> refresh skills -> restart services -> doctor probe.
	joined := strings.Join(events, " | ")
	idxStop := strings.Index(joined, "stop:io.xtwin.acme-prod")
	idxVer := strings.Index(joined, "cmd:version")
	idxSkill := strings.Index(joined, "cmd:skill install --target agents")
	idxStart := strings.Index(joined, "start:io.xtwin.acme-prod")
	idxDoctor := strings.Index(joined, "cmd:doctor --workspace ")
	if idxStop < 0 || idxVer < 0 || idxSkill < 0 || idxStart < 0 || idxDoctor < 0 {
		t.Fatalf("missing expected lifecycle events: %s", joined)
	}
	if !(idxStop < idxVer && idxVer < idxSkill && idxSkill < idxStart && idxStart < idxDoctor) {
		t.Fatalf("unexpected transactional step order: %s", joined)
	}
}

func TestUpgradeTamperedChecksumAbortsBeforeMutation(t *testing.T) {
	homeDir := t.TempDir()
	wsDir := setupTestWorkspaceWithSQLite(t, homeDir, "acme-secure")

	binPath := filepath.Join(t.TempDir(), "xtwin")
	origBytes := makeFakeExecutableScript("v1.0.0", false, false)
	if err := os.WriteFile(binPath, origBytes, 0o755); err != nil {
		t.Fatal(err)
	}

	ms := newMockReleaseServer(t, mockReleaseSpec{
		tag:            "v1.6.0",
		binaryContent:  makeFakeExecutableScript("v1.6.0", false, false),
		tamperChecksum: true,
	})

	stopCalls := 0
	startCalls := 0
	backupCalls := 0
	deps := upgradeDeps{
		HTTPClient:     ms.server.Client(),
		CurrentVersion: "v1.0.0",
		BinaryPath:     binPath,
		HomeDir:        homeDir,
		ServiceStatusFunc: func(_ context.Context, spec service.Spec) map[string]any {
			return map[string]any{
				"installed": spec.Label == "io.xtwin.acme-secure",
				"running":   spec.Label == "io.xtwin.acme-secure",
			}
		},
		ServiceStopFunc: func(_ context.Context, _ service.Spec) (map[string]any, error) {
			stopCalls++
			return map[string]any{"stopped": true}, nil
		},
		ServiceStartFunc: func(_ context.Context, _ service.Spec) (map[string]any, error) {
			startCalls++
			return map[string]any{"started": true}, nil
		},
		BackupWorkspaceFunc: func(ctx context.Context, ws discovery.WorkspaceInfo) (*upgradeBackupItem, error) {
			backupCalls++
			return defaultBackupWorkspaceSQLite(ctx, ws)
		},
	}

	_, err := runUpgrade(context.Background(), upgradeOptions{
		Repo:    defaultUpgradeRepo,
		APIBase: ms.server.URL,
	}, deps)
	if err == nil {
		t.Fatal("expected tampered checksum upgrade to fail closed")
	}
	if !errors.Is(err, errcode.ErrSecurityHighRisk) {
		t.Fatalf("expected ErrSecurityHighRisk on checksum mismatch, got %v", err)
	}
	if stopCalls != 0 || startCalls != 0 || backupCalls != 0 {
		t.Fatalf("checksum mismatch must abort BEFORE backups or stopping services: backups=%d stops=%d starts=%d", backupCalls, stopCalls, startCalls)
	}

	// Verify binary untouched and no .bak or DB backups created.
	gotBytes, readErr := os.ReadFile(binPath)
	if readErr != nil || !bytes.Equal(gotBytes, origBytes) {
		t.Fatalf("binary must remain untouched on checksum mismatch")
	}
	if _, bakErr := os.Stat(binPath + ".bak"); !os.IsNotExist(bakErr) {
		t.Fatalf("expected no .bak file on checksum mismatch")
	}
	if entries, rErr := os.ReadDir(filepath.Join(wsDir, "data", "backups")); rErr == nil && len(entries) > 0 {
		t.Fatalf("expected no SQLite backups on checksum mismatch, found %v", entries)
	}
}

func TestUpgradeAutoRollbackOnVerificationFailure(t *testing.T) {
	homeDir := t.TempDir()
	setupTestWorkspaceWithSQLite(t, homeDir, "acme-rb-ver")

	binPath := filepath.Join(t.TempDir(), "xtwin")
	origBytes := makeFakeExecutableScript("v1.0.0", false, false)
	if err := os.WriteFile(binPath, origBytes, 0o755); err != nil {
		t.Fatal(err)
	}

	// New release binary fails `version` smoke check!
	badBytes := makeFakeExecutableScript("v2.0.0", true, false)
	ms := newMockReleaseServer(t, mockReleaseSpec{
		tag:           "v2.0.0",
		binaryContent: badBytes,
	})

	var (
		mu       sync.Mutex
		stopped  []string
		started  []string
		isActive = true
	)
	deps := upgradeDeps{
		HTTPClient:          ms.server.Client(),
		CurrentVersion:      "v1.0.0",
		BinaryPath:          binPath,
		HomeDir:             homeDir,
		HealthCheckAttempts: 1,
		HealthCheckInterval: time.Millisecond,
		ServiceStatusFunc: func(_ context.Context, spec service.Spec) map[string]any {
			mu.Lock()
			active := isActive && spec.Label == "io.xtwin.acme-rb-ver"
			mu.Unlock()
			return map[string]any{
				"installed": spec.Label == "io.xtwin.acme-rb-ver",
				"running":   active,
			}
		},
		ServiceStopFunc: func(_ context.Context, spec service.Spec) (map[string]any, error) {
			mu.Lock()
			isActive = false
			stopped = append(stopped, spec.Label)
			mu.Unlock()
			return map[string]any{"stopped": true}, nil
		},
		ServiceStartFunc: func(_ context.Context, spec service.Spec) (map[string]any, error) {
			mu.Lock()
			isActive = true
			started = append(started, spec.Label)
			mu.Unlock()
			return map[string]any{"started": true}, nil
		},
	}

	ctx := logger.WithRequestID(context.Background(), "req-upg-rb-ver")
	out, err := captureStdoutForUpgrade(t, func() error {
		return executeUpgradeCommand(ctx, upgradeOptions{
			Repo:       defaultUpgradeRepo,
			APIBase:    ms.server.URL,
			SkipSkills: true,
		}, deps)
	})
	if err == nil {
		t.Fatalf("expected upgrade to fail and trigger auto-rollback; out=%s", out)
	}

	var exitErr *ExitError
	if !errors.As(err, &exitErr) || !exitErr.Printed {
		t.Fatalf("expected printed ExitError on rollback failure, got %v", err)
	}

	var payload map[string]any
	if jErr := json.Unmarshal([]byte(out), &payload); jErr != nil {
		t.Fatalf("expected structured JSON rollback payload, got err=%v out=%s", jErr, out)
	}
	if payload["ok"] != false || payload["upgraded"] != false || payload["rolled_back"] != true || payload["rollback_succeeded"] != true || payload["failed_step"] != "verify_version" {
		t.Fatalf("unexpected rollback JSON payload: %#v", payload)
	}

	// Verify original binary was atomically restored and service was restarted.
	restoredBytes, readErr := os.ReadFile(binPath)
	if readErr != nil || !bytes.Equal(restoredBytes, origBytes) {
		t.Fatalf("expected original binary bytes to be restored after rollback")
	}
	if _, bakErr := os.Stat(binPath + ".bak"); !os.IsNotExist(bakErr) {
		t.Fatalf("expected %s.bak to be cleaned up after successful rollback", binPath)
	}
	if len(stopped) != 1 || stopped[0] != "io.xtwin.acme-rb-ver" {
		t.Fatalf("expected service to have been stopped once, got %v", stopped)
	}
	if len(started) != 1 || started[0] != "io.xtwin.acme-rb-ver" || !isActive {
		t.Fatalf("expected service to be restarted during rollback, got started=%v active=%v", started, isActive)
	}
}

func TestUpgradeAutoRollbackOnPostRestartHealthFailure(t *testing.T) {
	homeDir := t.TempDir()
	setupTestWorkspaceWithSQLite(t, homeDir, "acme-rb-health")

	binPath := filepath.Join(t.TempDir(), "xtwin")
	origBytes := makeFakeExecutableScript("v1.0.0", false, false)
	if err := os.WriteFile(binPath, origBytes, 0o755); err != nil {
		t.Fatal(err)
	}

	// New binary passes `version`, but fails post-restart `doctor` health probe!
	flakyBytes := makeFakeExecutableScript("v2.1.0", false, true)
	ms := newMockReleaseServer(t, mockReleaseSpec{
		tag:           "v2.1.0",
		binaryContent: flakyBytes,
	})

	var (
		mu      sync.Mutex
		events  []string
		running = true
	)
	deps := upgradeDeps{
		HTTPClient:          ms.server.Client(),
		CurrentVersion:      "v1.0.0",
		BinaryPath:          binPath,
		HomeDir:             homeDir,
		HealthCheckAttempts: 1,
		HealthCheckInterval: time.Millisecond,
		ServiceStatusFunc: func(_ context.Context, spec service.Spec) map[string]any {
			mu.Lock()
			r := running && spec.Label == "io.xtwin.acme-rb-health"
			mu.Unlock()
			return map[string]any{
				"installed": spec.Label == "io.xtwin.acme-rb-health",
				"running":   r,
			}
		},
		ServiceStopFunc: func(_ context.Context, spec service.Spec) (map[string]any, error) {
			mu.Lock()
			running = false
			events = append(events, "stop:"+spec.Label)
			mu.Unlock()
			return map[string]any{"stopped": true}, nil
		},
		ServiceStartFunc: func(_ context.Context, spec service.Spec) (map[string]any, error) {
			mu.Lock()
			running = true
			events = append(events, "start:"+spec.Label)
			mu.Unlock()
			return map[string]any{"started": true}, nil
		},
	}

	out, err := captureStdoutForUpgrade(t, func() error {
		return executeUpgradeCommand(context.Background(), upgradeOptions{
			Repo:       defaultUpgradeRepo,
			APIBase:    ms.server.URL,
			SkipSkills: true,
			SkipBackup: true,
		}, deps)
	})
	if err == nil {
		t.Fatalf("expected post-restart health failure to trigger rollback; out=%s", out)
	}

	var payload map[string]any
	if jErr := json.Unmarshal([]byte(out), &payload); jErr != nil {
		t.Fatalf("invalid rollback JSON: %v\nout=%s", jErr, out)
	}
	if payload["rolled_back"] != true || payload["rollback_succeeded"] != true || payload["failed_step"] != "health_check" {
		t.Fatalf("unexpected health-failure rollback payload: %#v", payload)
	}

	// Verify original binary restored and service was stopped (initial + rollback stop) and restarted against old binary.
	restoredBytes, readErr := os.ReadFile(binPath)
	if readErr != nil || !bytes.Equal(restoredBytes, origBytes) {
		t.Fatalf("expected original binary bytes to be restored after health check rollback")
	}
	expectedEvents := "stop:io.xtwin.acme-rb-health,start:io.xtwin.acme-rb-health,stop:io.xtwin.acme-rb-health,start:io.xtwin.acme-rb-health"
	if got := strings.Join(events, ","); got != expectedEvents {
		t.Fatalf("expected rollback service sequence %q, got %q", expectedEvents, got)
	}
}

func TestUpgradeZipExtractionAndUpToDateShortCircuit(t *testing.T) {
	homeDir := t.TempDir()
	binPath := filepath.Join(t.TempDir(), "xtwin.exe")
	origBytes := []byte("old-windows-binary")
	if err := os.WriteFile(binPath, origBytes, 0o755); err != nil {
		t.Fatal(err)
	}
	newBytes := []byte("new-windows-binary-v1.8.0")
	ms := newMockReleaseServer(t, mockReleaseSpec{
		tag:           "v1.8.0",
		goos:          upgradeOSWindows,
		goarch:        "amd64",
		binaryContent: newBytes,
		useZip:        true,
	})

	deps := upgradeDeps{
		HTTPClient:     ms.server.Client(),
		GOOS:           upgradeOSWindows,
		GOARCH:         "amd64",
		CurrentVersion: "v1.7.0",
		BinaryPath:     binPath,
		HomeDir:        homeDir,
		RunCommandFunc: func(_ context.Context, _ string, _ ...string) ([]byte, error) {
			return []byte(`{"ok":true,"version":{"version":"v1.8.0"}}`), nil
		},
	}

	res, err := runUpgrade(context.Background(), upgradeOptions{
		Repo:       defaultUpgradeRepo,
		APIBase:    ms.server.URL,
		SkipBackup: true,
		SkipSkills: true,
	}, deps)
	if err != nil {
		t.Fatalf("zip upgrade failed: %v", err)
	}
	if !res.Upgraded || !strings.HasSuffix(res.AssetName, ".zip") {
		t.Fatalf("expected zip upgrade success, got %#v", res)
	}
	gotBytes, readErr := os.ReadFile(binPath)
	if readErr != nil || !bytes.Equal(gotBytes, newBytes) {
		t.Fatalf("expected extracted zip binary to be installed")
	}

	// Up-to-date short-circuit does not download archive again.
	downloadsBefore := ms.archiveDownloads
	deps.CurrentVersion = "v1.8.0"
	resUpToDate, err := runUpgrade(context.Background(), upgradeOptions{
		Repo:    defaultUpgradeRepo,
		APIBase: ms.server.URL,
	}, deps)
	if err != nil {
		t.Fatalf("up-to-date upgrade check failed: %v", err)
	}
	if resUpToDate.Upgraded || !resUpToDate.UpToDate || ms.archiveDownloads != downloadsBefore {
		t.Fatalf("expected up-to-date no-op without downloading archive: res=%#v downloads=%d->%d", resUpToDate, downloadsBefore, ms.archiveDownloads)
	}
}
