package node

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/double12gzh/xtwin/internal/config"
	"github.com/double12gzh/xtwin/pkg/errcode"
	"github.com/double12gzh/xtwin/pkg/sdk"
)

func TestValidateAllowedSSHCommand(t *testing.T) {
	cfg := config.RemoteNodeConfig{
		Transport:       config.RemoteNodeTransportSSHExec,
		Host:            "acme-node-1",
		AllowedCommands: []string{"sample-ctl", "/usr/local/bin/service-ctl"},
	}

	if err := ValidateAllowedSSHCommand(cfg, "sample-ctl", []string{"status", "--json"}); err != nil {
		t.Fatalf("expected allowlisted command to pass, got %v", err)
	}

	err := ValidateAllowedSSHCommand(cfg, "bash", []string{"-c", "id"})
	if !errors.Is(err, errcode.ErrSecurityHighRisk) {
		t.Fatalf("expected ErrSecurityHighRisk for unallowlisted command, got %v", err)
	}

	err = ValidateAllowedSSHCommand(cfg, "sample-ctl", []string{"bad\x00arg"})
	if !errors.Is(err, errcode.ErrParamInvalid) {
		t.Fatalf("expected ErrParamInvalid for NUL arg, got %v", err)
	}

	rpcCfg := config.RemoteNodeConfig{Host: "acme-rpc-1", AllowedRoot: "/srv/work"}
	err = ValidateAllowedSSHCommand(rpcCfg, "sample-ctl", nil)
	if !errors.Is(err, errcode.ErrConfigInvalid) {
		t.Fatalf("expected ErrConfigInvalid on node_rpc config, got %v", err)
	}
}

func TestBuildSSHExecAndPingArgs(t *testing.T) {
	cfg := config.RemoteNodeConfig{
		Transport:       config.RemoteNodeTransportSSHExec,
		Host:            "acme-gpu-1",
		User:            "ops",
		Port:            2222,
		AllowedCommands: []string{"sample-ctl"},
	}

	execArgs, err := BuildSSHExecArgs(cfg, "sample-ctl", []string{"status", "hello world"})
	if err != nil {
		t.Fatalf("BuildSSHExecArgs failed: %v", err)
	}
	if slices.Contains(execArgs, "sh") {
		t.Fatalf("did not expect sh -c wrapper in ssh_exec args: %v", execArgs)
	}
	joined := strings.Join(execArgs, " ")
	for _, want := range []string{"ControlMaster=auto", "BatchMode=yes", "-p 2222", "-- ops@acme-gpu-1", "'sample-ctl'", "'hello world'"} {
		if !strings.Contains(joined, want) {
			t.Fatalf("expected %q in args %q", want, joined)
		}
	}

	pingArgs, err := BuildSSHPingArgs(cfg)
	if err != nil {
		t.Fatalf("BuildSSHPingArgs failed: %v", err)
	}
	if pingArgs[len(pingArgs)-1] != "true" || pingArgs[len(pingArgs)-2] != "ops@acme-gpu-1" {
		t.Fatalf("unexpected ping tail args: %v", pingArgs)
	}
}

func TestExecAllowedSSHCommandAndMixedToolProviderHealth(t *testing.T) {
	tmpDir := t.TempDir()
	fakeRunner := filepath.Join(tmpDir, "fake-ssh.sh")
	script := `#!/bin/sh
cmd="$1"
shift
if [ "$cmd" = "true" ]; then
  exit 0
fi
if [ "$1" = "fail" ]; then
  echo "warn-out"
  echo "warn-err" >&2
  exit 3
fi
echo "ran:$cmd:$*"
exit 0
`
	if err := os.WriteFile(fakeRunner, []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}

	sshCfg := config.RemoteNodeConfig{
		Transport:       config.RemoteNodeTransportSSHExec,
		Host:            "acme-ssh-1",
		AllowedCommands: []string{"sample-ctl"},
		Command:         []string{fakeRunner},
	}

	pingRes, err := PingSSHNode(context.Background(), sshCfg, 5*time.Second)
	if err != nil || pingRes.ExitCode != 0 {
		t.Fatalf("PingSSHNode failed: res=%+v err=%v", pingRes, err)
	}

	okRes, err := ExecAllowedSSHCommand(context.Background(), sshCfg, "sample-ctl", []string{"status", "--json"}, 5*time.Second)
	if err != nil || okRes.ExitCode != 0 || !strings.Contains(okRes.Stdout, "ran:sample-ctl:status --json") {
		t.Fatalf("ExecAllowedSSHCommand failed: res=%+v err=%v", okRes, err)
	}

	failRes, err := ExecAllowedSSHCommand(context.Background(), sshCfg, "sample-ctl", []string{"fail"}, 5*time.Second)
	if !errors.Is(err, errcode.ErrExecutorFailed) || failRes.ExitCode != 3 || !strings.Contains(failRes.Stderr, "warn-err") {
		t.Fatalf("expected exit 3 failure with captured stderr, got res=%+v err=%v", failRes, err)
	}

	_, err = ExecAllowedSSHCommand(context.Background(), sshCfg, "rm", []string{"-rf", "/"}, 5*time.Second)
	if !errors.Is(err, errcode.ErrSecurityHighRisk) {
		t.Fatalf("expected ErrSecurityHighRisk for unallowlisted command, got %v", err)
	}

	// Mixed ToolProvider should expose node_rpc default cleanly and probe both transports in Health().
	rpcRoot := t.TempDir()
	sockDir, err := os.MkdirTemp("", "xtn-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(sockDir) })
	sockPath := filepath.Join(sockDir, "rpc.sock")
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	srvErr := make(chan error, 1)
	go func() {
		srvErr <- ServeUnixSocket(ctx, sockPath, ServerOptions{
			AllowedRepoRoots: []string{rpcRoot},
			Readonly:         true,
			UnixSocket:       sockPath,
		})
	}()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if _, statErr := os.Lstat(sockPath); statErr == nil {
			break
		}
		time.Sleep(15 * time.Millisecond)
	}

	tp := NewToolProvider(map[string]config.RemoteNodeConfig{
		"rpc-node": {UnixSocket: sockPath, Readonly: true},
		"ssh-node": sshCfg,
	})
	defer func() { _ = tp.Close() }()

	if tp.defaultNode != "rpc-node" {
		t.Fatalf("expected defaultNode rpc-node when only 1 node_rpc node is configured, got %q", tp.defaultNode)
	}
	if _, _, err := tp.resolveClientAndConfig("ssh-node"); !errors.Is(err, errcode.ErrParamInvalid) {
		t.Fatalf("expected ssh_exec node to reject node_rpc fs/git resolution, got %v", err)
	}

	reports := tp.Health(ctx)
	if len(reports) != 2 {
		t.Fatalf("expected 2 health reports, got %+v", reports)
	}
	for _, rep := range reports {
		if rep.State != sdk.HealthHealthy {
			t.Fatalf("expected healthy report for %s, got %+v", rep.Name, rep)
		}
	}

	cancel()
	select {
	case <-srvErr:
	case <-time.After(3 * time.Second):
	}
}
