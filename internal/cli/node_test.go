package cli

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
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
