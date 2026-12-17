package service

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/double12gzh/xtwin/pkg/errcode"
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
		!strings.Contains(macSpec.Content, "<key>DWS_DISABLE_KEYCHAIN</key>") ||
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
		!strings.Contains(linSpec.Content, "Environment=XTWIN_LOG_CONSOLE=false") ||
		!strings.Contains(linSpec.Content, "Environment=DWS_DISABLE_KEYCHAIN=1") ||
		!strings.Contains(linSpec.Content, "Environment=\"PATH=") {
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

	// Default InstallWithHome (AllowTCC=false) must fail closed on macOS TCC paths.
	if _, err := InstallWithHome(context.Background(), spec, true, false, fakeHome); err == nil {
		t.Fatal("expected InstallWithHome dry-run to fail closed on macOS TCC path without AllowTCC")
	} else {
		var ec *errcode.ErrCode
		if !errors.As(err, &ec) || !errors.Is(err, errcode.ErrParamInvalid) {
			t.Fatalf("expected ErrParamInvalid on TCC fail-closed, got %T %v", err, err)
		}
		if !strings.Contains(ec.Msg, "EX_NOPERM") {
			t.Fatalf("expected EX_NOPERM in TCC error msg, got %q", ec.Msg)
		}
		if !strings.Contains(ec.ActionHint, "xtwin workspace publish") || !strings.Contains(ec.ActionHint, "--allow-tcc") {
			t.Fatalf("expected workspace publish and --allow-tcc in ActionHint, got %q", ec.ActionHint)
		}
	}

	// Non-dry-run install without AllowTCC must fail closed without creating the plist file.
	if _, err := InstallWithHome(context.Background(), spec, false, false, fakeHome); !errors.Is(err, errcode.ErrParamInvalid) {
		t.Fatalf("expected ErrParamInvalid on non-dry-run TCC install, got %v", err)
	}
	if _, statErr := os.Stat(spec.ServiceFile); !os.IsNotExist(statErr) {
		t.Fatalf("expected plist not to be created when TCC guard rejects install, statErr=%v", statErr)
	}

	// Explicit AllowTCC=true succeeds and attaches warning metadata.
	res, err := InstallWithHomeOptions(context.Background(), spec, InstallOptions{
		DryRun:   true,
		AllowTCC: true,
	}, fakeHome)
	if err != nil {
		t.Fatalf("InstallWithHomeOptions(AllowTCC=true) failed: %v", err)
	}
	warnStr, _ := res["tcc_warning"].(string)
	if !strings.Contains(warnStr, "EX_NOPERM") {
		t.Fatalf("expected EX_NOPERM TCC warning metadata in service install result, got %#v", res)
	}

	// Non-darwin OS is unaffected by macOS TCC guard.
	linuxSpec := spec
	linuxSpec.GOOS = osLinux
	linuxSpec.ServiceFile = filepath.Join(fakeHome, ".config", "systemd", "user", "io.xtwin.tcc-demo.service")
	if _, err := InstallWithHome(context.Background(), linuxSpec, true, false, fakeHome); err != nil {
		t.Fatalf("expected linux install under ~/Documents to succeed without AllowTCC, got %v", err)
	}
}

