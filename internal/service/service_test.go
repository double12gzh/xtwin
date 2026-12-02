package service

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestRenderDarwinAndLinuxServices(t *testing.T) {
	macSpec, err := BuildSpec("darwin", "io.xtwin.personal", "/usr/local/bin/xtwin", "/tmp/ws", "/tmp/ws/logs")
	if err != nil {
		t.Fatalf("BuildSpec darwin failed: %v", err)
	}
	if !strings.HasSuffix(macSpec.ServiceFile, "io.xtwin.personal.plist") ||
		!strings.Contains(macSpec.Content, "<string>serve</string>") ||
		!strings.Contains(macSpec.Content, "<key>EnvironmentVariables</key>") ||
		!strings.Contains(macSpec.Content, "<key>PATH</key>") ||
		!strings.Contains(macSpec.Content, "<key>Umask</key>") ||
		!strings.Contains(macSpec.Content, "<key>XTWIN_LOG_CONSOLE</key>") {
		t.Fatalf("unexpected darwin spec: %#v", macSpec)
	}

	linSpec, err := BuildSpec("linux", "io.xtwin.team", "/usr/local/bin/xtwin", "/tmp/ws", "/tmp/ws/logs")
	if err != nil {
		t.Fatalf("BuildSpec linux failed: %v", err)
	}
	if !strings.HasSuffix(linSpec.ServiceFile, "io.xtwin.team.service") ||
		!strings.Contains(linSpec.Content, "ExecStart=/usr/local/bin/xtwin serve") ||
		!strings.Contains(linSpec.Content, "UMask=0077") ||
		!strings.Contains(linSpec.Content, "Environment=XTWIN_LOG_CONSOLE=false") {
		t.Fatalf("unexpected linux spec: %#v", linSpec)
	}

	dryRes, err := Install(context.Background(), macSpec, true, false)
	if err != nil || dryRes["dry_run"] != true {
		t.Fatalf("unexpected dry-run install result: %#v err=%v", dryRes, err)
	}
}

func TestLoadDarwinServiceWaitsForBootoutAndRetriesTransientEIO(t *testing.T) {
	origExec := execCombinedOutput
	origTimeout := darwinBootoutTimeout
	origPoll := darwinBootoutPoll
	origBackoff := darwinBootstrapBackoff
	t.Cleanup(func() {
		execCombinedOutput = origExec
		darwinBootoutTimeout = origTimeout
		darwinBootoutPoll = origPoll
		darwinBootstrapBackoff = origBackoff
	})

	darwinBootoutTimeout = 500 * time.Millisecond
	darwinBootoutPoll = 5 * time.Millisecond
	darwinBootstrapBackoff = 5 * time.Millisecond

	var (
		printCalls     int
		bootstrapCalls int
		callLog        []string
	)
	execCombinedOutput = func(_ context.Context, name string, args ...string) ([]byte, error) {
		callLog = append(callLog, name+" "+strings.Join(args, " "))
		if len(args) > 0 {
			switch args[0] {
			case "bootout":
				return nil, nil
			case "print":
				printCalls++
				if printCalls < 3 {
					return []byte("state = running"), nil
				}
				return []byte("Could not find service"), errors.New("exit status 113")
			case "bootstrap":
				bootstrapCalls++
				if bootstrapCalls == 1 {
					return []byte("Bootstrap failed: 5: Input/output error"), errors.New("exit status 5")
				}
				return nil, nil
			}
		}
		return nil, nil
	}

	spec := Spec{
		GOOS:        osDarwin,
		Label:       "io.xtwin.test",
		ServiceFile: "/tmp/io.xtwin.test.plist",
	}
	if err := loadDarwinService(context.Background(), "gui/501", spec); err != nil {
		t.Fatalf("expected loadDarwinService to succeed after bootout wait and EIO retry, got %v (calls=%v)", err, callLog)
	}
	if printCalls != 3 || bootstrapCalls != 2 {
		t.Fatalf("expected 3 print polls and 2 bootstrap attempts, got print=%d bootstrap=%d calls=%v", printCalls, bootstrapCalls, callLog)
	}
}

func TestCheckMacOSTCCPathsAndServiceInstallMetadata(t *testing.T) {
	fakeHome := t.TempDir()
	docsWS := filepath.Join(fakeHome, "Documents", "ops-twin")
	deskDir := filepath.Join(fakeHome, "Desktop", "repo")
	dlDir := filepath.Join(fakeHome, "Downloads", "vault")
	safeDir := filepath.Join(fakeHome, "srv", "ops-twin")
	if err := os.MkdirAll(docsWS, 0o750); err != nil {
		t.Fatal(err)
	}
	symToDocs := filepath.Join(fakeHome, "linked-ws")
	if err := os.Symlink(docsWS, symToDocs); err != nil {
		t.Fatal(err)
	}

	gotDarwin := CheckMacOSTCCPathsForOS("darwin", fakeHome, docsWS, deskDir, dlDir, symToDocs, safeDir)
	if len(gotDarwin) != 4 {
		t.Fatalf("expected 4 TCC protected paths (including symlink into ~/Documents), got %v", gotDarwin)
	}
	if gotLinux := CheckMacOSTCCPathsForOS("linux", fakeHome, docsWS, deskDir); len(gotLinux) != 0 {
		t.Fatalf("expected zero TCC warnings on linux, got %v", gotLinux)
	}

	spec := Spec{
		GOOS:         "darwin",
		Label:        "io.xtwin.tcc-demo",
		BinaryPath:   "/usr/local/bin/xtwin",
		WorkspaceDir: docsWS,
		LogDir:       filepath.Join(docsWS, "logs"),
		ServiceFile:  filepath.Join(fakeHome, "Library", "LaunchAgents", "io.xtwin.tcc-demo.plist"),
		Content:      "<plist/>",
	}
	res, err := InstallWithHome(context.Background(), spec, true, false, fakeHome)
	if err != nil {
		t.Fatalf("InstallWithHome failed: %v", err)
	}
	warnStr, _ := res["tcc_warning"].(string)
	if !strings.Contains(warnStr, "EX_NOPERM") {
		t.Fatalf("expected EX_NOPERM TCC warning metadata in service install result, got %#v", res)
	}
}
