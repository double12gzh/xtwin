package cli

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/double12gzh/xtwin/internal/config"
	"github.com/double12gzh/xtwin/internal/node"
)

func TestCLINodePullMirrorManifestAndDryRun(t *testing.T) {
	remoteRoot := t.TempDir()
	docsDir := filepath.Join(remoteRoot, "docs")
	if err := os.MkdirAll(docsDir, 0o750); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(docsDir, "README.md"), []byte("# Sample Docs\nhello world\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(docsDir, "cases.md"), []byte("- case 1\n- case 2\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(docsDir, "notes.txt"), []byte("skip me\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	sockDir, err := os.MkdirTemp("", "xtpull-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(sockDir) })
	sockPath := filepath.Join(sockDir, "node.sock")

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	errCh := make(chan error, 1)
	go func() {
		errCh <- node.ServeUnixSocket(ctx, sockPath, node.ServerOptions{
			AllowedRoot: remoteRoot,
			Readonly:    true,
			UnixSocket:  sockPath,
		})
	}()

	// Wait for socket readiness.
	probeClient, err := node.NewClient("buildbox", config.RemoteNodeConfig{UnixSocket: sockPath, Readonly: true})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = probeClient.Close() }()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		pCtx, pCancel := context.WithTimeout(ctx, time.Second)
		_, pErr := probeClient.Ping(pCtx)
		pCancel()
		if pErr == nil {
			break
		}
		select {
		case sErr := <-errCh:
			t.Fatalf("node server exited early: %v", sErr)
		case <-time.After(20 * time.Millisecond):
		}
	}

	ws := t.TempDir()
	cfgYAML := `version: "1"
preset: team
roles:
  default: triage
agents:
  triage:
    description: Triage
executor:
  type: echo
remote_nodes:
  buildbox:
    unix_socket: ` + sockPath + `
    readonly: true
`
	if err := os.WriteFile(filepath.Join(ws, "config.yaml"), []byte(cfgYAML), 0o600); err != nil {
		t.Fatal(err)
	}

	localMirror := filepath.Join(t.TempDir(), "mirror")

	// 1. Dry-run reports would_update without writing files.
	dryOut, err := runCLIForTest(t, "node", "pull",
		"--workspace", ws,
		"--include", "*.md",
		"--dry-run",
		"buildbox", "docs", localMirror,
	)
	if err != nil {
		t.Fatalf("node pull --dry-run failed: %v\nout=%s", err, dryOut)
	}
	var dryResp struct {
		OK           bool                          `json:"ok"`
		DryRun       bool                          `json:"dry_run"`
		MatchedCount int                           `json:"matched_count"`
		Written      int                           `json:"written"`
		Files        map[string]nodePullFileReport `json:"files"`
	}
	if err := json.Unmarshal([]byte(dryOut), &dryResp); err != nil {
		t.Fatalf("unmarshal dryOut: %v", err)
	}
	if !dryResp.OK || !dryResp.DryRun || dryResp.MatchedCount != 2 || dryResp.Written != 0 || dryResp.Files["README.md"].Action != "would_update" {
		t.Fatalf("unexpected dry-run response: %+v", dryResp)
	}
	if _, err := os.Stat(filepath.Join(localMirror, "README.md")); !os.IsNotExist(err) {
		t.Fatalf("expected dry-run not to write local README.md")
	}

	// 2. Real pull writes only *.md files + manifest.json.
	pullOut, err := runCLIForTest(t, "node", "pull",
		"--workspace", ws,
		"--include", "*.md",
		"--manifest",
		"buildbox", "docs", localMirror,
	)
	if err != nil {
		t.Fatalf("node pull failed: %v\nout=%s", err, pullOut)
	}
	var pullResp struct {
		OK           bool                          `json:"ok"`
		Written      int                           `json:"written"`
		Unchanged    int                           `json:"unchanged"`
		ManifestPath string                        `json:"manifest_path"`
		Files        map[string]nodePullFileReport `json:"files"`
	}
	if err := json.Unmarshal([]byte(pullOut), &pullResp); err != nil {
		t.Fatalf("unmarshal pullOut: %v", err)
	}
	if !pullResp.OK || pullResp.Written != 2 || pullResp.Unchanged != 0 || pullResp.ManifestPath == "" {
		t.Fatalf("unexpected pull response: %+v", pullResp)
	}
	if _, err := os.Stat(filepath.Join(localMirror, "notes.txt")); !os.IsNotExist(err) {
		t.Fatalf("expected notes.txt to be excluded by --include '*.md'")
	}
	if _, err := os.Stat(pullResp.ManifestPath); err != nil {
		t.Fatalf("expected manifest.json to exist: %v", err)
	}

	// 3. Second pull is idempotent (unchanged=2) and reports missing explicit files.
	pull2Out, err := runCLIForTest(t, "node", "pull",
		"--workspace", ws,
		"--files", "README.md,cases.md,missing.md",
		"buildbox", "docs", localMirror,
	)
	if err != nil {
		t.Fatalf("second node pull failed: %v\nout=%s", err, pull2Out)
	}
	var pull2Resp struct {
		OK           bool     `json:"ok"`
		Written      int      `json:"written"`
		Unchanged    int      `json:"unchanged"`
		MissingFiles []string `json:"missing_files"`
	}
	if err := json.Unmarshal([]byte(pull2Out), &pull2Resp); err != nil {
		t.Fatalf("unmarshal pull2Out: %v", err)
	}
	if !pull2Resp.OK || pull2Resp.Written != 0 || pull2Resp.Unchanged != 2 || len(pull2Resp.MissingFiles) != 1 || pull2Resp.MissingFiles[0] != "missing.md" {
		t.Fatalf("unexpected second pull response: %+v", pull2Resp)
	}

	cancel()
}