func TestServiceEnvProbesLocalBinNVMAndKeychainDisable(t *testing.T) {
	fakeHome := t.TempDir()
	localBin := filepath.Join(fakeHome, ".local", "bin")
	nvmV20 := filepath.Join(fakeHome, ".nvm", "versions", "node", "v20.11.0", "bin")
	nvmV22 := filepath.Join(fakeHome, ".nvm", "versions", "node", "v22.1.0", "bin")
	for _, dir := range []string{localBin, nvmV20, nvmV22} {
		if err := os.MkdirAll(dir, 0o750); err != nil {
			t.Fatal(err)
		}
	}

	ws := filepath.Join(fakeHome, ".xtwin", "demo")
	macSpec, err := BuildSpecWithHome(osDarwin, "io.xtwin.demo", "/usr/local/bin/xtwin", ws, filepath.Join(ws, "logs"), fakeHome)
	if err != nil {
		t.Fatalf("BuildSpecWithHome darwin failed: %v", err)
	}
	for _, needle := range []string{
		"<key>DWS_DISABLE_KEYCHAIN</key>",
		localBin,
		nvmV22,
		nvmV20,
	} {
		if !strings.Contains(macSpec.Content, needle) {
			t.Fatalf("expected darwin plist to contain %q, got:\n%s", needle, macSpec.Content)
		}
	}
	if strings.Index(macSpec.Content, nvmV22) > strings.Index(macSpec.Content, nvmV20) {
		t.Fatalf("expected newer nvm node v22 before v20 in PATH")
	}

	linSpec, err := BuildSpecWithHome(osLinux, "io.xtwin.demo", "/usr/local/bin/xtwin", ws, filepath.Join(ws, "logs"), fakeHome)
	if err != nil {
		t.Fatalf("BuildSpecWithHome linux failed: %v", err)
	}
	for _, needle := range []string{
		"Environment=DWS_DISABLE_KEYCHAIN=1",
		localBin,
		nvmV22,
	} {
		if !strings.Contains(linSpec.Content, needle) {
			t.Fatalf("expected linux systemd unit to contain %q, got:\n%s", needle, linSpec.Content)
		}
	}
}

func TestServiceStopAndStartManuallyStoppedSentinel(t *testing.T) {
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
	darwinBootoutTimeout = 200 * time.Millisecond
	darwinBootoutPoll = 5 * time.Millisecond
	darwinBootstrapBackoff = 5 * time.Millisecond

	for _, tc := range []struct {
		goos string
	}{
		{goos: osDarwin},
		{goos: osLinux},
	} {
		t.Run(tc.goos, func(t *testing.T) {
			fakeHome := t.TempDir()
			ws := filepath.Join(fakeHome, ".xtwin", "srv")
			logDir := filepath.Join(ws, "logs")
			spec, err := BuildSpecWithHome(tc.goos, "io.xtwin.sentinel", "/usr/local/bin/xtwin", ws, logDir, fakeHome)
			if err != nil {
				t.Fatal(err)
			}

			// Start before install must fail with ErrConfigNotFound.
			if _, err := Start(context.Background(), spec); !errors.Is(err, os.ErrNotExist) && (err == nil || !strings.Contains(err.Error(), "service file not found")) {
				t.Fatalf("expected missing service file error on Start, got %v", err)
			}

			if _, err := InstallWithHome(context.Background(), spec, false, false, fakeHome); err != nil {
				t.Fatalf("InstallWithHome failed: %v", err)
			}

			running := true
			var calls []string
			execCombinedOutput = func(_ context.Context, name string, args ...string) ([]byte, error) {
				cmdStr := name + " " + strings.Join(args, " ")
				calls = append(calls, cmdStr)
				switch name {
				case "launchctl":
					switch args[0] {
					case "bootout":
						running = false
						return nil, nil
					case "print":
						if running {
							return []byte("state = running\npid = 4242\n"), nil
						}
						return []byte("not loaded"), errors.New("exit 113")
					case "bootstrap":
						running = true
						return nil, nil
					}
				case "systemctl":
					if len(args) >= 2 && args[1] == "stop" {
						running = false
						return nil, nil
					}
					if len(args) >= 2 && args[1] == "start" {
						running = true
						return nil, nil
					}
					if len(args) >= 2 && args[1] == "is-active" {
						if running {
							return []byte("active\n"), nil
						}
						return []byte("inactive\n"), errors.New("exit 3")
					}
					if len(args) >= 2 && args[1] == "show" {
						if running {
							return []byte("4242\n"), nil
						}
						return []byte("0\n"), nil
					}
				}
				return nil, nil
			}

			stopRes, err := Stop(context.Background(), spec)
			if err != nil {
				t.Fatalf("Stop failed: %v", err)
			}
			if stopRes["stopped"] != true || stopRes["manually_stopped"] != true {
				t.Fatalf("unexpected Stop result: %#v", stopRes)
			}
			if _, err := os.Stat(spec.ServiceFile); err != nil {
				t.Fatalf("expected non-uninstalling Stop to preserve service file %s: %v", spec.ServiceFile, err)
			}
			sentinelPath := SentinelPath(spec)
			if _, err := os.Stat(sentinelPath); err != nil {
				t.Fatalf("expected .manually-stopped sentinel at %s: %v", sentinelPath, err)
			}

			stStopped := Status(context.Background(), spec)
			if stStopped["installed"] != true || stStopped["running"] != false || stStopped["manually_stopped"] != true {
				t.Fatalf("expected Status to report installed & manually_stopped=true, got %#v", stStopped)
			}

			startRes, err := Start(context.Background(), spec)
			if err != nil {
				t.Fatalf("Start failed: %v", err)
			}
			if startRes["started"] != true || startRes["manually_stopped"] != false || startRes["was_manually_stopped"] != true {
				t.Fatalf("unexpected Start result: %#v", startRes)
			}
			if _, err := os.Stat(sentinelPath); !os.IsNotExist(err) {
				t.Fatalf("expected Start to clear .manually-stopped sentinel, stat err=%v", err)
			}

			stRunning := Status(context.Background(), spec)
			if stRunning["installed"] != true || stRunning["running"] != true || stRunning["manually_stopped"] != false || stRunning["pid"] != 4242 {
				t.Fatalf("expected Status to report running=true, pid=4242 & manually_stopped=false after Start, got %#v (calls=%v)", stRunning, calls)
			}

			restarted, err := Restart(context.Background(), spec)
			if err != nil {
				t.Fatalf("Restart failed: %v", err)
			}
			if restarted["restarted"] != true || restarted["running"] != true || restarted["pid"] != 4242 {
				t.Fatalf("unexpected Restart result: %#v", restarted)
			}
		})
	}
}

