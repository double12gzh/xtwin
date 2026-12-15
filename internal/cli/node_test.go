package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/double12gzh/xtwin/internal/config"
	"github.com/double12gzh/xtwin/internal/node"
	"github.com/double12gzh/xtwin/pkg/errcode"
)

func TestNodeCLIValidationAndStdioRoundTrip(t *testing.T) {
	_, err := runCLIForTest(t, "node")
	if err == nil || !strings.Contains(err.Error(), "--stdio") {
		t.Fatalf("expected missing --stdio error, got %v", err)
	}

	_, err = runCLIForTest(t, "node", "--stdio")
	if err == nil || !strings.Contains(err.Error(), "--allowed-root") {
		t.Fatalf("expected missing --allowed-root error, got %v", err)
	}

	rootDir := t.TempDir()
	if err := os.WriteFile(filepath.Join(rootDir, "service.yaml"), []byte("name: order-api\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	reqLines := strings.Join([]string{
		`{"jsonrpc":"2.0","id":1,"method":"node.ping","params":{}}`,
		`{"jsonrpc":"2.0","id":2,"method":"fs.read","params":{"path":"service.yaml"}}`,
		`{"jsonrpc":"2.0","id":3,"method":"git.SwitchOrWorktree","params":{"branch":"feat/blocked"}}`,
	}, "\n") + "\n"

	var out bytes.Buffer
	cmd := NewRootCmd()
	cmd.SetIn(strings.NewReader(reqLines))
	cmd.SetOut(&out)
	cmd.SetArgs([]string{"node", "--stdio", "--allowed-root", rootDir, "--readonly"})
	if err := cmd.Execute(); err != nil {
		t.Fatalf("xtwin node --stdio failed: %v", err)
	}

	lines := strings.Split(strings.TrimSpace(out.String()), "\n")
	if len(lines) != 3 {
		t.Fatalf("expected 3 NDJSON responses, got %d: %s", len(lines), out.String())
	}

	var pingResp map[string]any
	if err := json.Unmarshal([]byte(lines[0]), &pingResp); err != nil {
		t.Fatalf("unmarshal ping: %v", err)
	}
	resMap, _ := pingResp["result"].(map[string]any)
	if resMap["readonly"] != true {
		t.Fatalf("expected readonly=true in ping result, got %#v", pingResp)
	}

	var readResp map[string]any
	if err := json.Unmarshal([]byte(lines[1]), &readResp); err != nil {
		t.Fatalf("unmarshal read: %v", err)
	}
	readMap, _ := readResp["result"].(map[string]any)
	if !strings.Contains(readMap["content"].(string), "order-api") {
		t.Fatalf("unexpected fs.read content: %#v", readResp)
	}

	var blockedResp map[string]any
	if err := json.Unmarshal([]byte(lines[2]), &blockedResp); err != nil {
		t.Fatalf("unmarshal blocked: %v", err)
	}
	if blockedResp["error"] == nil {
		t.Fatalf("expected readonly error on git.SwitchOrWorktree, got %#v", blockedResp)
	}

	// Verify dual-root flags (`--allowed-repo-roots` & `--allowed-worktree-roots`).
	dualRepoRoot := filepath.Join(t.TempDir(), "repos")
	dualWTRoot := filepath.Join(t.TempDir(), "wt")
	if err := os.MkdirAll(dualRepoRoot, 0o750); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(dualWTRoot, 0o750); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dualRepoRoot, "info.txt"), []byte("repo-data\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	dualCmd := NewRootCmd()
	var dualOut bytes.Buffer
	dualCmd.SetIn(strings.NewReader(`{"jsonrpc":"2.0","id":10,"method":"node.ping","params":{}}` + "\n" +
		`{"jsonrpc":"2.0","id":11,"method":"fs.read","params":{"path":"info.txt"}}` + "\n"))
	dualCmd.SetOut(&dualOut)
	dualCmd.SetArgs([]string{
		"node", "--stdio",
		"--allowed-repo-roots", dualRepoRoot,
		"--allowed-worktree-roots", dualWTRoot,
	})
	if err := dualCmd.Execute(); err != nil {
		t.Fatalf("xtwin node --stdio dual-root failed: %v", err)
	}
	dualLines := strings.Split(strings.TrimSpace(dualOut.String()), "\n")
	if len(dualLines) != 2 || !strings.Contains(dualLines[0], "allowed_repo_roots") || !strings.Contains(dualLines[1], "repo-data") {
		t.Fatalf("unexpected dual-root CLI stdio output: %s", dualOut.String())
	}
}

func TestApprovalCLIStructuredOptionsAndValidation(t *testing.T) {
	ws := filepath.Join(t.TempDir(), "ws")
	if _, err := runCLIForTest(t, "init", "--preset", "solo", "--dir", ws); err != nil {
		t.Fatalf("init failed: %v", err)
	}

	createOut, err := runCLIForTest(t,
		"approval", "create",
		"--workspace", ws,
		"--subject", "Choose rollout strategy for order-api",
		"--prompt", "Execute selected rollout plan",
		"--question", "Which rollout strategy should ops-bot run?",
		"--options", "canary,blue-green",
	)
	if err != nil {
		t.Fatalf("approval create failed: %v\nout=%s", err, createOut)
	}
	var created struct {
		Approval struct {
			ID string `json:"id"`
		} `json:"approval"`
	}
	if err := json.Unmarshal([]byte(createOut), &created); err != nil {
		t.Fatalf("unmarshal create: %v", err)
	}

	// Invalid option must be rejected.
	_, err = runCLIForTest(t,
		"approval", "decide", created.Approval.ID,
		"--workspace", ws,
		"--action", "approve",
		"--selected-option", "yolo-prod",
	)
	if err == nil {
		t.Fatalf("expected invalid --selected-option to fail")
	}

	// Valid option succeeds.
	decideOut, err := runCLIForTest(t,
		"approval", "decide", created.Approval.ID,
		"--workspace", ws,
		"--action", "approve",
		"--selected-option", "canary",
	)
	if err != nil {
		t.Fatalf("approval decide with valid option failed: %v\nout=%s", err, decideOut)
	}
	if !strings.Contains(decideOut, `"status":"approved"`) && !strings.Contains(decideOut, `"status": "approved"`) {
		t.Fatalf("expected approved status in decide output: %s", decideOut)
	}
}

func TestNodeCommandUnixSocketAndValidation(t *testing.T) {
	// 1. Missing both --stdio and --unix-socket -> ErrParamMissing.
	cmdMissing := NewRootCmd()
	cmdMissing.SetArgs([]string{"node", "--allowed-root", t.TempDir()})
	if err := cmdMissing.Execute(); !errors.Is(err, errcode.ErrParamMissing) {
		t.Fatalf("expected ErrParamMissing when transport flag omitted, got %v", err)
	}

	// 2. Both --stdio and --unix-socket -> ErrParamInvalid.
	cmdBoth := NewRootCmd()
	cmdBoth.SetArgs([]string{"node", "--stdio", "--unix-socket", "/tmp/x.sock", "--allowed-root", t.TempDir()})
	if err := cmdBoth.Execute(); !errors.Is(err, errcode.ErrParamInvalid) {
		t.Fatalf("expected ErrParamInvalid when both --stdio and --unix-socket passed, got %v", err)
	}

	// 3. Valid --unix-socket serves NDJSON-RPC over 0600 socket cleanly.
	root := t.TempDir()
	sockDir, err := os.MkdirTemp("", "xtcli-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_ = os.RemoveAll(sockDir)
	})
	sockPath := filepath.Join(sockDir, "cli.sock")

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	cmd := NewRootCmd()
	cmd.SetArgs([]string{"node", "--unix-socket", sockPath, "--allowed-root", root, "--readonly"})
	errCh := make(chan error, 1)
	go func() {
		errCh <- cmd.ExecuteContext(ctx)
	}()

	cli, err := node.NewClient("cli-sock", config.RemoteNodeConfig{UnixSocket: sockPath, Readonly: true})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = cli.Close() }()

	var pingRes node.PingResult
	var pingErr error
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if _, statErr := os.Lstat(sockPath); statErr == nil {
			pCtx, pCancel := context.WithTimeout(ctx, time.Second)
			pingRes, pingErr = cli.Ping(pCtx)
			pCancel()
			if pingErr == nil {
				break
			}
		}
		select {
		case execErr := <-errCh:
			t.Fatalf("node command exited unexpectedly: %v", execErr)
		case <-time.After(20 * time.Millisecond):
		}
	}
	if pingErr != nil || !pingRes.OK || pingRes.Transport != "unix" || !pingRes.Readonly {
		t.Fatalf("unexpected Ping over CLI unix socket: res=%+v err=%v", pingRes, pingErr)
	}

	fi, err := os.Lstat(sockPath)
	if err != nil {
		t.Fatal(err)
	}
	if fi.Mode().Perm() != 0o600 {
		t.Fatalf("expected 0600 socket permissions, got %#o", fi.Mode().Perm())
	}

	cancel()
	select {
	case execErr := <-errCh:
		if execErr != nil && !errors.Is(execErr, context.Canceled) {
			t.Fatalf("node command shutdown error: %v", execErr)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for node --unix-socket command shutdown")
	}
}