func TestBuildHubSpecDarwinAndLinux(t *testing.T) {
	home := t.TempDir()

	macSpec, err := BuildHubSpecWithHome("darwin", "/usr/local/bin/xtwin", "127.0.0.1:8070", false, home)
	if err != nil {
		t.Fatalf("BuildHubSpecWithHome darwin failed: %v", err)
	}
	if macSpec.Label != HubServiceLabel ||
		!strings.HasSuffix(macSpec.ServiceFile, filepath.Join("Library", "LaunchAgents", HubServiceLabel+".plist")) ||
		macSpec.WorkspaceDir != filepath.Join(home, ".xtwin", ".hub") ||
		macSpec.LogDir != filepath.Join(home, ".xtwin", ".hub", "logs") ||
		!strings.Contains(macSpec.Content, "<string>hub</string>") ||
		!strings.Contains(macSpec.Content, "<string>serve</string>") ||
		!strings.Contains(macSpec.Content, "<string>127.0.0.1:8070</string>") ||
		strings.Contains(macSpec.Content, "--allow-non-loopback") {
		t.Fatalf("unexpected darwin hub spec: %#v", macSpec)
	}

	linSpec, err := BuildHubSpecWithHome("linux", "/usr/local/bin/xtwin", "0.0.0.0:18070", true, home)
	if err != nil {
		t.Fatalf("BuildHubSpecWithHome linux failed: %v", err)
	}
	if linSpec.Label != HubServiceLabel ||
		!strings.HasSuffix(linSpec.ServiceFile, filepath.Join(".config", "systemd", "user", HubServiceLabel+".service")) ||
		!strings.Contains(linSpec.Content, "Description=XTwin Multi-Workspace Hub Daemon (io.xtwin.hub)") ||
		!strings.Contains(linSpec.Content, "ExecStart=/usr/local/bin/xtwin hub serve --addr 0.0.0.0:18070 --allow-non-loopback") {
		t.Fatalf("unexpected linux hub spec: %#v", linSpec)
	}

	dryRes, err := InstallWithHome(context.Background(), macSpec, true, false, home)
	if err != nil || dryRes["dry_run"] != true {
		t.Fatalf("unexpected dry-run hub install result: %#v err=%v", dryRes, err)
	}
}