func TestNodeClientSubcommandsListPingLSReadExec(t *testing.T) {
	tmpDir := t.TempDir()
	ws := filepath.Join(tmpDir, "ws")
	rpcRoot := filepath.Join(tmpDir, "rpc-root")
	sockDir, err := os.MkdirTemp("", "xtncli-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(sockDir) })
	sockPath := filepath.Join(sockDir, "n.sock")
	if err := os.MkdirAll(ws, 0o750); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(rpcRoot, "docs"), 0o750); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(rpcRoot, "docs", "readme.md"), []byte("# Sample Doc\nline2\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	fakeSSH := filepath.Join(tmpDir, "fake-ssh.sh")
	if err := os.WriteFile(fakeSSH, []byte(`#!/bin/sh
cmd="$1"
shift
if [ "$cmd" = "true" ]; then
  exit 0
fi
if [ "$1" = "nonzero" ]; then
  echo "partial"
  echo "errline" >&2
  exit 4
fi
echo "ssh-exec:$cmd:$*"
`), 0o700); err != nil {
		t.Fatal(err)
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	srvCmd := NewRootCmd()
	srvCmd.SetArgs([]string{"node", "--unix-socket", sockPath, "--allowed-repo-roots", rpcRoot, "--allowed-worktree-roots", rpcRoot})
	srvErr := make(chan error, 1)
	go func() {
		srvErr <- srvCmd.ExecuteContext(ctx)
	}()
	cliProbe, err := node.NewClient("probe", config.RemoteNodeConfig{UnixSocket: sockPath})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = cliProbe.Close() }()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if _, statErr := os.Lstat(sockPath); statErr == nil {
			pCtx, pCancel := context.WithTimeout(ctx, time.Second)
			_, pingErr := cliProbe.Ping(pCtx)
			pCancel()
			if pingErr == nil {
				break
			}
		}
		time.Sleep(15 * time.Millisecond)
	}

	cfgContent := `version: "1"
preset: team
roles:
  default: triage
agents:
  triage:
    description: Triage
executor:
  type: echo
remote_nodes:
  rpc-node:
    unix_socket: ` + sockPath + `
    allowed_repo_roots:
      - ` + rpcRoot + `
    allowed_worktree_roots:
      - ` + rpcRoot + `
  ssh-node:
    transport: ssh_exec
    host: acme-gpu-1
    allowed_commands:
      - sample-ctl
    command:
      - ` + fakeSSH + `
`
	if err := os.WriteFile(filepath.Join(ws, "config.yaml"), []byte(cfgContent), 0o600); err != nil {
		t.Fatal(err)
	}

	// 1. xtwin node list
	outList, err := runCLIForTest(t, "node", "list", "--workspace", ws)
	if err != nil {
		t.Fatalf("node list failed: %v out=%s", err, outList)
	}
	var listRes struct {
		OK    bool `json:"ok"`
		Count int  `json:"count"`
		Nodes []struct {
			Name      string `json:"name"`
			Transport string `json:"transport"`
		} `json:"nodes"`
	}
	if err := json.Unmarshal([]byte(outList), &listRes); err != nil || !listRes.OK || listRes.Count != 2 {
		t.Fatalf("unexpected node list output: err=%v res=%+v raw=%s", err, listRes, outList)
	}

	// 2. xtwin node ping (both ssh_exec and node_rpc)
	outPingSSH, err := runCLIForTest(t, "node", "ping", "--workspace", ws, "ssh-node")
	if err != nil || !strings.Contains(outPingSSH, `"ssh_exec"`) {
		t.Fatalf("node ping ssh-node failed: err=%v out=%s", err, outPingSSH)
	}
	outPingRPC, err := runCLIForTest(t, "node", "ping", "--workspace", ws, "rpc-node")
	if err != nil || !strings.Contains(outPingRPC, `"node_rpc"`) {
		t.Fatalf("node ping rpc-node failed: err=%v out=%s", err, outPingRPC)
	}

	// 3. xtwin node ls & xtwin node read on node_rpc
	outLS, err := runCLIForTest(t, "node", "ls", "--workspace", ws, "rpc-node", "docs")
	if err != nil || !strings.Contains(outLS, `"readme.md"`) {
		t.Fatalf("node ls failed: err=%v out=%s", err, outLS)
	}
	outRead, err := runCLIForTest(t, "node", "read", "--workspace", ws, "rpc-node", "docs/readme.md")
	if err != nil || !strings.Contains(outRead, "# Sample Doc") {
		t.Fatalf("node read failed: err=%v out=%s", err, outRead)
	}
	if _, err := runCLIForTest(t, "node", "read", "--workspace", ws, "ssh-node", "docs/readme.md"); err == nil {
		t.Fatal("expected node read on ssh_exec node to fail")
	}

	// 4. xtwin node exec allowlisted + rejected + nonzero
	outExecOK, err := runCLIForTest(t, "node", "exec", "--workspace", ws, "ssh-node", "--", "sample-ctl", "status", "--json")
	if err != nil || !strings.Contains(outExecOK, "ssh-exec:sample-ctl:status --json") {
		t.Fatalf("node exec allowlisted failed: err=%v out=%s", err, outExecOK)
	}
	if _, err := runCLIForTest(t, "node", "exec", "--workspace", ws, "ssh-node", "--", "forbidden-cmd"); !errors.Is(err, errcode.ErrSecurityHighRisk) {
		t.Fatalf("expected ErrSecurityHighRisk for disallowed cmd, got %v", err)
	}
	outExecNZ, err := runCLIForTest(t, "node", "exec", "--workspace", ws, "ssh-node", "--", "sample-ctl", "nonzero")
	var exitErr *ExitError
	if !errors.As(err, &exitErr) || exitErr.Code != 4 || !strings.Contains(outExecNZ, "errline") {
		t.Fatalf("expected ExitError(4) with captured stderr, got err=%v out=%s", err, outExecNZ)
	}
	outExecAllowNZ, err := runCLIForTest(t, "node", "exec", "--workspace", ws, "--allow-nonzero", "ssh-node", "--", "sample-ctl", "nonzero")
	if err != nil || !strings.Contains(outExecAllowNZ, `"exit_code": 4`) {
		t.Fatalf("expected --allow-nonzero to succeed with exit_code=4, got err=%v out=%s", err, outExecAllowNZ)
	}

	// 5. xtwin node exec on node_rpc
	outExecRPC, err := runCLIForTest(t, "node", "exec", "--workspace", ws, "rpc-node", "--", "/bin/sh", "-c", "echo rpc-ok")
	if err != nil || !strings.Contains(outExecRPC, "rpc-ok") {
		t.Fatalf("node exec rpc-node failed: err=%v out=%s", err, outExecRPC)
	}

	cancel()
	select {
	case <-srvErr:
	case <-time.After(5 * time.Second):
		t.Fatal("timed out stopping unix socket server")
	}
}