func TestRenderSystemdEscapesSpacesAndQuotes(t *testing.T) {
	home := t.TempDir()
	spacedBin := filepath.Join(home, `my "bin`, "xtwin")
	spacedWS := filepath.Join(home, "my ws")
	spacedLog := filepath.Join(spacedWS, "logs")
	customBinDir := filepath.Join(home, `tools "bin`)
	if err := os.MkdirAll(customBinDir, 0o750); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", customBinDir+string(os.PathListSeparator)+os.Getenv("PATH"))

	linSpec, err := BuildSpecWithHome(osLinux, "io.xtwin.spaced", spacedBin, spacedWS, spacedLog, home)
	if err != nil {
		t.Fatalf("BuildSpecWithHome linux failed: %v", err)
	}
	wantBin := quoteSystemdExecArg(spacedBin)
	wantWS := quoteSystemdExecArg(spacedWS)
	wantExec := "ExecStart=" + wantBin + " serve --workspace " + wantWS
	if !strings.Contains(linSpec.Content, wantExec) {
		t.Fatalf("expected %q in systemd unit, got:\n%s", wantExec, linSpec.Content)
	}
	if !strings.Contains(linSpec.Content, "WorkingDirectory="+spacedWS) {
		t.Fatalf("expected WorkingDirectory=%s in systemd unit, got:\n%s", spacedWS, linSpec.Content)
	}
	if !strings.Contains(linSpec.Content, "StandardOutput=append:"+filepath.Join(spacedLog, "daemon.log")) {
		t.Fatalf("expected StandardOutput append path in systemd unit, got:\n%s", linSpec.Content)
	}
	wantEscapedPathSegment := escapeSystemdEnvValue(customBinDir)
	if !strings.Contains(linSpec.Content, `Environment="PATH=`+wantEscapedPathSegment) {
		t.Fatalf("expected escaped PATH segment %q in systemd unit, got:\n%s", wantEscapedPathSegment, linSpec.Content)
	}
}

func TestLinuxLingerWarningMetadata(t *testing.T) {
	origLingerDir := linuxLingerDir
	origUserFn := currentUsernameFunc
	lingerDir := t.TempDir()
	linuxLingerDir = lingerDir
	currentUsernameFunc = func() string { return "opsuser" }
	t.Cleanup(func() {
		linuxLingerDir = origLingerDir
		currentUsernameFunc = origUserFn
	})

	home := t.TempDir()
	ws := filepath.Join(home, ".xtwin", "ops")
	logDir := filepath.Join(ws, "logs")

	linSpec, err := BuildSpecWithHome(osLinux, "io.xtwin.ops", "/usr/local/bin/xtwin", ws, logDir, home)
	if err != nil {
		t.Fatalf("BuildSpecWithHome linux failed: %v", err)
	}
	resMissing, err := InstallWithHome(context.Background(), linSpec, true, false, home)
	if err != nil {
		t.Fatalf("InstallWithHome linux dry-run failed: %v", err)
	}
	warn, _ := resMissing["linger_warning"].(string)
	if !strings.Contains(warn, "loginctl enable-linger opsuser") {
		t.Fatalf("expected linger_warning for opsuser when linger marker missing, got %#v", resMissing)
	}

	if err := os.WriteFile(filepath.Join(lingerDir, "opsuser"), []byte("LINGER=yes\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	resEnabled, err := InstallWithHome(context.Background(), linSpec, true, false, home)
	if err != nil {
		t.Fatalf("InstallWithHome linux dry-run with linger enabled failed: %v", err)
	}
	if _, exists := resEnabled["linger_warning"]; exists {
		t.Fatalf("expected no linger_warning when linger marker exists, got %#v", resEnabled)
	}

	macSpec, err := BuildSpecWithHome(osDarwin, "io.xtwin.ops", "/usr/local/bin/xtwin", ws, logDir, home)
	if err != nil {
		t.Fatalf("BuildSpecWithHome darwin failed: %v", err)
	}
	resDarwin, err := InstallWithHome(context.Background(), macSpec, true, false, home)
	if err != nil {
		t.Fatalf("InstallWithHome darwin dry-run failed: %v", err)
	}
	if _, exists := resDarwin["linger_warning"]; exists {
		t.Fatalf("expected no linger_warning on darwin, got %#v", resDarwin)
	}
}
